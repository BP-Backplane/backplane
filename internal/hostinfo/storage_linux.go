//go:build linux

package hostinfo

import (
	"os"
	"sort"
	"syscall"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func collectStorageUsage() (totalBytes, usedBytes uint64, partitions []protocol.StoragePartition) {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return 0, 0, nil
	}
	mounts := ParseProcMounts(string(raw))
	for _, m := range mounts {
		var st syscall.Statfs_t
		if err := syscall.Statfs(m.MountPoint, &st); err != nil || st.Blocks == 0 || st.Bsize <= 0 {
			continue
		}
		bsize := uint64(st.Bsize)
		total := st.Blocks * bsize
		var used uint64
		if st.Blocks > st.Bfree {
			used = (st.Blocks - st.Bfree) * bsize
		}
		totalBytes += total
		usedBytes += used
		if total >= 64*1024*1024 {
			partitions = append(partitions, protocol.StoragePartition{
				Device:     m.Device,
				MountPoint: m.MountPoint,
				FSType:     m.FSType,
				TotalBytes: total,
				UsedBytes:  used,
			})
		}
	}
	sort.Slice(partitions, func(i, j int) bool {
		if partitions[i].TotalBytes != partitions[j].TotalBytes {
			return partitions[i].TotalBytes > partitions[j].TotalBytes
		}
		return partitions[i].MountPoint < partitions[j].MountPoint
	})
	return totalBytes, usedBytes, partitions
}
