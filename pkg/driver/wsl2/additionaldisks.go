// SPDX-FileCopyrightText: Copyright The Lima Authors
// SPDX-License-Identifier: Apache-2.0

package wsl2

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lima-vm/go-qcow2reader"
	"github.com/lima-vm/go-qcow2reader/image/vhdx"
	"github.com/sirupsen/logrus"

	"github.com/lima-vm/lima/v2/pkg/imgutil/proxyimgutil"
	"github.com/lima-vm/lima/v2/pkg/limatype/filenames"
	"github.com/lima-vm/lima/v2/pkg/store"
)

// vhdxLinkPath returns the path of the hard link to the data disk in diskDir.
// `wsl.exe --mount --vhd` only attaches a VHDX file if its name ends in `.vhdx`.
func vhdxLinkPath(diskDir string) string {
	return filepath.Join(diskDir, filenames.DataDisk+".vhdx")
}

// ensureVHDX converts the disk to VHDX in place if it has another format, creates the link at vhdxLinkPath,
// and returns the VirtualDiskId as 32 lowercase hex digits, in the byte order of the guest's vpd_pg83.
func ensureVHDX(ctx context.Context, disk *store.Disk) (string, error) {
	dataDisk := filepath.Join(disk.Dir, filenames.DataDisk)
	if disk.Format != string(vhdx.Type) {
		logrus.Infof("Converting disk %#q from %s to VHDX", disk.Name, disk.Format)
		if err := proxyimgutil.NewDiskUtil(ctx).Convert(ctx, vhdx.Type, dataDisk, dataDisk, nil, true); err != nil {
			return "", fmt.Errorf("failed to convert disk %#q to VHDX: %w", disk.Name, err)
		}
	}
	if err := ensureHardLink(dataDisk, vhdxLinkPath(disk.Dir)); err != nil {
		return "", err
	}
	return virtualDiskID(dataDisk)
}

// ensureHardLink makes link a hard link to target.
func ensureHardLink(target, link string) error {
	targetInfo, err := os.Stat(target)
	if err != nil {
		return err
	}
	linkInfo, err := os.Stat(link)
	if err == nil {
		if os.SameFile(targetInfo, linkInfo) {
			return nil
		}
		// A conversion replaces the target, so the link can still name the previous file.
		err = os.Remove(link)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Link(target, link)
}

func virtualDiskID(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	img, err := qcow2reader.Open(f)
	if err != nil {
		return "", err
	}
	defer img.Close()
	v, ok := img.(*vhdx.Vhdx)
	if !ok {
		return "", fmt.Errorf("expected %#q to be a VHDX image, got %s", path, img.Type())
	}
	id := v.VirtualDiskID()
	return hex.EncodeToString(id[:]), nil
}

// lockForDetach locks the disk for the instance in instDir, so that another instance can't start using the disk
// while it is being detached. It returns false if another instance holds the lock, or if another process locks
// the disk for the same instance at the same time.
func lockForDetach(disk *store.Disk, instDir string) (bool, error) {
	if err := disk.UnlockForInstance(instDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	err := disk.Lock(instDir)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return err == nil, err
}

// unlockAfterDetach releases the lock from lockForDetach.
func unlockAfterDetach(disk *store.Disk) error {
	// A forced stop does not wait forever for the host agent to exit. So the host agent can unlock this disk
	// while another Lima process does the same, and the lock may already be gone.
	if err := disk.Unlock(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
