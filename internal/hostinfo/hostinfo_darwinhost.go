//go:build darwin

package hostinfo

import (
	"context"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var (
	darwinSampleMu      sync.Mutex
	darwinCPUBusyPct    float64
	darwinCPULastReq    time.Time
	darwinCPULoopActive bool

	darwinHasPrevNet      bool
	darwinPrevNetAt       time.Time
	darwinPrevNetPerIface map[string][2]uint64
)

// collectPlatformDetails enriches the summary with macOS hardware, OS, memory,
// storage, and uptime attributes via standard macOS CLI tools (no CGO).
func collectPlatformDetails(summary *protocol.HostSummary) {
	pretty := runtime.GOOS
	if out, err := runDarwinCmd("sw_vers"); err == nil {
		if v := ParseSwVersSoftware(string(out)); v != "" {
			pretty = runtime.GOOS + " " + v
		}
	} else if b, rErr := os.ReadFile("/System/Library/CoreServices/SystemVersion.plist"); rErr == nil {
		if _, v := ParseMacSystemVersionPlist(string(b)); v != "" {
			pretty = runtime.GOOS + " " + v
		}
	}
	summary.OSPretty = pretty

	if out, err := runDarwinCmd("sysctl", "-n", "kern.osrelease"); err == nil {
		summary.Kernel = strings.TrimSpace(string(out))
	}

	hwModel := ""
	if out, err := runDarwinCmd("sysctl", "-n", "hw.model"); err == nil {
		hwModel = strings.TrimSpace(string(out))
	}
	if out, err := runDarwinCmd("sysctl", "-n", "machdep.cpu.brand_string"); err == nil {
		summary.CPUModel = strings.TrimSpace(string(out))
	}
	if summary.CPUModel == "" {
		summary.CPUModel = hwModel
	}
	if hwModel != "" {
		summary.DMI = protocol.DMIInfo{
			SysVendor:   "Apple Inc.",
			ProductName: hwModel,
		}
	}

	summary.MemTotalBytes = queryDarwinMemTotalBytes()
	summary.MemUsedBytes = queryDarwinMemUsedBytes(summary.MemTotalBytes)
	summary.StorageTotalBytes, summary.StorageUsedBytes, summary.StoragePartitions = collectStorageUsage()
	summary.UptimeSec = queryDarwinUptimeSec()
}

// CollectRuntimeStats returns live macOS host metrics (uptime, memory, CPU%,
// load average, storage partitions, and per-interface network throughput) without CGO.
func CollectRuntimeStats() RuntimeStats {
	var stats RuntimeStats
	stats.UptimeSec = queryDarwinUptimeSec()
	totalMem := queryDarwinMemTotalBytes()
	stats.MemUsedBytes = queryDarwinMemUsedBytes(totalMem)
	if out, err := runDarwinCmd("sysctl", "-n", "vm.loadavg"); err == nil {
		stats.Load1, stats.Load5, stats.Load15 = ParseDarwinLoadAvg(string(out))
	}
	stats.CPUUsagePct = sampleDarwinCPUUsagePct()
	stats.StorageTotalBytes, stats.StorageUsedBytes, stats.StoragePartitions = collectStorageUsage()
	stats.NetRxBps, stats.NetTxBps, stats.NetInterfaces = sampleDarwinNetThroughputBps()
	return stats
}

func runDarwinCmd(name string, args ...string) ([]byte, error) {
	return runDarwinCmdTimeout(5*time.Second, name, args...)
}

func runDarwinCmdTimeout(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.Output()
}

// queryDarwinMemTotalBytes reads hw.memsize via sysctl.
func queryDarwinMemTotalBytes() uint64 {
	return queryDarwinSysctlUint("hw.memsize")
}

// queryDarwinMemUsedBytes parses `vm_stat` (Active + Wired + Compressed) so macOS
// file cache / inactive pages are not miscounted as used memory, falling back to
// free-page subtraction if vm_stat is unavailable.
func queryDarwinMemUsedBytes(total uint64) uint64 {
	if total == 0 {
		total = queryDarwinMemTotalBytes()
		if total == 0 {
			return 0
		}
	}
	pageSize := queryDarwinSysctlUint("hw.pagesize")
	if out, err := runDarwinCmd("vm_stat"); err == nil {
		if st, ok := ParseDarwinVMStat(string(out), pageSize); ok {
			return st.UsedBytes(total)
		}
	}
	freePages := queryDarwinSysctlUint("vm.page_free_count")
	if pageSize == 0 || freePages == 0 {
		return 0
	}
	freeBytes := freePages * pageSize
	if freeBytes >= total {
		return 0
	}
	return total - freeBytes
}

func queryDarwinSysctlUint(name string) uint64 {
	out, err := runDarwinCmd("sysctl", "-n", name)
	if err != nil {
		return 0
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// queryDarwinUptimeSec converts boottime seconds (kern.boottime) into whole uptime seconds.
func queryDarwinUptimeSec() uint64 {
	out, err := runDarwinCmd("sysctl", "-n", "kern.boottime")
	if err != nil {
		return 0
	}
	bootSec, ok := ParseDarwinBoottime(string(out))
	if !ok {
		return 0
	}
	nowSec := uint64(time.Now().Unix())
	if nowSec <= bootSec {
		return 0
	}
	return nowSec - bootSec
}

// sampleDarwinCPUUsagePct returns the latest cached 1s-delta CPU busy% while keeping
// a lightweight background `top -l 2 -n 0 -s 1` loop running on demand so heartbeats never block.
func sampleDarwinCPUUsagePct() float64 {
	darwinSampleMu.Lock()
	darwinCPULastReq = time.Now()
	pct := darwinCPUBusyPct
	if !darwinCPULoopActive {
		darwinCPULoopActive = true
		go runDarwinCPUSamplerLoop()
	}
	darwinSampleMu.Unlock()
	return pct
}

func runDarwinCPUSamplerLoop() {
	for {
		darwinSampleMu.Lock()
		idleTooLong := time.Since(darwinCPULastReq) > 30*time.Second
		if idleTooLong {
			darwinCPULoopActive = false
			darwinSampleMu.Unlock()
			return
		}
		darwinSampleMu.Unlock()

		if out, err := runDarwinCmdTimeout(4*time.Second, "top", "-l", "2", "-n", "0", "-s", "1"); err == nil {
			if pct, ok := ParseDarwinTopCPU(string(out)); ok {
				darwinSampleMu.Lock()
				darwinCPUBusyPct = pct
				darwinSampleMu.Unlock()
			}
		}

		time.Sleep(4 * time.Second)
	}
}

func sampleDarwinNetThroughputBps() (rxBps, txBps float64, perIface []protocol.InterfaceThroughput) {
	out, err := runDarwinCmd("netstat", "-ibn")
	if err != nil {
		return 0, 0, nil
	}
	counters := ParseDarwinNetstatIB(string(out))
	if len(counters) == 0 {
		return 0, 0, nil
	}

	currCounters := make(map[string][2]uint64)
	for iface, pair := range counters {
		if !IsCountedDarwinNetInterface(iface) {
			continue
		}
		currCounters[iface] = pair
	}

	now := time.Now()
	darwinSampleMu.Lock()
	if !darwinHasPrevNet {
		darwinHasPrevNet = true
		darwinPrevNetAt = now
		darwinPrevNetPerIface = currCounters
		darwinSampleMu.Unlock()
		return 0, 0, nil
	}
	dt := now.Sub(darwinPrevNetAt).Seconds()
	prevMap := darwinPrevNetPerIface
	darwinPrevNetAt = now
	darwinPrevNetPerIface = currCounters
	darwinSampleMu.Unlock()

	if dt <= 0.1 {
		return 0, 0, nil
	}

	ifaceIPMap, ifaceUpMap := collectIfaceIPv4Map()
	for iface, pair := range currCounters {
		prevPair, ok := prevMap[iface]
		var ifRx, ifTx float64
		if ok && pair[0] >= prevPair[0] && pair[1] >= prevPair[1] {
			ifRx = math.Round(float64(pair[0]-prevPair[0]) / dt)
			ifTx = math.Round(float64(pair[1]-prevPair[1]) / dt)
			rxBps += ifRx
			txBps += ifTx
		}

		ips := ifaceIPMap[iface]
		isLinkUp := ifaceUpMap[iface]
		if !isLinkUp && len(ips) == 0 && ifRx == 0 && ifTx == 0 {
			continue
		}
		perIface = append(perIface, protocol.InterfaceThroughput{
			Name:  iface,
			IPs:   ips,
			RxBps: ifRx,
			TxBps: ifTx,
		})
	}

	sortInterfaceThroughput(perIface)
	return rxBps, txBps, perIface
}
