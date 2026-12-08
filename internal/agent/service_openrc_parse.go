// OpenRC pure parsing/policy logic. Untagged (no platform APIs, no exec) so
// the parsers compile and unit-test on every GOOS — the same
// "解析器跨平台可测" principle as service_darwin_parse.go. Only the exec-backed
// callers (command_service_linux.go) carry //go:build linux.

package agent

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// openrcInitNamePattern validates OpenRC service names (script basenames under
// /etc/init.d): alphanumerics plus hyphen/underscore, no dots or slashes.
var openrcInitNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,159}$`)

// normalizeOpenrcServiceName validates an OpenRC init script name.
func normalizeOpenrcServiceName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("请指定服务名称")
	}
	if strings.ContainsAny(name, "/ \t\r\n.") || !openrcInitNamePattern.MatchString(name) {
		return "", fmt.Errorf("无效的 OpenRC 服务名称: %q", raw)
	}
	return name, nil
}

// ParseOpenrcStatusLine parses one line of `rc-status -s` output
// ("* crond | default | running" or "- sshd | default | stopped").
func ParseOpenrcStatusLine(line string) (name string, level string, running bool) {
	line = strings.TrimSpace(strings.ReplaceAll(line, "\r", ""))
	if line == "" || !strings.Contains(line, "|") {
		return "", "", false
	}
	prefix := line[:1]
	rest, _ := strings.CutPrefix(line, prefix)
	namePart, levelPart, _ := strings.Cut(rest, "|")
	name = strings.TrimSpace(namePart)
	// levelPart may itself contain '|' (e.g. "default | running"); take the first field.
	level = strings.TrimSpace(strings.Fields(levelPart)[0])
	running = prefix == "*"
	return name, level, running
}

// ParseOpenrcStatusList turns full `rc-status -s` output into name -> running.
func ParseOpenrcStatusList(output string) map[string]bool {
	out := make(map[string]bool)
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		// Skip the Sysinit header line (prefix "S", not a service).
		if strings.HasPrefix(trimmed, "Sysinit") {
			continue
		}
		name, _, running := ParseOpenrcStatusLine(rawLine)
		if name == "" {
			continue
		}
		out[name] = running
	}
	return out
}

// parseOpenrcBootDefault extracts the boot runlevel enablement verdict from
// `rc-update show` output ("default:  boot|none|<level>"). "none" means the
// default runlevel starts nothing; any other level means services are wired in.
func parseOpenrcBootDefault(output string) bool {
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "default:") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line, "default:"))
		for _, tok := range strings.Fields(rest) {
			// "none" means the default runlevel starts nothing; any other level
			// (boot, nonetwork, sysinit, ...) means services are wired in.
			if strings.EqualFold(tok, "none") {
				return false
			}
			return true
		}
	}
	return false
}

// mergeOpenrcServices merges `rc-status -s` runtime states with boot-default
// enablement and the /etc/init.d inventory into name-sorted ServiceUnits
// carrying the frozen start_mode / display_name compatibility fields.
func mergeOpenrcServices(status map[string]bool, bootDefault bool, initNames []string) []ServiceUnit {
	byName := make(map[string]ServiceUnit, len(initNames)+len(status))
	for _, name := range initNames {
		unit := ServiceUnit{
			Name:        name,
			DisplayName: name,
			LoadState:   "loaded",
			ActiveState: "inactive",
			SubState:    "dead",
		}
		if running, ok := status[name]; ok {
			if running {
				unit.ActiveState = "active"
				unit.SubState = "running"
			}
			unit.UnitFileState = "enabled"
		}
		byName[name] = unit
	}
	for name, running := range status {
		if _, exists := byName[name]; exists {
			continue
		}
		unit := ServiceUnit{
			Name:          name,
			DisplayName:   name,
			LoadState:     "loaded",
			ActiveState:   "inactive",
			SubState:      "dead",
			UnitFileState: "enabled",
		}
		if running {
			unit.ActiveState = "active"
			unit.SubState = "running"
		}
		byName[name] = unit
	}

	out := make([]ServiceUnit, 0, len(byName))
	for _, u := range byName {
		if bootDefault {
			u.UnitFileState = "enabled"
			u.DisplayStartMode = "enabled"
		} else {
			u.DisplayStartMode = "disabled"
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// checkOpenrcControlPolicy mirrors checkServiceControlPolicy for OpenRC init
// scripts: core Backplane services may only be restarted, never stopped/disabled.
func checkOpenrcControlPolicy(name, op string) (asyncRestart bool, errMsg string) {
	if !isCoreBackplaneInitName(name) {
		return false, ""
	}
	switch op {
	case "stop", "disable":
		return false, fmt.Sprintf("禁止停止或禁用 Backplane 核心服务 (%s)，仅允许重启", name)
	case "restart":
		return true, ""
	default:
		return false, ""
	}
}

// isCoreBackplaneInitName covers the well-known Backplane service names that
// double as OpenRC init scripts.
func isCoreBackplaneInitName(name string) bool {
	switch name {
	case "bp-agent", "backplaned":
		return true
	default:
		return false
	}
}

// openrcCapabilities / launchdCapabilities / systemdCapabilities pin the
// per-manager capability table shared by snapshot and control paths.
func launchdCapabilities() map[string]bool {
	return map[string]bool{
		"unit_editor":    false,
		"start_mode":     true,
		"restart":        true,
		"enable_disable": true,
		"logs":           true,
	}
}

func openrcCapabilities() map[string]bool {
	return map[string]bool{
		"unit_editor":    false,
		"start_mode":     true,
		"restart":        true,
		"enable_disable": true,
		"logs":           false,
	}
}

func systemdCapabilities() map[string]bool {
	return map[string]bool{
		"unit_editor":    true,
		"start_mode":     true,
		"restart":        true,
		"enable_disable": true,
		"logs":           true,
	}
}

// SortLaunchdServices orders parsed launchd jobs failed-first, then running,
// then the rest by label — matching the systemd service sort intent.
func SortLaunchdServices(units []ServiceUnit) {
	sort.SliceStable(units, func(i, j int) bool {
		ri, rj := serviceSortRank(units[i]), serviceSortRank(units[j])
		if ri != rj {
			return ri < rj
		}
		return units[i].Name < units[j].Name
	})
}
