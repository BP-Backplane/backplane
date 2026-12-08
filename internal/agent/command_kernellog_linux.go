//go:build linux

package agent

import (
	"context"
	"fmt"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand("dmesg_logs", handleDmesgLogs)
	registerCommand("dmesg_errors", handleDmesgErrors)
}

func handleDmesgErrors(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	out, err := runLogCommand(ctx, "dmesg", "-T", "-l", "err,crit,alert,emerg")
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: "读取内核日志失败: " + err.Error()}
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 80 {
		lines = lines[len(lines)-80:]
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: strings.Join(lines, "\n"),
		Data:   map[string]any{"lines": len(lines)},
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
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("读取内核日志失败: %v；回退 dmesg -r 也失败: %v", err, rawErr)}
		}
	}
	entries := ParseDmesgOutput(string(out), decoded, limit)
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
