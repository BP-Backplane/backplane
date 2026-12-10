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
	defer func() { _ = stream.Close() }()

	if dl, ok := stream.(interface{ SetDeadline(time.Time) error }); ok {
		_ = dl.SetDeadline(time.Now().Add(15 * time.Second))
	}

	frame, err := protocol.ReadFrame(stream)
	if err != nil {
		return
	}

	// Long-lived streaming channels (interactive PTY terminal & unlimited file upload/download)
	// clear the initial handshake deadline and run on dedicated handlers.
	switch frame.Type {
	case protocol.FrameTerminalOpen:
		if dl, ok := stream.(interface{ SetDeadline(time.Time) error }); ok {
			_ = dl.SetDeadline(time.Time{})
		}
		c.handleTerminalStream(ctx, stream, frame)
		return
	case protocol.FrameFileDownload:
		if dl, ok := stream.(interface{ SetDeadline(time.Time) error }); ok {
			_ = dl.SetDeadline(time.Time{})
		}
		c.handleFileDownloadStream(ctx, stream, frame)
		return
	case protocol.FrameFileUpload:
		if dl, ok := stream.(interface{ SetDeadline(time.Time) error }); ok {
			_ = dl.SetDeadline(time.Time{})
		}
		c.handleFileUploadStream(ctx, stream, frame)
		return
	case protocol.FrameCommandReq:
		if dl, ok := stream.(interface{ SetDeadline(time.Time) error }); ok {
			_ = dl.SetDeadline(time.Now().Add(130 * time.Second))
		}
	default:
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

	cmdCtx, cancel := context.WithTimeout(ctx, commandTimeoutFor(req.Action))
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

func init() {
	// Long-running actions get generous timeouts (identical to the legacy switch values).
	registerTimeout("probe_redfish", 70*time.Second)
	registerTimeout("probe_snmp", 70*time.Second)
	registerTimeout("dmesg_logs", 30*time.Second)
	registerTimeout("apt_update", 120*time.Second)
	registerTimeout("apt_mirror_apply", 120*time.Second)
	registerTimeout("apt_sources_save", 120*time.Second)

	registerCommand("chassis_identify", handleChassisIdentify)
	registerCommand("self_refresh", handleSelfRefresh)
	registerCommand("probe_redfish", handleProbeRedfish)
	registerCommand("probe_snmp", handleProbeSNMP)
	registerCommand("disk_smart", handleDiskSmart)
	// NOTE: service_* handlers live in command_service_linux.go / command_service_other.go,
	// dmesg_* in command_kernellog_linux.go / command_kernellog_other.go, and apt_* in command_apt.go.
}

func handleChassisIdentify(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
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
}

func handleSelfRefresh(ctx context.Context, _ protocol.CommandRequest, cctx *CommandContext) protocol.CommandResponse {
	hostinfo.RefreshLocalBMC()
	topology.InvalidateTopologyCache()
	summary := hostinfo.CollectSummary()
	report := topology.CollectNodeSnapshot(cctx.Creds.NodeID, summary)
	cctx.SendMu.Lock()
	err1 := cctx.Client.sendHostUpdate(cctx.ControlStream, summary)
	err2 := cctx.Client.writeTopologyReport(cctx.ControlStream, report)
	cctx.SendMu.Unlock()
	if err1 != nil || err2 != nil {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("刷新上报失败: %v / %v", err1, err2)}
	}
	return protocol.CommandResponse{OK: true, Output: "主机快照与拓扑已立即刷新上报"}
}

func handleProbeRedfish(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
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
}

func handleProbeSNMP(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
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
}

func handleDiskSmart(_ context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	report := topology.CollectDiskManagement(hostinfo.CollectStoragePartitions())
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已采集 %d 个分区与 %d 块物理盘 SMART 状态", len(report.Partitions), len(report.PhysicalDisks)),
		Data:   map[string]any{"disk_management": report},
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
