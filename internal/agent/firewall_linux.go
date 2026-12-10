//go:build linux

package agent

// Linux firewall status collection — STRICTLY read-only:
// every exec.CommandContext uses fixed literal argument arrays only; no user
// input ever reaches an argv slot, and no write verbs (flush/enable/disable/
// set/delete/reload/permanent) appear anywhere in this file.

import (
	"os/exec"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/internal/topology"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// firewallEngineTimeout bounds each engine probe so one hung tool can't eat
// the 20s action budget.
const firewallEngineTimeout = 5 * time.Second

func init() {
	registerFirewallStatusCollector("linux", collectFirewallStatusLinux)
}

// collectFirewallStatusLinux 探测 ufw / firewalld / nftables / iptables 引擎状态。
func collectFirewallStatusLinux() (engines []protocol.FirewallEngine, listen []protocol.PortBinding, route string) {
	engines = []protocol.FirewallEngine{
		collectUFWStatus(),
		collectFirewalldStatus(),
		collectNftablesStatus(),
		collectIptablesStatus(),
	}
	listen = collectFirewallListenPorts()
	// `ip route show default` 取第一行 trim；失败留空。
	route = runFirewallFixed(5*time.Second, "ip", "route", "show", "default")
	if idx := strings.IndexByte(route, '\n'); idx >= 0 {
		route = route[:idx]
	}
	route = strings.TrimSpace(route)
	return
}

// collectFirewallListenPorts 复用 internal/topology.CollectListeningPorts
// （ss -tulnp 解析，带进程信息）。
func collectFirewallListenPorts() []protocol.PortBinding {
	return topology.CollectListeningPorts()
}

// collectUFWStatus 解析 `ufw status verbose`。
func collectUFWStatus() protocol.FirewallEngine {
	e := protocol.FirewallEngine{Name: "ufw"}
	if _, err := exec.LookPath("ufw"); err != nil {
		e.Note = "未安装"
		return e
	}
	e.Available = true
	out, err := runFirewallOutput(firewallEngineTimeout, "ufw", "status", "verbose")
	e.StateText = firewallTruncate(out, firewallStateMaxBytes)
	switch {
	case err != nil && out == "":
		// 非 root 下 ufw 常报权限错误：无法判定，Enabled 保持 nil。
		e.Note = "ufw 状态读取失败(可能权限不足): " + err.Error()
	default:
		if s, ok := parseUFWStatusText(out); ok {
			e.Enabled = &s
		} else {
			e.Note = "ufw 状态读取失败(可能权限不足)"
			if err != nil {
				e.Note += ": " + err.Error()
			}
		}
	}
	return e
}

// collectFirewalldStatus 解析 `firewall-cmd --state` + `--list-all`。
func collectFirewalldStatus() protocol.FirewallEngine {
	e := protocol.FirewallEngine{Name: "firewalld"}
	if _, err := exec.LookPath("firewall-cmd"); err != nil {
		e.Note = "未安装"
		return e
	}
	e.Available = true
	state, err := runFirewallOutput(firewallEngineTimeout, "firewall-cmd", "--state")
	e.StateText = firewallTruncate(state, firewallStateMaxBytes)
	if enabled, ok := parseFirewalldStateText(state); ok {
		e.Enabled = &enabled
	} else if err != nil && state == "" {
		e.Note = "firewalld 状态读取失败: " + err.Error()
	} else {
		e.Note = "无法从 firewalld 输出判定运行状态"
	}
	if rules, rerr := runFirewallOutput(firewallEngineTimeout, "firewall-cmd", "--list-all"); rerr == nil {
		e.RulesText = firewallTruncate(rules, firewallRulesMaxBytes)
	}
	return e
}

// collectNftablesStatus 解析 `nft list ruleset`（有输出视为存在）。
func collectNftablesStatus() protocol.FirewallEngine {
	e := protocol.FirewallEngine{Name: "nftables"}
	if _, err := exec.LookPath("nft"); err != nil {
		e.Note = "未安装"
		return e
	}
	e.Available = true
	out, err := runFirewallOutput(firewallEngineTimeout, "nft", "list", "ruleset")
	e.RulesText = firewallTruncate(out, firewallRulesMaxBytes)
	if err != nil && out == "" {
		e.Note = "nft 规则读取失败(可能权限不足): " + err.Error()
	} else {
		// nftables 无“启用开关”概念，Enabled 无法判定 → nil。
		e.Note = "nftables 无启用开关，仅采集规则集"
	}
	return e
}

// collectIptablesStatus 解析 `iptables -S`。
func collectIptablesStatus() protocol.FirewallEngine {
	e := protocol.FirewallEngine{Name: "iptables"}
	if _, err := exec.LookPath("iptables"); err != nil {
		e.Note = "未安装"
		return e
	}
	e.Available = true
	out, err := runFirewallOutput(firewallEngineTimeout, "iptables", "-S")
	e.RulesText = firewallTruncate(out, firewallRulesMaxBytes)
	if err != nil && out == "" {
		e.Note = "iptables 规则读取失败(可能权限不足): " + err.Error()
	}
	return e
}
