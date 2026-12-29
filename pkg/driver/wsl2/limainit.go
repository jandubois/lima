// SPDX-FileCopyrightText: Copyright The Lima Authors
// SPDX-License-Identifier: Apache-2.0

package wsl2

import (
	_ "embed"

	"github.com/lima-vm/lima/v2/pkg/textutil"
)

//go:embed lima-init.TEMPLATE
var limaBoot string

// limaInitScript returns the script that starts Lima's boot process inside the distro.
// diskIDs are the VHDX VirtualDiskIds of the additional disks, in the order of the instance configuration.
func limaInitScript(ciDataPath string, diskIDs []string) ([]byte, error) {
	return textutil.ExecuteTemplate(limaBoot, map[string]any{
		"CIDataPath": ciDataPath,
		"DiskIDs":    diskIDs,
	})
}
