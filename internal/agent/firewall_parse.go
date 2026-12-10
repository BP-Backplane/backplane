package agent

// 防火墙采集的跨平台共享基础设施：exec 只读 helper、截断上限与纯文本解析函数。
// 本文件无 build tag、无平台副作用，任何 GOOS 均编译；单测集中在
// firewall_parse_test.go 表驱动覆盖（纯函数，离线）。

import (
	"bytes"
	"context"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// 输出截断上限：StateText <=2KB、RulesText <=16KB（协议层约定 Agent 侧负责收敛）。
const (
	firewallStateMaxBytes = 2 * 1024
	firewallRulesMaxBytes = 16 * 1024
)

// ---- 共享只读 exec helper（固定 argv，调用方只允许传字面量） ----

// runFirewallOutput 运行固定 argv 命令，同时返回 stdout 与 stderr 合并文本。
func runFirewallOutput(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

// runFirewallFixed 运行固定 argv 命令，仅返回 stdout（失败返回空串）。
func runFirewallFixed(timeout time.Duration, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	_ = cmd.Run()
	return buf.String()
}

// firewallTruncate 截断超限文本并追加 "...(truncated)"。
func firewallTruncate(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "...(truncated)"
}

// ---- Linux ----

// parseUFWStatusText 解析 `ufw status verbose` 输出："Status: active"/"Status: inactive"。
// 无法判定（权限错误/未知状态/空输出）返回 ok=false，调用方据此保持 Enabled=nil。
func parseUFWStatusText(out string) (enabled bool, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		lower := strings.ToLower(line)
		switch {
		case strings.HasPrefix(lower, "status: active"):
			return true, true
		case strings.HasPrefix(lower, "status: inactive"):
			return false, true
		}
	}
	return false, false
}

// parseFirewalldStateText 解析 `firewall-cmd --state`："running"/"not-running" 整行。
func parseFirewalldStateText(out string) (enabled bool, ok bool) {
	switch strings.TrimSpace(strings.ToLower(out)) {
	case "running":
		return true, true
	case "not-running":
		return false, true
	}
	return false, false
}

// ---- macOS ----

// parseDarwinGlobalStateText 解析 socketfilterfw --getglobalstate 输出
// （英文 "Firewall is enabled/disabled" 与中文 "已启用/已禁用" 均可判定）。
func parseDarwinGlobalStateText(out string) (enabled bool, ok bool) {
	lower := strings.ToLower(out)
	switch {
	case strings.Contains(lower, "enabled") || strings.Contains(out, "已启用"):
		return true, true
	case strings.Contains(lower, "disabled") || strings.Contains(out, "已禁用"):
		return false, true
	}
	return false, false
}

// parsePfInfoText 解析 `pfctl -s info` 的 "Status: Enabled"/"Status: Disabled" 行。
func parsePfInfoText(out string) (enabled bool, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		lower := strings.ToLower(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(lower, "status: enabled"):
			return true, true
		case strings.HasPrefix(lower, "status: disabled"):
			return false, true
		}
	}
	return false, false
}

// lsofListenLinePattern 匹配 lsof -iTCP -sTCP:LISTEN -n -P 数据行：
// 首列 COMMAND、FD 列（数字+字母修饰）、TYPE/.../NODE 列、末列 NAME 含 TCP 地址。
// 用字段扫描而非严格正则，容忍列数/修饰符差异。
var lsofTCPField = regexp.MustCompile(`(?i)\bTCP\b`)

// parseDarwinLsofListenText 解析 `lsof -iTCP -sTCP:LISTEN -n -P` 数据行为
// PortBinding 列表（Process=COMMAND，地址取 lsof NAME 列冒号前部分）。
func parseDarwinLsofListenText(raw string) []protocol.PortBinding {
	var out []protocol.PortBinding
	seen := make(map[string]struct{})
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		// 数据行至少 COMMAND/PID/USER/FD/TYPE/SIZE-OFF/NODE/NAME 8 列。
		if len(fields) < 8 {
			continue
		}
		// 行内必须含 TCP 协议标记（NAME 列形如 "TCP 192.168.1.10:53481 (LISTEN)"，
		// 协议列可能拆词也可能粘连，字段扫描宽容处理）。
		joined := strings.Join(fields, " ")
		if !lsofTCPField.MatchString(joined) {
			continue
		}
		// NAME 区域："TCP <地址>" 或 "<地址> (LISTEN)"（lsof 真实输出协议列与
		// 地址列分词，NAME 常拆成多列；粘连形式 "TCPaddr" 也宽容处理）。
		name := ""
		if i := strings.Index(joined, "TCP"); i >= 0 {
			name = strings.TrimSpace(joined[i+len("TCP"):])
		} else {
			// 无 TCP 列（理论上 lsof -iTCP 不会发生）：取最后一个含冒号的列。
			name = fields[len(fields)-1]
		}
		if name == "" {
			continue
		}
		// 去掉尾部 "(LISTEN)" 修饰。
		if sp := strings.IndexByte(name, ' '); sp >= 0 {
			name = name[:sp]
		}
		idx := strings.LastIndexByte(name, ':')
		if idx <= 0 {
			continue
		}
		port, err := strconv.Atoi(name[idx+1:])
		if err != nil || port <= 0 || port > 65535 {
			continue
		}
		addr := strings.Trim(name[:idx], "[]*")
		key := addr + "|" + strconv.Itoa(port) + "|" + fields[0]
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, protocol.PortBinding{Proto: "tcp", Address: addr, Port: port, Process: fields[0]})
	}
	return out
}

// parseDarwinDefaultRoute 从 `route -n get default` 输出提取 gateway 行值。
func parseDarwinDefaultRoute(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "gateway:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "gateway:"))
		}
	}
	return ""
}

// ---- Windows ----

// netshProfileStatePattern 匹配 netsh advfirewall show allprofiles state 的
// "<name> Profile State : ON|OFF" 行。
var netshProfileStatePattern = regexp.MustCompile(`(?i)^(\S.*profile)\s+state\s*:\s*(ON|OFF)\s*$`)

// parseNetshAllProfilesStateText 解析各 profile 的 ON/OFF 状态（按出现顺序）。
// 无任何匹配（权限错误/输出格式不符）返回 ok=false。
func parseNetshAllProfilesStateText(out string) (states []bool, ok bool) {
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if m := netshProfileStatePattern.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			states = append(states, strings.EqualFold(m[2], "ON"))
		}
	}
	if len(states) == 0 {
		return nil, false
	}
	return states, true
}

// parseWindowsDefaultRoute 从 `route print 0.0.0.0` 输出提取默认路由网关
// （Network=0.0.0.0 且 Netmask=0.0.0.0 的行，跳过 On-link 接口路由）。
func parseWindowsDefaultRoute(raw string) string {
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "0.0.0.0" && fields[1] == "0.0.0.0" && fields[2] != "On-link" {
			return fields[2]
		}
	}
	return ""
}
