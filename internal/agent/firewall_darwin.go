//go:build darwin

package agent

// macOS firewall status collection — STRICTLY read-only: fixed literal argv
// arrays only (socketfilterfw --getglobalstate / pfctl -s info / lsof / route),
// no write verbs anywhere in this file.

import (
	"os/exec"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// 截断上限常量见 firewall_parse.go（同包共享）。
const firewallDarwinToolTimeout = 5 * time.Second

func init() {
	registerFirewallStatusCollector("darwin", collectFirewallStatusDarwin)
}

// collectFirewallStatusDarwin 采集 Application Firewall / pf 状态。
func collectFirewallStatusDarwin() (engines []protocol.FirewallEngine, listen []protocol.PortBinding, route string) {
	engines = []protocol.FirewallEngine{
		collectSocketFilterStatus(),
		collectPFStatus(),
	}
	listen = collectDarwinListenPorts()
	// `route -n get default` 提取 gateway 行。
	route = parseDarwinDefaultRoute(runFirewallFixed(firewallDarwinToolTimeout, "route", "-n", "get", "default"))
	return
}

// collectSocketFilterStatus 解析 `/usr/libexec/ApplicationFirewall/socketfilterfw --getglobalstate`。
func collectSocketFilterStatus() protocol.FirewallEngine {
	e := protocol.FirewallEngine{Name: "socketfilterfw"}
	bin := "/usr/libexec/ApplicationFirewall/socketfilterfw"
	if _, err := exec.LookPath(bin); err != nil {
		e.Note = "未安装"
		return e
	}
	e.Available = true
	out, err := runFirewallOutput(firewallDarwinToolTimeout, bin, "--getglobalstate")
	e.StateText = firewallTruncate(out, firewallStateMaxBytes)
	if enabled, ok := parseDarwinGlobalStateText(out); ok {
		e.Enabled = &enabled
	} else if err != nil {
		e.Note = "Application Firewall 状态读取失败: " + err.Error()
	} else {
		e.Note = "无法从 socketfilterfw 输出判定启用状态"
	}
	return e
}

// collectPFStatus 解析 `pfctl -s info`。
func collectPFStatus() protocol.FirewallEngine {
	e := protocol.FirewallEngine{Name: "pf"}
	if _, err := exec.LookPath("pfctl"); err != nil {
		e.Note = "未安装"
		return e
	}
	e.Available = true
	out, err := runFirewallOutput(firewallDarwinToolTimeout, "pfctl", "-s", "info")
	e.StateText = firewallTruncate(out, firewallStateMaxBytes)
	if enabled, ok := parsePfInfoText(out); ok {
		e.Enabled = &enabled
	} else if err != nil {
		e.Note = "pf 状态读取失败(可能权限不足): " + err.Error()
	} else {
		e.Note = "无法从 pfctl 输出判定启用状态"
	}
	return e
}

// collectDarwinListenPorts 解析 `lsof -iTCP -sTCP:LISTEN -n -P` 只读摘要。
func collectDarwinListenPorts() []protocol.PortBinding {
	out := runFirewallFixed(firewallDarwinToolTimeout, "lsof", "-iTCP", "-sTCP:LISTEN", "-n", "-P")
	return parseDarwinLsofListenText(out)
}
