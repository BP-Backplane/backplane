//go:build linux

package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand("dmesg_logs", handleDmesgLogs)
	registerCommand("dmesg_errors", handleDmesgErrors)
	registerTimeout("dmesg_logs", 30*time.Second)
}

// journalKernelFallback runs `journalctl -k --no-pager -o short-iso` and returns
// its parsed entries. Used when both dmesg modes fail (unprivileged agent,
// restricted kmsg) or when journal-k priority filtering is requested.
func journalKernelFallback(ctx context.Context) ([]byte, error) {
	return runLogCommand(ctx, "journalctl", "-k", "--no-pager", "-o", "short-iso")
}

func handleDmesgErrors(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	out, err := runLogCommand(ctx, "dmesg", "-T", "-l", "err,crit,alert,emerg")
	if err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) > 80 {
			lines = lines[len(lines)-80:]
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: strings.Join(lines, "\n"),
			Data:   map[string]any{"lines": len(lines), "source": klogSourceDmesg},
		}
	}
	// Fallback: journal kernel ring with error-level priority filter.
	out, jErr := runLogCommand(ctx, "journalctl", "-k", "-p", "err", "--no-pager", "-o", "short-iso")
	if jErr != nil {
		return protocol.CommandResponse{
			OK:    false,
			Error: fmt.Sprintf("读取内核日志失败: %v；回退 journalctl -k 也失败: %v", err, jErr),
		}
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 80 {
		lines = lines[len(lines)-80:]
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: strings.Join(lines, "\n"),
		Data:   map[string]any{"lines": len(lines), "source": klogSourceJournalK},
	}
}

func handleDmesgLogs(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	limit := 0
	if v, ok := req.Params["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	// Preferred: util-linux decoded facility/level + wall-clock time. Fallback: raw buffer with
	// "<N>" priority prefixes (BusyBox / old util-linux), which still carries the real level.
	out, err := runLogCommand(ctx, "dmesg", "-T", "-x")
	decoded := true
	if err != nil {
		decoded = false
		var rawErr error
		out, rawErr = runLogCommand(ctx, "dmesg", "-r")
		if rawErr != nil {
			// Last resort: journal kernel ring (short-iso), parsed by its own parser.
			var jOut []byte
			jOut, rawErr = journalKernelFallback(ctx)
			if rawErr != nil {
				return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("读取内核日志失败: %v；回退 dmesg -r / journalctl -k 也失败: %v", err, rawErr)}
			}
			return respondKernelLog(ctx, req, ParseJournalKernelOutput(string(jOut), limit))
		}
	}
	entries := ParseDmesgOutput(string(out), decoded, limit)
	return respondKernelLog(ctx, req, entries)
}

// respondKernelLog tags untagged dmesg entries with Source "dmesg" and applies
// the shared incremental tail_anchor slicing (works across all sources because
// timestamps are normalized to a sortable form).
func respondKernelLog(_ context.Context, req protocol.CommandRequest, entries []protocol.DmesgEntry) protocol.CommandResponse {
	for i := range entries {
		if entries[i].Source == "" {
			entries[i].Source = klogSourceDmesg
		}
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
		Data:   map[string]any{"entries": entries, "total": len(entries), "incremental": incremental},
	}
}
