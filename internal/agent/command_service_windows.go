//go:build windows

package agent

// Windows platform registration for service_* actions. systemd is Linux-only;
// until the service backend lands (task T-SVC), windows registers explicit
// "当前平台暂不支持" stubs (shared stubs live in the untagged
// command_unsupported.go). This file registers service_* only — kernel-log
// (dmesg_*) registration lives in command_kernellog_windows.go, keeping the
// two categories file-disjoint with no init() ordering hazard. When the real
// service backend arrives, replace these registrations here or add handlers in
// a new command_service_windows*.go file — no other file needs to change.
func init() {
	registerCommand("services_snapshot", handleServicesSnapshotUnsupported)
	registerCommand("service_control", handleServiceControlUnsupported)
	registerCommand("service_logs", handleServiceLogsUnsupported)
	registerCommand("service_unit_read", handleServiceUnitReadUnsupported)
	registerCommand("service_unit_save", handleServiceUnitSaveUnsupported)
	registerCommand("service_unit_verify", handleServiceUnitVerifyUnsupported)
}

// Compile-time signature assertion: future windows service handlers must
// match CommandHandler.
var _ CommandHandler = handleServicesSnapshotUnsupported
