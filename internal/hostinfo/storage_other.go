//go:build !linux

package hostinfo

func collectStorageUsage() (totalBytes, usedBytes uint64) {
	return 0, 0
}
