//go:build darwin

package hostinfo

import "git.itouc.cn/Backplane/backplane/pkg/protocol"

func collectStorageUsage() (totalBytes, usedBytes uint64, partitions []protocol.StoragePartition) {
	dfOut, err := runDarwinCmd("df", "-kPl")
	if err != nil {
		return 0, 0, nil
	}
	var fsTypes map[string]string
	if mountOut, mErr := runDarwinCmd("mount"); mErr == nil {
		fsTypes = ParseDarwinMountFSTypes(string(mountOut))
	}
	return ParseDarwinDfStorage(string(dfOut), fsTypes)
}

// CollectStoragePartitions returns deduplicated mounted local storage partitions on macOS.
func CollectStoragePartitions() []protocol.StoragePartition {
	_, _, parts := collectStorageUsage()
	return parts
}
