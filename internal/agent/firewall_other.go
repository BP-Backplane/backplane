//go:build !linux && !darwin && !windows

package agent

// 不支持平台的降级实现：不执行任何命令，返回空引擎列表与降级说明。
// OS 字段由 handler 侧统一回填 runtime.GOOS。

import (
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func init() {
	registerFirewallStatusCollector("freebsd", collectFirewallStatusOther)
	registerFirewallStatusCollector("openbsd", collectFirewallStatusOther)
	registerFirewallStatusCollector("netbsd", collectFirewallStatusOther)
	registerFirewallStatusCollector("solaris", collectFirewallStatusOther)
	registerFirewallStatusCollector("plan9", collectFirewallStatusOther)
	registerFirewallStatusCollector("js", collectFirewallStatusOther)
	registerFirewallStatusCollector("wasip1", collectFirewallStatusOther)
	registerFirewallStatusCollector("aix", collectFirewallStatusOther)
}

// collectFirewallStatusOther 非 linux/darwin/windows 平台的只读降级快照。
func collectFirewallStatusOther() (engines []protocol.FirewallEngine, listen []protocol.PortBinding, route string) {
	return []protocol.FirewallEngine{{
		Name: "unsupported",
		Note: "当前平台未提供防火墙只读采集实现，引擎与监听端口留空",
	}}, []protocol.PortBinding{}, ""
}
