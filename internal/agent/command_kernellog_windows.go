//go:build windows

package agent

// Windows kernel-log (T-KLOG) registration: dmesg is Linux-only, so windows
// registers explicit "当前平台暂不支持" stubs (shared stubs live in the
// untagged command_unsupported.go). When windows gains native kernel/event-log
// support, replace these registrations with real handlers — this file is the
// only windows kernel-log entry point, so no init() ordering hazard exists
// with command_service_windows.go (which registers service_* only).
func init() {
	registerCommand("dmesg_logs", handleDmesgLogsUnsupported)
	registerCommand("dmesg_errors", handleDmesgErrorsUnsupported)
}

// Compile-time signature assertion: future windows kernel-log handlers must
// match CommandHandler.
var _ CommandHandler = handleDmesgLogsUnsupported
var _ CommandHandler = handleDmesgErrorsUnsupported
