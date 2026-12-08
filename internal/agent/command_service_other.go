//go:build !linux

// Non-Linux placeholder for the service-related master commands: they are
// systemd-only today and return an explicit "platform not supported" error.
// Later service-platform tasks (T-SVC) register real handlers for their GOOS
// via registerCommand(...) in new files; since *_darwin.go / *_windows.go sort
// after this file, their init() registration replaces these stubs.
package agent

import (
	"context"
	"fmt"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// svcUnsupported builds the standard "platform not supported" error response
// for service actions on non-Linux platforms.
func svcUnsupported(action string) protocol.CommandResponse {
	return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("当前平台暂不支持（%s on %s）", action, runtimeGOOS())}
}

func init() {
	registerCommand("services_snapshot", handleServicesSnapshotUnsupported)
	registerCommand("service_control", handleServiceControlUnsupported)
	registerCommand("service_logs", handleServiceLogsUnsupported)
	registerCommand("service_unit_read", handleServiceUnitReadUnsupported)
	registerCommand("service_unit_save", handleServiceUnitSaveUnsupported)
	registerCommand("service_unit_verify", handleServiceUnitVerifyUnsupported)
}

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
