package agent

// 表驱动纯函数解析单测（离线，无 exec 依赖）。

import (
	"strings"
	"testing"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func TestParseUFWStatusText(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		wantOK bool
		wantOn bool
	}{
		{"active", "Status: active\nLogging: on (low)\nDefault: deny (incoming), allow (outgoing)\n", true, true},
		{"inactive", "Status: inactive\n", true, false},
		{"权限错误", "ERROR: You need to run this command with root privileges.\n", false, false},
		{"空输出", "", false, false},
		{"未知状态", "Status: weird\n", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseUFWStatusText(tc.input)
			if ok != tc.wantOK || (ok && got != tc.wantOn) {
				t.Fatalf("parseUFWStatusText(%q) = (%v, %v)，期望 (%v, %v)", tc.input, got, ok, tc.wantOn, tc.wantOK)
			}
		})
	}
}

func TestParseFirewalldStateText(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		wantOK bool
		wantOn bool
	}{
		{"running", "running\n", true, true},
		{"not-running", "not-running\n", true, false},
		{"not-running 文案", "Error:  firewall is not running\n", false, false},
		{"空输出", "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseFirewalldStateText(tc.input)
			if ok != tc.wantOK || (ok && got != tc.wantOn) {
				t.Fatalf("parseFirewalldStateText(%q) = (%v, %v)，期望 (%v, %v)", tc.input, got, ok, tc.wantOn, tc.wantOK)
			}
		})
	}
}

func TestParseDarwinGlobalStateText(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		wantOK bool
		wantOn bool
	}{
		{"enabled", "Firewall is enabled. (State = 1)\n", true, true},
		{"disabled", "Firewall is disabled. (State = 0)\n", true, false},
		{"中文 enabled", "防火墙已启用。(State = 1)\n", true, true},
		{"无法判定", "command not found\n", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseDarwinGlobalStateText(tc.input)
			if ok != tc.wantOK || (ok && got != tc.wantOn) {
				t.Fatalf("parseDarwinGlobalStateText(%q) = (%v, %v)，期望 (%v, %v)", tc.input, got, ok, tc.wantOn, tc.wantOK)
			}
		})
	}
}

func TestParsePfInfoText(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		wantOK bool
		wantOn bool
	}{
		{"enabled", "Status: Enabled\nRules: 3\n", true, true},
		{"disabled", "Status: Disabled\nRules: 0\n", true, false},
		{"权限不足", "pfctl: pf not enabled\n", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parsePfInfoText(tc.input)
			if ok != tc.wantOK || (ok && got != tc.wantOn) {
				t.Fatalf("parsePfInfoText(%q) = (%v, %v)，期望 (%v, %v)", tc.input, got, ok, tc.wantOn, tc.wantOK)
			}
		})
	}
}

func TestParseNetshAllProfilesStateText(t *testing.T) {
	netshAllOn := `State: ALL PROFILES
Setting: WINDEFENDERFW_STATE
----------------------------------------------------------------------
Domain Profile State             : ON
Private Profile State             : ON
Public Profile State             : ON
----------------------------------------------------------------------
`
	netshMixed := `State: ALL PROFILES
Setting: WINDEFENDERFW_STATE
----------------------------------------------------------------------
Domain Profile State             : ON
Private Profile State             : OFF
Public Profile State             : ON
----------------------------------------------------------------------
`
	got, ok := parseNetshAllProfilesStateText(netshAllOn)
	if !ok || len(got) != 3 {
		t.Fatalf("全 ON 解析失败: (%v, %d)", ok, len(got))
	}
	for _, on := range got {
		if !on {
			t.Fatal("全 ON 样本不应有 false")
		}
	}
	got, ok = parseNetshAllProfilesStateText(netshMixed)
	if !ok || len(got) != 3 {
		t.Fatalf("混合解析失败: (%v, %d)", ok, len(got))
	}
	// 顺序无关，只校验存在一真一假（[ON,OFF,ON] 与 [OFF,ON,ON] 均合法）。
	var hasTrue, hasFalse bool
	for _, st := range got {
		if st {
			hasTrue = true
		} else {
			hasFalse = true
		}
	}
	if !hasTrue || !hasFalse {
		t.Fatalf("混合样本期望一真一假，得到 %v", got)
	}
	if _, ok := parseNetshAllProfilesStateText("拒绝访问。"); ok {
		t.Fatal("权限错误输出不应解析成功")
	}
	// 截断输出：只剩部分 profile 行也应解析出已出现的部分（调用方据 err!=nil 保持 Enabled=nil）。
	truncated := "State: ALL PROFILES\nDomain Profile State             : ON\n"
	if got, ok := parseNetshAllProfilesStateText(truncated); !ok || len(got) != 1 || !got[0] {
		t.Fatalf("截断输出期望解析出 1 条 ON，得到 (%v, %v)", ok, got)
	}
	// 混合且截断：[ON,OFF] 部分缺失第三 profile。
	mixedTrunc := "State: ALL PROFILES\nDomain Profile State             : ON\nPrivate Profile State             : OFF\n"
	if got, ok := parseNetshAllProfilesStateText(mixedTrunc); !ok || len(got) != 2 || got[0] != true || got[1] != false {
		t.Fatalf("混合截断输出期望 [true,false]，得到 (%v, %v)", ok, got)
	}
}

func TestParseDarwinLsofListenText(t *testing.T) {
	lsofOut := `COMMAND   PID USER   FD   TYPE             DEVICE SIZE/OFF NODE NAME
rapportd  501   wentao   10u  IPv4 0x9c8f1c2e3d4e      0t0  TCP 192.168.1.10:53481 (LISTEN)
rapportd  501   wentao   12u  IPv6 0x9c8f1c2e3d4f      0t0  TCP [fd00::1]:53482 (LISTEN)
ssh     1234      0    5u  IPv4 0x9c8f1c2e3d50      0t0  TCP *:22 (LISTEN)
garbage line without columns
`
	got := parseDarwinLsofListenText(lsofOut)
	if len(got) != 3 {
		t.Fatalf("期望 3 条监听，得到 %d: %+v", len(got), got)
	}
	byPort := map[int]protocol.PortBinding{}
	for _, b := range got {
		if b.Proto != "tcp" || b.Port <= 0 {
			t.Fatalf("期望 tcp 合法端口: %+v", b)
		}
		byPort[b.Port] = b
	}
	for _, port := range []int{22, 53481, 53482} {
		b, ok := byPort[port]
		if !ok {
			t.Fatalf("缺少端口 %d: %+v", port, got)
		}
		if b.Process == "" {
			t.Fatalf("端口 %d 应解析出进程名: %+v", port, b)
		}
	}
}

func TestParseDarwinDefaultRouteText(t *testing.T) {
	routeOut := `   route to: default
destination: default
       mask: default
    gateway: 192.168.1.1
  interface: en0
`
	if got := parseDarwinDefaultRoute(routeOut); got != "192.168.1.1" {
		t.Fatalf("期望 192.168.1.1，得到 %q", got)
	}
	if got := parseDarwinDefaultRoute("route: sending source routing failed (Code 2)"); got != "" {
		t.Fatalf("失败输出应返回空，得到 %q", got)
	}
}

func TestParseWindowsDefaultRouteText(t *testing.T) {
	routeOut := `===========================================================================
Interface List
 12...aa bb cc dd ee ff ...Realtek PCIe GbE Family Controller
===========================================================================
Route table (IPv4)

Network Destination        Netmask          Gateway       Interface  Metric
          0.0.0.0          0.0.0.0     192.168.31.1   192.168.31.100     25
        127.0.0.0        255.0.0.0         On-link       127.0.0.1    331
===========================================================================
`
	if got := parseWindowsDefaultRoute(routeOut); got != "192.168.31.1" {
		t.Fatalf("期望 192.168.31.1，得到 %q", got)
	}
}

func TestFirewallTruncate(t *testing.T) {
	long := strings.Repeat("x", 500)
	if got := firewallTruncate(long, 2048); got != long {
		t.Fatal("未超限不应截断")
	}
	got := firewallTruncate(strings.Repeat("x", 3000), 100)
	if !strings.HasSuffix(got, "...(truncated)") || len(got) != 100+len("...(truncated)") {
		t.Fatalf("超限截断格式不符: len=%d suffix=%q", len(got), got[len(got)-20:])
	}
}
