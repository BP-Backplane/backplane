//go:build darwin

package hostinfo

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// collectPlatformDetails enriches the summary with best-effort macOS attributes
// via sysctl / sw_vers. Values that require extra privileges are left empty.
func collectPlatformDetails(summary *protocol.HostSummary) {
	pretty := runtime.GOOS
	if out, err := runDarwinCmd("sw_vers"); err == nil {
		if v := ParseSwVersSoftware(string(out)); v != "" {
			pretty = runtime.GOOS + " " + v
		}
	}
	summary.OSPretty = pretty

	if out, err := runDarwinCmd("sysctl", "-n", "kern.osrelease"); err == nil {
		summary.Kernel = strings.TrimSpace(string(out))
	}
	if out, err := runDarwinCmd("sysctl", "-a"); err == nil {
		if m := ParseSysctlHwModel(string(out)); m != "" {
			summary.CPUModel = m
		}
	}

	summary.MemTotalBytes = queryDarwinMemTotalBytes()
	summary.UptimeSec = queryDarwinUptimeSec()
}

// CollectRuntimeStats returns dynamic metrics available without CGO on macOS.
// CPU/network throughput collectors are intentionally omitted here;
// add sysctl-based implementations later if heartbeat detail becomes necessary.
func CollectRuntimeStats() RuntimeStats {
	var stats RuntimeStats
	stats.UptimeSec = queryDarwinUptimeSec()
	stats.MemUsedBytes = queryDarwinMemUsedBytes()
	return stats
}

func runDarwinCmd(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.Output()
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

// queryDarwinMemTotalBytes reads hw.memsize via sysctl.
func queryDarwinMemTotalBytes() uint64 {
	out, err := runDarwinCmd("sysctl", "-n", "hw.memsize")
	if err != nil {
		return 0
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// queryDarwinMemUsedBytes approximates used memory as hw.memsize - vm.page_free_count * pagesize.
// vm.page_free_count and hw.pagesize are plain integer sysctls readable without privileges.
func queryDarwinMemUsedBytes() uint64 {
	total := queryDarwinMemTotalBytes()
	if total == 0 {
		return 0
	}
	pageSize := queryDarwinSysctlUint("hw.pagesize")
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
