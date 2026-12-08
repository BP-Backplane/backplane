//go:build darwin

package agent

// macOS kernel-log (T-KLOG) registration: dmesg is Linux-only, so darwin
// registers explicit "当前平台暂不支持" stubs (shared stubs live in the
// untagged command_unsupported.go). When darwin gains native kernel-log
// support, replace these registrations with real handlers — this file is the
// only darwin kernel-log entry point, so no init() ordering hazard exists
// with command_service_darwin.go (which registers service_* only).
func init() {
	registerCommand("dmesg_logs", handleDmesgLogsUnsupported)
	registerCommand("dmesg_errors", handleDmesgErrorsUnsupported)
}

// Compile-time signature assertion: future darwin kernel-log handlers must
// match CommandHandler.
var _ CommandHandler = handleDmesgLogsUnsupported
var _ CommandHandler = handleDmesgErrorsUnsupported
