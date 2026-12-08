// Package hostinfo collects baseline OS, hardware identity, and runtime load metrics.
package hostinfo

import (
	"context"
	"math"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// RuntimeStats holds periodic dynamic host resource metrics for heartbeats.
type RuntimeStats struct {
	UptimeSec         uint64
	MemUsedBytes      uint64
	CPUUsagePct       float64
	StorageTotalBytes uint64
	StorageUsedBytes  uint64
	StoragePartitions []protocol.StoragePartition
	NetRxBps          float64
	NetTxBps          float64
	NetInterfaces     []protocol.InterfaceThroughput
	Load1             float64
	Load5             float64
	Load15            float64
}

// MountEntry represents one deduplicated local filesystem mount from /proc/mounts.
type MountEntry struct {
	Device     string
	MountPoint string
	FSType     string
}

var (
	sampleMu        sync.Mutex
	hasPrevCPU      bool
	prevCPUTotal    uint64
	prevCPUIdle     uint64
	hasPrevNet      bool
	prevNetAt       time.Time
	prevNetPerIface map[string][2]uint64
)

// CollectSummary gathers static and baseline dynamic host attributes.
func CollectSummary() protocol.HostSummary {
	hostname, _ := os.Hostname()
	primaryIPs, primaryCIDRs, tunnelIPs := collectNetworkAddrs()
	summary := protocol.HostSummary{
		Hostname:     hostname,
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		CPUCores:     runtime.NumCPU(),
		PrimaryIPs:   primaryIPs,
		PrimaryCIDRs: primaryCIDRs,
		TunnelIPs:    tunnelIPs,
	}

	if runtime.GOOS != "linux" {
		summary.OSPretty = runtime.GOOS + " " + runtime.GOARCH
		summary.Kernel = runtime.GOOS
		return summary
	}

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
	return summary
}

func runHostCmd(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.Output()
}

// CollectRuntimeStats samples current uptime, memory, CPU%, storage, network throughput, and load averages.
func CollectRuntimeStats() RuntimeStats {
	if runtime.GOOS != "linux" {
		return RuntimeStats{}
	}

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

// ParseOSReleasePretty extracts PRETTY_NAME from /etc/os-release content.
func ParseOSReleasePretty(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			val := strings.TrimPrefix(line, "PRETTY_NAME=")
			return strings.Trim(val, `"'`)
		}
	}
	return ""
}

// ParseCPUModel extracts the CPU model name from /proc/cpuinfo or lscpu output.
func ParseCPUModel(content string) string {
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "model name") || strings.HasPrefix(line, "Model name") || strings.HasPrefix(line, "BIOS Model name") {
			if _, val, ok := strings.Cut(line, ":"); ok {
				if trimmed := strings.TrimSpace(val); trimmed != "" && trimmed != "-" {
					return trimmed
				}
			}
		}
	}
	return ""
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

// ParseMemInfo parses MemTotal and derives MemUsed (MemTotal - MemAvailable) in bytes.
func ParseMemInfo(content string) (totalBytes, usedBytes uint64) {
	var totalKB, availKB, freeKB uint64
	var hasAvail bool

	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.TrimSuffix(fields[0], ":")
		val, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "MemTotal":
			totalKB = val
		case "MemAvailable":
			availKB = val
			hasAvail = true
		case "MemFree":
			freeKB = val
		}
	}

	if !hasAvail {
		availKB = freeKB
	}
	totalBytes = totalKB * 1024
	if totalKB > availKB {
		usedBytes = (totalKB - availKB) * 1024
	}
	return totalBytes, usedBytes
}

// ParseUptime extracts whole seconds from /proc/uptime content.
func ParseUptime(content string) uint64 {
	fields := strings.Fields(content)
	if len(fields) == 0 {
		return 0
	}
	sec, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || sec < 0 {
		return 0
	}
	return uint64(sec)
}

// ParseLoadAvg extracts 1m, 5m, and 15m load averages from /proc/loadavg content.
func ParseLoadAvg(content string) (l1, l5, l15 float64) {
	fields := strings.Fields(content)
	if len(fields) < 3 {
		return 0, 0, 0
	}
	l1, _ = strconv.ParseFloat(fields[0], 64)
	l5, _ = strconv.ParseFloat(fields[1], 64)
	l15, _ = strconv.ParseFloat(fields[2], 64)
	return l1, l5, l15
}

func collectLinuxDMI() protocol.DMIInfo {
	return protocol.DMIInfo{
		SysVendor:   readTrimmed("/sys/class/dmi/id/sys_vendor"),
		ProductName: readTrimmed("/sys/class/dmi/id/product_name"),
		BoardName:   readTrimmed("/sys/class/dmi/id/board_name"),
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

func collectNetworkAddrs() (primaryIPs, primaryCIDRs, tunnelIPs []string) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil, nil
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isIgnoredInterface(iface.Name) {
			continue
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
			ones, bits := ipNet.Mask.Size()
			if bits == 0 {
				continue
			}
			if v4 := ipNet.IP.To4(); v4 != nil {
				if v4.IsLoopback() || v4.IsLinkLocalUnicast() {
					continue
				}
				if isTunnelInterface(iface.Name) || isBenchmarkNet(v4) {
					tunnelIPs = append(tunnelIPs, v4.String())
				} else {
					primaryIPs = append(primaryIPs, v4.String())
					if addr4, err := netip.ParseAddr(v4.String()); err == nil {
						primaryCIDRs = append(primaryCIDRs, netip.PrefixFrom(addr4, ones).String())
					}
				}
				continue
			}
			// Global-unicast IPv6 addresses
			if len(ipNet.IP) == net.IPv6len && !ipNet.IP.IsLoopback() && !ipNet.IP.IsLinkLocalUnicast() && !ipNet.IP.IsLinkLocalMulticast() {
				if addr6, ok := netip.AddrFromSlice(ipNet.IP); ok {
					cidr := netip.PrefixFrom(addr6.Unmap(), ones).String()
					if isTunnelInterface(iface.Name) {
						tunnelIPs = append(tunnelIPs, addr6.String())
					} else {
						primaryCIDRs = append(primaryCIDRs, cidr)
					}
				}
			}
		}
	}
	return primaryIPs, primaryCIDRs, tunnelIPs
}

func isIgnoredInterface(name string) bool {
	prefixes := []string{"docker", "veth", "tap", "fwbr", "fwpr", "fwln", "vxlan", "virbr", "cni", "flannel", "cali", "weave", "podman", "kube"}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func isTunnelInterface(name string) bool {
	lower := strings.ToLower(name)
	if lower == "meta" {
		return true
	}
	prefixes := []string{"tun", "utun", "wg", "tailscale", "zt", "vp"}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

// isBenchmarkNet checks RFC 2544 (198.18.0.0/15), commonly used by proxy TUN drivers (e.g. Mihomo/Clash Meta).
func isBenchmarkNet(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 198 && (v4[1] == 18 || v4[1] == 19)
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

// IsCountedNetInterface selects physical NICs when available (preventing bridge/tap/VLAN double-counting),
// or falls back to non-virtual interfaces inside containers without /sys/class/net/*/device.
func IsCountedNetInterface(name string, physIfaces map[string]bool) bool {
	if name == "" || name == "lo" {
		return false
	}
	if len(physIfaces) > 0 {
		return physIfaces[name]
	}
	if isIgnoredInterface(name) || isTunnelInterface(name) || strings.HasPrefix(name, "br") || strings.HasPrefix(name, "vmbr") {
		return false
	}
	return true
}

// ParseProcStatCPU extracts aggregate (totalJiffies, idlePlusIOWaitJiffies) from /proc/stat.
func ParseProcStatCPU(content string) (total, idle uint64, ok bool) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != "cpu" {
			continue
		}
		for i := 1; i < len(fields); i++ {
			v, err := strconv.ParseUint(fields[i], 10, 64)
			if err != nil {
				continue
			}
			total += v
			if i == 4 || i == 5 { // idle (4) + iowait (5)
				idle += v
			}
		}
		return total, idle, total > 0
	}
	return 0, 0, false
}

// ParseProcNetDev extracts per-interface [rxBytes, txBytes] from /proc/net/dev.
func ParseProcNetDev(content string) map[string][2]uint64 {
	out := make(map[string][2]uint64)
	for _, rawLine := range strings.Split(content, "\n") {
		iface, rest, ok := strings.Cut(rawLine, ":")
		if !ok {
			continue
		}
		iface = strings.TrimSpace(iface)
		fields := strings.Fields(rest)
		if iface == "" || len(fields) < 9 {
			continue
		}
		rx, err1 := strconv.ParseUint(fields[0], 10, 64)
		tx, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out[iface] = [2]uint64{rx, tx}
	}
	return out
}

// ParseProcMounts returns deduplicated local block/ZFS mounts from /proc/mounts,
// skipping pseudo, fuse, overlay, squashfs, and network filesystems (NFS/CIFS).
func ParseProcMounts(content string) []MountEntry {
	var out []MountEntry
	seen := make(map[string]struct{})
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		dev, mp, fsType := fields[0], fields[1], fields[2]
		if fsType == "fuse" || strings.HasPrefix(fsType, "fuse.") ||
			fsType == "overlay" || fsType == "squashfs" ||
			fsType == "tmpfs" || fsType == "devtmpfs" || fsType == "efivarfs" ||
			fsType == "nfs" || fsType == "nfs4" || fsType == "cifs" || fsType == "smb3" ||
			fsType == "iso9660" || fsType == "udf" {
			continue
		}
		dedupeKey := ""
		switch {
		case strings.HasPrefix(dev, "/dev/") && !strings.HasPrefix(dev, "/dev/loop") && dev != "/dev/fuse":
			dedupeKey = dev
		case fsType == "zfs":
			pool, _, _ := strings.Cut(dev, "/")
			if pool != "" {
				dedupeKey = "zfs:" + pool
			}
		}
		if dedupeKey == "" {
			continue
		}
		if _, dup := seen[dedupeKey]; dup {
			continue
		}
		seen[dedupeKey] = struct{}{}
		out = append(out, MountEntry{
			Device:     dev,
			MountPoint: unescapeProcMountField(mp),
			FSType:     fsType,
		})
	}
	return out
}

func unescapeProcMountField(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}
