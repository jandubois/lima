// SPDX-FileCopyrightText: Copyright The Lima Authors
// SPDX-License-Identifier: Apache-2.0

package cidata

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

// TestDisksScriptFindsDeviceByID runs 05-lima-disks.sh with a temporary directory in place of /sys/block.
func TestDisksScriptFindsDeviceByID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script needs a POSIX shell")
	}
	const id = "00112233445566778899aabbccddeeff"
	vpd := func(lastByte string) string {
		return "\x00\x83\x00\x14\x01\x03\x00\x10\x00\x11\x22\x33\x44\x55\x66\x77\x88\x99\xaa\xbb\xcc\xdd\xee" + lastByte
	}
	b, err := os.ReadFile(filepath.Join("cidata.TEMPLATE.d", "boot.Linux", "05-lima-disks.sh"))
	assert.NilError(t, err)
	script := string(b)
	assert.Assert(t, strings.Contains(script, "/sys/block/"))

	// This PATH leaves out the tools that change a disk, so the script can't run them.
	bin := t.TempDir()
	for _, tool := range []string{"od", "seq", "tr"} {
		path, err := exec.LookPath(tool)
		assert.NilError(t, err)
		assert.NilError(t, os.Symlink(path, filepath.Join(bin, tool)))
	}
	bash, err := exec.LookPath("bash")
	assert.NilError(t, err)

	for _, tc := range []struct {
		name, id, partition, expectedErr string
		devices                          map[string]string
	}{
		{name: "no ID", partition: "/dev/limatest1"},
		{name: "one match", id: id, devices: map[string]string{"sdx": vpd("\xfe"), "sdy": vpd("\xff")}, partition: "/dev/sdy1"},
		{name: "no match", id: id, devices: map[string]string{"sdx": vpd("\xfe")}, expectedErr: "for disk 'data', found 0"},
		{name: "two matches", id: id, devices: map[string]string{"sdx": vpd("\xff"), "sdy": vpd("\xff")}, expectedErr: "for disk 'data', found 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sysBlock := t.TempDir()
			for name, content := range tc.devices {
				dir := filepath.Join(sysBlock, name, "device")
				assert.NilError(t, os.MkdirAll(dir, 0o755))
				assert.NilError(t, os.WriteFile(filepath.Join(dir, "vpd_pg83"), []byte(content), 0o644))
			}
			cmd := exec.CommandContext(t.Context(), bash, "-c", strings.ReplaceAll(script, "/sys/block/", sysBlock+"/"))
			cmd.Env = []string{
				"PATH=" + bin,
				"LIMA_CIDATA_DISKS=1",
				"LIMA_CIDATA_DISK_0_NAME=data",
				"LIMA_CIDATA_DISK_0_DEVICE=limatest",
				"LIMA_CIDATA_DISK_0_FORMAT=false",
				"LIMA_CIDATA_DISK_0_FSTYPE=",
				"LIMA_CIDATA_DISK_0_FSARGS=",
				"LIMA_CIDATA_DISK_0_MOUNT=false",
				"LIMA_CIDATA_DISK_0_MOUNTPOINT=",
			}
			if tc.id != "" {
				cmd.Env = append(cmd.Env, "LIMA_CIDATA_DISK_0_ID="+tc.id)
			}
			out, err := cmd.CombinedOutput()
			if tc.expectedErr != "" {
				assert.ErrorContains(t, err, "exit status 1")
				assert.Assert(t, strings.Contains(string(out), tc.expectedErr), "%s", out)
				assert.Assert(t, !strings.Contains(string(out), "PARTITION="), "%s", out)
				return
			}
			assert.NilError(t, err, "%s", out)
			// The script runs with `set -x`.
			assert.Assert(t, strings.Contains(string(out), "+ PARTITION="+tc.partition+"\n"), "%s", out)
		})
	}
}
