//go:build linux

// Linux (systemd) implementation of the service-related master commands.
// Handlers are byte-for-byte identical to the pre-refactor executeCommand cases.
package agent

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand("services_snapshot", handleServicesSnapshot)
	registerCommand("service_control", handleServiceControl)
	registerCommand("service_logs", handleServiceLogs)
	registerCommand("service_unit_read", handleServiceUnitRead)
	registerCommand("service_unit_save", handleServiceUnitSave)
	registerCommand("service_unit_verify", handleServiceUnitVerify)
}

func handleServicesSnapshot(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	snap := collectServicesSnapshot(ctx)
	return protocol.CommandResponse{
		OK:     true,
		Output: "服务与端口快照采集成功",
		Data:   snap,
	}
}

func handleServiceControl(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	op, _ := req.Params["operation"].(string)
	op = strings.ToLower(strings.TrimSpace(op))
	switch op {
	case "start", "stop", "restart", "reload", "enable", "disable":
	default:
		return protocol.CommandResponse{OK: false, Error: "不支持的服务操作: " + op}
	}
	asyncRestart, policyErr := checkServiceControlPolicy(unit, op)
	if policyErr != "" {
		return protocol.CommandResponse{
			OK:    false,
			Error: policyErr,
		}
	}
	if asyncRestart {
		// Queue restart asynchronously via --no-block so the Yamux/HTTP response returns before service restarts.
		out, err := exec.CommandContext(ctx, "systemctl", "--no-block", "restart", unit).CombinedOutput()
		if err != nil {
			detail := strings.TrimSpace(string(out))
			if detail == "" {
				detail = err.Error()
			} else {
				detail = fmt.Sprintf("%s (%v)", detail, err)
			}
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("触发重启 %s 失败: %s", unit, detail)}
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("已触发 %s 重启，连接将在数秒内恢复", unit),
		}
	}
	out, err := exec.CommandContext(ctx, "systemctl", op, unit).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("执行 systemctl %s %s 失败: %s", op, unit, msg)}
	}
	showOut, _ := exec.CommandContext(
		ctx,
		"systemctl",
		"show",
		unit,
		"--property=Id,Description,LoadState,ActiveState,SubState,UnitFileState,MainPID,MemoryCurrent,CPUUsageNSec,NRestarts,ActiveEnterTimestamp",
		"--no-pager",
	).Output()
	parsed := ParseSystemctlShow(string(showOut))
	var updated *ServiceUnit
	if len(parsed) > 0 {
		updated = &parsed[0]
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("%s：已%s", unit, serviceOpLabel(op)),
		Data:   map[string]any{"service": updated},
	}
}

func handleServiceLogs(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	limit := 200
	if v, ok := req.Params["lines"].(float64); ok && v > 0 {
		limit = int(v)
		if limit > 1000 {
			limit = 1000
		}
		if limit < 20 {
			limit = 20
		}
	}
	out, err := runLogCommand(ctx, "journalctl", "-u", unit, "-n", strconv.Itoa(limit), "--no-pager", "-o", "json")
	var entries []ServiceLogEntry
	if err == nil {
		entries = ParseJournalctlJSONOutput(string(out))
	} else {
		outText, errText := runLogCommand(ctx, "journalctl", "-u", unit, "-n", strconv.Itoa(limit), "--no-pager", "-o", "short-iso")
		if errText != nil {
			return protocol.CommandResponse{OK: false, Error: "读取服务日志 (journalctl) 失败: " + errText.Error()}
		}
		entries = ParseJournalctlTextOutput(string(outText))
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已加载 %s 的 %d 条日志", unit, len(entries)),
		Data:   map[string]any{"unit": unit, "entries": entries, "total": len(entries)},
	}
}

func handleServiceUnitRead(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	info, err := readServiceUnitFile(ctx, unit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已读取 %s (%s)", unit, info.TargetPath),
		Data:   map[string]any{"unit_file": info},
	}
}

func handleServiceUnitSave(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	content, _ := req.Params["content"].(string)
	restart, _ := req.Params["restart"].(bool)
	res, err := saveServiceUnitFile(ctx, unit, content, restart)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
	}
	msg := fmt.Sprintf("已保存 %s 并执行 daemon-reload", unit)
	if restart {
		msg = fmt.Sprintf("已保存 %s，并重新加载与重启服务", unit)
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   res,
	}
}

func handleServiceUnitVerify(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	content, _ := req.Params["content"].(string)
	diags, _, err := verifyServiceUnitDraft(ctx, unit, content)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	hasErr := false
	for _, d := range diags {
		if d.Severity == "error" {
			hasErr = true
			break
		}
	}
	msg := fmt.Sprintf("校验完成：发现 %d 条提示", len(diags))
	if len(diags) == 0 {
		msg = "systemd-analyze verify 校验通过，无错误"
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   map[string]any{"valid": !hasErr, "diagnostics": diags},
	}
}
