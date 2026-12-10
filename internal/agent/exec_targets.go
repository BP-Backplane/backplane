package agent

import (
	"context"
	"fmt"
	"os"
	"runtime"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand("exec_targets_list", handleExecTargetsList)
}

func handleExecTargetsList(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targets := CollectExecTargets(ctx)
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("发现 %d 个可执行目标", len(targets)),
		Data: map[string]any{
			"targets": targets,
		},
	}
}

// CollectExecTargets returns the host target followed by any local LXC or Docker/Podman containers.
func CollectExecTargets(ctx context.Context) []protocol.ExecTarget {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "host"
	}
	out := []protocol.ExecTarget{
		{
			Type:    protocol.TargetHost,
			ID:      "host",
			Name:    hostname,
			Engine:  "host",
			Status:  "running",
			OS:      runtime.GOOS,
			Default: true,
		},
	}
	out = append(out, collectContainerExecTargets(ctx)...)
	return out
}
