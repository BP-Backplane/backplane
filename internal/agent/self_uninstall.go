package agent

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var scheduleAgentUninstallFn = stageAndScheduleAgentUninstall

func init() {
	registerCommand(protocol.ActionAgentSelfUninstall, handleAgentSelfUninstall)
	registerTimeout(protocol.ActionAgentSelfUninstall, 30*time.Second)
}

func boolParam(params map[string]any, key string, def bool) bool {
	if params == nil {
		return def
	}
	v, ok := params[key]
	if !ok || v == nil {
		return def
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}

// isSafeAgentStateDir prevents deleting root or critical system directories when keep_data=false.
func isSafeAgentStateDir(dir string) bool {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return false
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil || abs == "" {
		return false
	}
	clean := filepath.Clean(abs)
	vol := filepath.VolumeName(clean)
	rest := strings.TrimPrefix(clean, vol)
	rest = strings.Trim(rest, string(filepath.Separator))
	if rest == "" {
		return false
	}
	parts := strings.Split(rest, string(filepath.Separator))
	if len(parts) < 2 {
		return false
	}
	lower := strings.ToLower(filepath.ToSlash(strings.TrimPrefix(clean, vol)))
	switch lower {
	case "/var/lib", "/var/log", "/etc/systemd", "/etc/systemd/system", "/usr/local", "/usr/local/bin",
		"/library/launchdaemons", "/program files", "/program files (x86)":
		return false
	}
	return true
}

func handleAgentSelfUninstall(_ context.Context, req protocol.CommandRequest, cctx *CommandContext) protocol.CommandResponse {
	if cctx == nil || cctx.Client == nil {
		return protocol.CommandResponse{OK: false, Error: "内部客户端上下文不可用"}
	}
	keepData := boolParam(req.Params, "keep_data", true)
	stateDir := strings.TrimSpace(cctx.Client.cfg.StateDir)
	if !keepData && stateDir != "" && !isSafeAgentStateDir(stateDir) {
		return protocol.CommandResponse{
			OK:    false,
			Error: "检测到不安全的状态目录路径，拒绝清空数据目录: " + stateDir,
		}
	}
	if err := scheduleAgentUninstallFn(keepData, cctx.Client); err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	msg := "已下发节点卸载任务：正在停止并移除 bp-agent 服务与程序（保留数据目录）"
	if !keepData {
		msg = "已下发节点卸载任务：正在停止并移除 bp-agent 服务、程序及数据目录"
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data: map[string]any{
			"keep_data": keepData,
			"state_dir": stateDir,
		},
	}
}
