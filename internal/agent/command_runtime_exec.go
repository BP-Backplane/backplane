package agent

// 运行时引擎命令执行抽象层：把「如何跑一条引擎 CLI」收敛为包级可替换变量，
// 生产默认实现走 exec.CommandContext（固定 argv 数组，绝不做 shell 拼接），
// 单测注入假 runner/假 LookPath 验证行为（t.Cleanup 恢复原变量）。
//
// 返回值语义（统一约定）：
//   - output：命令的合并输出（stdout+stderr）。无论成功与否都尽量返回已捕获内容，
//     以支持「命令失败但仍需要 stdout 摘要」的场景（如 stats 失败取 0、control
//     失败取 stderr 摘要）；
//   - err：非 nil 表示命令执行失败（退出码非 0 / ctx 超时 / 无法启动）。

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// runtimeEngines 是 5 引擎白名单的有序列表（探测/枚举顺序即展示顺序）。
var runtimeEngines = []string{
	protocol.RuntimeEngineDocker,
	protocol.RuntimeEnginePodman,
	protocol.RuntimeEngineVirsh,
	protocol.RuntimeEngineQm,
	protocol.RuntimeEnginePct,
}

// runtimeExecRunner 执行一条引擎命令（固定 argv 数组）。默认实现用
// exec.CommandContext + CombinedOutput；单测可替换为假 runner。
var runtimeExecRunner func(ctx context.Context, argv ...string) ([]byte, error)

// runtimeLookPath 探测引擎 CLI 是否在 PATH 中。默认实现用 exec.LookPath；
// 单测可替换为假实现模拟「可用/不可用」两态。
var runtimeLookPath func(name string) (string, error)

// runtimeVersionProber 抓取引擎版本短摘要（如 "Docker version 24.0.7, build afdd53b"）。
// 默认实现走真实命令；失败时调用方保留 Available:true 且 Version 为空串
// （qm/pct 的 --version 在部分发行版缺失，不算不可用）。单测可替换。
var runtimeVersionProber func(ctx context.Context, engine string) string

func init() {
	runtimeExecRunner = func(ctx context.Context, argv ...string) ([]byte, error) {
		if len(argv) == 0 {
			return nil, errRuntimeEmptyArgv
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		return buf.Bytes(), err
	}
	runtimeLookPath = func(name string) (string, error) { return exec.LookPath(name) }
	runtimeVersionProber = func(ctx context.Context, engine string) string {
		out, err := runtimeExecRunner(ctx, engine, "--version")
		if err != nil {
			// 部分命令把版本打到 stderr 且退出码非 0：仍尝试取摘要。
			out, _ = runtimeExecRunner(ctx, engine, "version")
		}
		return runtimeVersionSummary(string(out))
	}
}

// errRuntimeEmptyArgv 标记空 argv 之类的调用方错误（非引擎退出码失败）。
var errRuntimeEmptyArgv = errors.New("空命令参数")

// runtimeVersionSummary 从版本命令输出中取首行非空文本（trim 后）作为摘要。
func runtimeVersionSummary(out string) string {
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			return s
		}
	}
	return ""
}
