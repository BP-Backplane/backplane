//go:build windows

package agent

// Windows platform registration for service_* and kernel-log actions.
// systemd/dmesg are Linux-only; until the platform backends land (tasks T-SVC
// and T-KLOG), windows registers explicit "当前平台暂不支持" stubs (shared stubs
// live in command_unsupported.go). When a real backend arrives, replace the
// affected registerCommand lines here or add the handler in a new
// command_{service,kernellog}_windows*.go file — no other file needs to change.
func init() {
	registerCommand("services_snapshot", handleServicesSnapshotUnsupported)
	registerCommand("service_control", handleServiceControlUnsupported)
	registerCommand("service_logs", handleServiceLogsUnsupported)
	registerCommand("service_unit_read", handleServiceUnitReadUnsupported)
	registerCommand("service_unit_save", handleServiceUnitSaveUnsupported)
	registerCommand("service_unit_verify", handleServiceUnitVerifyUnsupported)

	registerCommand("dmesg_logs", handleDmesgLogsUnsupported)
	registerCommand("dmesg_errors", handleDmesgErrorsUnsupported)
}

// Compile-time signature assertion: future windows handlers must match
// CommandHandler.
var _ CommandHandler = handleDmesgLogsUnsupported
