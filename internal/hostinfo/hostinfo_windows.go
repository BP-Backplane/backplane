//go:build windows

package hostinfo

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// collectPlatformDetails enriches the summary with best-effort Windows attributes
// via wmic / reg / PowerShell. Values that require extra privileges are left empty.
func collectPlatformDetails(summary *protocol.HostSummary) {
	if out, err := runWindowsCmd(6*time.Second, "cmd", "/C", "reg", "query",
		`HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion`, "/v", "ProductName"); err == nil {
		if name := ParseWinRegProductName(string(out)); name != "" {
			summary.OSPretty = "Windows " + name
		}
	}
	if summary.OSPretty == "" {
		if out, err := runWindowsCmd(4*time.Second, "powershell", "-NoProfile", "-Command",
			"(Get-CimInstance Win32_OperatingSystem).Caption"); err == nil {
			if cap := strings.TrimSpace(string(out)); cap != "" && !strings.Contains(cap, "cannot be found") {
				summary.OSPretty = cap
			}
		}
	}

	if out, err := runWindowsCmd(5*time.Second, "cmd", "/C", "wmic", "os", "get", "Caption,Version"); err == nil {
		if v := ParseWindowsOSVersion(string(out)); v != "" {
			summary.Kernel = v
		}
	}
	if out, err := runWindowsCmd(5*time.Second, "cmd", "/C", "wmic", "cpu", "get", "Name"); err == nil {
		if m := ParseWindowsCPUName(string(out)); m != "" {
			summary.CPUModel = m
		}
	}
}

// CollectRuntimeStats returns dynamic metrics available without CGO on Windows.
// Detailed CPU/throughput collectors are intentionally omitted here;
// PowerShell counter-based implementations can be added later if needed.
func CollectRuntimeStats() RuntimeStats {
	var stats RuntimeStats
	if out, err := runWindowsCmd(6*time.Second, "powershell", "-NoProfile", "-Command",
		"[math]::Floor(((Get-Date) - (Get-CimInstance Win32_OperatingSystem).LastBootUpTime).TotalSeconds)"); err == nil {
		stats.UptimeSec = ParseWindowsUptimeSec(string(out))
	}
	if out, err := runWindowsCmd(6*time.Second, "powershell", "-NoProfile", "-Command",
		"$o=Get-CimInstance Win32_OperatingSystem; [math]::Floor(($o.TotalVisibleMemorySize-$o.FreePhysicalMemory)*1KB)"); err == nil {
		stats.MemUsedBytes = ParseWindowsMemUsedBytes(string(out))
	}
	return stats
}

func runWindowsCmd(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.Output()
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
