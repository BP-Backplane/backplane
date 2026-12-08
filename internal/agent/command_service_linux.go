//go:build linux

// Linux platform registration + service backends for the service_* master
// commands. The runtime probe (detectServiceManagerEnv) selects systemd
// (systemctl present AND /run/systemd/system exists), the OpenRC fallback
// (rc-service / rc-status present), or an explicit "unsupported" answer for
// minimal containers — an unsupported environment never fakes an empty list.
// Unit-editing handlers (service_unit_*) are systemd-only.
package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand("services_snapshot", handleServicesSnapshot)
	registerCommand("service_control", handleServiceControl)
	registerCommand("service_logs", handleServiceLogs)
	registerCommand("service_unit_read", handleServiceUnitRead)
	registerCommand("service_unit_save", handleServiceUnitSave)
	registerCommand("service_unit_verify", handleServiceUnitVerify)
}

// Compile-time signature assertions: the registered handlers must match
// CommandHandler.
var (
	_ CommandHandler = handleServicesSnapshot
	_ CommandHandler = handleServiceControl
	_ CommandHandler = handleServiceLogs
	_ CommandHandler = handleServiceUnitRead
	_ CommandHandler = handleServiceUnitSave
	_ CommandHandler = handleServiceUnitVerify
)

// Linux service-manager runtime detection and the OpenRC fallback backend.
// Selection order (frozen by task 9 contract): systemd (systemctl present AND
// /run/systemd/system exists) > OpenRC (rc-service / rc-status present) >
// unsupported (minimal containers). An unsupported environment must never
// masquerade as an empty service list — every handler answers explicitly.

// serviceManagerKind identifies the detected init/service manager.
const (
	serviceManagerSystemd     = "systemd"
	serviceManagerOpenRC      = "openrc"
	serviceManagerUnsupported = "unsupported"
)

// serviceManagerEnv caches the detection result for the process lifetime: a
// running system does not swap its init manager underneath us.
var serviceManagerEnv = detectServiceManagerEnv()

type serviceManagerEnvInfo struct {
	manager string
	caps    map[string]bool
	// procsOK is false when /proc-based metrics are unavailable (systemd
	// running inside a container without procfs): the snapshot then skips the
	// /proc delta machinery instead of reading nonexistent files.
	procsOK bool
}

func detectServiceManagerEnv() serviceManagerEnvInfo {
	if haveSystemd() {
		return serviceManagerEnvInfo{
			manager: serviceManagerSystemd,
			caps:    systemdCapabilities(),
			procsOK: procMetricsSupported(),
		}
	}
	if haveOpenRC() {
		return serviceManagerEnvInfo{
			manager: serviceManagerOpenRC,
			caps:    openrcCapabilities(),
			procsOK: procMetricsSupported(),
		}
	}
	return serviceManagerEnvInfo{
		manager: serviceManagerUnsupported,
		caps:    map[string]bool{},
		procsOK: procMetricsSupported(),
	}
}

func haveSystemd() bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return false
	}
	return true
}

func haveOpenRC() bool {
	_, err1 := exec.LookPath("rc-service")
	_, err2 := exec.LookPath("rc-status")
	return err1 == nil && err2 == nil
}

func openrcInitScripts() []string {
	entries, err := os.ReadDir("/etc/init.d")
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "" || strings.HasPrefix(name, ".") {
			continue
		}
		if _, err := normalizeOpenrcServiceName(name); err != nil {
			continue
		}
		names = append(names, name)
	}
	return names
}

func parseOpenrcBootDefault(output string) bool {
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "default:") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line, "default:"))
		for _, tok := range strings.Fields(rest) {
			if strings.EqualFold(tok, "none") || strings.EqualFold(tok, "boot") {
				return false
			}
			return true
		}
	}
	return false
}

// openrcRunLevels lists the runlevels a service is wired into, from
// `rc-update show <name>`.
func openrcRunLevels(ctx context.Context, name string) []string {
	out, err := exec.CommandContext(ctx, "rc-update", "show", name).Output()
	if err != nil {
		return nil
	}
	var levels []string
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "default:") {
			continue
		}
		if seg, ok := lastPathSegment(line); ok && !containsFold(levels, seg) {
			levels = append(levels, seg)
		}
	}
	return levels
}

func containsFold(list []string, s string) bool {
	for _, item := range list {
		if strings.EqualFold(item, s) {
			return true
		}
	}
	return false
}

// mergeOpenrcServices merges `rc-status -s` runtime states with boot-default
// enablement and the /etc/init.d inventory into sorted ServiceUnits carrying
// the frozen start_mode / display_name compatibility fields.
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
	sortServicesByName(out)
	return out
}

func sortServicesByName(units []ServiceUnit) {
	for i := range units {
		for j := i + 1; j < len(units); j++ {
			if units[j].Name < units[i].Name {
				units[i], units[j] = units[j], units[i]
			}
		}
	}
}

// ---- handlers (only compiled on Linux; registered in command_service_linux.go) ----

func handleServicesSnapshot(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	if serviceManagerEnv.manager == serviceManagerSystemd {
		snap := collectServicesSnapshot(ctx)
		return protocol.CommandResponse{
			OK:     true,
			Output: "服务与端口快照采集成功",
			Data:   snap,
		}
	}
	if serviceManagerEnv.manager == serviceManagerOpenRC {
		return openrcServicesSnapshot(ctx)
	}
	return protocol.CommandResponse{
		OK:    false,
		Error: "未检测到 systemd 或 OpenRC 服务管理器，当前环境不支持服务管理（极简容器？）",
	}
}

func openrcServicesSnapshot(ctx context.Context) protocol.CommandResponse {
	statusOut, err := exec.CommandContext(ctx, "rc-status", "-s").Output()
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: "读取 OpenRC 服务状态失败: " + err.Error()}
	}
	status := ParseOpenrcStatusList(string(statusOut))
	bootOut, bootErr := exec.CommandContext(ctx, "rc-update", "show").Output()
	bootDefault := bootErr == nil && parseOpenrcBootDefault(string(bootOut))

	initNames := openrcInitScripts()
	if len(initNames) == 0 && len(status) == 0 {
		return protocol.CommandResponse{
			OK:    false,
			Error: "未检测到 OpenRC 服务（/etc/init.d 为空或不可读）",
		}
	}

	snap := serviceSnapshotBase(serviceManagerOpenRC, openrcCapabilities())
	snap["services"] = mergeOpenrcServices(status, bootDefault, initNames)

	// Processes / network interfaces are best-effort on OpenRC hosts; the
	// frozen contract tolerates empty arrays when procfs is unavailable.
	snap["processes"] = openrcProcessList(ctx)
	snap["ports"] = []protocol.PortBinding{}
	snap["interfaces"] = openrcInterfaceList()
	snap["disks"] = []DiskIOStat{}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("服务快照采集成功（OpenRC，%d 个服务）", len(snap["services"].([]ServiceUnit))),
		Data:   snap,
	}
}

func openrcProcessList(ctx context.Context) []ProcessMetric {
	cmd := exec.CommandContext(ctx, "ps", "-eo", "pid=,ppid=,comm=,%cpu=,%mem=,rss=,stat=")
	cmd.Env = append(cmd.Env, "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return []ProcessMetric{}
	}
	return SelectTopProcesses(ParsePSOutput(string(out)), 60)
}

func openrcInterfaceList() []NetInterfaceStat {
	raw, _ := os.ReadFile("/proc/net/dev")
	return ParseProcNetDev(string(raw))
}

func handleServiceControl(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	if serviceManagerEnv.manager == serviceManagerSystemd {
		return serviceControlSystemd(ctx, req)
	}
	if serviceManagerEnv.manager == serviceManagerOpenRC {
		return serviceControlOpenRC(ctx, req)
	}
	return protocol.CommandResponse{
		OK:    false,
		Error: "未检测到 systemd 或 OpenRC 服务管理器，当前环境不支持服务控制",
	}
}

func handleServiceLogs(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	if serviceManagerEnv.manager != serviceManagerSystemd {
		return protocol.CommandResponse{
			OK:    false,
			Error: "当前服务管理器（" + serviceManagerEnv.manager + "）暂不支持结构化日志读取",
		}
	}
	return serviceLogsSystemd(ctx, req)
}

// ---- OpenRC control ----

var validOpenrcOps = map[string]bool{"start": true, "stop": true, "restart": true, "enable": true, "disable": true}

func serviceControlOpenRC(ctx context.Context, req protocol.CommandRequest) protocol.CommandResponse {
	rawName, _ := req.Params["unit"].(string)
	name, err := normalizeOpenrcServiceName(rawName)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	op, _ := req.Params["operation"].(string)
	op = strings.ToLower(strings.TrimSpace(op))
	if !validOpenrcOps[op] {
		return protocol.CommandResponse{OK: false, Error: "不支持的服务操作: " + op}
	}
	asyncRestart, policyErr := checkOpenrcControlPolicy(name, op)
	if policyErr != "" {
		return protocol.CommandResponse{OK: false, Error: policyErr}
	}

	switch op {
	case "enable", "disable":
		verb := "add"
		if op == "disable" {
			verb = "del"
		}
		out, err := exec.CommandContext(ctx, "rc-update", verb, name).CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("执行 rc-update %s %s 失败: %s", verb, name, msg)}
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("%s：已%s", name, serviceOpLabel(op)),
			Data:   map[string]any{"service": openrcUnitAfterUpdate(ctx, name)},
		}
	case "stop":
		out, err := exec.CommandContext(ctx, "rc-service", name, "stop").CombinedOutput()
		if err != nil {
			return openrcControlError("stop", name, out, err)
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("%s：已%s", name, serviceOpLabel(op)),
			Data:   map[string]any{"service": openrcUnitAfterStatus(ctx, name)},
		}
	default: // start / restart
		if asyncRestart {
			// Restart the core agent asynchronously so the Yamux/HTTP response
			// returns before this process is replaced (mirrors systemd --no-block).
			if err := exec.CommandContext(ctx, "sh", "-c",
				fmt.Sprintf("nohup rc-service %s restart >/dev/null 2>&1 &", shellQuote(name))).Start(); err != nil {
				return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("触发重启 %s 失败: %v", name, err)}
			}
			return protocol.CommandResponse{
				OK:     true,
				Output: fmt.Sprintf("已触发 %s 重启，连接将在数秒内恢复", name),
			}
		}
		out, err := exec.CommandContext(ctx, "rc-service", name, op).CombinedOutput()
		if err != nil {
			return openrcControlError(op, name, out, err)
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("%s：已%s", name, serviceOpLabel(op)),
			Data:   map[string]any{"service": openrcUnitAfterStatus(ctx, name)},
		}
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func openrcControlError(op, name string, out []byte, err error) protocol.CommandResponse {
	msg := strings.TrimSpace(string(out))
	if msg == "" {
		msg = err.Error()
	}
	return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("执行 rc-service %s %s 失败: %s", op, name, msg)}
}

func openrcUnitAfterStatus(ctx context.Context, name string) *ServiceUnit {
	out, err := exec.CommandContext(ctx, "rc-status", "-s").Output()
	if err != nil {
		return nil
	}
	status := ParseOpenrcStatusList(string(out))
	running, ok := status[name]
	unit := ServiceUnit{
		Name:        name,
		DisplayName: name,
		LoadState:   "loaded",
		ActiveState: "inactive",
		SubState:    "dead",
	}
	if !ok {
		return nil
	}
	if running {
		unit.ActiveState = "active"
		unit.SubState = "running"
	}
	unit.UnitFileState = "enabled"
	return &unit
}

func openrcUnitAfterUpdate(ctx context.Context, name string) *ServiceUnit {
	unit := openrcUnitAfterStatus(ctx, name)
	if unit == nil {
		return nil
	}
	levels := openrcRunLevels(ctx, name)
	if len(levels) > 0 {
		unit.UnitFileState = "enabled"
		unit.DisplayStartMode = "enabled"
	} else {
		unit.UnitFileState = "disabled"
		unit.DisplayStartMode = "disabled"
	}
	return unit
}

// Systemd implementation of the service_* master commands on Linux.
// Handlers keep the pre-refactor exec-based behaviour; they are dispatched
// from service_linux.go once the runtime probe detects systemd.

func serviceControlSystemd(ctx context.Context, req protocol.CommandRequest) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	op, _ := req.Params["operation"].(string)
	op = strings.ToLower(strings.TrimSpace(op))
	switch op {
	case "start", "stop", "restart", "reload", "enable", "disable":
	default:
		return protocol.CommandResponse{OK: false, Error: "不支持的服务操作: " + op}
	}
	asyncRestart, policyErr := checkServiceControlPolicy(unit, op)
	if policyErr != "" {
		return protocol.CommandResponse{
			OK:    false,
			Error: policyErr,
		}
	}
	if asyncRestart {
		// Queue restart asynchronously via --no-block so the Yamux/HTTP response returns before service restarts.
		out, err := exec.CommandContext(ctx, "systemctl", "--no-block", "restart", unit).CombinedOutput()
		if err != nil {
			detail := strings.TrimSpace(string(out))
			if detail == "" {
				detail = err.Error()
			} else {
				detail = fmt.Sprintf("%s (%v)", detail, err)
			}
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("触发重启 %s 失败: %s", unit, detail)}
		}
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("已触发 %s 重启，连接将在数秒内恢复", unit),
		}
	}
	out, err := exec.CommandContext(ctx, "systemctl", op, unit).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("执行 systemctl %s %s 失败: %s", op, unit, msg)}
	}
	showOut, _ := exec.CommandContext(
		ctx,
		"systemctl",
		"show",
		unit,
		"--property=Id,Description,LoadState,ActiveState,SubState,UnitFileState,MainPID,MemoryCurrent,CPUUsageNSec,NRestarts,ActiveEnterTimestamp",
		"--no-pager",
	).Output()
	parsed := ParseSystemctlShow(string(showOut))
	var updated *ServiceUnit
	if len(parsed) > 0 {
		updated = &parsed[0]
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("%s：已%s", unit, serviceOpLabel(op)),
		Data:   map[string]any{"service": updated},
	}
}

func serviceLogsSystemd(ctx context.Context, req protocol.CommandRequest) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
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
	out, err := runLogCommand(ctx, "journalctl", "-u", unit, "-n", strconv.Itoa(limit), "--no-pager", "-o", "json")
	var entries []ServiceLogEntry
	if err == nil {
		entries = ParseJournalctlJSONOutput(string(out))
	} else {
		outText, errText := runLogCommand(ctx, "journalctl", "-u", unit, "-n", strconv.Itoa(limit), "--no-pager", "-o", "short-iso")
		if errText != nil {
			return protocol.CommandResponse{OK: false, Error: "读取服务日志 (journalctl) 失败: " + errText.Error()}
		}
		entries = ParseJournalctlTextOutput(string(outText))
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已加载 %s 的 %d 条日志", unit, len(entries)),
		Data:   map[string]any{"unit": unit, "entries": entries, "total": len(entries)},
	}
}

func handleServiceUnitRead(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	info, err := readServiceUnitFile(ctx, unit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已读取 %s (%s)", unit, info.TargetPath),
		Data:   map[string]any{"unit_file": info},
	}
}

func handleServiceUnitSave(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	content, _ := req.Params["content"].(string)
	restart, _ := req.Params["restart"].(bool)
	res, err := saveServiceUnitFile(ctx, unit, content, restart)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
	}
	msg := fmt.Sprintf("已保存 %s 并执行 daemon-reload", unit)
	if restart {
		msg = fmt.Sprintf("已保存 %s，并重新加载与重启服务", unit)
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   res,
	}
}

func handleServiceUnitVerify(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawUnit, _ := req.Params["unit"].(string)
	unit, err := normalizeAndValidateUnitName(rawUnit)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	content, _ := req.Params["content"].(string)
	diags, _, err := verifyServiceUnitDraft(ctx, unit, content)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	hasErr := false
	for _, d := range diags {
		if d.Severity == "error" {
			hasErr = true
			break
		}
	}
	msg := fmt.Sprintf("校验完成：发现 %d 条提示", len(diags))
	if len(diags) == 0 {
		msg = "systemd-analyze verify 校验通过，无错误"
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   map[string]any{"valid": !hasErr, "diagnostics": diags},
	}
}
