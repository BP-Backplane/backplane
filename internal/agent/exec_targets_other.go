//go:build !linux

package agent

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func collectContainerExecTargets(ctx context.Context) []protocol.ExecTarget {
	var out []protocol.ExecTarget
	for _, tool := range []string{"docker", "podman"} {
		if _, err := exec.LookPath(tool); err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		raw, err := exec.CommandContext(cctx, tool, "ps", "-a", "--format", "{{json .}}").Output()
		cancel()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var doc struct {
				ID    string `json:"ID"`
				Names string `json:"Names"`
				Image string `json:"Image"`
				State string `json:"State"`
			}
			if json.Unmarshal([]byte(line), &doc) != nil {
				continue
			}
			name := strings.TrimSpace(doc.Names)
			if name == "" {
				name = doc.ID
			}
			out = append(out, protocol.ExecTarget{
				Type:   protocol.TargetDocker,
				ID:     name,
				Name:   name,
				Engine: tool,
				Status: strings.ToLower(strings.TrimSpace(doc.State)),
				Image:  doc.Image,
			})
		}
	}
	return out
}
