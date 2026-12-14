//go:build darwin

package agent

import (
	"context"
	"os"
	"os/exec"
	"sync"
	"time"
)

var (
	darwinDiskMu       sync.Mutex
	darwinPrevDiskTime time.Time
	darwinPrevDiskMap  map[string]darwinDiskByteCounter
)

func collectDiskThroughputDeltaNonLinux() (readBps, writeBps uint64, iops float64) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ioreg", "-r", "-c", "IOBlockStorageDriver", "-w", "0")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, 0
	}

	now := time.Now()
	diskMap := ParseDarwinIORegDiskStats(string(out))

	darwinDiskMu.Lock()
	defer darwinDiskMu.Unlock()
	if !darwinPrevDiskTime.IsZero() {
		dtSec := now.Sub(darwinPrevDiskTime).Seconds()
		if dtSec > 0.1 {
			readBps, writeBps, iops = sumDarwinDiskRateDelta(darwinPrevDiskMap, diskMap, dtSec)
		}
	}
	darwinPrevDiskTime = now
	darwinPrevDiskMap = diskMap
	return readBps, writeBps, round1(iops)
}
