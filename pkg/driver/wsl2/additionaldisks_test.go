// SPDX-FileCopyrightText: Copyright The Lima Authors
// SPDX-License-Identifier: Apache-2.0

package wsl2

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lima-vm/go-qcow2reader/image/vhdx"
	"gotest.tools/v3/assert"

	"github.com/lima-vm/lima/v2/pkg/limatype/filenames"
	"github.com/lima-vm/lima/v2/pkg/store"
)

func newTestDisk(t *testing.T) *store.Disk {
	t.Helper()
	t.Setenv("LIMA_HOME", t.TempDir())
	diskDir, err := store.DiskDir("data")
	assert.NilError(t, err)
	assert.NilError(t, os.MkdirAll(diskDir, 0o700))
	assert.NilError(t, os.WriteFile(filepath.Join(diskDir, filenames.DataDisk), make([]byte, 1024*1024), 0o644))
	return inspectTestDisk(t)
}

func inspectTestDisk(t *testing.T) *store.Disk {
	t.Helper()
	disk, err := store.InspectDisk("data", nil)
	assert.NilError(t, err)
	return disk
}

func TestEnsureVHDX(t *testing.T) {
	disk := newTestDisk(t)
	dataDisk := filepath.Join(disk.Dir, filenames.DataDisk)
	link := vhdxLinkPath(disk.Dir)
	assert.NilError(t, os.WriteFile(link, []byte("stale"), 0o644))

	id, err := ensureVHDX(t.Context(), disk)
	assert.NilError(t, err)
	converted, err := os.Stat(dataDisk)
	assert.NilError(t, err)
	linked, err := os.Stat(link)
	assert.NilError(t, err)
	assert.Assert(t, os.SameFile(converted, linked), "the link and the converted disk are different files")
	content, err := os.ReadFile(link)
	assert.NilError(t, err)
	assert.Equal(t, len(id), 32)
	rawID, err := hex.DecodeString(id)
	assert.NilError(t, err)
	assert.Assert(t, bytes.Contains(content, rawID), "the file does not contain the ID %s", id)

	disk = inspectTestDisk(t)
	assert.Equal(t, disk.Format, string(vhdx.Type))
	assert.Equal(t, disk.Size, int64(1024*1024))

	secondID, err := ensureVHDX(t.Context(), disk)
	assert.NilError(t, err)
	assert.Equal(t, secondID, id)
	kept, err := os.Stat(dataDisk)
	assert.NilError(t, err)
	assert.Assert(t, os.SameFile(converted, kept), "the second call replaced the disk")
}

func TestLockForDetach(t *testing.T) {
	instDir, otherDir := t.TempDir(), t.TempDir()
	for _, tc := range []struct {
		name, holder string
		expected     bool
	}{
		{name: "unlocked", expected: true},
		{name: "locked by the instance", holder: instDir, expected: true},
		{name: "locked by a deleted instance", holder: filepath.Join(otherDir, "deleted"), expected: true},
		{name: "locked by another instance", holder: otherDir, expected: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk := newTestDisk(t)
			if tc.holder != "" {
				assert.NilError(t, disk.Lock(tc.holder))
				disk = inspectTestDisk(t)
			}
			locked, err := lockForDetach(disk, instDir)
			assert.NilError(t, err)
			assert.Equal(t, locked, tc.expected)
			expectedHolder := instDir
			if !tc.expected {
				expectedHolder = tc.holder
			}
			assert.Equal(t, inspectTestDisk(t).InstanceDir, expectedHolder)
			if locked {
				assert.NilError(t, unlockAfterDetach(disk))
				assert.Equal(t, inspectTestDisk(t).InstanceDir, "")
				assert.NilError(t, unlockAfterDetach(disk), "the lock is already gone")
			}
		})
	}
}
