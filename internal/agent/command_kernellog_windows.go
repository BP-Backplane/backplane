//go:build windows

package agent

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// Windows kernel/system-log collection (T-KLOG): backed by Get-WinEvent over the
// System log, filtered to kernel providers and critical system drivers. The
// PowerShell script converts events to JSON objects and emits them oldest-first.
func init() {
	registerCommand("dmesg_logs", handleDmesgLogsWindows)
	registerCommand("dmesg_errors", handleDmesgErrorsWindows)
	registerTimeout("dmesg_logs", 30*time.Second)
	registerTimeout("dmesg_errors", 30*time.Second)
}

// windowsKernelEventFilter matches Microsoft-Windows-Kernel-* providers plus the
// key storage/network/power drivers; error/warning filtering happens in Go (the
// parser maps Level 1/2/3 to crit/err/warn) so this filter stays provider-only.
const windowsKernelEventFilter = `@{ LogName = 'System'; ProviderName = @('Microsoft-Windows-Kernel-General','Microsoft-Windows-Kernel-Boot','Microsoft-Windows-Kernel-Power','Microsoft-Windows-Kernel-Processor-Power','Microsoft-Windows-Kernel-Pnp','Microsoft-Windows-Kernel-ShimEngine','Microsoft-Windows-Kernel-Memory','Microsoft-Windows-Kernel-Storage','Microsoft-Windows-Kernel-Processor-Perf','Microsoft-Windows-Kernel-Arbitrator','Microsoft-Windows-Kernel-WHEA','Microsoft-Windows-Kernel-EventTracing','Microsoft-Windows-Kernel-Registry','Microsoft-Windows-Kernel-Network','Microsoft-Windows-Kernel-IRPMonitoring','WHEA-Logger','disk','Ntfs','Tcpip','volmgr','ACPI') }`

// buildWindowsKernelLogScript builds a PowerShell script that fetches the most
// recent kernel/system events (oldest-first) and prints them as ConvertTo-Json
// objects. -MaxEvents 500 bounds runtime so the agent cannot hang on huge logs.
// Level is emitted as an explicit [int] alongside LevelDisplayName: on localized
// Windows (e.g. zh-CN) LevelDisplayName is 「错误/警告/信息」, so the numeric
// Level is what guarantees stable crit/err/warn mapping in the Go parser.
func buildWindowsKernelLogScript(filter string) string {
	prefix := `$ErrorActionPreference = 'Stop'; try { $utf8 = New-Object System.Text.UTF8Encoding($false); $OutputEncoding = $utf8; [Console]::OutputEncoding = $utf8 } catch {}; `
	mid := ` -MaxEvents 500 -ErrorAction SilentlyContinue | Sort-Object TimeCreated; `
	suffix := "foreach ($e in $ev) { " +
		"$o = [ordered]@{ TimeCreated = $e.TimeCreated.ToString('o'); Level = [int]$e.Level; LevelDisplayName = $e.LevelDisplayName; " +
		"ProviderName = $e.ProviderName; Id = $e.Id; Message = $e.Message }; " +
		"$o | ConvertTo-Json -Compress }; "
	return prefix + "$ev = Get-WinEvent -FilterHashtable " + filter + mid + suffix
}

// runWindowsKernelLog runs the PowerShell collector and returns parsed entries
// in chronological order (oldest first).
func runWindowsKernelLog(ctx context.Context) ([]protocol.DmesgEntry, error) {
	script := buildWindowsKernelLogScript(windowsKernelEventFilter)
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%s", msg)
		}
		return nil, err
	}
	entries := ParseWindowsKernelEventsJSON(string(out), 0)
	return entries, nil
}

func handleDmesgLogsWindows(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	limit := 0
	if v, ok := req.Params["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	entries, err := runWindowsKernelLog(ctx)
	if err != nil {
		return protocol.CommandResponse{
			OK:    false,
			Error: fmt.Sprintf("读取系统内核日志失败: %v", err),
		}
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	incremental := false
	if anchor, ok := req.Params["tail_anchor"].(map[string]any); ok {
		aLvl, _ := anchor["level"].(string)
		aTime, _ := anchor["time"].(string)
		aMsg, _ := anchor["message"].(string)
		if delta, matched := SliceDmesgAfterAnchor(entries, aLvl, aTime, aMsg); matched {
			entries = delta
			incremental = true
		}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已加载 %d 条内核日志", len(entries)),
		Data:   map[string]any{"entries": entries, "total": len(entries), "incremental": incremental, "source": klogSourceWindowsEvt},
	}
}

func handleDmesgErrorsWindows(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	entries, err := runWindowsKernelLog(ctx)
	if err != nil {
		return protocol.CommandResponse{
			OK:    false,
			Error: fmt.Sprintf("读取系统内核日志失败: %v", err),
		}
	}
	var errs []protocol.DmesgEntry
	for _, e := range entries {
		switch e.Level {
		case "emerg", "alert", "crit", "err":
			errs = append(errs, e)
		}
	}
	if len(errs) > 80 {
		errs = errs[len(errs)-80:]
	}
	var lines []string
	for _, e := range errs {
		lines = append(lines, strings.TrimSpace(fmt.Sprintf("%s [%s] %s", e.Time, e.Level, e.Message)))
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: strings.Join(lines, "\n"),
		Data:   map[string]any{"lines": len(lines), "source": klogSourceWindowsEvt},
	}
}

// Compile-time signature assertion: windows kernel-log handlers must match CommandHandler.
var _ CommandHandler = handleDmesgLogsWindows
var _ CommandHandler = handleDmesgErrorsWindows
