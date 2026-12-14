package agent

// Master command registration for the perf_deep_snapshot action (P2 task 2).
// Registration lives here (untagged) so it happens exactly once per GOOS; the
// handler itself is platform-specific:
//   - perf_linux.go  — real /proc-based collection, PlatformSupported=true
//   - perf_darwin.go — real macOS top/vm_stat/ioreg/netstat/ps collection, PlatformSupported=true
//   - perf_other.go  — explicit unsupported answer, PlatformSupported=false
//
// The 20s timeout covers the first-call priming sample (200ms) plus the
// /proc process enumeration on busy hosts; it is registered from this init so
// the contract (action name + timeout) stays in one place.

import (
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// perfInitInterval is the short sampling gap used on the first deep-snapshot
// call so rates are real from the very first response instead of all-zero deltas.
const perfInitInterval = 200 * time.Millisecond

func init() {
	registerCommand(protocol.ActionPerfDeepSnapshot, handlePerfDeepSnapshot)
	registerTimeout(protocol.ActionPerfDeepSnapshot, 20*time.Second)
}

// Compile-time signature assertions for the platform handlers.
var (
	_ CommandHandler = handlePerfDeepSnapshot
)
