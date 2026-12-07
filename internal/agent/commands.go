package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	frame, err := protocol.ReadFrame(stream)
	if err != nil {
		return
	}
	if frame.Type != protocol.FrameCommandReq {
		respFrame, _ := protocol.NewFrame(protocol.FrameCommandResp, frame.Seq, protocol.CommandResponse{
			OK:    false,
			Error: "unsupported command frame type",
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
			Error: "invalid command request json: " + err.Error(),
		})
		if respFrame != nil {
			_ = protocol.WriteFrame(stream, respFrame)
		}
		return
	}

	timeout := 15 * time.Second
	if req.Action == "probe_redfish" || req.Action == "probe_snmp" {
		timeout = 70 * time.Second
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp := c.executeCommand(cmdCtx, req, creds, controlStream, sendMu)

	respFrame, err := protocol.NewFrame(protocol.FrameCommandResp, frame.Seq, resp)
	if err == nil {
		_ = protocol.WriteFrame(stream, respFrame)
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
		if err != nil {
			return protocol.CommandResponse{
				OK:     false,
				Output: strings.TrimSpace(string(out)),
				Error:  fmt.Sprintf("ipmitool failed: %v", err),
			}
		}
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			if secs == 0 {
				msg = "定位指示灯已关闭"
			} else {
				msg = fmt.Sprintf("定位指示灯已点亮 %d 秒", secs)
			}
		}
		return protocol.CommandResponse{OK: true, Output: msg}

	case "dmesg_errors":
		out, err := exec.CommandContext(ctx, "dmesg", "-T", "-l", "err,crit,alert,emerg").CombinedOutput()
		if err != nil && len(out) == 0 {
			return protocol.CommandResponse{OK: false, Error: err.Error()}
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
		limit := 500
		if v, ok := req.Params["limit"].(float64); ok && v > 0 {
			limit = int(v)
			if limit > 1500 {
				limit = 1500
			}
		}
		out, err := exec.CommandContext(ctx, "dmesg", "-T", "-x").CombinedOutput()
		decoded := true
		if err != nil && len(out) == 0 {
			decoded = false
			out, err = exec.CommandContext(ctx, "dmesg", "-T").CombinedOutput()
			if err != nil && len(out) == 0 {
				return protocol.CommandResponse{OK: false, Error: err.Error()}
			}
		}
		entries := ParseDmesgOutput(string(out), decoded, limit)
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("loaded %d kernel log lines", len(entries)),
			Data:   map[string]any{"entries": entries, "total": len(entries)},
		}

	case "self_refresh":
		hostinfo.RefreshLocalBMC()
		summary := hostinfo.CollectSummary()
		sendMu.Lock()
		err1 := c.sendHostUpdate(controlStream, summary)
		err2 := c.sendTopologyReport(controlStream, creds.NodeID, summary)
		sendMu.Unlock()
		if err1 != nil || err2 != nil {
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("refresh error: %v / %v", err1, err2)}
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

	default:
		return protocol.CommandResponse{OK: false, Error: "unknown action: " + req.Action}
	}
}

// DmesgEntry represents one parsed line from `dmesg -T -x`.
type DmesgEntry struct {
	Facility string `json:"facility,omitempty"`
	Level    string `json:"level"`
	Time     string `json:"time,omitempty"`
	Message  string `json:"message"`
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
		low := strings.ToLower(line)
		switch {
		case strings.Contains(low, "xid") || strings.Contains(low, "error") || strings.Contains(low, "failed") || strings.Contains(low, "bug:"):
			lvl = "err"
		case strings.Contains(low, "warn"):
			lvl = "warn"
		default:
			lvl = "info"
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
