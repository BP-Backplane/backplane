//go:build !((linux || darwin) && (amd64 || arm64))

package topology

import (
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// CollectDiskManagement is only implemented on Linux and macOS amd64/arm64 hosts.
func CollectDiskManagement(mounts []protocol.StoragePartition) DiskManagementReport {
	return DiskManagementReport{
		CollectedAtUnix: time.Now().UTC().Unix(),
	}
}
