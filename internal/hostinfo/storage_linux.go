//go:build linux

package hostinfo

import (
	"os"
	"syscall"
)

func collectStorageUsage() (totalBytes, usedBytes uint64) {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return 0, 0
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
	}
	return totalBytes, usedBytes
}
