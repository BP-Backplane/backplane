//go:build windows

package agent

// Windows (SCM) service backend for the service_* master commands (task T-SVC).
//
// Design notes:
//   - All SCM queries go through `powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass`
//     using Get-CimInstance / Get-WinEvent, so the agent keeps a pure-Go
//     (CGO_ENABLED=0) build with no Windows API bindings.
//   - Parsing lives in the untagged service_windows_parse.go so it is unit
//     testable on Linux.
//   - Ports use `netstat -ano` (no external deps) since the linux `ss`
//     collector in internal/topology is unix-only.
//   - Core bp-agent self-protection mirrors the linux policy: stop/disable are
//     refused; restart is fired asynchronously (detached) so the Yamux response
//     frame is written before the service actually terminates.

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const windowsPowerShellTimeout = 12 * time.Second

// winRunPowerShell runs powershell with the frozen flag set and returns stdout,
// surfacing stderr on failure so master sees actionable errors.
func winRunPowerShell(ctx context.Context, timeout time.Duration, script string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	utf8Script := `try { $utf8 = New-Object System.Text.UTF8Encoding($false); $OutputEncoding = $utf8; [Console]::OutputEncoding = $utf8 } catch {}; ` + script
	cmd := exec.CommandContext(cctx,
		"powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", utf8Script)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return out, fmt.Errorf("%s", msg)
		}
		return out, err
	}
	return out, nil
}

// winServicesScript is the frozen collector command (kept in one constant so
// tests and docs reference the same shape).
const winServicesScript = `Get-CimInstance Win32_Service | Select-Object Name,DisplayName,State,StartMode,ProcessId,Description,PathName | ConvertTo-Csv -NoTypeInformation`

var (
	winSnapMu     sync.Mutex
	winSnapCached map[string]any
	winSnapAt     time.Time
)

// collectWindowsServicesSnapshot returns the services/processes/ports snapshot
// with a 1500ms cache, mirroring the linux collector's debounce.
func collectWindowsServicesSnapshot(ctx context.Context) map[string]any {
	winSnapMu.Lock()
	if winSnapCached != nil && time.Since(winSnapAt) < 1500*time.Millisecond {
		cached := winSnapCached
		winSnapMu.Unlock()
		return cached
	}
	winSnapMu.Unlock()

	res := collectWindowsServicesSnapshotOnce(ctx)

	winSnapMu.Lock()
	winSnapCached = res
	winSnapAt = time.Now()
	winSnapMu.Unlock()
	return res
}

func collectWindowsServicesSnapshotOnce(ctx context.Context) map[string]any {
	csvOut, err := winRunPowerShell(ctx, windowsPowerShellTimeout, winServicesScript)
	if err != nil {
		return map[string]any{
			"services":           []WindowsService{},
			"ports":              []protocol.PortBinding{},
			"error":              "采集 Windows 服务列表失败: " + err.Error(),
			"service_manager":    "scm",
			"platform_supported": true,
			"capabilities":       windowsServiceCapabilities(),
		}
	}
	services := ParseWin32ServiceCSV(string(csvOut))
	if services == nil {
		services = []WindowsService{}
	}

	// Attach TCP connection counts per running service PID (from all tcp rows).
	pidCount := make(map[int]int)
	tcpOut, tcpErr := winRunNetstat(ctx, "tcp")
	var tcpBindings []protocol.PortBinding
	if tcpErr == nil {
		tcpBindings = ParseNetstatAnoOutput(string(tcpOut), "tcp")
		for _, b := range tcpBindings {
			if b.PID > 0 {
				pidCount[b.PID]++
			}
		}
	}
	var ports []protocol.PortBinding
	ports = append(ports, tcpBindings...)
	udpOut, udpErr := winRunNetstat(ctx, "udp")
	if udpErr == nil {
		ports = append(ports, ParseNetstatAnoOutput(string(udpOut), "udp")...)
	}
	if ports == nil {
		ports = []protocol.PortBinding{}
	}
	for i := range services {
		if services[i].ProcessId > 0 {
			services[i].TCPConns = pidCount[services[i].ProcessId]
		}
	}

	return map[string]any{
		"services":           services,
		"processes":          []any{},
		"ports":              ports,
		"interfaces":         []any{},
		"disks":              []any{},
		"service_manager":    "scm",
		"platform_supported": true,
		"capabilities":       windowsServiceCapabilities(),
	}
}

// winRunNetstat runs `netstat -ano -p <proto>` with a short timeout.
func winRunNetstat(ctx context.Context, proto string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "netstat", "-ano", "-p", proto)
	return cmd.Output()
}

func handleServicesSnapshotWindows(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	snap := collectWindowsServicesSnapshot(ctx)
	if errMsg, _ := snap["error"].(string); errMsg != "" {
		return protocol.CommandResponse{OK: false, Error: errMsg, Data: snap}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: "Windows 服务与端口快照采集成功",
		Data:   snap,
	}
}

// winListServiceNames returns the live SCM service names (one per line) for
// inventory resolution (P1-10). Empty list on any failure — resolveWinSCMName
// then keeps the requested name and sc.exe surfaces the authoritative error.
func winListServiceNames(ctx context.Context) []string {
	out, err := winRunPowerShell(ctx, windowsPowerShellTimeout, `(Get-CimInstance Win32_Service).Name`)
	if err != nil {
		return nil
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if n := strings.TrimSpace(line); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// start/stop/restart go through sc.exe (fast, no PowerShell startup cost);
// enable/disable use `sc config <name> start= auto|disabled` — note the
// mandatory space after `start=` which sc.exe requires verbatim.
func handleServiceControlWindows(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawName, _ := req.Params["unit"].(string)
	if rawName == "" {
		rawName, _ = req.Params["service"].(string)
	}
	name, err := normalizeAndValidateServiceName(rawName)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	// P1-10：执行身份解析回真实 SCM 清单（大小写不敏感精确匹配优先；未命中
	// 且带 .service 展示后缀时才尝试去后缀变体），绝不使用有损归一化名。
	name = resolveWinSCMName(name, winListServiceNames(ctx))
	op, _ := req.Params["operation"].(string)
	op = strings.ToLower(strings.TrimSpace(op))
	switch op {
	case "start", "stop", "restart", "enable", "disable":
	default:
		return protocol.CommandResponse{OK: false, Error: "不支持的服务操作: " + op}
	}

	asyncRestart, policyErr := checkWinServiceControlPolicy(name, op)
	if policyErr != "" {
		return protocol.CommandResponse{OK: false, Error: policyErr}
	}
	if asyncRestart {
		if err := triggerAsyncWindowsRestart(name); err != nil {
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("触发重启 %s 失败: %s", name, err)}
		}
		// P1-14：显式过渡态供 Master 分类为异步接受（仅异步接受，绝非确认）。
		return protocol.CommandResponse{
			OK:     true,
			Output: fmt.Sprintf("已触发 %s 重启，连接将在数秒内恢复", name),
			Data:   map[string]any{"state": "activating"},
		}
	}

	if err := runScServiceOp(ctx, name, op); err != nil {
		resp := protocol.CommandResponse{OK: false, Error: err.Error()}
		// P1-16：restart 的 stop 已成功、start 失败属部分执行（服务停在停止态），
		// 绝非明确拒绝；显式 Code 供 Master 精确分类。
		if errors.Is(err, errWinRestartPartial) {
			resp.Code = "service_partial"
		}
		return resp
	}
	// P1-14：普通同步 SCM 成功必须携带操作后状态查询结果（绝不发布无观测的
	// 接受）；查询失败时缺省 state，Master 按 unknown 分类。
	data := map[string]any{}
	if state := winScmStateAfterOp(ctx, name); state != "" {
		data["state"] = state
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("%s：已%s", name, serviceOpLabel(op)),
		Data:   data,
	}
}

// winScmStateAfterOp 查询操作后的 SCM 状态并映射为 Master 确认词汇
// （P1-14）：RUNNING→running、STOPPED→inactive、START_PENDING→activating、
// STOP_PENDING→deactivating；其他/查询失败返回空串（Master 按 unknown 处理）。
func winScmStateAfterOp(ctx context.Context, name string) string {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "sc", "query", name).CombinedOutput()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "STATE") {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(val))
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "1":
			return "inactive"
		case "2":
			return "activating"
		case "3":
			return "deactivating"
		case "4":
			return "running"
		}
	}
	return ""
}

// errWinRestartPartial 标记 restart 的部分执行：sc stop 成功、sc start 失败
// （服务停在停止态）。Master 据此分类 partial_applied，绝不当作明确拒绝。
var errWinRestartPartial = errors.New("restart 部分执行：停止成功、启动失败")

func runScServiceOp(ctx context.Context, name, op string) error {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch op {
	case "start":
		cmd = exec.CommandContext(cctx, "sc", "start", name)
	case "stop":
		cmd = exec.CommandContext(cctx, "sc", "stop", name)
	case "restart":
		out, err := exec.CommandContext(cctx, "sc", "stop", name).CombinedOutput()
		// 1062 = service not started; treat as success for restart semantics.
		if err != nil && !strings.Contains(string(out), "1062") {
			return fmt.Errorf("执行 sc stop %s 失败: %s", name, winExecDetail(out, err))
		}
		out, err = exec.CommandContext(cctx, "sc", "start", name).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w（sc stop %s 已成功，服务当前为停止态）: %s", errWinRestartPartial, name, winExecDetail(out, err))
		}
		return nil
	case "enable":
		// sc.exe requires the literal "start= auto" (space after =) as one token;
		// separate argv elements would drop it to "start" + "auto" and fail.
		cmd = exec.CommandContext(cctx, "sc", "config", name, "start= auto")
	case "disable":
		cmd = exec.CommandContext(cctx, "sc", "config", name, "start= disabled")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("执行 sc %s %s 失败: %s", op, name, winExecDetail(out, err))
	}
	return nil
}

func winExecDetail(out []byte, err error) string {
	msg := strings.TrimSpace(string(out))
	if msg == "" {
		return err.Error()
	}
	return fmt.Sprintf("%s (%v)", msg, err)
}

// triggerAsyncWindowsRestart fires `sc stop & sc start` in a detached child
// process so the Yamux response frame is written before the service goes down.
// The 500ms sleep covers frame flush + network transit; `timeout /t 2` between
// stop and start lets SCM finish teardown. NOTE: if the agent runs inside a
// job object without JOB_OBJECT_LIMIT_BREAKAWAY_OK, the child dies with it —
// documented deviation, deployers should use a wrapper service or scheduled
// task for the strictest self-restart guarantee.
func triggerAsyncWindowsRestart(name string) error {
	time.Sleep(500 * time.Millisecond)
	script := fmt.Sprintf("sc stop %s & timeout /t 2 /nobreak >nul & sc start %s", winEscPS(name), winEscPS(name))
	cmd := exec.Command("cmd", "/C", "start", "/MIN", "", "cmd", "/C", script)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }() // reap after agent death or before
	return nil
}

// service_logs: query System & Application logs for events of the service's
// own provider, plus Service Control Manager events whose message mentions the
// service name. Arbitrary message-wide search (Get-WinEvent -FilterMessage)
// is far slower, so provider filtering is server-side and message filtering
// client-side.
const winLogBatch = 200

func handleServiceLogsWindows(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	rawName, _ := req.Params["unit"].(string)
	if rawName == "" {
		rawName, _ = req.Params["service"].(string)
	}
	name, err := normalizeAndValidateServiceName(rawName)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	// P1-10：事件查询的 provider 同样解析回真实 SCM 名。
	name = resolveWinSCMName(name, winListServiceNames(ctx))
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

	// Most services log under their own provider name; System-log service
	// control events (7036 etc.) come from "Service Control Manager".
	var entries []ServiceLogEntry
	for _, logName := range []string{"Application", "System"} {
		provider := name
		if logName == "System" {
			provider = "Service Control Manager"
		}
		script := fmt.Sprintf(
			`Get-WinEvent -FilterHashtable @{Logname='%s'; ProviderName='%s'} -MaxEvents %d -ErrorAction SilentlyContinue | ConvertTo-Json -Depth 3`,
			logName, winEscPS(provider), winLogBatch)
		out, err := winRunPowerShell(ctx, windowsPowerShellTimeout, script)
		if err != nil || len(strings.TrimSpace(string(out))) == 0 {
			continue
		}
		for _, e := range ParseWindowsEventLogJSON(string(out)) {
			if logName == "System" && !strings.Contains(strings.ToLower(e.Message), strings.ToLower(name)) {
				continue // SCM events for *other* services — filter client-side
			}
			entries = append(entries, e)
		}
	}
	// Newest-first is what Get-WinEvent returns; cap to the requested limit.
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已加载 %s 的 %d 条日志", name, len(entries)),
		Data:   map[string]any{"service": name, "entries": entries, "total": len(entries)},
	}
}

// winEscPS escapes a string for safe embedding in single-quoted PowerShell.
func winEscPS(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// Windows SCM has no systemd unit files; these three actions return an explicit
// domain error (not the generic "platform unsupported" stub) so the web UI can
// explain why unit editing is unavailable while start/enable still work.
func winUnitUnsupported(action string) protocol.CommandResponse {
	return protocol.CommandResponse{
		OK:    false,
		Error: "Windows SCM 不支持 systemd unit 文件编辑（" + action + "），请使用启动方式（start_mode）控制服务",
	}
}

func handleServiceUnitReadWindows(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return winUnitUnsupported("service_unit_read")
}

func handleServiceUnitSaveWindows(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return winUnitUnsupported("service_unit_save")
}

func handleServiceUnitVerifyWindows(context.Context, protocol.CommandRequest, *CommandContext) protocol.CommandResponse {
	return winUnitUnsupported("service_unit_verify")
}
