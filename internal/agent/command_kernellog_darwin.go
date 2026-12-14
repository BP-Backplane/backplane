//go:build darwin

package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// macOS kernel-log collection (T-KLOG): `log show` uses the PID index when gated
// by `processID == 0` with a short time window (`--last 1h`, or `--last 5m` for
// incremental tail refreshes) and bounded streaming ring buffer so queries never
// scan 24h of user-space tracev3 archives or block indefinitely.
func init() {
	registerCommand("dmesg_logs", handleDmesgLogsDarwin)
	registerCommand("dmesg_errors", handleDmesgErrorsDarwin)
	registerTimeout("dmesg_logs", 30*time.Second)
	registerTimeout("dmesg_errors", 30*time.Second)
}

const (
	darwinKernelPredicate = `processID == 0`
	darwinLogMaxLines     = 2000
)

func runLogStreamTail(ctx context.Context, timeout time.Duration, maxLines int, name string, args ...string) ([]string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.WaitDelay = 2 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, err
	}
	lines, scanErr := readLastLines(stdout, maxLines)
	waitErr := cmd.Wait()
	if waitErr != nil && len(lines) == 0 {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%s", msg)
		}
		return nil, waitErr
	}
	if scanErr != nil && len(lines) == 0 {
		return nil, scanErr
	}
	return lines, nil
}

func collectDarwinKernelLog(ctx context.Context, lastWindow string, predicate string, maxLines int) ([]protocol.DmesgEntry, error) {
	if lastWindow == "" {
		lastWindow = "1h"
	}
	if maxLines <= 0 || maxLines > darwinLogMaxLines {
		maxLines = darwinLogMaxLines
	}
	args := []string{"show", "--last", lastWindow, "--style", "ndjson"}
	if predicate != "" {
		args = append(args, "--predicate", predicate)
	}
	lines, err := runLogStreamTail(ctx, 10*time.Second, maxLines, "log", args...)
	if err != nil && len(lines) == 0 {
		return nil, err
	}
	entries := ParseDarwinLogNDJSON(strings.Join(lines, "\n"), 0)
	if entries == nil {
		entries = []protocol.DmesgEntry{}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		ti, tj := entries[i].Time, entries[j].Time
		if ti == "" || tj == "" {
			return false
		}
		return ti < tj
	})
	return entries, nil
}

func collectDarwinDmesgFallback(ctx context.Context, maxLines int) ([]protocol.DmesgEntry, error) {
	if maxLines <= 0 || maxLines > darwinLogMaxLines {
		maxLines = darwinLogMaxLines
	}
	lines, err := runLogStreamTail(ctx, 5*time.Second, maxLines, "dmesg")
	if err != nil && len(lines) == 0 {
		return nil, err
	}
	entries := ParseDmesgOutput(strings.Join(lines, "\n"), false, 0)
	if entries == nil {
		entries = []protocol.DmesgEntry{}
	}
	return entries, nil
}

func handleDmesgLogsDarwin(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	limit := 0
	if v, ok := req.Params["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	_, hasAnchor := req.Params["tail_anchor"].(map[string]any)
	window := "1h"
	if hasAnchor {
		window = "5m"
	}

	var firstErr error
	entries, err := collectDarwinKernelLog(ctx, window, darwinKernelPredicate, limit)
	if err != nil || len(entries) == 0 {
		firstErr = err
		// Fallback to /sbin/dmesg (instant ring buffer; try even when `log show` yielded 0 lines).
		if fbEntries, fbErr := collectDarwinDmesgFallback(ctx, limit); fbErr == nil && (len(fbEntries) > 0 || firstErr != nil) {
			entries = fbEntries
			err = nil
		} else if firstErr != nil {
			if fbErr == nil {
				fbErr = fmt.Errorf("empty dmesg")
			}
			return protocol.CommandResponse{
				OK:    false,
				Error: fmt.Sprintf("读取内核日志失败: %v；回退 dmesg 也失败: %v", firstErr, fbErr),
			}
		}
	}
	if entries == nil {
		entries = []protocol.DmesgEntry{}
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
	entries, err := collectDarwinKernelLog(ctx, "2h", darwinKernelPredicate, darwinLogMaxLines)
	if err != nil || len(entries) == 0 {
		fbEntries, fbErr := collectDarwinDmesgFallback(ctx, darwinLogMaxLines)
		if fbErr == nil {
			entries = fbEntries
		} else if err != nil {
			return protocol.CommandResponse{
				OK:    false,
				Error: fmt.Sprintf("读取内核日志失败: %v；回退 dmesg 也失败: %v", err, fbErr),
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
