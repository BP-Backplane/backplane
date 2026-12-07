//go:build !linux

package hostinfo

import "git.itouc.cn/Backplane/backplane/pkg/protocol"

func collectStorageUsage() (totalBytes, usedBytes uint64, partitions []protocol.StoragePartition) {
	return 0, 0, nil
}
