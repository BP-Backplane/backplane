// Shared "platform not supported" stub handlers for the service_unit_* actions
// on platforms without a systemd unit backend. The definitions are intentionally
// untagged (compiled on every GOOS) so each platform file can reference them;
// registration happens exactly once per platform via each platform's own init
// (command_service_darwin.go on darwin). There is deliberately no catch-all
// registration: an unlisted GOOS fails to build with "undefined:
// handleServiceUnitXxxUnsupported", a clear signal to add an explicit platform
// registration instead of relying on init/filename-order semantics.

package agent

import (
	"context"
	"fmt"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// svcUnsupported builds the standard "platform not supported" error response
// for service actions on platforms without a systemd service backend.
func svcUnsupported(action string) protocol.CommandResponse {
	return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("当前平台暂不支持（%s on %s）", action, runtimeGOOS())}
}

// Compile-time signature assertions for the shared unsupported stubs.
var (
	_ CommandHandler = handleServiceUnitReadUnsupported
	_ CommandHandler = handleServiceUnitSaveUnsupported
	_ CommandHandler = handleServiceUnitVerifyUnsupported
)

func handleServiceUnitReadUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return svcUnsupported("service_unit_read")
}

func handleServiceUnitSaveUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return svcUnsupported("service_unit_save")
}

func handleServiceUnitVerifyUnsupported(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return svcUnsupported("service_unit_verify")
}
