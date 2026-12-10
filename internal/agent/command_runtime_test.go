package agent

// 单测通过注入假 runtimeExecRunner / runtimeLookPath / runtimeVersionProber
// 验证 runtime_* 处理器行为（t.Cleanup 恢复原变量，避免污染其他测试）。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// fakeRunner 按 argv[0]（工具名）分发假输出，每个工具维护输出队列：
// 第 N 次调用弹出一个输出（同一工具可区分 ps 与 stats 两次调用）。
type fakeRunner struct {
	byTool map[string][]string // tool -> 按调用序的输出队列
	calls  [][]string
	errs   map[string]error // tool -> 固定错误（一般不用，按队列内场景为准）
}

func (f *fakeRunner) run(ctx context.Context, argv ...string) ([]byte, error) {
	f.calls = append(f.calls, argv)
	if len(argv) == 0 {
		return nil, errors.New("空 argv")
	}
	if err, ok := f.errs[argv[0]]; ok {
		return nil, err
	}
	queue := f.byTool[argv[0]]
	if len(queue) > 0 {
		out := queue[0]
		f.byTool[argv[0]] = queue[1:]
		return []byte(out), nil
	}
	return nil, nil
}

// stubRuntimeExec 注入假 runner 并在测试结束恢复。
func stubRuntimeExec(t *testing.T, f *fakeRunner) {
	t.Helper()
	orig := runtimeExecRunner
	runtimeExecRunner = f.run
	t.Cleanup(func() { runtimeExecRunner = orig })
}

// ---- parseRuntimeStats：docker / podman 内存与 CPU 格式 ----

func TestParseRuntimeStatsDockerAndPodman(t *testing.T) {
	// docker 风格：二进制单位 GiB
	dockerOut := `{"Name":"web1","CPUPerc":"1.23%","MemUsage":"1.23GiB / 4.00GiB","MemPerc":"30.75%"}` + "\n" +
		`{"Name":"api2","CPUPerc":"0.00%","MemUsage":"512MiB / 1GiB"}` + "\n"
	stats := parseRuntimeStats(dockerOut)
	if len(stats) != 2 {
		t.Fatalf("期望 2 条 stats，实际 %d: %v", len(stats), stats)
	}
	if stats["web1"].CPUPct != 1.23 {
		t.Errorf("web1 CPUPct = %v, 期望 1.23", stats["web1"].CPUPct)
	}
	if stats["web1"].MemUsedMB != 1.23*1024 {
		t.Errorf("web1 MemUsedMB = %v, 期望 %v", stats["web1"].MemUsedMB, 1.23*1024)
	}
	if stats["web1"].MemLimitMB != 4.00*1024 {
		t.Errorf("web1 MemLimitMB = %v, 期望 %v", stats["web1"].MemLimitMB, 4.00*1024)
	}
	// 无 "/" 限额 → limit 0
	if stats["api2"].MemUsedMB != 512 {
		t.Errorf("api2 MemUsedMB = %v, 期望 512", stats["api2"].MemUsedMB)
	}
	if stats["api2"].MemLimitMB != 1024 {
		t.Errorf("api2 MemLimitMB = %v, 期望 1024", stats["api2"].MemLimitMB)
	}

	// podman 风格：MiB 单位 + 部分字段缺失 → 取不到填 0 不失败
	podmanOut := `{"Name":"ct-101","CPUPerc":"42.50%","MemUsage":"256.00MiB"}` + "\n" +
		`not-json-garbage` + "\n"
	stats = parseRuntimeStats(podmanOut)
	if len(stats) != 1 {
		t.Fatalf("期望 1 条 stats（跳过垃圾行），实际 %d", len(stats))
	}
	if stats["ct-101"].CPUPct != 42.50 || stats["ct-101"].MemUsedMB != 256 || stats["ct-101"].MemLimitMB != 0 {
		t.Errorf("ct-101 解析错误: %+v", stats["ct-101"])
	}

	// 完全病态输入 → 空结果、零值，不 panic
	for _, in := range []string{"", "  ", "{}", `{"CPUPerc":"abc%","MemUsage":"xx/yy"}`} {
		got := parseRuntimeStats(in)
		for _, st := range got {
			if st.CPUPct != 0 || st.MemUsedMB != 0 || st.MemLimitMB != 0 {
				t.Errorf("病态输入应全 0，实际 %+v（输入 %q）", st, in)
			}
		}
	}
}

// ---- collectRuntimeList：5 引擎 LookPath 两态 + Engine 区分 + stats 挂载 ----

func TestCollectRuntimeListAllEnginesAvailable(t *testing.T) {
	origLook := runtimeLookPath
	origProbe := runtimeVersionProber
	runtimeLookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	runtimeVersionProber = func(_ context.Context, engine string) string { return engine + " 1.0" }
	t.Cleanup(func() { runtimeLookPath = origLook; runtimeVersionProber = origProbe })

	f := &fakeRunner{byTool: map[string][]string{
		"docker": {"{\"ID\":\"abc123\",\"Names\":\"web1\",\"State\":\"running\"}",
			"{\"Name\":\"web1\",\"CPUPerc\":\"2.00%\",\"MemUsage\":\"100MiB / 1GiB\"}"},
		"podman": {"{\"ID\":\"de456\",\"Names\":\"\",\"State\":\"exited\"}",
			"{\"Name\":\"de456\",\"CPUPerc\":\"0.50%\",\"MemUsage\":\"10MiB\"}"},
		"virsh": {" Id    Name    State\n--    ----    -----\n 0     vm1     running\n 1     vm2     shut off\n", ""},
		"qm":    {"VMID NAME STATUS MEM\n 100 web  running 512\n", ""},
		"pct":   {"VMID STATUS NAME\n 201 running ct-web\n", ""},
	}}
	stubRuntimeExec(t, f)

	result := collectRuntimeList(context.Background())

	if len(result.Engines) != 5 {
		t.Fatalf("期望 5 引擎条目，实际 %d", len(result.Engines))
	}
	for _, e := range result.Engines {
		if !e.Available || e.Version == "" {
			t.Errorf("引擎 %s 应 Available 且有版本: %+v", e.Engine, e)
		}
	}

	byEngine := map[string][]protocol.RuntimeInstance{}
	for _, inst := range result.Instances {
		byEngine[inst.Engine] = append(byEngine[inst.Engine], inst)
	}
	// docker 与 podman 的 Engine 字段必须严格区分，不得混淆
	if len(byEngine["docker"]) != 1 || byEngine["docker"][0].ID != "abc123" || byEngine["docker"][0].Name != "web1" {
		t.Errorf("docker 实例错误: %+v", byEngine["docker"])
	}
	if len(byEngine["podman"]) != 1 || byEngine["podman"][0].ID != "de456" || byEngine["podman"][0].Status != "exited" {
		t.Errorf("podman 实例错误: %+v", byEngine["podman"])
	}
	if len(byEngine["virsh"]) != 2 || byEngine["virsh"][0].ID != "0" || byEngine["virsh"][1].Status != "stopped" {
		t.Errorf("virsh 实例错误: %+v", byEngine["virsh"])
	}
	if len(byEngine["qm"]) != 1 || byEngine["qm"][0].ID != "100" || byEngine["qm"][0].Status != "running" {
		t.Errorf("qm 实例错误: %+v", byEngine["qm"])
	}
	if len(byEngine["pct"]) != 1 || byEngine["pct"][0].ID != "201" || byEngine["pct"][0].Name != "ct-web" {
		t.Errorf("pct 实例错误: %+v", byEngine["pct"])
	}

	// stats 挂载：docker 容器取到 CPU/内存；podman 容器按 Name 匹配
	for _, inst := range byEngine["docker"] {
		if inst.CPUPct != 2.00 || inst.MemUsedMB != 100 || inst.MemLimitMB != 1024 {
			t.Errorf("docker 实例 stats 错误: %+v", inst)
		}
	}
	if result.CollectedAtUnix <= 0 {
		t.Errorf("CollectedAtUnix 应 >0，实际 %d", result.CollectedAtUnix)
	}

	// 断言固定 argv 数组调用（绝不 shell 拼接）
	assertRuntimeCall(t, f.calls, []string{"docker", "ps", "-a", "--format", "{{json .}}"})
	assertRuntimeCall(t, f.calls, []string{"podman", "ps", "-a", "--format", "{{json .}}"})
	assertRuntimeCall(t, f.calls, []string{"virsh", "list", "--all"})
	assertRuntimeCall(t, f.calls, []string{"qm", "list"})
	assertRuntimeCall(t, f.calls, []string{"pct", "list"})
	assertRuntimeCall(t, f.calls, []string{"docker", "stats", "--no-stream", "--format", "{{json .}}"})
	assertRuntimeCall(t, f.calls, []string{"podman", "stats", "--no-stream", "--format", "{{json .}}"})
}

func TestCollectRuntimeListNoEnginesAvailable(t *testing.T) {
	origLook := runtimeLookPath
	origProbe := runtimeVersionProber
	runtimeLookPath = func(name string) (string, error) {
		return "", &os.PathError{Op: "lookpath", Path: name, Err: errors.New("not found")}
	}
	runtimeVersionProber = func(_ context.Context, engine string) string {
		t.Errorf("不可用引擎不应探测版本: %s", engine)
		return ""
	}
	t.Cleanup(func() { runtimeLookPath = origLook; runtimeVersionProber = origProbe })

	f := &fakeRunner{byTool: map[string][]string{}}
	stubRuntimeExec(t, f)

	result := collectRuntimeList(context.Background())
	if len(result.Engines) != 5 {
		t.Fatalf("期望 5 引擎条目，实际 %d", len(result.Engines))
	}
	for _, e := range result.Engines {
		if e.Available || e.Version != "" {
			t.Errorf("引擎 %s 应不可用且版本为空: %+v", e.Engine, e)
		}
	}
	if len(result.Instances) != 0 {
		t.Errorf("无引擎时不应有实例: %+v", result.Instances)
	}
	if len(f.calls) != 0 {
		t.Errorf("无引擎时不应执行任何命令: %v", f.calls)
	}
}

func TestCollectRuntimeListStatsFailureKeepsZero(t *testing.T) {
	origLook := runtimeLookPath
	origProbe := runtimeVersionProber
	runtimeLookPath = func(name string) (string, error) {
		if name == "docker" {
			return "/usr/bin/docker", nil
		}
		return "", errors.New("not found")
	}
	runtimeVersionProber = func(_ context.Context, engine string) string { return "" }
	t.Cleanup(func() { runtimeLookPath = origLook; runtimeVersionProber = origProbe })

	// 手写假 runner：ps 返回实例，stats 返回错误（stats 失败仅置 0 不失败）。
	f := &fakeRunner{}
	origRun := runtimeExecRunner
	queued := func(_ context.Context, argv ...string) ([]byte, error) {
		f.calls = append(f.calls, argv)
		if argv[0] == "docker" && len(argv) > 1 && argv[1] == "stats" {
			return nil, errors.New("stats 超时")
		}
		return []byte("{\"ID\":\"abc\",\"Names\":\"web1\",\"State\":\"running\"}"), nil
	}
	runtimeExecRunner = queued
	t.Cleanup(func() { runtimeExecRunner = origRun })

	result := collectRuntimeList(context.Background())
	if len(result.Instances) != 1 {
		t.Fatalf("期望 1 实例，实际 %d", len(result.Instances))
	}
	inst := result.Instances[0]
	if inst.CPUPct != 0 || inst.MemUsedMB != 0 || inst.MemLimitMB != 0 {
		t.Errorf("stats 失败应全 0 不失败，实际 %+v", inst)
	}
}

// ---- handleRuntimeLogs ----

func TestHandleRuntimeLogsTailNormalizedTo100(t *testing.T) {
	f := &fakeRunner{byTool: map[string][]string{"docker": {"line1\nline2\n"}}}
	stubRuntimeExec(t, f)

	req := protocol.CommandRequest{
		Action: protocol.ActionRuntimeLogs,
		Params: map[string]any{"engine": "docker", "container": "web1", "tail": 0},
	}
	resp := handleRuntimeLogs(context.Background(), req, nil)
	if !resp.OK {
		t.Fatalf("期望 OK，实际 %+v", resp)
	}
	result := resp.Data["runtime_logs"].(protocol.RuntimeLogsResult)
	if result.Tail != 100 {
		t.Errorf("tail=0 应归一化为 100，实际 %d", result.Tail)
	}
	if result.Logs != "line1\nline2\n" {
		t.Errorf("日志内容错误: %q", result.Logs)
	}
	assertRuntimeCall(t, f.calls, []string{"docker", "logs", "--tail", "100", "web1"})
}

func TestHandleRuntimeLogsTruncation(t *testing.T) {
	big := strings.Repeat("x", runtimeMaxLogsBytes+1024)
	f := &fakeRunner{byTool: map[string][]string{"podman": {big}}}
	stubRuntimeExec(t, f)

	req := protocol.CommandRequest{
		Action: protocol.ActionRuntimeLogs,
		Params: map[string]any{"engine": "podman", "container": "ct-1", "tail": 50},
	}
	resp := handleRuntimeLogs(context.Background(), req, nil)
	if !resp.OK {
		t.Fatalf("期望 OK，实际 %+v", resp)
	}
	result := resp.Data["runtime_logs"].(protocol.RuntimeLogsResult)
	if !result.Truncated || len(result.Logs) != runtimeMaxLogsBytes {
		t.Errorf("超 64KB 应截断且 Truncated=true：len=%d truncated=%v", len(result.Logs), result.Truncated)
	}
	assertRuntimeCall(t, f.calls, []string{"podman", "logs", "--tail", "50", "ct-1"})
}

// 多字节 UTF-8 日志恰好跨越 64KB 边界：截断后必须回退到完整 rune 边界，
// Logs 恒为 valid UTF-8 且 Truncated=true（旧实现按字节硬切会切出非法 UTF-8）。
func TestHandleRuntimeLogsTruncationUTF8Boundary(t *testing.T) {
	// "中" 占 3 字节：ASCII 前缀恰好凑满 64*1024 字节，其后紧跟一个
	// 被截断点切进中间的 3 字节 CJK 字符。
	var sb strings.Builder
	sb.WriteString(strings.Repeat("a", runtimeMaxLogsBytes))
	sb.WriteString("中")
	sb.WriteString(strings.Repeat("x", 1024))
	big := sb.String()
	f := &fakeRunner{byTool: map[string][]string{"docker": {big}}}
	stubRuntimeExec(t, f)

	req := protocol.CommandRequest{
		Action: protocol.ActionRuntimeLogs,
		Params: map[string]any{"engine": "docker", "container": "web1", "tail": 100},
	}
	resp := handleRuntimeLogs(context.Background(), req, nil)
	if !resp.OK {
		t.Fatalf("期望 OK，实际 %+v", resp)
	}
	result := resp.Data["runtime_logs"].(protocol.RuntimeLogsResult)
	if !result.Truncated {
		t.Errorf("超 64KB 应置 Truncated=true")
	}
	if !utf8.ValidString(result.Logs) {
		t.Errorf("截断后 Logs 非 valid UTF-8（len=%d）", len(result.Logs))
	}
	if len(result.Logs) > runtimeMaxLogsBytes {
		t.Errorf("截断后长度 %d 超过上限 %d", len(result.Logs), runtimeMaxLogsBytes)
	}
	if len(result.Logs) != runtimeMaxLogsBytes {
		t.Errorf("ASCII 前缀恰满 64KB、截断点恰在 rune 边界，不应回退: len=%d", len(result.Logs))
	}
}

// 同样构造 handler 级用例，但把截断点切进 CJK 字符内部（回退 1 字节），
// 验证 handleRuntimeLogs 全链路下 Logs 仍为 valid UTF-8 且 Truncated=true。
func TestHandleRuntimeLogsTruncationUTF8MidRune(t *testing.T) {
	// max-1 字节 ASCII + 3 字节 "中"：截断点（max 处）落在 "中" 的第 2 字节之后
	//（cut = ASCII + "中" 首 2 字节，非法）→ 应回退 1 字节到 max-1。
	var sb strings.Builder
	sb.WriteString(strings.Repeat("a", runtimeMaxLogsBytes-1))
	sb.WriteString("中")
	sb.WriteString(strings.Repeat("x", 1024))
	big := sb.String() // (max-1)+3+1024 > max，截断点 = 第 65536 字节 = "中" 的第 3 字节前，回退后 max-1
	f := &fakeRunner{byTool: map[string][]string{"docker": {big}}}
	stubRuntimeExec(t, f)

	req := protocol.CommandRequest{
		Action: protocol.ActionRuntimeLogs,
		Params: map[string]any{"engine": "docker", "container": "web1", "tail": 100},
	}
	resp := handleRuntimeLogs(context.Background(), req, nil)
	if !resp.OK {
		t.Fatalf("期望 OK，实际 %+v", resp)
	}
	result := resp.Data["runtime_logs"].(protocol.RuntimeLogsResult)
	if !result.Truncated {
		t.Errorf("超 64KB 应置 Truncated=true")
	}
	if !utf8.ValidString(result.Logs) {
		t.Errorf("截断切进 rune 内部后 Logs 非 valid UTF-8（len=%d）", len(result.Logs))
	}
	if len(result.Logs) != runtimeMaxLogsBytes-1 {
		t.Errorf("应回退到 %d 字节完整 rune 边界，实际 len=%d", runtimeMaxLogsBytes-1, len(result.Logs))
	}
}

// runtimeTruncateUTF8 直测：rune 边界回退、ASCII 边界不回退、未超限原样返回。
func TestRuntimeTruncateUTF8(t *testing.T) {
	// 未超限：原样返回且 Truncated 信号为 false。
	if got, tr := runtimeTruncateUTF8("abc", 10); got != "abc" || tr {
		t.Errorf("未超限应原样返回: %q %v", got, tr)
	}
	// ASCII 恰好切在边界：不回退。
	if got, tr := runtimeTruncateUTF8(strings.Repeat("a", 100), 64); got != strings.Repeat("a", 64) || tr {
		t.Errorf("ASCII 边界不应回退: len=%d tr=%v", len(got), tr)
	}
	// 3 字节 CJK：maxBytes=66 恰在 rune 边界（66=22×3）→ 不回退。
	big := strings.Repeat("中", 30) + strings.Repeat("x", 100)
	gotEdge, trEdge := runtimeTruncateUTF8(big, 66)
	if gotEdge != big[:66] || trEdge || !utf8.ValidString(gotEdge) {
		t.Errorf("rune 边界截断不应回退且 tr=false: len=%d tr=%v", len(gotEdge), trEdge)
	}
	// maxBytes=65 切进第 22 个 "中" 内部（65 = 21×3 + 2）→ 回退 2 字节到 63。
	got, tr := runtimeTruncateUTF8(big, 65)
	if !utf8.ValidString(got) || len(got) != 63 || !tr || got != big[:63] {
		t.Errorf("应回退到 63 字节完整 rune 边界且 tr=true: len=%d valid=%v tr=%v", len(got), utf8.ValidString(got), tr)
	}
	// 4 字节 emoji：maxBytes=70 = 17×4 + 2 切进第 18 个 emoji 内部 → 回退 2 字节到 68。
	big4 := strings.Repeat("\U0001F600", 20) // 每个 4 字节
	got4, tr4 := runtimeTruncateUTF8(big4, 70)
	if !utf8.ValidString(got4) || len(got4) != 68 || !tr4 || got4 != big4[:68] {
		t.Errorf("4 字节 rune 应回退到 68 字节且 tr=true: len=%d valid=%v tr=%v", len(got4), utf8.ValidString(got4), tr4)
	}
	// 合法 UTF-8 边界截断：不回退且 tr=false。
	gotOk, trOk := runtimeTruncateUTF8(big4, 68) // 恰在 rune 边界
	if gotOk != big4[:68] || trOk {
		t.Errorf("rune 边界截断不应回退且 tr=false: len=%d tr=%v", len(gotOk), trOk)
	}
}

func TestHandleRuntimeLogsRejectsBadContainers(t *testing.T) {
	bad := []string{
		"-rf",
		"a;b",
		"$(x)",
		"a b",
		"a\r\nb",
		"a\nb",
		strings.Repeat("a", 129),
	}
	for _, container := range bad {
		f := &fakeRunner{byTool: map[string][]string{}}
		stubRuntimeExec(t, f)
		req := protocol.CommandRequest{
			Action: protocol.ActionRuntimeLogs,
			Params: map[string]any{"request": map[string]any{"engine": "docker", "container": container, "tail": 10}},
		}
		resp := handleRuntimeLogs(context.Background(), req, nil)
		if resp.OK {
			t.Errorf("container=%q 应被拒绝", container)
		}
		if _, ok := resp.Data["runtime_logs"]; !ok {
			t.Errorf("container=%q 拒绝时 Data 仍应带 runtime_logs 部分结果", container)
		}
		if len(f.calls) != 0 {
			t.Errorf("container=%q 拒绝时不应执行任何命令: %v", container, f.calls)
		}
	}
}

func TestHandleRuntimeLogsRejectsVMEngine(t *testing.T) {
	f := &fakeRunner{byTool: map[string][]string{}}
	stubRuntimeExec(t, f)
	for _, engine := range []string{"virsh", "qm", "pct", "kubernetes"} {
		req := protocol.CommandRequest{
			Action: protocol.ActionRuntimeLogs,
			Params: map[string]any{"engine": engine, "container": "web1", "tail": 10},
		}
		if resp := handleRuntimeLogs(context.Background(), req, nil); resp.OK {
			t.Errorf("engine=%q 不应支持日志拉取", engine)
		}
	}
}

// ---- handleRuntimeControl：argv 映射锁定 ----

func TestHandleRuntimeControlArgvMapping(t *testing.T) {
	cases := []struct {
		engine   string
		op       string
		instance string
		want     []string
	}{
		{"docker", "start", "web1", []string{"docker", "start", "web1"}},
		{"docker", "stop", "web1", []string{"docker", "stop", "web1"}},
		{"docker", "restart", "web1", []string{"docker", "restart", "web1"}},
		{"podman", "stop", "web1", []string{"podman", "stop", "web1"}},
		{"virsh", "start", "vm1", []string{"virsh", "start", "vm1"}},
		// virsh 停止必须安全关机，绝不强杀
		{"virsh", "stop", "vm1", []string{"virsh", "shutdown", "vm1"}},
		{"virsh", "restart", "vm1", []string{"virsh", "reboot", "vm1"}},
		{"qm", "start", "100", []string{"qm", "start", "100"}},
		{"qm", "stop", "100", []string{"qm", "shutdown", "100"}},
		// qm/pct 原生重启动作是 reboot 而非 restart —— 必须锁定
		{"qm", "restart", "100", []string{"qm", "reboot", "100"}},
		{"pct", "start", "201", []string{"pct", "start", "201"}},
		{"pct", "stop", "201", []string{"pct", "shutdown", "201"}},
		{"pct", "restart", "201", []string{"pct", "reboot", "201"}},
	}
	for _, tc := range cases {
		f := &fakeRunner{byTool: map[string][]string{}}
		stubRuntimeExec(t, f)
		req := protocol.CommandRequest{
			Action: protocol.ActionRuntimeControl,
			Params: map[string]any{"request": map[string]any{"engine": tc.engine, "op": tc.op, "instance": tc.instance}},
		}
		resp := handleRuntimeControl(context.Background(), req, nil)
		if !resp.OK {
			t.Fatalf("%s %s %s 期望 OK，实际 %+v", tc.engine, tc.op, tc.instance, resp)
		}
		result := resp.Data["runtime_control"].(protocol.RuntimeControlResult)
		if !result.OK || result.Engine != tc.engine || result.Op != tc.op || result.Instance != tc.instance {
			t.Errorf("结果负载错误: %+v", result)
		}
		if len(f.calls) != 1 || !equalRuntimeArgv(f.calls[0], tc.want) {
			t.Errorf("%s %s argv = %v, 期望 %v", tc.engine, tc.op, f.calls, tc.want)
		}
	}
}

func TestHandleRuntimeControlRejectsDangerousOps(t *testing.T) {
	for _, op := range []string{"rm", "destroy", "exec", "kill", ""} {
		f := &fakeRunner{byTool: map[string][]string{}}
		stubRuntimeExec(t, f)
		req := protocol.CommandRequest{
			Action: protocol.ActionRuntimeControl,
			Params: map[string]any{"engine": "docker", "op": op, "instance": "web1"},
		}
		resp := handleRuntimeControl(context.Background(), req, nil)
		if resp.OK {
			t.Errorf("op=%q 应被拒绝", op)
		}
		if len(f.calls) != 0 {
			t.Errorf("op=%q 拒绝时不应执行任何命令: %v", op, f.calls)
		}
	}
}

func TestHandleRuntimeControlRejectsBadInstancesAndEngines(t *testing.T) {
	cases := []struct{ engine, instance string }{
		{"docker", "-rf"},
		{"virsh", "$(x)"},
		{"qm", "a b"},
		{"pct", "a\r\nb"},
		{"podman", strings.Repeat("a", 129)},
		{"kubernetes", "web1"},
		{"", "web1"},
	}
	for _, tc := range cases {
		f := &fakeRunner{byTool: map[string][]string{}}
		stubRuntimeExec(t, f)
		req := protocol.CommandRequest{
			Action: protocol.ActionRuntimeControl,
			Params: map[string]any{"engine": tc.engine, "op": "stop", "instance": tc.instance},
		}
		resp := handleRuntimeControl(context.Background(), req, nil)
		if resp.OK {
			t.Errorf("engine=%q instance=%q 应被拒绝", tc.engine, tc.instance)
		}
		result, ok := resp.Data["runtime_control"].(protocol.RuntimeControlResult)
		if !ok || result.OK {
			t.Errorf("engine=%q instance=%q 结果负载应 OK:false: %+v", tc.engine, tc.instance, resp.Data)
		}
		if len(f.calls) != 0 {
			t.Errorf("拒绝时不应执行命令: %v", f.calls)
		}
	}
}

func TestHandleRuntimeControlEngineFailureMessage(t *testing.T) {
	origRun := runtimeExecRunner
	runtimeExecRunner = func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte("Error: no such container web1\n"), errors.New("exit status 1")
	}
	t.Cleanup(func() { runtimeExecRunner = origRun })

	req := protocol.CommandRequest{
		Action: protocol.ActionRuntimeControl,
		Params: map[string]any{"engine": "docker", "op": "stop", "instance": "web1"},
	}
	resp := handleRuntimeControl(context.Background(), req, nil)
	if resp.OK {
		t.Fatalf("期望失败")
	}
	result := resp.Data["runtime_control"].(protocol.RuntimeControlResult)
	if result.OK || !strings.Contains(result.Message, "no such container") {
		t.Errorf("失败 Message 应带引擎 stderr 摘要: %+v", result)
	}
}

// ---- 注册与超时断言 ----

func TestRuntimeCommandsRegisteredWithTimeouts(t *testing.T) {
	cases := []struct {
		action string
		want   time.Duration
	}{
		{protocol.ActionRuntimeList, 20 * time.Second},
		{protocol.ActionRuntimeLogs, 15 * time.Second},
		{protocol.ActionRuntimeControl, 60 * time.Second},
	}
	for _, tc := range cases {
		if _, ok := lookupCommand(tc.action); !ok {
			t.Errorf("action %q 未注册", tc.action)
		}
		if got := commandTimeoutFor(tc.action); got != tc.want {
			t.Errorf("action %q 超时应为 %v，实际 %v", tc.action, tc.want, got)
		}
	}
}

// ---- 静态源码检查：防 shell 拼接与高危动词 ----

func TestRuntimeSourcesNoShellConcat(t *testing.T) {
	dir := "."
	files := []string{"command_runtime.go", "command_runtime_exec.go"}
	forbidden := []string{`"-c"`, `"sh"`, `"sh -c"`, `"destroy"`, "syscall", `os/exec\"; exec.Command(\"sh`}
	for _, name := range files {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", name, err)
		}
		src := string(b)
		for _, word := range forbidden {
			if strings.Contains(src, word) {
				t.Errorf("%s 不得包含 %s", name, word)
			}
		}
		if strings.Contains(src, `exec.Command("`) && !strings.Contains(src, "exec.CommandContext") {
			t.Errorf("%s 不得使用无 ctx 的 exec.Command", name)
		}
	}
}

// ---- helpers ----

func equalRuntimeArgv(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func assertRuntimeCall(t *testing.T, calls [][]string, want []string) {
	t.Helper()
	for _, c := range calls {
		if equalRuntimeArgv(c, want) {
			return
		}
	}
	t.Errorf("未观察到期望调用 %v，实际调用集: %v", want, calls)
}
