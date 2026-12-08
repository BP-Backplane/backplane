//go:build !linux

package agent

import (
	"context"
	"fmt"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand("dmesg_logs", handleDmesgLogsUnsupported)
	registerCommand("dmesg_errors", handleDmesgErrorsUnsupported)
}

func handleDmesgLogsUnsupported(_ context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("当前平台暂不支持 (dmesg_logs on %s)", runtimeGOOS())}
}

func handleDmesgErrorsUnsupported(_ context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("当前平台暂不支持 (dmesg_errors on %s)", runtimeGOOS())}
}
