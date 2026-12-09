// 容器与虚拟机运行时（Runtime）共享契约类型：第3轮 Wave 1 冻结，本文件类型只引用不修改（红线）。
//
// CommandResponse.Data 外层键名约定（Controller 冻结）：
//   - runtime_list    -> {"runtime_list": RuntimeListResult}
//   - runtime_logs    -> {"runtime_logs": RuntimeLogsResult}
//   - runtime_control -> {"runtime_control": RuntimeControlResult}
//
// 与 pkg/protocol/webservices.go 的关系：runtime_* 是节点侧运行时枚举/日志/控制 action；
// 控制动作仅 start/stop/restart 三枚举，rm/destroy/exec 等一律拒绝（见 ValidateRuntimeOp）。
// TS 对应类型见 web/src/types/backplane.ts 的 Runtime* / WebOverview* 分节。
package protocol

import (
	"fmt"
	"regexp"
)

// 运行时 action 名称常量。
const (
	// ActionRuntimeList 枚举本机容器/VM 运行时引擎与实例列表。
	ActionRuntimeList = "runtime_list"
	// ActionRuntimeLogs 拉取容器日志（仅 docker/podman）。
	ActionRuntimeLogs = "runtime_logs"
	// ActionRuntimeControl 对运行时实例执行 start/stop/restart。
	ActionRuntimeControl = "runtime_control"
)

// 运行时引擎常量（5 枚举白名单）。
const (
	RuntimeEngineDocker = "docker"
	RuntimeEnginePodman = "podman"
	RuntimeEngineVirsh  = "virsh"
	RuntimeEngineQm     = "qm"
	RuntimeEnginePct    = "pct"
)

// 运行时控制动作常量（仅 3 枚举，冻结：rm/destroy/exec 等永不入列）。
const (
	RuntimeOpStart   = "start"
	RuntimeOpStop    = "stop"
	RuntimeOpRestart = "restart"
)

// RuntimeEngineInfo 一个运行时引擎的可用性与版本信息。
type RuntimeEngineInfo struct {
	Engine    string `json:"engine"` // one of the RuntimeEngine* constants
	Available bool   `json:"available"`
	Version   string `json:"version"` // 引擎 CLI 版本输出摘要，不可用时为空串
}

// RuntimeInstance 一个运行中的容器/VM 实例。
type RuntimeInstance struct {
	ID         string  `json:"id"` // 引擎侧实例 ID（已过 ValidateRuntimeInstanceID 语义）
	Name       string  `json:"name"`
	Engine     string  `json:"engine"` // one of the RuntimeEngine* constants
	Status     string  `json:"status"` // 引擎原始状态串，如 "running" / "stopped"
	Image      string  `json:"image,omitempty"`
	CPUPct     float64 `json:"cpu_pct"`
	MemUsedMB  float64 `json:"mem_used_mb"`
	MemLimitMB float64 `json:"mem_limit_mb"` // 0 表示未设限
}

// RuntimeListResult ActionRuntimeList 的结果负载（外层键 "runtime_list"）。
type RuntimeListResult struct {
	Engines         []RuntimeEngineInfo `json:"engines"`
	Instances       []RuntimeInstance   `json:"instances"`
	CollectedAtUnix int64               `json:"collected_at_unix"`
}

// RuntimeLogsRequest ActionRuntimeLogs 请求体（外层键 "runtime_logs"）。
type RuntimeLogsRequest struct {
	Engine    string `json:"engine"` // 仅允许 docker/podman（VM 引擎不支持日志拉取）
	Container string `json:"container"`
	Tail      int    `json:"tail"` // 0 或缺省用 100；负数或 >500 拒绝
}

// RuntimeLogsResult ActionRuntimeLogs 的结果负载（外层键 "runtime_logs"）。
type RuntimeLogsResult struct {
	Engine    string `json:"engine"`
	Container string `json:"container"`
	Tail      int    `json:"tail"` // 实际生效的行数（缺省已归一化为 100）
	Logs      string `json:"logs"`
	Truncated bool   `json:"truncated"` // 日志因体积/行数被截断时为 true
}

// RuntimeControlRequest ActionRuntimeControl 请求体（外层键 "runtime_control"）。
type RuntimeControlRequest struct {
	Engine   string `json:"engine"` // 5 引擎枚举白名单
	Op       string `json:"op"`     // 仅 start/stop/restart
	Instance string `json:"instance"`
}

// RuntimeControlResult ActionRuntimeControl 的结果负载（外层键 "runtime_control"）。
type RuntimeControlResult struct {
	Engine   string `json:"engine"`
	Op       string `json:"op"`
	Instance string `json:"instance"`
	OK       bool   `json:"ok"`
	Message  string `json:"message,omitempty"` // 失败原因（已脱敏语义）；成功时为空串
}

// runtimeInstanceIDPattern 实例 ID 白名单正则：
// 首字符必须字母/数字，后续仅允许字母/数字/下划线/点/连字符，总长 1..128。
// 严格拒绝 "-" 开头（防被当作引擎选项，如 "-rf"）、任何 shell 危险字符、空白、CR/LF 与超长。
var runtimeInstanceIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// runtimeDefaultLogsTail 日志默认行数（tail 为 0 或缺省时生效）。
const runtimeDefaultLogsTail = 100

// runtimeMaxLogsTail 日志行数上限。
const runtimeMaxLogsTail = 500

// ValidateRuntimeEngine 校验引擎是否为 5 枚举白名单之一（大小写敏感，"Docker" 亦拒绝）。
// 防命令注入红线：调用方必须以固定 argv 数组调用引擎 CLI，绝不 shell 拼接。
func ValidateRuntimeEngine(engine string) error {
	switch engine {
	case RuntimeEngineDocker, RuntimeEnginePodman, RuntimeEngineVirsh, RuntimeEngineQm, RuntimeEnginePct:
		return nil
	default:
		return fmt.Errorf("非法运行时引擎 %q：仅允许 docker/podman/virsh/qm/pct", engine)
	}
}

// ValidateRuntimeOp 校验控制动作是否为 start/stop/restart 三枚举之一。
// rm/destroy/exec 等高危动作一律拒绝（红线：本面板永不暴露删除类控制）。
func ValidateRuntimeOp(op string) error {
	switch op {
	case RuntimeOpStart, RuntimeOpStop, RuntimeOpRestart:
		return nil
	default:
		return fmt.Errorf("非法控制动作 %q：仅允许 start/stop/restart，rm/destroy/exec 等一律拒绝", op)
	}
}

// ValidateRuntimeInstanceID 校验实例 ID 是否匹配 ^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$。
// 防命令注入红线：
//   - 严格拒绝 "-" 开头（防止注入引擎选项，如 "-rf"）、";"、"$()"、"&&"、管道、
//     反引号、空白、CR/LF 及任何正则外字符，超长（>128 字符）亦拒绝；
//   - 调用方必须将校验后的 ID 作为固定 argv 数组元素传给引擎 CLI，
//     绝不拼接进 shell 命令字符串。
func ValidateRuntimeInstanceID(id string) error {
	if !runtimeInstanceIDPattern.MatchString(id) {
		return fmt.Errorf("非法实例 ID %q：须匹配 ^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$（禁止危险字符/空白/CR/LF/超长，且不得以 - 开头）", id)
	}
	return nil
}

// ValidateRuntimeLogsRequest 校验日志拉取请求：
//   - engine 仅允许 docker/podman（virsh/qm/pct 无容器日志语义，一律拒绝）；
//   - tail 语义：0 或缺省用 100（调用方在校验通过后按此归一化），负数或 >500 拒绝；
//   - container 必须过 ValidateRuntimeInstanceID。
func ValidateRuntimeLogsRequest(req *RuntimeLogsRequest) error {
	if req == nil {
		return fmt.Errorf("runtime_logs 请求为空")
	}
	switch req.Engine {
	case RuntimeEngineDocker, RuntimeEnginePodman:
	default:
		return fmt.Errorf("非法日志引擎 %q：日志拉取仅支持 docker/podman（virsh/qm/pct 不允许）", req.Engine)
	}
	if req.Tail < 0 || req.Tail > runtimeMaxLogsTail {
		return fmt.Errorf("非法 tail=%d：0 或缺省用 100，负数或 >%d 拒绝", req.Tail, runtimeMaxLogsTail)
	}
	return ValidateRuntimeInstanceID(req.Container)
}

// ValidateRuntimeControlRequest 校验控制请求：依次校验 engine（5 枚举白名单）、
// op（3 枚举）、instance（ValidateRuntimeInstanceID）。
func ValidateRuntimeControlRequest(req *RuntimeControlRequest) error {
	if req == nil {
		return fmt.Errorf("runtime_control 请求为空")
	}
	if err := ValidateRuntimeEngine(req.Engine); err != nil {
		return err
	}
	if err := ValidateRuntimeOp(req.Op); err != nil {
		return err
	}
	return ValidateRuntimeInstanceID(req.Instance)
}
