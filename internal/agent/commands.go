package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"git.itouc.cn/Backplane/backplane/internal/hostinfo"
	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func (c *Client) acceptMasterCommands(ctx context.Context, session *yamux.Session, creds *Credentials, controlStream io.Writer, sendMu *sync.Mutex) {
	for {
		stream, err := session.AcceptStream()
		if err != nil {
			if !errors.Is(err, io.EOF) && !session.IsClosed() && ctx.Err() == nil {
				c.logger.Printf("accept master command stream error: %v", err)
			}
			return
		}
		go c.handleMasterCommandStream(ctx, stream, creds, controlStream, sendMu)
	}
}

func (c *Client) handleMasterCommandStream(ctx context.Context, stream io.ReadWriteCloser, creds *Credentials, controlStream io.Writer, sendMu *sync.Mutex) {
	defer stream.Close()

	if dl, ok := stream.(interface{ SetDeadline(time.Time) error }); ok {
		_ = dl.SetDeadline(time.Now().Add(130 * time.Second))
	}

	frame, err := protocol.ReadFrame(stream)
	if err != nil {
		return
	}
	if frame.Type != protocol.FrameCommandReq {
		respFrame, _ := protocol.NewFrame(protocol.FrameCommandResp, frame.Seq, protocol.CommandResponse{
			OK:    false,
			Error: "不支持的指令帧类型",
		})
		if respFrame != nil {
			_ = protocol.WriteFrame(stream, respFrame)
		}
		return
	}

	var req protocol.CommandRequest
	if err := json.Unmarshal(frame.Payload, &req); err != nil {
		respFrame, _ := protocol.NewFrame(protocol.FrameCommandResp, frame.Seq, protocol.CommandResponse{
			OK:    false,
			Error: "无效的指令请求 JSON: " + err.Error(),
		})
		if respFrame != nil {
			_ = protocol.WriteFrame(stream, respFrame)
		}
		return
	}

	timeout := 15 * time.Second
	switch req.Action {
	case "probe_redfish", "probe_snmp":
		timeout = 70 * time.Second
	case "dmesg_logs":
		timeout = 30 * time.Second
	case "apt_update", "apt_mirror_apply", "apt_sources_save":
		timeout = 120 * time.Second
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp := c.executeCommand(cmdCtx, req, creds, controlStream, sendMu)

	respFrame, err := protocol.NewFrame(protocol.FrameCommandResp, frame.Seq, resp)
	if err != nil {
		errFrame, _ := protocol.NewFrame(protocol.FrameCommandResp, frame.Seq, protocol.CommandResponse{
			OK:    false,
			Error: "构造指令响应帧失败: " + err.Error(),
		})
		if errFrame != nil {
			_ = protocol.WriteFrame(stream, errFrame)
		}
		return
	}
	if wErr := protocol.WriteFrame(stream, respFrame); wErr != nil {
		errFrame, _ := protocol.NewFrame(protocol.FrameCommandResp, frame.Seq, protocol.CommandResponse{
			OK:    false,
			Error: "响应数据过大或写入失败: " + wErr.Error(),
		})
		if errFrame != nil {
			_ = protocol.WriteFrame(stream, errFrame)
		}
	}
}

func (c *Client) executeCommand(ctx context.Context, req protocol.CommandRequest, creds *Credentials, controlStream io.Writer, sendMu *sync.Mutex) protocol.CommandResponse {
	switch req.Action {
	case "chassis_identify":
		secs := 15
		if v, ok := req.Params["seconds"].(float64); ok {
			secs = int(v)
		}
		if secs < 0 {
			secs = 0
		}
		if secs > 255 {
			secs = 255
		}
		out, err := exec.CommandContext(ctx, "ipmitool", "chassis", "identify", strconv.Itoa(secs)).CombinedOutput()
		rawOut := strings.TrimSpace(string(out))
		if err != nil {
			errDetail := err.Error()
			if rawOut != "" {
				errDetail = fmt.Sprintf("%s (%v)", rawOut, err)
			}
			return protocol.CommandResponse{
				OK:     false,
				Output: rawOut,
				Error:  "定位指示灯控制失败: " + errDetail,
			}
		}
		msg := fmt.Sprintf("定位指示灯已点亮 %d 秒", secs)
		if secs == 0 {
			msg = "定位指示灯已关闭"
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: msg,
			Data:   map[string]any{"raw": rawOut, "seconds": secs},
		}

	case "dmesg_errors":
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

	case "dmesg_logs":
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

	case "self_refresh":
		hostinfo.RefreshLocalBMC()
		topology.InvalidateTopologyCache()
		summary := hostinfo.CollectSummary()
		report := topology.CollectNodeSnapshot(creds.NodeID, summary)
		sendMu.Lock()
		err1 := c.sendHostUpdate(controlStream, summary)
		err2 := c.writeTopologyReport(controlStream, report)
		sendMu.Unlock()
		if err1 != nil || err2 != nil {
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("刷新上报失败: %v / %v", err1, err2)}
		}
		return protocol.CommandResponse{OK: true, Output: "主机快照与拓扑已立即刷新上报"}

	case "probe_redfish":
		targetIP, _ := req.Params["target_ip"].(string)
		username, _ := req.Params["username"].(string)
		password, _ := req.Params["password"].(string)
		tel, err := topology.ProbeRedfish(ctx, targetIP, username, password)
		if err != nil {
			return protocol.CommandResponse{OK: false, Error: err.Error()}
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("Redfish 采集成功: %s %s", tel.Manufacturer, tel.Model),
			Data:   map[string]any{"redfish": tel},
		}

	case "probe_snmp":
		targetIP, _ := req.Params["target_ip"].(string)
		community, _ := req.Params["community"].(string)
		tel, err := topology.ProbeSNMPv2c(ctx, targetIP, community)
		if err != nil {
			return protocol.CommandResponse{OK: false, Error: err.Error()}
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("SNMP 采集成功: %s (%d/%d 端口在线)", tel.SysName, tel.PortsUp, tel.PortsTotal),
			Data:   map[string]any{"snmp": tel},
		}

	case "services_snapshot":
		snap := collectServicesSnapshot(ctx)
		return protocol.CommandResponse{
			OK:     true,
			Output: "服务与端口快照采集成功",
			Data:   snap,
		}

	case "service_logs":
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

	case "service_control":
		rawUnit, _ := req.Params["unit"].(string)
		unit, err := normalizeAndValidateUnitName(rawUnit)
		if err != nil {
			return protocol.CommandResponse{OK: false, Error: err.Error()}
		}
		op, _ := req.Params["operation"].(string)
		op = strings.ToLower(strings.TrimSpace(op))
		switch op {
		case "start", "stop", "restart", "reload", "enable", "disable":
		case "apt_sources_list":
			snap := CollectAptSourcesSnapshot(ctx)
			return protocol.CommandResponse{
				OK:     true,
				Output: "已读取节点 APT 软件源配置",
				Data:   map[string]any{"snapshot": snap},
			}

		case "apt_sources_save":
			path, _ := req.Params["path"].(string)
			content, _ := req.Params["content"].(string)
			runUpdate, _ := req.Params["run_update"].(bool)
			rollbackOnErr := true
			if v, ok := req.Params["rollback_on_error"].(bool); ok {
				rollbackOnErr = v
			}
			res, err := SaveAptSourceFile(ctx, defaultAptEnv(), path, content, runUpdate, rollbackOnErr)
			if err != nil {
				return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
			}
			msg := fmt.Sprintf("已保存 %s", path)
			if runUpdate {
				msg = fmt.Sprintf("已保存 %s 并完成 apt-get update", path)
			}
			return protocol.CommandResponse{
				OK:     true,
				Output: msg,
				Data:   res,
			}

		case "apt_sources_delete":
			path, _ := req.Params["path"].(string)
			res, err := DeleteAptSourceFile(ctx, defaultAptEnv(), path)
			if err != nil {
				return protocol.CommandResponse{OK: false, Error: err.Error()}
			}
			return protocol.CommandResponse{
				OK:     true,
				Output: fmt.Sprintf("已删除源文件 %s", path),
				Data:   res,
			}

		case "apt_mirror_preview":
			var mirrorReq AptMirrorRequest
			if rawBytes, err := json.Marshal(req.Params); err == nil {
				_ = json.Unmarshal(rawBytes, &mirrorReq)
			}
			env := defaultAptEnv()
			snap := collectAptSourcesSnapshotWithEnv(ctx, env)
			plan, err := BuildMirrorPlan(snap, mirrorReq, env.aptDir)
			if err != nil {
				return protocol.CommandResponse{OK: false, Error: err.Error()}
			}
			return protocol.CommandResponse{
				OK:     true,
				Output: fmt.Sprintf("已生成换源预览（涉及 %d 个文件）", len(plan.Changes)),
				Data:   map[string]any{"plan": plan},
			}

		case "apt_mirror_apply":
			var mirrorReq AptMirrorRequest
			if rawBytes, err := json.Marshal(req.Params); err == nil {
				_ = json.Unmarshal(rawBytes, &mirrorReq)
			}
			res, err := ApplyMirrorPlan(ctx, defaultAptEnv(), mirrorReq)
			if err != nil {
				return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
			}
			msg := "已应用 APT 镜像源配置"
			if mirrorReq.RunUpdate {
				msg = "已应用 APT 镜像源配置并完成 apt-get update"
			}
			return protocol.CommandResponse{
				OK:     true,
				Output: msg,
				Data:   res,
			}

		case "apt_update":
			out, durationMs, err := RunAptUpdate(ctx)
			if err != nil {
				return protocol.CommandResponse{
					OK:    false,
					Error: err.Error(),
					Data:  map[string]any{"command_output": out, "duration_ms": durationMs},
				}
			}
			return protocol.CommandResponse{
				OK:     true,
				Output: fmt.Sprintf("apt-get update 执行成功 (耗时 %.1fs)", float64(durationMs)/1000.0),
				Data:   map[string]any{"command_output": out, "duration_ms": durationMs},
			}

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

	case "service_unit_read":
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

	case "service_unit_verify":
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

	case "service_unit_save":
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

	case "apt_sources_list":
		snap := CollectAptSourcesSnapshot(ctx)
		return protocol.CommandResponse{
			OK:     true,
			Output: "已读取节点 APT 软件源配置",
			Data:   map[string]any{"snapshot": snap},
		}

	case "apt_sources_save":
		path, _ := req.Params["path"].(string)
		content, _ := req.Params["content"].(string)
		runUpdate, _ := req.Params["run_update"].(bool)
		rollbackOnErr := true
		if v, ok := req.Params["rollback_on_error"].(bool); ok {
			rollbackOnErr = v
		}
		res, err := SaveAptSourceFile(ctx, defaultAptEnv(), path, content, runUpdate, rollbackOnErr)
		if err != nil {
			return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
		}
		msg := fmt.Sprintf("已保存 %s", path)
		if runUpdate {
			msg = fmt.Sprintf("已保存 %s 并完成 apt-get update", path)
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: msg,
			Data:   res,
		}

	case "apt_sources_delete":
		path, _ := req.Params["path"].(string)
		res, err := DeleteAptSourceFile(ctx, defaultAptEnv(), path)
		if err != nil {
			return protocol.CommandResponse{OK: false, Error: err.Error()}
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("已删除源文件 %s", path),
			Data:   res,
		}

	case "apt_mirror_preview":
		var mirrorReq AptMirrorRequest
		if rawBytes, err := json.Marshal(req.Params); err == nil {
			_ = json.Unmarshal(rawBytes, &mirrorReq)
		}
		env := defaultAptEnv()
		snap := collectAptSourcesSnapshotWithEnv(ctx, env)
		plan, err := BuildMirrorPlan(snap, mirrorReq, env.aptDir)
		if err != nil {
			return protocol.CommandResponse{OK: false, Error: err.Error()}
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("已生成换源预览（涉及 %d 个文件）", len(plan.Changes)),
			Data:   map[string]any{"plan": plan},
		}

	case "apt_mirror_apply":
		var mirrorReq AptMirrorRequest
		if rawBytes, err := json.Marshal(req.Params); err == nil {
			_ = json.Unmarshal(rawBytes, &mirrorReq)
		}
		res, err := ApplyMirrorPlan(ctx, defaultAptEnv(), mirrorReq)
		if err != nil {
			return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
		}
		msg := "已应用 APT 镜像源配置"
		if mirrorReq.RunUpdate {
			msg = "已应用 APT 镜像源配置并完成 apt-get update"
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: msg,
			Data:   res,
		}

	case "apt_update":
		out, durationMs, err := RunAptUpdate(ctx)
		if err != nil {
			return protocol.CommandResponse{
				OK:    false,
				Error: err.Error(),
				Data:  map[string]any{"command_output": out, "duration_ms": durationMs},
			}
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("apt-get update 执行成功 (耗时 %.1fs)", float64(durationMs)/1000.0),
			Data:   map[string]any{"command_output": out, "duration_ms": durationMs},
		}

	case "disk_smart":
		report := topology.CollectDiskManagement(hostinfo.CollectStoragePartitions())
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("已采集 %d 个分区与 %d 块物理盘 SMART 状态", len(report.Partitions), len(report.PhysicalDisks)),
			Data:   map[string]any{"disk_management": report},
		}

	default:
		return protocol.CommandResponse{OK: false, Error: "未知的指令动作: " + req.Action}
	}
}

func serviceOpLabel(op string) string {
	switch op {
	case "start":
		return "启动"
	case "stop":
		return "停止"
	case "restart":
		return "重启"
	case "reload":
		return "重载配置"
	case "enable":
		return "设为开机自启"
	case "disable":
		return "取消开机自启"
	default:
		return op
	}
}

// DmesgEntry represents one parsed line from `dmesg -T -x`.
type DmesgEntry = protocol.DmesgEntry

var syslogLevelNames = [8]string{"emerg", "alert", "crit", "err", "warn", "notice", "info", "debug"}

var syslogFacilityNames = map[int]string{
	0: "kern", 1: "user", 2: "mail", 3: "daemon", 4: "auth", 5: "syslog", 6: "lpr", 7: "news",
}

// runLogCommand runs a log-reading command with LC_ALL=C, keeping stderr out of the parsed output.
// A non-zero exit is always an error (carrying the stderr text), so permission or unsupported-flag
// messages are never mistaken for log lines.
func runLogCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return out, fmt.Errorf("%s", msg)
		}
		return out, err
	}
	return out, nil
}

var knownDmesgLevels = map[string]bool{
	"emerg": true, "alert": true, "crit": true, "err": true,
	"warn": true, "notice": true, "info": true, "debug": true,
}

// ParseDmesgOutput parses `dmesg -T -x` (or `dmesg -T`) output and returns up to limit trailing entries.
func ParseDmesgOutput(output string, decoded bool, limit int) []DmesgEntry {
	var out []DmesgEntry
	lastLevel := "info"
	lastFacility := "kern"

	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(rawLine) == "" {
			continue
		}
		entry := parseDmesgLine(rawLine, decoded, lastFacility, lastLevel)
		lastFacility = entry.Facility
		lastLevel = entry.Level
		out = append(out, entry)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// SliceDmesgAfterAnchor returns entries strictly following the last entry matching (level, time, message).
// When the anchor is found, only the incremental delta is sent over Yamux instead of the full ring buffer.
func SliceDmesgAfterAnchor(entries []DmesgEntry, level, timeStr, message string) ([]DmesgEntry, bool) {
	if message == "" || len(entries) == 0 {
		return nil, false
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Level == level && entries[i].Message == message && (timeStr == "" || entries[i].Time == timeStr) {
			if i == len(entries)-1 {
				return []DmesgEntry{}, true
			}
			delta := make([]DmesgEntry, len(entries)-1-i)
			copy(delta, entries[i+1:])
			return delta, true
		}
	}
	return nil, false
}

func parseDmesgLine(line string, decoded bool, prevFac, prevLvl string) DmesgEntry {
	fac := prevFac
	lvl := prevLvl
	rest := line

	if decoded {
		// Format: "kern  :err   : [Mon Dec  7 22:00:01 2026] message..."
		if c1 := strings.IndexByte(line, ':'); c1 > 0 && c1 <= 12 {
			after1 := line[c1+1:]
			if c2 := strings.IndexByte(after1, ':'); c2 > 0 && c2 <= 12 {
				candFac := strings.TrimSpace(line[:c1])
				candLvl := strings.ToLower(strings.TrimSpace(after1[:c2]))
				if knownDmesgLevels[candLvl] {
					fac = candFac
					lvl = candLvl
					rest = strings.TrimSpace(after1[c2+1:])
				}
			}
		}
	} else {
		// Raw buffer format: "<6>[  12.345678] message". The prefix encodes facility<<3 | level.
		// Without it the real level is unknowable, so report "unknown" instead of guessing from keywords.
		lvl = "unknown"
		fac = "kern"
		trimmed := strings.TrimLeft(line, " ")
		if strings.HasPrefix(trimmed, "<") {
			if end := strings.IndexByte(trimmed, '>'); end > 1 && end <= 5 {
				if pri, err := strconv.Atoi(trimmed[1:end]); err == nil && pri >= 0 {
					lvl = syslogLevelNames[pri&7]
					if f, ok := syslogFacilityNames[pri>>3]; ok {
						fac = f
					}
					rest = trimmed[end+1:]
				}
			}
		}
	}

	ts := ""
	msg := strings.TrimSpace(rest)
	if strings.HasPrefix(msg, "[") {
		if end := strings.IndexByte(msg, ']'); end > 1 {
			ts = strings.TrimSpace(msg[1:end])
			msg = strings.TrimSpace(msg[end+1:])
		}
	}

	return DmesgEntry{
		Facility: fac,
		Level:    lvl,
		Time:     ts,
		Message:  msg,
	}
}
