//go:build darwin

package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// macOS kernel-log collection (T-KLOG): there is no dmesg syscall surface, so
// dmesg_logs/dmesg_errors are backed by `log show --style ndjson` filtered to
// kernel messages, falling back to plain `dmesg` (legacy macOS command).
func init() {
	registerCommand("dmesg_logs", handleDmesgLogsDarwin)
	registerCommand("dmesg_errors", handleDmesgErrorsDarwin)
	registerTimeout("dmesg_logs", 30*time.Second)
	registerTimeout("dmesg_errors", 30*time.Second)
}

const darwinKernelPredicate = `processID == 0 OR senderImagePath CONTAINS "kernel"`

// collectDarwinKernelLog runs `log show` with the kernel predicate. `log show
// --style ndjson` emits records oldest-first, and ParseDarwinLogNDJSON preserves
// that order; a stable sort by the normalized timestamp is applied defensively so
// the tail is always the newest (required by SliceDmesgAfterAnchor, limit slicing
// and the dmesg_errors "latest 80" tail).
func collectDarwinKernelLog(ctx context.Context, predicate string) ([]protocol.DmesgEntry, error) {
	args := []string{"show", "--last", "24h", "--style", "ndjson"}
	if predicate != "" {
		args = append(args, "--predicate", predicate)
	}
	out, err := runLogCommand(ctx, "log", args...)
	if err != nil {
		return nil, err
	}
	entries := ParseDarwinLogNDJSON(string(out), 0)
	sort.SliceStable(entries, func(i, j int) bool {
		ti, tj := entries[i].Time, entries[j].Time
		if ti == "" || tj == "" {
			// Entries without a usable timestamp keep their original relative position.
			return false
		}
		return ti < tj
	})
	return entries, nil
}

func collectDarwinDmesgFallback(ctx context.Context) ([]protocol.DmesgEntry, error) {
	out, err := runLogCommand(ctx, "dmesg")
	if err != nil {
		return nil, err
	}
	return ParseDmesgOutput(string(out), false, 0), nil
}

func handleDmesgLogsDarwin(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	limit := 0
	if v, ok := req.Params["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	var firstErr error
	entries, err := collectDarwinKernelLog(ctx, darwinKernelPredicate)
	if err != nil {
		firstErr = err
		// Legacy `dmesg` fallback (may also be restricted by SIP / root).
		entries, err = collectDarwinDmesgFallback(ctx)
		if err != nil {
			return protocol.CommandResponse{
				OK:    false,
				Error: fmt.Sprintf("读取内核日志失败: %v；回退 dmesg 也失败: %v", firstErr, err),
			}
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
		Data:   map[string]any{"entries": entries, "total": len(entries), "incremental": incremental, "source": klogSourceMacOSLog},
	}
}

func handleDmesgErrorsDarwin(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	// dmesg_errors has no priority field on macOS; return the most recent
	// error-and-above kernel log entries parsed from `log show`. Entries arrive
	// oldest-first, so the tail slice below keeps the newest 80.
	entries, err := collectDarwinKernelLog(ctx, darwinKernelPredicate)
	if err != nil {
		var dmErr error
		entries, dmErr = collectDarwinDmesgFallback(ctx)
		if dmErr != nil {
			return protocol.CommandResponse{
				OK:    false,
				Error: fmt.Sprintf("读取内核日志失败: %v；回退 dmesg 也失败: %v", err, dmErr),
			}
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
		Data:   map[string]any{"lines": len(lines), "source": klogSourceMacOSLog},
	}
}

// Compile-time signature assertion: darwin kernel-log handlers must match CommandHandler.
var _ CommandHandler = handleDmesgLogsDarwin
var _ CommandHandler = handleDmesgErrorsDarwin
