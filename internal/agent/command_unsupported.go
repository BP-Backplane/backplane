// Shared "platform not supported" stub handlers for service_* and dmesg_*
// actions on platforms whose backends have not landed yet. The function
// definitions are intentionally untagged (compiled on every GOOS) so each
// platform file can reference them; registration happens exactly once per
// platform via each platform's own init (command_service_linux.go +
// command_kernellog_linux.go on Linux; command_service_darwin.go on darwin;
// command_service_windows.go on windows). There is deliberately no catch-all
// registration: an unlisted GOOS fails to build with "undefined:
// handleXxxUnsupported", a clear signal to add an explicit platform
// registration instead of relying on init/filename-order semantics.

package agent

import (
	"context"
	"fmt"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// svcUnsupported builds the standard "platform not supported" error response
// for service actions on platforms without a systemd service backend.
func svcUnsupported(action string) protocol.CommandResponse {
	return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("当前平台暂不支持（%s on %s）", action, runtimeGOOS())}
}

// kernelLogUnsupported builds the standard "platform not supported" error
// response for kernel-log actions on platforms without a dmesg backend.
func kernelLogUnsupported(action string) protocol.CommandResponse {
	return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("当前平台暂不支持（%s on %s）", action, runtimeGOOS())}
}

// Compile-time signature assertions for the shared unsupported stubs.
var (
	_ CommandHandler = handleServicesSnapshotUnsupported
	_ CommandHandler = handleServiceControlUnsupported
	_ CommandHandler = handleServiceLogsUnsupported
	_ CommandHandler = handleServiceUnitReadUnsupported
	_ CommandHandler = handleServiceUnitSaveUnsupported
	_ CommandHandler = handleServiceUnitVerifyUnsupported
	_ CommandHandler = handleDmesgLogsUnsupported
	_ CommandHandler = handleDmesgErrorsUnsupported
)

func handleServicesSnapshotUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return svcUnsupported("services_snapshot")
}

func handleServiceControlUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return svcUnsupported("service_control")
}

func handleServiceLogsUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return svcUnsupported("service_logs")
}

func handleServiceUnitReadUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return svcUnsupported("service_unit_read")
}

func handleServiceUnitSaveUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return svcUnsupported("service_unit_save")
}

func handleServiceUnitVerifyUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return svcUnsupported("service_unit_verify")
}

func handleDmesgLogsUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return kernelLogUnsupported("dmesg_logs")
}

func handleDmesgErrorsUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return kernelLogUnsupported("dmesg_errors")
}
