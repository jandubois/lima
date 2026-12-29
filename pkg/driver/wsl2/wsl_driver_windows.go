// SPDX-FileCopyrightText: Copyright The Lima Authors
// SPDX-License-Identifier: Apache-2.0

package wsl2

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/sirupsen/logrus"

	"github.com/lima-vm/lima/v2/pkg/driver"
	"github.com/lima-vm/lima/v2/pkg/freeport"
	"github.com/lima-vm/lima/v2/pkg/limatype"
	"github.com/lima-vm/lima/v2/pkg/reflectutil"
	"github.com/lima-vm/lima/v2/pkg/store"
	"github.com/lima-vm/lima/v2/pkg/windows"
)

var knownYamlProperties = []string{
	"AdditionalDisks",
	"Arch",
	"Audio",
	"Containerd",
	"CopyToHost",
	"CPUType",
	"Disk",
	"DNS",
	"Env",
	"HostResolver",
	"Images",
	"Message",
	"Mounts",
	"MountType",
	"NetworkOpts",
	"Param",
	"Plain",
	"PortForwards",
	"Probes",
	"PropagateProxyEnv",
	"Provision",
	"SSH",
	"TPM",
	"VMType",
}

const Enabled = true

type LimaWslDriver struct {
	Instance *limatype.Instance

	SSHLocalPort int
	vSockPort    int
	virtioPort   string
}

var (
	_ driver.Driver                 = (*LimaWslDriver)(nil)
	_ driver.GuestSSHHostKeysReader = (*LimaWslDriver)(nil)
)

func New() *LimaWslDriver {
	port, err := freeport.VSock()
	if err != nil {
		logrus.WithError(err).Error("failed to get free VSock port")
	}

	return &LimaWslDriver{
		vSockPort:  port,
		virtioPort: "",
	}
}

func (l *LimaWslDriver) Configure(ctx context.Context, inst *limatype.Instance) (*driver.ConfiguredDriver, error) {
	cfg := inst.Config
	if cfg.VMType == nil {
		cfg.VMType = new(limatype.WSL2)
	}
	if cfg.MountType == nil {
		cfg.MountType = new(limatype.WSLMount)
	}
	if err := validateConfig(ctx, cfg); err != nil {
		return nil, err
	}

	l.Instance = inst
	l.SSHLocalPort = inst.SSHLocalPort

	return &driver.ConfiguredDriver{
		Driver: l,
	}, nil
}

func (l *LimaWslDriver) Validate(ctx context.Context) error {
	// Configure, which deletion also uses, runs validateConfig, so these start-time checks are here.
	if cfg := l.Instance.Config; cfg != nil {
		if cfg.NetworkOpts.HostLoopback != nil && !*cfg.NetworkOpts.HostLoopback {
			return fmt.Errorf("field `networkOpts.hostLoopback: false` is not supported for vmType: %s", limatype.WSL2)
		}
		for i, d := range cfg.AdditionalDisks {
			// All distros share one kernel, so the swap would stay active after the distro stops and the disk is detached.
			if d.FSType != nil && *d.FSType == "swap" {
				return fmt.Errorf("field `additionalDisks[%d].fsType: swap` is not supported for vmType: %s", i, limatype.WSL2)
			}
		}
	}
	return validateConfig(ctx, l.Instance.Config)
}

func validateConfig(_ context.Context, cfg *limatype.LimaYAML) error {
	if cfg == nil {
		return errors.New("configuration is nil")
	}
	if cfg.MountType != nil && *cfg.MountType != limatype.WSLMount {
		return fmt.Errorf("field `mountType` must be %#q for WSL2 driver, got %#q", limatype.WSLMount, *cfg.MountType)
	}
	if len(cfg.BlockDevices) > 0 {
		return fmt.Errorf("field `blockDevices` is not supported for vmType: %s", limatype.WSL2)
	}
	// TODO: revise this list for WSL2
	if cfg.VMType != nil {
		if unknown := reflectutil.UnknownNonEmptyFields(cfg, knownYamlProperties...); len(unknown) > 0 {
			logrus.Warnf("Ignoring: vmType %s: %+v", *cfg.VMType, unknown)
		}
	}

	if cfg.OS != nil && *cfg.OS == limatype.WINDOWS {
		return errors.New("currently Windows guest OS is only supported on QEMU")
	}

	if cfg.Arch != nil && !limatype.IsNativeArch(*cfg.Arch) {
		return fmt.Errorf("unsupported arch: %#q", *cfg.Arch)
	}

	if cfg.TPM != nil && *cfg.TPM {
		return errors.New("field `tpm` is not supported on WSL2 driver")
	}

	if cfg.VMType != nil {
		if cfg.Images != nil && cfg.Arch != nil {
			// TODO: real filetype checks
			tarFileRegex := regexp.MustCompile(`\.(tar|tgz|txz|tbz2|tzst|tar\.(gz|xz|bz2|zstd|zst))$`)
			unsupportedVMImgRegex := regexp.MustCompile(`\.(qcow2|raw|img|iso|ipsw)(\.(gz|xz|bz2|zstd|zst))?$`)
			squashfsRegex := regexp.MustCompile(`\.squashfs(\.(gz|xz|bz2|zstd|zst))?$`)
			for i, image := range cfg.Images {
				if unknown := reflectutil.UnknownNonEmptyFields(image, "File", "Variant", "ArchVariant"); len(unknown) > 0 {
					logrus.Warnf("Ignoring: vmType %s: images[%d]: %+v", *cfg.VMType, i, unknown)
				}
				if image.Arch == *cfg.Arch {
					location := image.Location
					if !tarFileRegex.MatchString(location) {
						if unsupportedVMImgRegex.MatchString(location) {
							return fmt.Errorf("unsupported image type for %s: %q. %s only supports importing tar archive root filesystems, not standard VM disk images", *cfg.VMType, location, *cfg.VMType)
						}
						if squashfsRegex.MatchString(location) {
							return fmt.Errorf("unsupported image type for %s: %q. %s does not natively support importing SquashFS images; please convert the image to a tar archive before importing", *cfg.VMType, location, *cfg.VMType)
						}
						return fmt.Errorf("unsupported image type for %s: %q. A tar archive root filesystem (.tar, .tar.gz, .tar.xz, etc.) is required", *cfg.VMType, location)
					}
				}
			}
		}

		if cfg.Mounts != nil {
			for i, mount := range cfg.Mounts {
				if unknown := reflectutil.UnknownNonEmptyFields(mount, "Location",
					"MountPoint",
					"Writable",
					"SSHFS",
					"NineP",
				); len(unknown) > 0 {
					logrus.Warnf("Ignoring: vmType %s: mounts[%d]: %+v", *cfg.VMType, i, unknown)
				}
			}
		}

		if cfg.Networks != nil {
			for i, network := range cfg.Networks {
				if unknown := reflectutil.UnknownNonEmptyFields(network); len(unknown) > 0 {
					logrus.Warnf("Ignoring: vmType %s: networks[%d]: %+v", *cfg.VMType, i, unknown)
				}
			}
		}

		audio := cfg.Audio
		if audio.Device != nil && *audio.Device == "" {
			audio.Device = nil
		}
		if audio.Interface != nil && *audio.Interface == "" {
			audio.Interface = nil
		}
		if audio.Microphone != nil && !*audio.Microphone {
			audio.Microphone = nil
		}
		if unknown := reflectutil.UnknownNonEmptyFields(audio); len(unknown) > 0 {
			logrus.Warnf("Ignoring: vmType %s: audio: %+v", *cfg.VMType, unknown)
		}
	}

	return nil
}

//go:embed boot.Linux/*.sh
var bootLinuxFS embed.FS

func (l *LimaWslDriver) BootScripts(_ context.Context) (map[string][]byte, error) {
	scripts := make(map[string][]byte)

	entries, err := bootLinuxFS.ReadDir("boot.Linux")
	if err != nil {
		return scripts, err
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		entryPath := "boot.Linux/" + entry.Name()

		content, err := bootLinuxFS.ReadFile(entryPath)
		if err != nil {
			return nil, err
		}

		scripts[entryPath] = content
	}

	return scripts, nil
}

func (l *LimaWslDriver) InspectStatus(ctx context.Context, inst *limatype.Instance) string {
	status, err := getWslStatus(ctx, inst.Name)
	if err != nil {
		inst.Status = limatype.StatusBroken
		inst.Errors = append(inst.Errors, err)
	} else {
		inst.Status = status
	}

	inst.SSHLocalPort = 22

	// Each `wsl -d` from getSSHAddress restarts WSL's idle timer for the
	// distro, so skip it while no host agent runs. Otherwise, when another
	// program relaunches the distro after `limactl stop` terminates it, the
	// status checks keep it from going idle and the stop times out.
	if inst.Status == limatype.StatusRunning && inst.HostAgentPID != 0 {
		sshAddr, err := getSSHAddress(ctx, inst.Name)
		if err == nil {
			inst.SSHAddress = sshAddr
		} else {
			inst.Errors = append(inst.Errors, err)
		}
	}

	return string(inst.Status)
}

func (l *LimaWslDriver) Delete(ctx context.Context) error {
	distroName := "lima-" + l.Instance.Name
	status, err := getWslStatus(ctx, l.Instance.Name)
	if err != nil {
		return err
	}
	disks := l.additionalDisks()
	if status == limatype.StatusRunning && len(disks) > 0 {
		if err := stopVM(ctx, distroName); err != nil {
			logrus.WithError(err).Warn("Failed to stop the WSL2 VM before unregistering it")
		}
	}
	switch status {
	case limatype.StatusRunning, limatype.StatusStopped, limatype.StatusBroken, limatype.StatusInstalling:
		if err := unregisterVM(ctx, distroName); err != nil {
			return err
		}
	default:
		logrus.Info("WSL VM is not running or does not exist, skipping deletion")
	}
	if err := l.detachDisks(ctx, disks); err != nil {
		logrus.WithError(err).Warn("Failed to detach the additional disks")
	}
	return nil
}

func (l *LimaWslDriver) additionalDisks() []limatype.Disk {
	if l.Instance.Config == nil {
		return nil
	}
	return l.Instance.Config.AdditionalDisks
}

// attachDisk attaches a disk that is locked for the instance, and returns its VirtualDiskId.
func attachDisk(ctx context.Context, disk *store.Disk) (string, error) {
	id, err := ensureVHDX(ctx, disk)
	if err != nil {
		return "", err
	}
	return id, attachVHD(ctx, vhdxLinkPath(disk.Dir))
}

// detachDisks detaches and unlocks the disks. The distro must be stopped, because WSL detaches a disk even while
// the guest has it mounted, and any data that the guest has not synced yet is then lost.
func (l *LimaWslDriver) detachDisks(ctx context.Context, disks []limatype.Disk) error {
	var errs []error
	for _, d := range disks {
		errs = append(errs, l.detachDisk(ctx, d.Name))
	}
	return errors.Join(errs...)
}

// detachDisk detaches and unlocks a disk, unless its lock is held elsewhere.
func (l *LimaWslDriver) detachDisk(ctx context.Context, diskName string) (retErr error) {
	disk, err := store.InspectDisk(diskName, nil)
	if err != nil {
		return fmt.Errorf("failed to load disk %#q: %w", diskName, err)
	}
	locked, err := lockForDetach(disk, l.Instance.Dir)
	if err != nil {
		return fmt.Errorf("failed to lock disk %#q for detaching: %w", diskName, err)
	}
	if !locked {
		// Another instance uses the disk, or another process is already detaching it for this instance.
		logrus.Infof("Not detaching disk %#q, because it is locked", diskName)
		return nil
	}
	defer func() {
		retErr = errors.Join(retErr, unlockAfterDetach(disk))
	}()
	link := vhdxLinkPath(disk.Dir)
	if _, err := os.Stat(link); errors.Is(err, os.ErrNotExist) {
		// The disk is not attached. Lima attaches it through this link, and Windows refuses to delete an attached file.
		return nil
	}
	return detachVHD(ctx, link)
}

func (l *LimaWslDriver) Start(ctx context.Context) (_ chan error, retErr error) {
	if l.Instance.Config.SSH.OverVsock != nil && *l.Instance.Config.SSH.OverVsock {
		// Probably never supportable for WSL2
		logrus.Warn(".ssh.overVsock is not supported for WSL2 driver")
	}
	logrus.Infof("Starting WSL VM")
	status, err := getWslStatus(ctx, l.Instance.Name)
	if err != nil {
		return nil, err
	}

	distroName := "lima-" + l.Instance.Name

	if status == limatype.StatusUninitialized {
		if err := EnsureFs(ctx, l.Instance); err != nil {
			return nil, err
		}
		if err := initVM(ctx, l.Instance.Dir, distroName); err != nil {
			return nil, err
		}
	}

	disks := l.additionalDisks()
	if status == limatype.StatusRunning && len(disks) > 0 {
		// The distro outlived its host agent and may still have the disks mounted.
		if err := stopVM(ctx, distroName); err != nil {
			return nil, err
		}
	}

	var (
		lockedDisks []limatype.Disk
		diskIDs     []string
		vmStarted   bool
	)
	defer func() {
		if retErr == nil || len(lockedDisks) == 0 {
			return
		}
		ctx := context.WithoutCancel(ctx)
		if vmStarted {
			if err := stopVM(ctx, distroName); err != nil {
				logrus.WithError(err).Warn("Not detaching the additional disks, because the WSL2 VM did not stop")
				return
			}
		}
		if err := l.detachDisks(ctx, lockedDisks); err != nil {
			logrus.WithError(err).Warn("Failed to detach the additional disks")
		}
	}()
	for _, d := range disks {
		disk, err := store.InspectDisk(d.Name, d.FSType)
		if err != nil {
			return nil, fmt.Errorf("failed to load disk %#q: %w", d.Name, err)
		}
		logrus.Infof("Attaching disk %#q", d.Name)
		if err := disk.LockForInstance(l.Instance.Dir); err != nil {
			return nil, fmt.Errorf("failed to attach disk %#q: %w", d.Name, err)
		}
		lockedDisks = append(lockedDisks, d)
		id, err := attachDisk(ctx, disk)
		if err != nil {
			return nil, fmt.Errorf("failed to attach disk %#q: %w", d.Name, err)
		}
		diskIDs = append(diskIDs, id)
	}

	errCh := make(chan error)

	// Set before the call, because a failed or canceled startVM can still leave the distro running.
	vmStarted = true
	if err := startVM(ctx, distroName); err != nil {
		return nil, err
	}

	if err := provisionVM(
		ctx,
		l.Instance.Dir,
		l.Instance.Name,
		distroName,
		diskIDs,
		errCh,
	); err != nil {
		return nil, err
	}

	keepAlive(ctx, distroName, errCh)

	return errCh, err
}

// CanRunGUI requires WSLg, which requires specific version of WSL2 to be installed.
// TODO: Add check and add support for WSLg (instead of VNC) to hostagent.
func (l *LimaWslDriver) canRunGUI() bool {
	return false
}

func (l *LimaWslDriver) RunGUI(_ context.Context) error {
	return fmt.Errorf("RunGUI is not supported for the given driver '%s' and display '%s'", "wsl", *l.Instance.Config.Video.Display)
}

func (l *LimaWslDriver) Stop(ctx context.Context) error {
	logrus.Info("Shutting down WSL2 VM")
	distroName := "lima-" + l.Instance.Name
	if err := stopVM(ctx, distroName); err != nil {
		return err
	}
	// Disks stay attached when the distro stops.
	return l.detachDisks(ctx, l.additionalDisks())
}

// GuestAgentConn returns the guest agent connection, or nil (if forwarded by ssh).
// As of 08-01-2024, github.com/mdlayher/vsock does not natively support vsock on
// Windows, so use the winio library to create the connection.
func (l *LimaWslDriver) GuestAgentConn(ctx context.Context) (net.Conn, string, error) {
	VMIDStr, err := windows.GetInstanceVMID(ctx, fmt.Sprintf("lima-%s", l.Instance.Name))
	if err != nil {
		return nil, "", err
	}
	VMIDGUID, err := guid.FromString(VMIDStr)
	if err != nil {
		return nil, "", err
	}
	sockAddr := &winio.HvsockAddr{
		VMID:      VMIDGUID,
		ServiceID: winio.VsockServiceID(uint32(l.vSockPort)),
	}
	conn, err := winio.Dial(ctx, sockAddr)
	if err != nil {
		return nil, "", err
	}

	return conn, "vsock", nil
}

func (l *LimaWslDriver) Info(_ context.Context) driver.Info {
	var info driver.Info
	info.Name = "wsl2"
	if l.Instance != nil {
		info.InstanceDir = l.Instance.Dir
	}
	info.VirtioPort = l.virtioPort
	info.VsockPort = l.vSockPort

	info.Features = driver.DriverFeatures{
		DynamicSSHAddress:    true,
		StaticSSHPort:        true,
		SkipSocketForwarding: true,
		NoCloudInit:          true,
		CanRunGUI:            l.canRunGUI(),
	}
	return info
}

// GuestSSHHostKeys implements driver.GuestSSHHostKeysReader.
func (l *LimaWslDriver) GuestSSHHostKeys(ctx context.Context) ([]byte, error) {
	return readGuestSSHHostKeys(ctx, "lima-"+l.Instance.Name)
}

func (l *LimaWslDriver) SSHAddress(_ context.Context) (string, error) {
	return "127.0.0.1", nil
}

func (l *LimaWslDriver) Create(_ context.Context) error {
	return nil
}

func (l *LimaWslDriver) CreateDisk(_ context.Context) error {
	return nil
}

func (l *LimaWslDriver) ChangeDisplayPassword(_ context.Context, _ string) error {
	return nil
}

func (l *LimaWslDriver) DisplayConnection(_ context.Context) (string, error) {
	return "", nil
}

func (l *LimaWslDriver) CreateSnapshot(_ context.Context, _ string) error {
	return errUnimplemented
}

func (l *LimaWslDriver) ApplySnapshot(_ context.Context, _ string) error {
	return errUnimplemented
}

func (l *LimaWslDriver) DeleteSnapshot(_ context.Context, _ string) error {
	return errUnimplemented
}

func (l *LimaWslDriver) ListSnapshots(_ context.Context) ([]driver.Snapshot, error) {
	return nil, errUnimplemented
}

func (l *LimaWslDriver) ForwardGuestAgent(_ context.Context) bool {
	// If driver is not providing, use host agent
	return l.vSockPort == 0 && l.virtioPort == ""
}

func (l *LimaWslDriver) AdditionalSetupForSSH(_ context.Context) error {
	return nil
}
