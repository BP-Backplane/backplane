// Package hostinfo collects baseline OS, hardware identity, and runtime load metrics.
package hostinfo

import (
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// RuntimeStats holds periodic dynamic host resource metrics for heartbeats.
type RuntimeStats struct {
	UptimeSec    uint64
	MemUsedBytes uint64
	Load1        float64
	Load5        float64
	Load15       float64
}

// CollectSummary gathers static and baseline dynamic host attributes.
func CollectSummary() protocol.HostSummary {
	hostname, _ := os.Hostname()
	primaryIPs, tunnelIPs := collectIPv4s()
	summary := protocol.HostSummary{
		Hostname:   hostname,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		CPUCores:   runtime.NumCPU(),
		PrimaryIPs: primaryIPs,
		TunnelIPs:  tunnelIPs,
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
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		summary.UptimeSec = ParseUptime(string(b))
	}

	summary.DMI = collectLinuxDMI()
	summary.Virtualization = detectVirtualization()
	summary.BMC = CachedLocalBMC()
	return summary
}

// CollectRuntimeStats samples current uptime, memory usage, and load averages.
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
	if out, err := exec.Command("lscpu").Output(); err == nil {
		if m := ParseCPUModel(string(out)); m != "" {
			return m
		}
	}
	if out, err := exec.Command("dmidecode", "-s", "processor-version").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if s := strings.TrimSpace(line); s != "" && !strings.EqualFold(s, "Not Specified") {
				return s
			}
		}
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
		if out, err := exec.Command("pveversion").Output(); err == nil {
			ver = strings.TrimSpace(string(out))
		}
		return protocol.VirtPlatformInfo{Platform: "pve", Version: ver}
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

func collectIPv4s() (primaryIPs, tunnelIPs []string) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil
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
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			if isTunnelInterface(iface.Name) || isBenchmarkNet(v4) {
				tunnelIPs = append(tunnelIPs, v4.String())
			} else {
				primaryIPs = append(primaryIPs, v4.String())
			}
		}
	}
	return primaryIPs, tunnelIPs
}

func isIgnoredInterface(name string) bool {
	prefixes := []string{"docker", "veth", "tap", "fwbr", "fwpr", "fwln", "vxlan"}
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
