//go:build linux

package hostinfo

import (
	"context"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

var (
	sampleMu        sync.Mutex
	hasPrevCPU      bool
	prevCPUTotal    uint64
	prevCPUIdle     uint64
	hasPrevNet      bool
	prevNetAt       time.Time
	prevNetPerIface map[string][2]uint64
)

// collectPlatformDetails enriches the summary with Linux-specific hardware and OS attributes.
func collectPlatformDetails(summary *protocol.HostSummary) {
	if b, err := os.ReadFile("/etc/os-release"); err == nil {
		summary.OSPretty = ParseOSReleasePretty(string(b))
	}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		summary.Kernel = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		summary.CPUModel = ParseCPUModel(string(b))
	}
	if summary.CPUModel == "" {
		summary.CPUModel = detectCPUModelFallback()
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		total, used := ParseMemInfo(string(b))
		summary.MemTotalBytes = total
		summary.MemUsedBytes = used
	}
	summary.StorageTotalBytes, summary.StorageUsedBytes, summary.StoragePartitions = collectStorageUsage()
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		summary.UptimeSec = ParseUptime(string(b))
	}

	summary.DMI = collectLinuxDMI()
	summary.Virtualization = detectVirtualization()
	summary.BMC = CachedLocalBMC()
}

// CollectRuntimeStats samples current uptime, memory, CPU%, storage, network throughput, and load averages.
func CollectRuntimeStats() RuntimeStats {
	var stats RuntimeStats
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		stats.UptimeSec = ParseUptime(string(b))
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		_, used := ParseMemInfo(string(b))
		stats.MemUsedBytes = used
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		stats.Load1, stats.Load5, stats.Load15 = ParseLoadAvg(string(b))
	}
	stats.CPUUsagePct = sampleCPUUsagePct()
	stats.StorageTotalBytes, stats.StorageUsedBytes, stats.StoragePartitions = collectStorageUsage()
	stats.NetRxBps, stats.NetTxBps, stats.NetInterfaces = sampleNetThroughputBps()
	return stats
}

func detectCPUModelFallback() string {
	if out, err := runHostCmd(4*time.Second, "lscpu"); err == nil {
		if m := ParseCPUModel(string(out)); m != "" {
			return m
		}
	}
	if out, err := runHostCmd(4*time.Second, "dmidecode", "-s", "processor-version"); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if s := strings.TrimSpace(line); s != "" && !strings.EqualFold(s, "Not Specified") {
				return s
			}
		}
	}
	if model := strings.TrimRight(readTrimmed("/proc/device-tree/model"), "\x00 \r\n"); model != "" {
		return model
	}
	return ""
}

func runHostCmd(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.Output()
}

func collectLinuxDMI() protocol.DMIInfo {
	return protocol.DMIInfo{
		SysVendor:   readTrimmed("/sys/class/dmi/id/sys_vendor"),
		ProductName: readTrimmed("/sys/class/dmi/id/product_name"),
		BoardName:   readTrimmed("/sys/class/dmi/id/board_name"),
		BIOSVersion: readTrimmed("/sys/class/dmi/id/bios_version"),
	}
}

func detectVirtualization() protocol.VirtPlatformInfo {
	if _, err := os.Stat("/etc/pve"); err == nil {
		ver := ""
		if out, err := runHostCmd(4*time.Second, "pveversion"); err == nil {
			ver = strings.TrimSpace(string(out))
		}
		return protocol.VirtPlatformInfo{Platform: "pve", Version: ver}
	}
	if _, err := exec.LookPath("virsh"); err == nil {
		if out, err := runHostCmd(3*time.Second, "virsh", "version", "--daemon"); err == nil {
			ver := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
			return protocol.VirtPlatformInfo{Platform: "libvirt", Version: ver}
		}
		if _, err := os.Stat("/var/run/libvirt/libvirt-sock"); err == nil {
			return protocol.VirtPlatformInfo{Platform: "libvirt"}
		}
	}
	if _, err := exec.LookPath("docker"); err == nil {
		if out, err := runHostCmd(3*time.Second, "docker", "version", "--format", "{{.Server.Version}}"); err == nil {
			return protocol.VirtPlatformInfo{Platform: "docker", Version: strings.TrimSpace(string(out))}
		}
	}
	if _, err := exec.LookPath("podman"); err == nil {
		if out, err := runHostCmd(3*time.Second, "podman", "version", "--format", "{{.Version}}"); err == nil {
			return protocol.VirtPlatformInfo{Platform: "podman", Version: strings.TrimSpace(string(out))}
		}
	}
	if _, err := exec.LookPath("ctr"); err == nil {
		if _, err := os.Stat("/run/containerd/containerd.sock"); err == nil {
			return protocol.VirtPlatformInfo{Platform: "containerd"}
		}
	}
	return protocol.VirtPlatformInfo{Platform: "none"}
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func sampleCPUUsagePct() float64 {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	total, idle, ok := ParseProcStatCPU(string(raw))
	if !ok {
		return 0
	}

	sampleMu.Lock()
	defer sampleMu.Unlock()
	if !hasPrevCPU {
		hasPrevCPU = true
		prevCPUTotal = total
		prevCPUIdle = idle
		return 0
	}
	if total <= prevCPUTotal {
		prevCPUTotal = total
		prevCPUIdle = idle
		return 0
	}
	dTotal := float64(total - prevCPUTotal)
	var dIdle float64
	if idle >= prevCPUIdle {
		dIdle = float64(idle - prevCPUIdle)
	}
	prevCPUTotal = total
	prevCPUIdle = idle

	pct := (1.0 - dIdle/dTotal) * 100.0
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return math.Round(pct*10) / 10
}

func sampleNetThroughputBps() (rxBps, txBps float64, perIface []protocol.InterfaceThroughput) {
	raw, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, 0, nil
	}
	counters := ParseProcNetDev(string(raw))
	if len(counters) == 0 {
		return 0, 0, nil
	}

	physIfaces := detectPhysicalNetIfaces()
	currCounters := make(map[string][2]uint64)
	for iface, pair := range counters {
		if !IsCountedNetInterface(iface, physIfaces) {
			continue
		}
		currCounters[iface] = pair
	}

	now := time.Now()
	sampleMu.Lock()
	if !hasPrevNet {
		hasPrevNet = true
		prevNetAt = now
		prevNetPerIface = currCounters
		sampleMu.Unlock()
		return 0, 0, nil
	}
	dt := now.Sub(prevNetAt).Seconds()
	prevMap := prevNetPerIface
	prevNetAt = now
	prevNetPerIface = currCounters
	sampleMu.Unlock()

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
		masterName := ""
		if target, err := os.Readlink(filepath.Join("/sys/class/net", iface, "master")); err == nil {
			masterName = filepath.Base(target)
		}
		if len(ips) == 0 && masterName != "" {
			ips = ifaceIPMap[masterName]
		}
		operState := strings.ToLower(readTrimmed(filepath.Join("/sys/class/net", iface, "operstate")))
		isLinkUp := operState == "up" || (operState == "" && ifaceUpMap[iface])
		if !isLinkUp && len(ips) == 0 && ifRx == 0 && ifTx == 0 {
			continue
		}
		perIface = append(perIface, protocol.InterfaceThroughput{
			Name:   iface,
			Master: masterName,
			IPs:    ips,
			RxBps:  ifRx,
			TxBps:  ifTx,
		})
	}

	sort.Slice(perIface, func(i, j int) bool {
		hasIPi := len(perIface[i].IPs) > 0
		hasIPj := len(perIface[j].IPs) > 0
		if hasIPi != hasIPj {
			return hasIPi
		}
		if hasIPi && perIface[i].IPs[0] != perIface[j].IPs[0] {
			return perIface[i].IPs[0] < perIface[j].IPs[0]
		}
		return perIface[i].Name < perIface[j].Name
	})

	return rxBps, txBps, perIface
}

func collectIfaceIPv4Map() (map[string][]string, map[string]bool) {
	ips := make(map[string][]string)
	up := make(map[string]bool)
	ifaces, err := net.Interfaces()
	if err != nil {
		return ips, up
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if iface.Flags&net.FlagUp != 0 {
			up[iface.Name] = true
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() || isBenchmarkNet(v4) {
				continue
			}
			ips[iface.Name] = append(ips[iface.Name], v4.String())
		}
	}
	return ips, up
}

func detectPhysicalNetIfaces() map[string]bool {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return nil
	}
	phys := make(map[string]bool)
	for _, e := range entries {
		devPath := filepath.Join("/sys/class/net", e.Name(), "device")
		if _, err := os.Stat(devPath); err == nil {
			phys[e.Name()] = true
		}
	}
	return phys
}
