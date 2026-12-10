package agent

// Master command handlers for runtime (容器/虚拟机运行时)：枚举引擎与实例、
// 拉取容器日志、启停/重启实例。Registered via init() so the frozen shared
// files (command.go / commands.go) never need modification.
//
// 防命令注入红线（与 pkg/protocol/runtime.go 契约一致）：
//   - 所有引擎调用一律固定 argv 数组，绝不 shell 拼接；
//   - 控制动作仅 start/stop/restart 三枚举（VM/PVE 引擎按语义安全映射，
//     停止一律走安全关机而非强杀，重启动作为各引擎原生 reboot 动词）；
//   - 实例 ID 一律先过 protocol.ValidateRuntimeInstanceID。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BP-Backplane/backplane/internal/topology"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand(protocol.ActionRuntimeList, handleRuntimeList)
	registerCommand(protocol.ActionRuntimeLogs, handleRuntimeLogs)
	registerCommand(protocol.ActionRuntimeControl, handleRuntimeControl)

	registerTimeout(protocol.ActionRuntimeList, 20*time.Second)
	registerTimeout(protocol.ActionRuntimeLogs, 15*time.Second)
	registerTimeout(protocol.ActionRuntimeControl, 60*time.Second)
}

const (
	// runtimeMaxLogsBytes 日志响应字节上限（64KB），超限截断并置 Truncated。
	runtimeMaxLogsBytes = 64 * 1024
	// runtimeLogsTailDefault 日志默认行数（请求 tail=0 或缺省时归一化为此值）。
	runtimeLogsTailDefault = 100
)

// ---- handleRuntimeList ----

// handleRuntimeList 枚举 5 引擎可用性/版本与容器/VM 实例列表。
// 单个引擎失败不影响整体（跳过即可），实例指标（stats）失败仅置 0。
func handleRuntimeList(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	result := collectRuntimeList(ctx)
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("runtime_list: %d 个引擎可用，%d 个实例", countRuntimeEnginesAvailable(result.Engines), len(result.Instances)),
		Data:   map[string]any{"runtime_list": result},
	}
}

// collectRuntimeList 依次探测引擎、抓版本、枚举实例、补容器资源指标。
// 暴露为包级函数便于单测注入假 runner/假 LookPath。
func collectRuntimeList(ctx context.Context) protocol.RuntimeListResult {
	result := protocol.RuntimeListResult{
		Engines:         make([]protocol.RuntimeEngineInfo, 0, len(runtimeEngines)),
		Instances:       []protocol.RuntimeInstance{},
		CollectedAtUnix: time.Now().Unix(),
	}
	for _, engine := range runtimeEngines {
		available := false
		if _, err := runtimeLookPath(engine); err == nil {
			available = true
		}
		version := ""
		if available {
			// 版本探测失败仅置空串，Available 仍为 true。
			version = runtimeVersionProber(ctx, engine)
		}
		result.Engines = append(result.Engines, protocol.RuntimeEngineInfo{
			Engine:    engine,
			Available: available,
			Version:   version,
		})
		if !available {
			continue
		}
		result.Instances = append(result.Instances, collectRuntimeInstances(ctx, engine)...)
	}
	// docker/podman：补充每容器资源指标（stats）。失败仅置 0，绝不整体失败。
	availableEngines := map[string]bool{}
	for _, e := range result.Engines {
		if e.Available {
			availableEngines[e.Engine] = true
		}
	}
	attachRuntimeStats(ctx, result.Instances, availableEngines)
	return result
}

// collectRuntimeInstances 按引擎类型枚举实例（复用 internal/topology 解析器）。
func collectRuntimeInstances(ctx context.Context, engine string) []protocol.RuntimeInstance {
	var guests []topology.GuestInstance
	var out []byte
	var err error
	switch engine {
	case protocol.RuntimeEngineDocker, protocol.RuntimeEnginePodman:
		out, err = runtimeExecRunner(ctx, engine, "ps", "-a", "--format", "{{json .}}")
		if err != nil {
			return nil
		}
		guests = topology.ParseContainerPSJSON(string(out))
	case protocol.RuntimeEngineVirsh:
		out, err = runtimeExecRunner(ctx, "virsh", "list", "--all")
		if err != nil {
			return nil
		}
		guests = topology.ParseVirshList(string(out))
	case protocol.RuntimeEngineQm:
		out, err = runtimeExecRunner(ctx, "qm", "list")
		if err != nil {
			return nil
		}
		guests = topology.ParseQMList(string(out))
	case protocol.RuntimeEnginePct:
		out, err = runtimeExecRunner(ctx, "pct", "list")
		if err != nil {
			return nil
		}
		guests = topology.ParsePCTList(string(out))
	}
	instances := make([]protocol.RuntimeInstance, 0, len(guests))
	for _, g := range guests {
		instances = append(instances, protocol.RuntimeInstance{
			ID:     g.VMID,
			Name:   g.Name,
			Engine: engine, // 按工具区分：docker 与 podman 各归各，不得混淆
			Status: g.Status,
		})
	}
	return instances
}

// attachRuntimeStats 对 docker/podman 实例追加 CPU/内存指标（`<tool> stats --no-stream`）。
// 任何失败（含整体命令失败）都只保持 0，绝不返回错误。availableEngines 为
// LookPath 探测结果，仅对可用引擎执行 stats（避免在缺引擎主机上空跑）。
func attachRuntimeStats(ctx context.Context, instances []protocol.RuntimeInstance, availableEngines map[string]bool) {
	for _, engine := range []string{protocol.RuntimeEngineDocker, protocol.RuntimeEnginePodman} {
		if !availableEngines[engine] {
			continue
		}
		out, err := runtimeExecRunner(ctx, engine, "stats", "--no-stream", "--format", "{{json .}}")
		if err != nil {
			continue
		}
		statsByName := parseRuntimeStats(string(out))
		for i := range instances {
			if instances[i].Engine != engine {
				continue
			}
			if st, ok := statsByName[instances[i].Name]; ok {
				instances[i].CPUPct = st.CPUPct
				instances[i].MemUsedMB = st.MemUsedMB
				instances[i].MemLimitMB = st.MemLimitMB
			}
		}
	}
}

// runtimeStats 一条 `stats --no-stream --format {{json .}}` 解析结果。
type runtimeStats struct {
	Name       string
	CPUPct     float64
	MemUsedMB  float64
	MemLimitMB float64
}

// parseRuntimeStats 解析 stats JSON 行：CPU 形如 "12.34%"，内存形如
// "1.23GiB / 4.00GiB"（docker 常用二进制单位，podman 亦用 MiB/GiB 或 KiB/MiB/GiB）。
// 取不到的字段保持 0。
func parseRuntimeStats(out string) map[string]runtimeStats {
	stats := map[string]runtimeStats{}
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var doc struct {
			Name      string `json:"Name"`
			CPUPerc   string `json:"CPUPerc"`
			MemUsage  string `json:"MemUsage"`
			Container string `json:"Container"`
		}
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			continue
		}
		name := doc.Name
		if name == "" {
			// 部分版本输出短 ID 字段（Container 或 ID）。
			name = doc.Container
		}
		if name == "" {
			continue
		}
		st := runtimeStats{
			Name:   name,
			CPUPct: parseRuntimePercent(doc.CPUPerc),
		}
		used, limit, _ := strings.Cut(doc.MemUsage, "/")
		st.MemUsedMB = parseRuntimeMemSizeMB(used)
		st.MemLimitMB = parseRuntimeMemSizeMB(limit)
		stats[name] = st
	}
	return stats
}

// parseRuntimePercent 解析 "12.34%" → 12.34；取不到返回 0。
func parseRuntimePercent(s string) float64 {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// parseRuntimeMemSizeMB 解析 "1.23GiB"/"256.00MiB"/"1.50GB"/"1024kB" → MB。
// 单位缺失视为 MB 本身；解析失败返回 0（不视为错误）。
func parseRuntimeMemSizeMB(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	// 分离数值前缀与单位后缀（单位大小写不敏感，含 docker 十进制 kB/MB/GB 与
	// podman 二进制 KiB/MiB/GiB，以及无单位（视为 MB 本身））。
	cut := 0
	for cut < len(s) {
		if (s[cut] >= '0' && s[cut] <= '9') || s[cut] == '.' || s[cut] == '-' || s[cut] == '+' {
			cut++
			continue
		}
		break
	}
	numStr := strings.TrimSpace(s[:cut])
	unit := strings.ToLower(strings.TrimSpace(s[cut:]))
	// docker stats 实测单位如 "22.82MiB"，也常见 "1.5GB"/"512kB"；
	// 末尾字母序列整体匹配单位（mib/gib/kib/b 单列）。
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil || v < 0 || numStr == "" {
		return 0
	}
	const (
		kiB = 1.0 / 1024.0
		MiB = 1.0
		GiB = 1024.0
		TiB = 1024.0 * 1024.0
	)
	var mult float64
	switch unit {
	case "", "mb":
		mult = MiB
	case "mib":
		mult = MiB
	case "kb":
		mult = kiB
	case "kib":
		mult = kiB
	case "b":
		mult = kiB / 1024.0
	case "gb":
		mult = GiB
	case "gib":
		mult = GiB
	case "tb":
		mult = TiB
	case "tib":
		mult = TiB
	default:
		return 0
	}
	return v * mult
}

func countRuntimeEnginesAvailable(engines []protocol.RuntimeEngineInfo) int {
	n := 0
	for _, e := range engines {
		if e.Available {
			n++
		}
	}
	return n
}

// ---- handleRuntimeLogs ----

// handleRuntimeLogs 拉取容器日志（仅 docker/podman）。
// 校验失败也返回 Data（含部分结果）以便前端展示具体拒绝原因。
func handleRuntimeLogs(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	var reqBody protocol.RuntimeLogsRequest
	runtimeDecodeRequest(req, &reqBody)

	if err := protocol.ValidateRuntimeLogsRequest(&reqBody); err != nil {
		result := protocol.RuntimeLogsResult{
			Engine:    reqBody.Engine,
			Container: reqBody.Container,
			Tail:      reqBody.Tail,
		}
		return protocol.CommandResponse{
			OK:    false,
			Error: err.Error(),
			Data:  map[string]any{"runtime_logs": result},
		}
	}

	tail := reqBody.Tail
	if tail == 0 {
		tail = runtimeLogsTailDefault
	}
	result := protocol.RuntimeLogsResult{
		Engine:    reqBody.Engine,
		Container: reqBody.Container,
		Tail:      tail,
	}

	out, runErr := runtimeExecRunner(ctx, reqBody.Engine, "logs", "--tail", strconv.Itoa(tail), reqBody.Container)
	raw := string(out)
	result.Truncated = len(raw) > runtimeMaxLogsBytes
	if result.Truncated {
		raw, _ = runtimeTruncateUTF8(raw, runtimeMaxLogsBytes)
	}
	result.Logs = raw
	if runErr != nil {
		return protocol.CommandResponse{
			OK:    false,
			Error: fmt.Sprintf("拉取 %s 容器 %s 日志失败: %v", reqBody.Engine, reqBody.Container, runErr),
			Data:  map[string]any{"runtime_logs": result},
		}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("拉取 %s 容器 %s 日志 %d 字节", reqBody.Engine, reqBody.Container, len(result.Logs)),
		Data:   map[string]any{"runtime_logs": result},
	}
}

// runtimeTruncateUTF8 将 s 按字节上限 maxBytes 截断并保证返回值恒为 valid UTF-8：
// 硬切点若落在多字节 rune 中间（截断点前是首字节、后是后续字节），从末字节
// 向前逐字节剥离非法尾部（最多 3 字节）直到 cut 为合法 UTF-8。
// 注意不可用 utf8.DecodeLastRuneInString 做回退：它对非法尾部只回退 1 字节，
// 剥完后 cut 仍非法（实测），必须循环剥离。
//
// 第二返回值：是否因回退丢弃了截断点处的不完整尾部 rune。
// len(s) <= maxBytes 时原样返回 (s, false)；cut 为合法 UTF-8 时返回 (cut, false)；
// cut 落在多字节 rune 中间（非法 UTF-8）时回退到完整 rune 边界并返回 (回退串, true)。
// Truncated 由调用方按 len(raw)>maxBytes 置位，与本返回值无关。
func runtimeTruncateUTF8(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	cut := s[:maxBytes]
	if utf8.ValidString(cut) {
		return cut, false
	}
	// 截断点落在某多字节 rune 内部：逐字节剥离非法尾部直到合法 UTF-8。
	for !utf8.ValidString(cut) && len(cut) > 0 {
		cut = cut[:len(cut)-1]
	}
	return cut, true
}

// ---- handleRuntimeControl ----

// handleRuntimeControl 对运行时实例执行 start/stop/restart。
// 命令构建为编译期静态 switch + 固定 argv 数组（无任何动态拼接）。
func handleRuntimeControl(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	var reqBody protocol.RuntimeControlRequest
	runtimeDecodeRequest(req, &reqBody)

	if err := protocol.ValidateRuntimeControlRequest(&reqBody); err != nil {
		result := protocol.RuntimeControlResult{
			Engine:   reqBody.Engine,
			Op:       reqBody.Op,
			Instance: reqBody.Instance,
			OK:       false,
			Message:  err.Error(),
		}
		return protocol.CommandResponse{
			OK:    false,
			Error: err.Error(),
			Data:  map[string]any{"runtime_control": result},
		}
	}

	argv, mapErr := runtimeControlArgv(reqBody.Engine, reqBody.Op, reqBody.Instance)
	result := protocol.RuntimeControlResult{
		Engine:   reqBody.Engine,
		Op:       reqBody.Op,
		Instance: reqBody.Instance,
	}
	if mapErr != nil {
		result.OK = false
		result.Message = mapErr.Error()
		return protocol.CommandResponse{
			OK:    false,
			Error: mapErr.Error(),
			Data:  map[string]any{"runtime_control": result},
		}
	}

	out, runErr := runtimeExecRunner(ctx, argv...)
	if runErr != nil {
		result.OK = false
		result.Message = runtimeFailureSummary(string(out), runErr)
		return protocol.CommandResponse{
			OK:    false,
			Error: result.Message,
			Data:  map[string]any{"runtime_control": result},
		}
	}
	result.OK = true
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("%s %s %s 执行成功", reqBody.Engine, reqBody.Op, reqBody.Instance),
		Data:   map[string]any{"runtime_control": result},
	}
}

// runtimeControlArgv 把 (engine, op, instance) 映射为固定 argv 数组。
// 映射为编译期静态 switch：docker/podman 动词原样透传；virsh 与 qm/pct 的
// 停止一律安全关机（shutdown），重启一律映射到各引擎原生 reboot 动词。
// 删除类动词永不在此出现（协议层已拒绝，此处双保险）。
func runtimeControlArgv(engine, op, instance string) ([]string, error) {
	if err := protocol.ValidateRuntimeOp(op); err != nil {
		return nil, err
	}
	switch engine {
	case protocol.RuntimeEngineDocker, protocol.RuntimeEnginePodman:
		switch op {
		case protocol.RuntimeOpStart:
			return []string{engine, "start", instance}, nil
		case protocol.RuntimeOpStop:
			return []string{engine, "stop", instance}, nil
		case protocol.RuntimeOpRestart:
			return []string{engine, "restart", instance}, nil
		}
	case protocol.RuntimeEngineVirsh:
		switch op {
		case protocol.RuntimeOpStart:
			return []string{"virsh", "start", instance}, nil
		case protocol.RuntimeOpStop:
			// 安全关机：绝不用强杀动词。
			return []string{"virsh", "shutdown", instance}, nil
		case protocol.RuntimeOpRestart:
			return []string{"virsh", "reboot", instance}, nil
		}
	case protocol.RuntimeEngineQm, protocol.RuntimeEnginePct:
		switch op {
		case protocol.RuntimeOpStart:
			return []string{engine, "start", instance}, nil
		case protocol.RuntimeOpStop:
			// qm/pct 原生停止动词是 shutdown（安全关机）。
			return []string{engine, "shutdown", instance}, nil
		case protocol.RuntimeOpRestart:
			// qm/pct 原生重启动作是 reboot 而非 restart。
			return []string{engine, "reboot", instance}, nil
		}
	}
	return nil, fmt.Errorf("无法映射引擎 %q 的动作 %q", engine, op)
}

// runtimeFailureSummary 生成失败摘要：优先引擎输出首行非空文本，回退 err。
func runtimeFailureSummary(out string, runErr error) string {
	summary := ""
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			summary = s
			break
		}
	}
	if summary == "" {
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			return runErr.Error()
		}
		return "命令执行失败"
	}
	return summary
}

// runtimeDecodeRequest 反序列化 req.Params → 目标结构体：
// 仓库习惯（参考 command_netprobe.go）：req.Params["request"] 非空则取其 JSON，
// 否则将整个 req.Params 视为请求体扁平 JSON。
func runtimeDecodeRequest(req protocol.CommandRequest, dst any) {
	if raw, ok := req.Params["request"]; ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, dst)
		}
		return
	}
	if len(req.Params) > 0 {
		if b, err := json.Marshal(req.Params); err == nil {
			_ = json.Unmarshal(b, dst)
		}
	}
}
