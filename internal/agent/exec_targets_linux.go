//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/internal/topology"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

var (
	lxcConfIPRe = regexp.MustCompile(`ip=([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+)`)
	lxcConfOSRe = regexp.MustCompile(`(?m)^ostype:\s*(\S+)`)
)

func collectContainerExecTargets(ctx context.Context) []protocol.ExecTarget {
	var out []protocol.ExecTarget

	// 1. PVE LXC containers (`pct list`)
	if _, err := exec.LookPath("pct"); err == nil {
		if raw, err := execCmdTimeout(ctx, 4*time.Second, "pct", "list"); err == nil {
			for _, g := range topology.ParsePCTList(raw) {
				t := protocol.ExecTarget{
					Type:   protocol.TargetLXC,
					ID:     g.VMID,
					Name:   g.Name,
					Engine: "pve-lxc",
					Status: g.Status,
				}
				confPath := filepath.Join("/etc/pve/local/lxc", g.VMID+".conf")
				if confRaw, rErr := os.ReadFile(confPath); rErr == nil {
					if m := lxcConfOSRe.FindSubmatch(confRaw); len(m) == 2 {
						t.OS = string(m[1])
					}
					if m := lxcConfIPRe.FindSubmatch(confRaw); len(m) == 2 {
						t.IP = string(m[1])
					}
				}
				if strings.EqualFold(g.Status, "running") {
					t.PID = lookupLXCPIDLinux(ctx, g.VMID)
				}
				out = append(out, t)
			}
		}
	} else if _, err := exec.LookPath("lxc-ls"); err == nil {
		// 2. Native LXC (`lxc-ls -f`)
		if raw, err := execCmdTimeout(ctx, 4*time.Second, "lxc-ls", "-f"); err == nil {
			out = append(out, ParseLXCLSOutput(raw)...)
		}
	}

	// 3. Docker / Podman containers
	out = append(out, collectDockerPodmanTargets(ctx)...)
	return out
}

// ParseLXCLSOutput parses `lxc-ls -f` output into ExecTarget entries.
func ParseLXCLSOutput(output string) []protocol.ExecTarget {
	var out []protocol.ExecTarget
	for i, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || (i == 0 && strings.HasPrefix(strings.ToUpper(line), "NAME")) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		state := strings.ToLower(fields[1])
		var ip string
		for _, f := range fields[2:] {
			f = strings.TrimRight(f, ",")
			if strings.Count(f, ".") == 3 && f != "-" {
				ip = f
				break
			}
		}
		out = append(out, protocol.ExecTarget{
			Type:   protocol.TargetLXC,
			ID:     name,
			Name:   name,
			Engine: "lxc",
			Status: state,
			IP:     ip,
		})
	}
	return out
}

func collectDockerPodmanTargets(ctx context.Context) []protocol.ExecTarget {
	var out []protocol.ExecTarget
	seen := make(map[string]bool)
	for _, tool := range []string{"docker", "podman"} {
		if _, err := exec.LookPath(tool); err != nil {
			continue
		}
		raw, err := execCmdTimeout(ctx, 4*time.Second, tool, "ps", "-a", "--format", "{{json .}}")
		if err != nil {
			continue
		}
		var names []string
		for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var doc struct {
				ID     string `json:"ID"`
				Names  any    `json:"Names"`
				Image  string `json:"Image"`
				State  string `json:"State"`
				Status string `json:"Status"`
			}
			if json.Unmarshal([]byte(line), &doc) != nil {
				continue
			}
			name := doc.ID
			switch v := doc.Names.(type) {
			case string:
				if strings.TrimSpace(v) != "" {
					name = strings.TrimSpace(v)
				}
			case []any:
				if len(v) > 0 {
					if s, ok := v[0].(string); ok && strings.TrimSpace(s) != "" {
						name = strings.TrimSpace(s)
					}
				}
			}
			key := tool + ":" + doc.ID
			if seen[key] {
				continue
			}
			seen[key] = true
			state := strings.ToLower(strings.TrimSpace(doc.State))
			if state == "" {
				if strings.HasPrefix(strings.ToLower(doc.Status), "up") {
					state = "running"
				} else {
					state = "exited"
				}
			}
			names = append(names, doc.ID)
			out = append(out, protocol.ExecTarget{
				Type:   protocol.TargetDocker,
				ID:     name,
				Name:   name,
				Engine: tool,
				Status: state,
				Image:  doc.Image,
			})
		}
		// Batch inspect running container PIDs in a single CLI call for instant /proc/<pid>/root access.
		if len(names) > 0 {
			args := append([]string{"inspect", "-f", "{{.Name}}\t{{.State.Pid}}\t{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}"}, names...)
			if insp, iErr := execCmdTimeout(ctx, 4*time.Second, tool, args...); iErr == nil {
				pidByName := make(map[string]int)
				ipByName := make(map[string]string)
				for _, ln := range strings.Split(strings.TrimSpace(insp), "\n") {
					parts := strings.Split(ln, "\t")
					if len(parts) < 2 {
						continue
					}
					cName := strings.TrimPrefix(strings.TrimSpace(parts[0]), "/")
					pid, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
					pidByName[cName] = pid
					if len(parts) >= 3 {
						if ips := strings.Fields(parts[2]); len(ips) > 0 {
							ipByName[cName] = ips[0]
						}
					}
				}
				for i := range out {
					if out[i].Engine != tool {
						continue
					}
					if p := pidByName[out[i].Name]; p > 0 {
						out[i].PID = p
					}
					if ip := ipByName[out[i].Name]; ip != "" {
						out[i].IP = ip
					}
				}
			}
		}
	}
	return out
}

func execCmdTimeout(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := exec.CommandContext(cctx, name, args...).Output()
	return string(out), err
}
