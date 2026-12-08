//go:build darwin

package agent

// macOS platform registration for service_* actions. systemd is Linux-only;
// until the launchd-backed backend lands (task T-SVC), darwin registers
// explicit "当前平台暂不支持" stubs (shared stubs live in the untagged
// command_unsupported.go). This file registers service_* only — kernel-log
// (dmesg_*) registration lives in command_kernellog_darwin.go, keeping the
// two categories file-disjoint with no init() ordering hazard. When the real
// service backend arrives, replace these registrations here or add handlers in
// a new command_service_darwin*.go file — no other file needs to change.
func init() {
	registerCommand("services_snapshot", handleServicesSnapshotUnsupported)
	registerCommand("service_control", handleServiceControlUnsupported)
	registerCommand("service_logs", handleServiceLogsUnsupported)
	registerCommand("service_unit_read", handleServiceUnitReadUnsupported)
	registerCommand("service_unit_save", handleServiceUnitSaveUnsupported)
	registerCommand("service_unit_verify", handleServiceUnitVerifyUnsupported)
}

// Compile-time signature assertion: future darwin service handlers must
// match CommandHandler.
var _ CommandHandler = handleServicesSnapshotUnsupported
