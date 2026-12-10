package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func (c *Client) handleTerminalStream(ctx interface{ Done() <-chan struct{} }, stream io.ReadWriteCloser, initial *protocol.Frame) {
	var req protocol.TerminalOpenRequest
	if err := json.Unmarshal(initial.Payload, &req); err != nil {
		_ = protocol.WriteTerminalPacket(stream, protocol.TermMsgError, []byte("无效的终端请求: "+err.Error()))
		return
	}
	if req.TargetType == "" {
		req.TargetType = protocol.TargetHost
	}
	if req.Cols <= 0 {
		req.Cols = 80
	}
	if req.Rows <= 0 {
		req.Rows = 24
	}
	if err := validateTargetID(req.TargetType, req.TargetID); err != nil {
		_ = protocol.WriteTerminalPacket(stream, protocol.TermMsgError, []byte(err.Error()))
		return
	}
	runPlatformTerminal(ctx, stream, req)
}

func validateTargetID(t protocol.ExecTargetType, id string) error {
	if t == protocol.TargetHost {
		return nil
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return fmt.Errorf("未指定容器目标 ID")
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("非法容器目标 ID: %q", id)
	}
	return nil
}

func detectUnixShell(preferred string) string {
	candidates := []string{}
	if strings.TrimSpace(preferred) != "" {
		candidates = append(candidates, strings.TrimSpace(preferred))
	}
	if env := strings.TrimSpace(os.Getenv("SHELL")); env != "" {
		candidates = append(candidates, env)
	}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates, "/bin/zsh", "/opt/homebrew/bin/zsh", "/bin/bash", "/bin/sh")
	} else {
		candidates = append(candidates, "/bin/bash", "/usr/bin/bash", "/bin/zsh", "/bin/sh")
	}
	for _, c := range candidates {
		if c == "" || strings.HasPrefix(c, "-") {
			continue
		}
		if _, err := os.Stat(c); err == nil {
			return c
		}
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return "/bin/sh"
}

func findContainerCLIForTarget(targetID string) string {
	for _, tool := range []string{"docker", "podman"} {
		if _, err := exec.LookPath(tool); err == nil {
			if exec.Command(tool, "inspect", targetID).Run() == nil {
				return tool
			}
		}
	}
	if _, err := exec.LookPath("docker"); err == nil {
		return "docker"
	}
	return "podman"
}
