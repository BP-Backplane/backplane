//go:build darwin

// macOS (launchd) service backend. Snapshot merges `launchctl list` (both
// domains) with `launchctl print` status; control uses launchctl
// kickstart/bootout/bootstrap plus enable/disable and plist Disabled rewrites
// via plutil. The core Backplane label (cn.itouc.backplane.bp-agent / bp-agent)
// may only be restarted, and SIP-protected plists (/System/...) are never
// rewritten. Parsers/policy live in the untagged service_darwin_parse.go so
// they stay unit-testable on Linux.
package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// launchdPlistDirs lists the standard daemon/agent plist locations scanned for
// the snapshot, each paired with the launchd domain label used for
// `launchctl print` lookups.
var launchdPlistDirs = []struct {
	dirs   []string
	domain string
}{
	{[]string{"/Library/LaunchDaemons", "/System/Library/LaunchDaemons"}, "system"},
	{[]string{"/Library/LaunchAgents", "/System/Library/LaunchAgents",
		filepath.Join(os.Getenv("HOME"), "Library/LaunchAgents")}, "gui/501"},
}

// launchdCoreLabel is the preferred label of the running Backplane agent
// (resolved from its plist so renamed installs stay protected).
var launchdCoreLabel = launchdCoreLabelResolve()

func launchdCoreLabelResolve() string {
	// The running agent's plist label, best-effort: match our executable path
	// against plists in the standard agent directories.
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	exe, _ = filepath.EvalSymlinks(exe)
	for _, dirSpec := range launchdPlistDirs {
		for _, dir := range dirSpec.dirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !strings.HasSuffix(e.Name(), ".plist") {
					continue
				}
				detail, err := readLaunchdPlist(filepath.Join(dir, e.Name()))
				if err != nil || detail == nil {
					continue
				}
				for _, arg := range detail.ProgramArguments {
					if arg == "" {
						continue
					}
					if resolved, err := filepath.EvalSymlinks(arg); err == nil && resolved == exe {
						if detail.Label != "" {
							return detail.Label
						}
					}
				}
			}
		}
	}
	return ""
}

func handleServicesSnapshotDarwin(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	services, warnings := collectLaunchdServices(ctx)
	snap := serviceSnapshotBase("launchd", launchdCapabilities())
	snap["services"] = services
	snap["processes"] = darwinProcessList(ctx)
	snap["ports"] = []protocol.PortBinding{}
	snap["interfaces"] = []NetInterfaceStat{}
	snap["disks"] = []DiskIOStat{}
	if len(warnings) > 0 {
		snap["warnings"] = warnings
	}
	out := fmt.Sprintf("服务快照采集成功（launchd，%d 个服务）", len(services))
	if len(warnings) > 0 {
		out += fmt.Sprintf("（%d 条警告）", len(warnings))
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: out,
		Data:   snap,
	}
}

// collectLaunchdServices merges plist metadata with launchctl runtime state.
// A launchctl failure is surfaced as a warning, never a silent empty list.
func collectLaunchdServices(ctx context.Context) ([]ServiceUnit, []string) {
	var warnings []string

	listOut, listErr := runLaunchctl(ctx, "list")
	if listErr != nil {
		warnings = append(warnings, "launchctl list 执行失败: "+listErr.Error())
	}
	runtime := ParseLaunchctlList(string(listOut))

	var units []ServiceUnit
	seen := make(map[string]struct{})
	for _, dirSpec := range launchdPlistDirs {
		for _, dir := range dirSpec.dirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue // user dirs (~/Library/LaunchAgents) may legitimately not exist
			}
			for _, e := range entries {
				name := e.Name()
				if !strings.HasSuffix(name, ".plist") {
					continue
				}
				path := filepath.Join(dir, name)
				detail, err := readLaunchdPlist(path)
				if err != nil {
					warnings = append(warnings, fmt.Sprintf("解析 %s 失败: %v", path, err))
					continue
				}
				label := detail.Label
				if label == "" {
					label = strings.TrimSuffix(name, ".plist")
				}
				if _, dup := seen[label]; dup {
					continue
				}
				seen[label] = struct{}{}
				units = append(units, launchdServiceUnit(label, detail, runtime, dirSpec.domain, ctx))
			}
		}
	}
	// Include running jobs that have no on-disk plist we scanned (rare, but
	// `launchctl list` is the source of truth for what is loaded).
	for label, info := range runtime {
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		unit := ServiceUnit{
			Name:             label,
			DisplayName:      label,
			LoadState:        "loaded",
			ActiveState:      "inactive",
			SubState:         "dead",
			DisplayStartMode: "enabled",
		}
		if pid, err := strconv.Atoi(info.PID); err == nil && pid > 0 {
			unit.MainPID = pid
			unit.ActiveState = "active"
			unit.SubState = "running"
		}
		units = append(units, unit)
	}
	SortLaunchdServices(units)
	return units, warnings
}

func launchdServiceUnit(label string, detail *LaunchdJobDetail, runtime map[string]LaunchdInfo, domain string, ctx context.Context) ServiceUnit {
	unit := ServiceUnit{
		Name:        label,
		DisplayName: label,
		LoadState:   "loaded",
		ActiveState: "inactive",
		SubState:    "dead",
	}
	if detail.Disabled {
		unit.UnitFileState = "disabled"
		unit.DisplayStartMode = "disabled"
	} else {
		unit.UnitFileState = "enabled"
		unit.DisplayStartMode = "enabled"
	}
	if info, ok := runtime[label]; ok {
		if pid, err := strconv.Atoi(info.PID); err == nil && pid > 0 {
			unit.MainPID = pid
			unit.ActiveState = "active"
			unit.SubState = "running"
		} else if code, err := strconv.Atoi(info.Status); err == nil && code != 0 {
			unit.ActiveState = "failed"
			unit.SubState = "failed"
		}
	}
	return unit
}

// readLaunchdPlist exports a plist to JSON via plutil and parses it.
func readLaunchdPlist(path string) (*LaunchdJobDetail, error) {
	out, err := exec.CommandContext(launchdCtx, "plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		return nil, err
	}
	return ParseLaunchdPlistJSON(string(out))
}

// launchdCtx is a short-lived context for plist reads inside snapshot collection.
var launchdCtx = context.Background()

func runLaunchctl(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "launchctl", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.Output()
}

func handleServiceControlDarwin(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawLabel, _ := req.Params["unit"].(string)
	label := strings.TrimSpace(rawLabel)
	if label == "" {
		return protocol.CommandResponse{OK: false, Error: "请指定 launchd 服务 label"}
	}
	if strings.ContainsAny(label, " \t\r\n/;|&$`") {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("无效的 launchd label: %q", label)}
	}
	if isCoreBackplaneLabel(label) || (launchdCoreLabel != "" && label == launchdCoreLabel) {
		label = launchdCoreLabel
	}
	op, _ := req.Params["operation"].(string)
	op = strings.ToLower(strings.TrimSpace(op))
	switch op {
	case "start", "stop", "restart", "enable", "disable":
	default:
		return protocol.CommandResponse{OK: false, Error: "不支持的服务操作: " + op}
	}

	asyncRestart, policyErr := checkLaunchdControlPolicy(label, op)
	if policyErr != "" {
		return protocol.CommandResponse{OK: false, Error: policyErr}
	}

	switch op {
	case "restart":
		if asyncRestart {
			if err := launchdKickstartAsync(ctx, label); err != nil {
				return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("触发重启 %s 失败: %v", label, err)}
			}
			return protocol.CommandResponse{
				OK:     true,
				Output: fmt.Sprintf("已触发 %s 重启，连接将在数秒内恢复", label),
			}
		}
		// kickstart -k force-kills and restarts a loaded job.
		out, err := exec.CommandContext(ctx, "launchctl", "kickstart", "-k", domainPrefix()+"/"+label).CombinedOutput()
		if err != nil {
			return launchdControlError("kickstart", label, out, err)
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("%s：已%s", label, serviceOpLabel(op)),
			Data:   map[string]any{"service": launchdUnitAfterControl(ctx, label)},
		}
	case "start":
		out, err := exec.CommandContext(ctx, "launchctl", "kickstart", domainPrefix()+"/"+label).CombinedOutput()
		if err != nil {
			return launchdControlError("kickstart", label, out, err)
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("%s：已%s", label, serviceOpLabel(op)),
			Data:   map[string]any{"service": launchdUnitAfterControl(ctx, label)},
		}
	case "stop":
		out, err := exec.CommandContext(ctx, "launchctl", "bootout", domainPrefix()+"/"+label).CombinedOutput()
		if err != nil {
			return launchdControlError("bootout", label, out, err)
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("%s：已%s", label, serviceOpLabel(op)),
			Data:   map[string]any{"service": launchdUnitAfterControl(ctx, label)},
		}
	case "enable":
		if err := launchdSetDisabled(ctx, label, false); err != nil {
			return protocol.CommandResponse{OK: false, Error: err.Error()}
		}
		// A disabled-but-loaded job needs a re-bootstrap for Disabled=false to take effect.
		_, _ = exec.CommandContext(ctx, "launchctl", "bootstrap", domainPrefix(), launchdPlistPathForLabel(label)).CombinedOutput()
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("%s：已%s", label, serviceOpLabel(op)),
			Data:   map[string]any{"service": launchdUnitAfterControl(ctx, label)},
		}
	default: // disable
		if err := launchdSetDisabled(ctx, label, true); err != nil {
			return protocol.CommandResponse{OK: false, Error: err.Error()}
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("%s：已%s", label, serviceOpLabel(op)),
			Data:   map[string]any{"service": launchdUnitAfterControl(ctx, label)},
		}
	}
}

func domainPrefix() string {
	if os.Getuid() == 0 {
		return "system"
	}
	return "gui/" + strconv.Itoa(os.Getuid())
}

// launchdKickstartAsync defers the restart so this process answers first
// (mirrors systemctl --no-block for the core agent).
func launchdKickstartAsync(ctx context.Context, label string) error {
	script := fmt.Sprintf("nohup sh -c 'sleep 1; launchctl kickstart -k %s/%s' >/dev/null 2>&1 &", domainPrefix(), label)
	return exec.CommandContext(ctx, "sh", "-c", script).Start()
}

func launchdControlError(op, label string, out []byte, err error) protocol.CommandResponse {
	msg := strings.TrimSpace(string(out))
	if msg == "" {
		msg = err.Error()
	}
	return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("执行 launchctl %s %s 失败: %s", op, label, msg)}
}

func launchdUnitAfterControl(ctx context.Context, label string) *ServiceUnit {
	out, err := runLaunchctl(ctx, "list")
	if err != nil {
		return nil
	}
	info, ok := ParseLaunchctlList(string(out))[label]
	if !ok {
		return nil
	}
	unit := ServiceUnit{
		Name:        label,
		DisplayName: label,
		LoadState:   "loaded",
		ActiveState: "inactive",
		SubState:    "dead",
	}
	if pid, err := strconv.Atoi(info.PID); err == nil && pid > 0 {
		unit.MainPID = pid
		unit.ActiveState = "active"
		unit.SubState = "running"
	}
	return &unit
}

// launchdPlistPathForLabel finds the plist whose Label matches.
func launchdPlistPathForLabel(label string) string {
	for _, dirSpec := range launchdPlistDirs {
		for _, dir := range dirSpec.dirs {
			cand := filepath.Join(dir, label+".plist")
			if _, err := os.Stat(cand); err == nil {
				return cand
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !strings.HasSuffix(e.Name(), ".plist") {
					continue
				}
				path := filepath.Join(dir, e.Name())
				detail, err := readLaunchdPlist(path)
				if err == nil && detail != nil && detail.Label == label {
					return path
				}
			}
		}
	}
	return ""
}

// launchdSetDisabled rewrites the plist Disabled key via plutil round-trip,
// protecting SIP paths and the core Backplane label.
func launchdSetDisabled(ctx context.Context, label string, disabled bool) error {
	if isCoreBackplaneLabel(label) {
		return fmt.Errorf("禁止停止或禁用 Backplane 核心服务 (%s)，仅允许重启", label)
	}
	path := launchdPlistPathForLabel(label)
	if path == "" {
		return fmt.Errorf("未找到 %s 对应的 plist 文件，无法修改自启状态", label)
	}
	if err := checkLaunchdPlistPathPolicy(path); err != nil {
		return err
	}
	if _, err := os.ReadFile(path); err != nil {
		return fmt.Errorf("读取 %s 失败: %w", path, err)
	}
	exported, err := exec.CommandContext(ctx, "plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		return fmt.Errorf("plutil 导出 %s 失败: %w", path, err)
	}
	updated, err := RenderLaunchdDisabledJSON(string(exported), disabled)
	if err != nil {
		return err
	}
	// Atomic write: temp file next to target, then plutil json -> xml1 into it.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".bp-agent-*")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		tmp.Close()
		os.Remove(tmpName)
	}()
	if _, err := tmp.WriteString(updated); err != nil {
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	writeCmd := exec.CommandContext(ctx, "plutil", "-convert", "xml1", "-o", tmpName, "-", tmpName)
	writeCmd.Stdin = strings.NewReader(updated)
	if out, err := writeCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("plutil 转换 %s 失败: %s", path, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("设置权限失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换 %s 失败: %w", path, err)
	}
	return nil
}

func handleServiceLogsDarwin(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawLabel, _ := req.Params["unit"].(string)
	label := strings.TrimSpace(rawLabel)
	if label == "" {
		return protocol.CommandResponse{OK: false, Error: "请指定 launchd 服务 label"}
	}
	if strings.ContainsAny(label, " \t\r\n/;|&$`") {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("无效的 launchd label: %q", label)}
	}
	limit := 200
	if v, ok := req.Params["lines"].(float64); ok && v > 0 {
		limit = int(v)
		if limit > 1000 {
			limit = 1000
		}
		if limit < 20 {
			limit = 20
		}
	}
	predicate := fmt.Sprintf("process == \"%s\"", label)
	out, err := exec.CommandContext(ctx, "log", "show", "--last", "1h", "--style", "ndjson",
		"--predicate", predicate).Output()
	var entries []ServiceLogEntry
	var warnings []string
	if err != nil {
		warnings = append(warnings, "log show 执行失败: "+err.Error())
		entries = nil
	} else {
		entries = ParseLaunchdLogShowNDJSON(string(out), label, limit)
	}
	// Supplement with plist-declared stdout/stderr files when present.
	fileEntries, fileWarnings := readLaunchdLogFileOutputs(ctx, label, limit-len(entries))
	warnings = append(warnings, fileWarnings...)
	entries = append(entries, fileEntries...)
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已加载 %s 的 %d 条日志", label, len(entries)),
		Data:   map[string]any{"unit": label, "entries": entries, "total": len(entries), "warnings": warnings},
	}
}

// readLaunchdLogFileOutputs tails StandardOutPath/StandardErrorPath declared by
// the job's plist. Best-effort: parse failures become warnings, not errors.
func readLaunchdLogFileOutputs(ctx context.Context, label string, limit int) ([]ServiceLogEntry, []string) {
	var entries []ServiceLogEntry
	var warnings []string
	if limit <= 0 {
		return entries, warnings
	}
	path := launchdPlistPathForLabel(label)
	if path == "" {
		return entries, warnings
	}
	detail, err := readLaunchdPlist(path)
	if err != nil || detail == nil {
		return entries, warnings
	}
	for _, p := range []string{detail.StandardOutPath, detail.StandardErrorPath} {
		if p == "" {
			continue
		}
		fileEntries, err := tailTextLogFile(p, limit, label)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("读取日志文件 %s 失败: %v", p, err))
			continue
		}
		entries = append(entries, fileEntries...)
	}
	return entries, warnings
}

var logFileTimePattern = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2})`)

// tailTextLogFile returns the last `limit` lines of a plain-text log file as
// ServiceLogEntry rows, extracting a leading "YYYY-MM-DD HH:MM:SS" timestamp
// when present.
func tailTextLogFile(path string, limit int, identifier string) ([]ServiceLogEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if limit > 0 && len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	var entries []ServiceLogEntry
	for _, l := range lines {
		ts := ""
		msg := l
		if m := logFileTimePattern.FindStringSubmatch(l); m != nil {
			ts = strings.ReplaceAll(m[1], "T", " ")
			msg = strings.TrimSpace(l[len(m[0]):])
		}
		entries = append(entries, ServiceLogEntry{
			Time:       ts,
			Level:      launchdLogLevel(nil, msg),
			Identifier: identifier,
			Message:    msg,
		})
	}
	return entries, nil
}

func darwinProcessList(ctx context.Context) []ProcessMetric {
	cmd := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,%cpu=,%mem=,rss=,stat=,comm=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return []ProcessMetric{}
	}
	return SelectTopProcesses(parseDarwinPS(string(out)), 60)
}

// parseDarwinPS parses `ps -axo pid=,ppid=,%cpu=,%mem=,rss=,stat=,comm=` lines
// (comm last, so paths with spaces survive).
func parseDarwinPS(output string) []ProcessMetric {
	var procs []ProcessMetric
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 7 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		cpuPct, err3 := strconv.ParseFloat(fields[2], 64)
		memPct, err4 := strconv.ParseFloat(fields[3], 64)
		rssKB, err5 := strconv.ParseUint(fields[4], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
			continue
		}
		comm := strings.Join(fields[6:], " ")
		procs = append(procs, ProcessMetric{
			PID:      pid,
			PPID:     ppid,
			Command:  comm,
			CPUPct:   cpuPct,
			MemPct:   memPct,
			RSSBytes: rssKB * 1024,
			Stat:     fields[5],
		})
	}
	return procs
}
