//go:build windows

package hostinfo

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// collectPlatformDetails enriches the summary with best-effort Windows attributes
// via wmic / reg / PowerShell. Values that require extra privileges are left empty.
func collectPlatformDetails(summary *protocol.HostSummary) {
	if out, err := runWindowsCmd(6*time.Second, "cmd", "/C", "reg", "query",
		`HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion`, "/v", "ProductName"); err == nil {
		if name := ParseWinRegProductName(string(out)); name != "" {
			if strings.HasPrefix(strings.ToLower(name), "windows") {
				summary.OSPretty = name
			} else {
				summary.OSPretty = "Windows " + name
			}
		}
	}
	if summary.OSPretty == "" {
		if out, err := runWindowsCmd(4*time.Second, "powershell", "-NoProfile", "-Command",
			"try { $utf8 = New-Object System.Text.UTF8Encoding($false); $OutputEncoding = $utf8; [Console]::OutputEncoding = $utf8 } catch {}; (Get-CimInstance Win32_OperatingSystem).Caption"); err == nil {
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
