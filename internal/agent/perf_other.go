//go:build !linux

// Non-Linux deep-perf stub (P2 task 2). The perf_deep_snapshot contract is
// procfs-based (/proc/stat, /proc/pressure, /proc/diskstats, ...), so on
// macOS/Windows we answer with PlatformSupported=false and a clear reason —
// metric fields stay nil and we never fabricate values.

package agent

import (
	"context"
	"fmt"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// Compile-time signature assertion.
var _ CommandHandler = handlePerfDeepSnapshot

func handlePerfDeepSnapshot(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	reason := fmt.Sprintf("性能深度采集依赖 Linux /proc 指标源（stat/pressure/diskstats/net-snmp），当前平台 %s 不支持", runtimeGOOS())
	snap := protocol.PerfSnapshot{
		PlatformSupported: false,
		UnavailableReason: reason,
		CollectedAtUnix:   time.Now().Unix(),
		PerCoreCPU:        []protocol.CoreCPUStat{},
		Disks:             []protocol.DiskPerfStat{},
		DStateProcesses:   []protocol.ProcessPerfItem{},
		TopCPUProcesses:   []protocol.ProcessPerfItem{},
		TopIOProcesses:    []protocol.ProcessPerfItem{},
	}
	return protocol.CommandResponse{
		OK:     false,
		Error:  reason,
		Output: reason,
		Data:   map[string]any{"snapshot": snap},
	}
}
