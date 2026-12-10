//go:build linux

package hostinfo

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func collectStorageUsage() (totalBytes, usedBytes uint64, partitions []protocol.StoragePartition) {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return 0, 0, nil
	}
	mounts := ParseProcMounts(string(raw))
	seenRealDev := make(map[string]struct{})
	seenFSID := make(map[[2]int32]struct{})
	for _, m := range mounts {
		realDev := m.Device
		if strings.HasPrefix(m.Device, "/dev/") {
			if resolved, err := filepath.EvalSymlinks(m.Device); err == nil {
				realDev = resolved
			}
			if _, dup := seenRealDev[realDev]; dup {
				continue
			}
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(m.MountPoint, &st); err != nil || st.Blocks == 0 || st.Bsize <= 0 {
			continue
		}
		fsid := [2]int32{st.Fsid.X__val[0], st.Fsid.X__val[1]}
		if fsid != ([2]int32{}) {
			if _, dup := seenFSID[fsid]; dup {
				continue
			}
			seenFSID[fsid] = struct{}{}
		}
		if strings.HasPrefix(m.Device, "/dev/") {
			seenRealDev[realDev] = struct{}{}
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

// CollectStoragePartitions returns deduplicated mounted local storage partitions and capacity stats.
func CollectStoragePartitions() []protocol.StoragePartition {
	_, _, parts := collectStorageUsage()
	return parts
}
