//go:build windows

package agent

// Windows firewall status collection — STRICTLY read-only: fixed literal argv
// arrays only (`netsh advfirewall show allprofiles state` / `netstat -ano` /
// `route print`), no write verbs anywhere in this file.

import (
	"os/exec"
	"strconv"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// 截断上限常量见 firewall_parse.go（同包共享）。
const firewallWindowsToolTimeout = 5 * time.Second

func init() {
	registerFirewallStatusCollector("windows", collectFirewallStatusWindows)
}

// collectFirewallStatusWindows 采集 Windows Defender Firewall 各 profile 状态。
func collectFirewallStatusWindows() (engines []protocol.FirewallEngine, listen []protocol.PortBinding, route string) {
	engines = []protocol.FirewallEngine{collectWindowsFirewallStatus()}
	listen = collectWindowsListenPorts()
	// `route print 0.0.0.0` 提取网关（0.0.0.0 行）。
	route = parseWindowsDefaultRoute(runFirewallFixed(firewallWindowsToolTimeout, "route", "print", "0.0.0.0"))
	return
}

// collectWindowsFirewallStatus 解析 `netsh advfirewall show allprofiles state`。
// Enabled 裁决：全部 profile 均 ON → true；全部 OFF 或解析失败 → false；
// 部分 ON 部分 OFF → true（有任何防护即视为开启，Note 说明）。
func collectWindowsFirewallStatus() protocol.FirewallEngine {
	e := protocol.FirewallEngine{Name: "windefender"}
	if _, err := exec.LookPath("netsh"); err != nil {
		e.Note = "未安装"
		return e
	}
	e.Available = true
	out, err := runFirewallOutput(firewallWindowsToolTimeout, "netsh", "advfirewall", "show", "allprofiles", "state")
	e.StateText = firewallTruncate(out, firewallStateMaxBytes)
	states, ok := parseNetshAllProfilesStateText(out)
	if !ok {
		e.Note = "无法从 netsh 输出判定各 profile 状态"
		if err != nil && out == "" {
			e.Note += ": " + err.Error()
		}
		return e
	}
	enabled := true
	partial := false
	for _, on := range states {
		if !on {
			enabled = false
			partial = true
		}
	}
	e.Enabled = &enabled
	if partial {
		e.Note = "部分 profile 开启、部分关闭（Enabled=true 表示存在生效防护）"
	} else if enabled {
		e.Note = "全部 profile 均开启"
	} else {
		e.Note = "全部 profile 均关闭"
	}
	return e
}

// collectWindowsListenPorts 复用包内既有 ParseNetstatAnoOutput（service_windows_parse.go）。
func collectWindowsListenPorts() []protocol.PortBinding {
	tcp := ParseNetstatAnoOutput(runFirewallFixed(firewallWindowsToolTimeout, "netstat", "-ano", "-p", "tcp"), "tcp")
	udp := ParseNetstatAnoOutput(runFirewallFixed(firewallWindowsToolTimeout, "netstat", "-ano", "-p", "udp"), "udp")
	var out []protocol.PortBinding
	out = append(out, tcp...)
	out = append(out, udp...)
	// 去重 + 排序（新切片，避免 append 覆写 tcp/udp 底层数组）。
	seen := make(map[string]struct{}, len(out))
	deduped := make([]protocol.PortBinding, 0, len(out))
	for _, b := range out {
		key := b.Proto + "|" + b.Address + "|" + strconv.Itoa(b.Port) + "|" + strconv.Itoa(b.PID)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, b)
	}
	return deduped
}
