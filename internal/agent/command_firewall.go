package agent

// Shared dispatcher for the net_firewall_status master command. Registration
// lives here (untagged) so it happens exactly once per GOOS; the platform
// collectors live in firewall_{linux,darwin,windows,other}.go and register
// themselves in their own init() (mirroring the command_service_* pattern).

import (
	"context"
	"runtime"
	"sync"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// firewallStatusCollector 单个平台的采集入口签名。
type firewallStatusCollector func() (engines []protocol.FirewallEngine, listen []protocol.PortBinding, route string)

// firewallStatusCollectors 平台分发注册表。不能用 `switch runtime.GOOS` 死
// 分支裁剪：实测本仓库 Go 1.24 工具链不对 runtime.GOOS 常量 switch 做
// deadbranch 裁剪，非当前平台 case 仍要求函数存在，交叉编译必挂；也不可用
// 包级变量初始化器引用平台符号（同样在所有 GOOS 参与编译）。运行期查表 +
// 各平台文件自身 init 注册，天然只引用当前构建存在的符号。
var firewallStatusCollectors = struct {
	sync.RWMutex
	m map[string]firewallStatusCollector
}{m: map[string]firewallStatusCollector{}}

// registerFirewallStatusCollector 平台文件在自身 init() 中注册采集入口；
// 重复注册幂等。
func registerFirewallStatusCollector(goos string, fn firewallStatusCollector) {
	if fn == nil {
		return
	}
	firewallStatusCollectors.Lock()
	defer firewallStatusCollectors.Unlock()
	firewallStatusCollectors.m[goos] = fn
}

// lookupFirewallStatusCollector 运行期按 GOOS 查采集入口。
func lookupFirewallStatusCollector() (firewallStatusCollector, bool) {
	firewallStatusCollectors.RLock()
	defer firewallStatusCollectors.RUnlock()
	fn, ok := firewallStatusCollectors.m[runtime.GOOS]
	return fn, ok
}

func init() {
	registerCommand(protocol.ActionNetFirewallStatus, handleNetFirewallStatus)
	registerTimeout(protocol.ActionNetFirewallStatus, 20*time.Second)
}

// handleNetFirewallStatus 采集防火墙状态快照。params 为空即可；本 handler
// 不读取任何用户参数，也不存在任何写操作路径。
func handleNetFirewallStatus(_ context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	engines, listen, route := collectFirewallStatusSnapshot()
	if engines == nil {
		engines = []protocol.FirewallEngine{}
	}
	if listen == nil {
		listen = []protocol.PortBinding{}
	}
	status := protocol.NetFirewallStatus{
		OS:              runtime.GOOS,
		Engines:         engines,
		ListenPorts:     listen,
		DefaultRoute:    route,
		CollectedAtUnix: time.Now().UTC().Unix(),
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: "采集防火墙状态快照",
		Data:   map[string]any{"firewall_status": status},
	}
}

// collectFirewallStatusSnapshot 查表调用平台采集实现；未注册平台降级返回
// 空引擎列表与降级说明（listen 保持空切片语义）。
func collectFirewallStatusSnapshot() (engines []protocol.FirewallEngine, listen []protocol.PortBinding, route string) {
	collector, ok := lookupFirewallStatusCollector()
	if !ok {
		return []protocol.FirewallEngine{{
			Name: "unsupported",
			Note: "当前平台未提供防火墙只读采集实现，引擎与监听端口留空",
		}}, []protocol.PortBinding{}, ""
	}
	return collector()
}
