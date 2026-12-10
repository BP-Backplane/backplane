//go:build !linux

package hostinfo

import "github.com/BP-Backplane/backplane/pkg/protocol"

func collectStorageUsage() (totalBytes, usedBytes uint64, partitions []protocol.StoragePartition) {
	return 0, 0, nil
}

// CollectStoragePartitions returns mounted local storage partitions (non-Linux stub).
func CollectStoragePartitions() []protocol.StoragePartition {
	return nil
}
