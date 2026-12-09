package protocol

import (
	"strings"
	"testing"
)

// 第3轮 Wave 1 冻结契约测试：枚举常量值、强校验纯函数正例/负例全覆盖。

func TestRuntimeActionConstants(t *testing.T) {
	if ActionRuntimeList != "runtime_list" {
		t.Errorf("ActionRuntimeList = %q", ActionRuntimeList)
	}
	if ActionRuntimeLogs != "runtime_logs" {
		t.Errorf("ActionRuntimeLogs = %q", ActionRuntimeLogs)
	}
	if ActionRuntimeControl != "runtime_control" {
		t.Errorf("ActionRuntimeControl = %q", ActionRuntimeControl)
	}
}

func TestRuntimeEngineConstants(t *testing.T) {
	cases := map[string]string{
		RuntimeEngineDocker: "docker",
		RuntimeEnginePodman: "podman",
		RuntimeEngineVirsh:  "virsh",
		RuntimeEngineQm:     "qm",
		RuntimeEnginePct:    "pct",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("引擎常量 %q != %q", got, want)
		}
	}
}

func TestRuntimeOpConstants(t *testing.T) {
	cases := map[string]string{
		RuntimeOpStart:   "start",
		RuntimeOpStop:    "stop",
		RuntimeOpRestart: "restart",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("控制动作常量 %q != %q", got, want)
		}
	}
}

func TestValidateRuntimeEngine(t *testing.T) {
	// 正例：5 枚举全过
	for _, ok := range []string{"docker", "podman", "virsh", "qm", "pct"} {
		if err := ValidateRuntimeEngine(ok); err != nil {
			t.Errorf("ValidateRuntimeEngine(%q) 应通过: %v", ok, err)
		}
	}
	// 负例：大小写敏感、空串、白名单外
	for _, bad := range []string{"Docker", "DOCKER", "", "k3s", "containerd", "nerdctl", "docker ", " docker"} {
		if err := ValidateRuntimeEngine(bad); err == nil {
			t.Errorf("ValidateRuntimeEngine(%q) 应拒绝", bad)
		} else if !strings.Contains(err.Error(), "非法运行时引擎") {
			t.Errorf("ValidateRuntimeEngine(%q) 错误文案异常: %v", bad, err)
		}
	}
}

func TestValidateRuntimeOp(t *testing.T) {
	// 正例：3 枚举全过
	for _, ok := range []string{"start", "stop", "restart"} {
		if err := ValidateRuntimeOp(ok); err != nil {
			t.Errorf("ValidateRuntimeOp(%q) 应通过: %v", ok, err)
		}
	}
	// 负例：高危动作与变体一律拒绝
	for _, bad := range []string{"rm", "destroy", "exec", "start ", "START", "", "kill", "pause", "unpause"} {
		if err := ValidateRuntimeOp(bad); err == nil {
			t.Errorf("ValidateRuntimeOp(%q) 应拒绝", bad)
		}
	}
}

func TestValidateRuntimeInstanceID(t *testing.T) {
	// 正例：字母/数字开头 + 常规合法字符
	for _, ok := range []string{
		"a", "abc123", "my-container", "web_01", "vm.100", "1x",
		strings.Repeat("a", 128), // 128 字符恰好上限
	} {
		if err := ValidateRuntimeInstanceID(ok); err != nil {
			t.Errorf("ValidateRuntimeInstanceID(%q) 应通过: %v", ok, err)
		}
	}
	// 负例：命令注入/危险字符/空白/CR/LF/超长/-开头
	bad := []string{
		"-rf",                    // "-" 开头（引擎选项注入）
		"; rm -rf /",             // shell 分号
		"a b",                    // 空格
		"$(id)",                  // 命令替换
		"a&&b",                   // &&
		"a|b",                    // 管道
		"a`id`",                  // 反引号
		"a\rb",                   // CR
		"a\nb",                   // LF
		"a\tb",                   // 制表符
		"",                       // 空串
		strings.Repeat("a", 129), // 129 字符超长
		"_abc",                   // 下划线开头
		".abc",                   // 点开头
		"a'b",                    // 单引号
		"a\"b",                   // 双引号
		"a>b",                    // 重定向
		"a;b",                    // 分号
	}
	for _, b := range bad {
		if err := ValidateRuntimeInstanceID(b); err == nil {
			t.Errorf("ValidateRuntimeInstanceID(%q) 应拒绝", b)
		} else if !strings.Contains(err.Error(), "非法实例 ID") {
			t.Errorf("ValidateRuntimeInstanceID(%q) 错误文案异常: %v", b, err)
		}
	}
}

func TestValidateRuntimeLogsRequest(t *testing.T) {
	// 正例：docker/podman + 合法 container + 合法 tail
	good := []*RuntimeLogsRequest{
		{Engine: "docker", Container: "web-01", Tail: 0}, // tail 0 通过（缺省语义）
		{Engine: "podman", Container: "db_2", Tail: 100},
		{Engine: "docker", Container: "a", Tail: 500},
		{Engine: "podman", Container: "a", Tail: 1},
	}
	for _, req := range good {
		if err := ValidateRuntimeLogsRequest(req); err != nil {
			t.Errorf("ValidateRuntimeLogsRequest(%+v) 应通过: %v", req, err)
		}
	}
	// tail 0 缺省语义约定：校验通过后由调用方归一化为 100（本函数不改写请求）；
	// 归一化常量为 runtimeDefaultLogsTail。
	if runtimeDefaultLogsTail != 100 {
		t.Errorf("runtimeDefaultLogsTail = %d，应为 100", runtimeDefaultLogsTail)
	}

	// 负例：VM 引擎不允许看日志
	for _, bad := range []*RuntimeLogsRequest{
		{Engine: "virsh", Container: "vm-100", Tail: 100},
		{Engine: "qm", Container: "100", Tail: 100},
		{Engine: "pct", Container: "101", Tail: 100},
	} {
		if err := ValidateRuntimeLogsRequest(bad); err == nil {
			t.Errorf("ValidateRuntimeLogsRequest(%+v) 应拒绝（VM 引擎不支持日志）", bad)
		}
	}
	// 负例：tail 越界与非法 engine/container
	bad := []*RuntimeLogsRequest{
		{Engine: "docker", Container: "web-01", Tail: -1},  // 负数拒绝
		{Engine: "docker", Container: "web-01", Tail: 501}, // 超上限拒绝
		{Engine: "docker", Container: "-rf", Tail: 100},    // container 注入拒绝
		{Engine: "k3s", Container: "web-01", Tail: 100},    // 白名单外引擎拒绝
	}
	for _, req := range bad {
		if err := ValidateRuntimeLogsRequest(req); err == nil {
			t.Errorf("ValidateRuntimeLogsRequest(%+v) 应拒绝", req)
		}
	}
	// nil 请求拒绝
	if err := ValidateRuntimeLogsRequest(nil); err == nil {
		t.Errorf("ValidateRuntimeLogsRequest(nil) 应拒绝")
	}
}

func TestValidateRuntimeControlRequest(t *testing.T) {
	// 正例：5 引擎 × 3 动作全组合 + 合法 instance
	for _, eng := range []string{"docker", "podman", "virsh", "qm", "pct"} {
		for _, op := range []string{"start", "stop", "restart"} {
			req := &RuntimeControlRequest{Engine: eng, Op: op, Instance: "web-01"}
			if err := ValidateRuntimeControlRequest(req); err != nil {
				t.Errorf("ValidateRuntimeControlRequest(%+v) 应通过: %v", req, err)
			}
		}
	}
	// 负例：非法引擎/动作/实例
	bad := []*RuntimeControlRequest{
		{Engine: "docker", Op: "rm", Instance: "web-01"},
		{Engine: "docker", Op: "destroy", Instance: "web-01"},
		{Engine: "docker", Op: "exec", Instance: "web-01"},
		{Engine: "k3s", Op: "start", Instance: "web-01"},
		{Engine: "", Op: "start", Instance: "web-01"},
		{Engine: "Docker", Op: "start", Instance: "web-01"},
		{Engine: "docker", Op: "start", Instance: "-rf"},
		{Engine: "docker", Op: "start", Instance: "; rm -rf /"},
	}
	for _, req := range bad {
		if err := ValidateRuntimeControlRequest(req); err == nil {
			t.Errorf("ValidateRuntimeControlRequest(%+v) 应拒绝", req)
		}
	}
	if err := ValidateRuntimeControlRequest(nil); err == nil {
		t.Errorf("ValidateRuntimeControlRequest(nil) 应拒绝")
	}
}

// TestRuntimeValidateErrorMessages 抽查错误文案包含中文关键语义（防止未来误改丢信息）。
func TestRuntimeValidateErrorMessages(t *testing.T) {
	err := ValidateRuntimeOp("rm")
	if !strings.Contains(err.Error(), "仅允许 start/stop/restart") {
		t.Errorf("op 错误文案缺少白名单说明: %v", err)
	}
}
