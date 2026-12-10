package agent

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func TestNetFirewallStatusRegistration(t *testing.T) {
	if _, ok := lookupCommand(protocol.ActionNetFirewallStatus); !ok {
		t.Fatal("net_firewall_status handler 未注册")
	}
	if d := commandTimeoutFor(protocol.ActionNetFirewallStatus); d != 20*time.Second {
		t.Fatalf("net_firewall_status 超时期望 20s，实际 %v", d)
	}
}

func TestNetFirewallStatusHandlerOK(t *testing.T) {
	h, ok := lookupCommand(protocol.ActionNetFirewallStatus)
	if !ok {
		t.Fatal("net_firewall_status handler 未注册")
	}
	// 当前 GOOS 下 params 为空必须返回 OK:true 且 Data 含 firewall_status。
	resp := h(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionNetFirewallStatus,
	}, &CommandContext{})
	if !resp.OK {
		t.Fatalf("期望 OK:true，得到 %s", resp.Error)
	}
	m, ok := resp.Data["firewall_status"]
	if !ok {
		t.Fatalf("Data 缺少 firewall_status: %#v", resp.Data)
	}
	status, ok := m.(protocol.NetFirewallStatus)
	if !ok {
		t.Fatalf("firewall_status 类型断言失败: %T", m)
	}
	if status.OS != runtime.GOOS {
		t.Fatalf("OS 字段期望 %q，得到 %q", runtime.GOOS, status.OS)
	}
	if status.CollectedAtUnix <= 0 {
		t.Fatalf("CollectedAtUnix 应回填，得到 %d", status.CollectedAtUnix)
	}
	if status.Engines == nil {
		t.Fatal("Engines 不应为 nil")
	}
	if status.ListenPorts == nil {
		t.Fatal("ListenPorts 不应为 nil")
	}
}
