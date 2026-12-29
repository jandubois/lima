// SPDX-FileCopyrightText: Copyright The Lima Authors
// SPDX-License-Identifier: Apache-2.0

package wsl2

import (
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

func TestLimaInitScript(t *testing.T) {
	const (
		mnt  = `export LIMA_CIDATA_MNT="$(/usr/bin/wslpath 'C:\lima\cidata')"` + "\n"
		boot = `exec "$LIMA_CIDATA_MNT/boot.sh"`
	)
	for _, tc := range []struct {
		name     string
		diskIDs  []string
		expected string
	}{
		{name: "no disks", expected: mnt + boot},
		{
			name:     "two disks",
			diskIDs:  []string{"00aa", "11bb"},
			expected: mnt + "export LIMA_CIDATA_DISK_0_ID=00aa\nexport LIMA_CIDATA_DISK_1_ID=11bb\n" + boot,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := limaInitScript(`C:\lima\cidata`, tc.diskIDs)
			assert.NilError(t, err)
			assert.Assert(t, strings.HasSuffix(strings.TrimSpace(string(b)), tc.expected), "%s", b)
		})
	}
}
