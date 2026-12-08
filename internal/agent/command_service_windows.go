//go:build windows

package agent

import "time"

// Windows platform registration for service_* actions (task T-SVC, SCM backend).
// This file registers service_* only — kernel-log (dmesg_*) registration lives
// in command_kernellog_windows.go, keeping the two categories file-disjoint with
// no init() ordering hazard.
func init() {
	registerCommand("services_snapshot", handleServicesSnapshotWindows)
	registerCommand("service_control", handleServiceControlWindows)
	registerCommand("service_logs", handleServiceLogsWindows)
	registerCommand("service_unit_read", handleServiceUnitReadWindows)
	registerCommand("service_unit_save", handleServiceUnitSaveWindows)
	registerCommand("service_unit_verify", handleServiceUnitVerifyWindows)
	registerTimeout("services_snapshot", 20*time.Second)
	registerTimeout("service_logs", 30*time.Second)
	registerTimeout("service_control", 20*time.Second)
}

// Compile-time signature assertions: the windows service handlers match CommandHandler.
var (
	_ CommandHandler = handleServicesSnapshotWindows
	_ CommandHandler = handleServiceControlWindows
	_ CommandHandler = handleServiceLogsWindows
	_ CommandHandler = handleServiceUnitReadWindows
	_ CommandHandler = handleServiceUnitSaveWindows
	_ CommandHandler = handleServiceUnitVerifyWindows
)
