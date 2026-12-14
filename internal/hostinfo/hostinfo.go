// Package hostinfo collects baseline OS, hardware identity, and runtime load metrics.
//
// The cross-platform skeleton (hostname / OS / arch / CPU cores / IP classification) lives here,
// while platform-specific collectors (OSPretty, Kernel, CPU model, memory, storage, uptime,
// runtime stats, and IPMI/BMC discovery) are split into hostinfo_linux.go, hostinfo_darwin.go,
// and hostinfo_windows.go behind //go:build constraints. Parse* helpers stay platform-neutral so
// they can be unit-tested from any host OS.
package hostinfo

import (
	"net"
	"net/netip"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"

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

// CollectSummary gathers static and baseline dynamic host attributes.
// Platform-specific enrichment is delegated to the per-OS collectPlatformDetails.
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
	collectPlatformDetails(&summary)
	return summary
}

// isIgnoredInterface filters virtual/container network interfaces from primary IP reporting.
func isIgnoredInterface(name string) bool {
	prefixes := []string{"docker", "veth", "tap", "fwbr", "fwpr", "fwln", "vxlan", "virbr", "cni", "flannel", "cali", "weave", "podman", "kube"}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// isTunnelInterface detects VPN/tunnel interfaces whose addresses feed tunnelIPs.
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

func sortInterfaceThroughput(perIface []protocol.InterfaceThroughput) {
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

// ParseSysctlHwModel extracts `hw.model : ...` from macOS `sysctl -a` output.
func ParseSysctlHwModel(content string) string {
	for _, line := range strings.Split(content, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "hw.model" {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// ParseSwVersSoftware extracts the first ProductVersion from `sw_vers` output (macOS).
func ParseSwVersSoftware(content string) string {
	for _, line := range strings.Split(content, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "ProductVersion" {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// ParseWindowsCPUName extracts the first non-empty data row from `wmic cpu get Name` output.
func ParseWindowsCPUName(content string) string {
	lines := wmicDataLines(content)
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(strings.Fields(lines[0]), " ")
}

// ParseWindowsOSVersion extracts the Version column from `wmic os get Caption,Version` output.
func ParseWindowsOSVersion(content string) string {
	lines := wmicDataLines(content)
	if len(lines) == 0 {
		return ""
	}
	// Two requested columns: Caption, Version -> last whitespace-separated field is Version.
	fields := strings.Fields(strings.TrimRight(lines[0], " \r"))
	if len(fields) < 2 {
		return ""
	}
	return fields[len(fields)-1]
}

// ParseWindowsUptimeSec parses whole uptime seconds printed by PowerShell.
func ParseWindowsUptimeSec(content string) uint64 {
	trimmed := strings.TrimSpace(strings.TrimRight(content, "\r\n"))
	v, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// ParseWindowsMemUsedBytes parses used-memory bytes printed by PowerShell.
func ParseWindowsMemUsedBytes(content string) uint64 {
	trimmed := strings.TrimSpace(strings.TrimRight(content, "\r\n"))
	v, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// wmicDataLines returns data rows of wmic `get` output: skip blank lines and the header row.
func wmicDataLines(content string) []string {
	var out []string
	for _, line := range strings.Split(content, "\r\n") {
		line = strings.TrimRight(line, "\r\n ")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "name") || strings.HasPrefix(lower, "caption") {
			continue // header row
		}
		out = append(out, trimmed)
	}
	return out
}

// ParseWinRegProductName extracts `ProductName` / display version values from `reg query` output (Windows).
// Data rows look like `    ProductName    REG_SZ    Windows 11 Pro`:
// after the matched key we skip the value-type marker (REG_SZ/REG_DWORD/...)
// and join the remaining fields so values containing spaces survive.
func ParseWinRegProductName(content string) string {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(fields[0], "\r"), ":"))
		switch key {
		case "productname", "displayversion":
			rest := fields[1:]
			if len(rest) > 0 && strings.HasPrefix(strings.ToUpper(rest[0]), "REG_") {
				rest = rest[1:]
			}
			if len(rest) > 0 {
				return strings.Join(rest, " ")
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

// ParseMacSystemVersionPlist extracts ProductName and ProductVersion from the
// plain-text XML of /System/Library/CoreServices/SystemVersion.plist.
// It is exposed as a neutral parser so it can be unit-tested from any host OS.
func ParseMacSystemVersionPlist(content string) (productName, productVersion string) {
	current := ""
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "<key>") {
			current = strings.TrimSuffix(strings.TrimPrefix(line, "<key>"), "</key>")
			continue
		}
		if strings.HasPrefix(line, "<string>") {
			val := strings.TrimSuffix(strings.TrimPrefix(line, "<string>"), "</string>")
			switch current {
			case "ProductName":
				productName = val
			case "ProductVersion":
				productVersion = val
			}
		}
	}
	return productName, productVersion
}

// ParseDarwinBoottime extracts the `sec = NNN;` field from `sysctl kern.boottime` output,
// e.g. `{ sec = 1710000000, usec = 123456 } Tue May  7 ...`. Kept platform-neutral for testing.
func ParseDarwinBoottime(content string) (sec uint64, ok bool) {
	idx := strings.Index(content, "sec = ")
	if idx < 0 {
		return 0, false
	}
	rest := content[idx+len("sec = "):]
	end := strings.IndexAny(rest, ",} \t\r\n")
	if end < 0 {
		end = len(rest)
	}
	v, err := strconv.ParseUint(strings.TrimSpace(rest[:end]), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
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

// MountEntry represents one deduplicated local filesystem mount from /proc/mounts.
type MountEntry struct {
	Device     string
	MountPoint string
	FSType     string
}

func unescapeProcMountField(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}
