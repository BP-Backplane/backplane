//go:build !linux || (!amd64 && !arm64)

package topology

import (
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// CollectDiskManagement is only implemented on Linux amd64/arm64 hosts.
func CollectDiskManagement(mounts []protocol.StoragePartition) DiskManagementReport {
	return DiskManagementReport{
		CollectedAtUnix: time.Now().UTC().Unix(),
	}
}
