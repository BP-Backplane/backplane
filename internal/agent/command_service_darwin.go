//go:build darwin

package agent

// macOS (launchd) registration for service_* actions. All handlers live in
// service_darwin.go; this file is the single darwin service_* registration
// entry point, file-disjoint from command_kernellog_darwin.go (kernel-log) so
// no init() ordering hazard exists. Unit-editing (service_unit_*) has no
// launchd equivalent and keeps the shared unsupported stubs from
// command_unsupported.go.
func init() {
	registerCommand("services_snapshot", handleServicesSnapshotDarwin)
	registerCommand("service_control", handleServiceControlDarwin)
	registerCommand("service_logs", handleServiceLogsDarwin)
	registerCommand("service_unit_read", handleServiceUnitReadUnsupported)
	registerCommand("service_unit_save", handleServiceUnitSaveUnsupported)
	registerCommand("service_unit_verify", handleServiceUnitVerifyUnsupported)
}

// Compile-time signature assertions: future darwin service handlers must
// match CommandHandler.
var (
	_ CommandHandler = handleServicesSnapshotDarwin
	_ CommandHandler = handleServiceControlDarwin
	_ CommandHandler = handleServiceLogsDarwin
)
