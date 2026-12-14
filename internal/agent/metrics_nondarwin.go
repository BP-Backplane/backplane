//go:build !darwin

package agent

func collectDiskThroughputDeltaNonLinux() (readBps, writeBps uint64, iops float64) {
	return 0, 0, 0
}
