// Command bpctl is a zero-dependency CLI control plane for Backplane.
// It talks to the Master HTTP API with net/http + encoding/json only,
// is designed to be driven by AI coding agents, and emits either compact
// JSON (--json) or human-readable text on stdout. Errors go to stderr
// with a non-zero exit code.
package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// cli bundles the runtime context for a single invocation.
type cli struct {
	baseURL string
	token   string
	client  *http.Client
	jsonOut bool
	stdout  io.Writer
	stderr  io.Writer
}

// defaultBaseURL is used unless overridden by --url / BPCTL_URL.
const defaultBaseURL = "http://127.0.0.1:8080"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes bpctl with the given argv (without the program name) and
// returns the process exit code. stdout/stderr are injected for testing.
func run(argv []string, stdout, stderr io.Writer) int {
	var (
		rawURL  string
		rawTok  string
		rest    []string
		jsonOut bool
	)
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "--json":
			jsonOut = true
		case strings.HasPrefix(a, "--url="):
			rawURL = strings.TrimPrefix(a, "--url=")
		case a == "--url":
			if i+1 < len(argv) {
				i++
				rawURL = argv[i]
			}
		case strings.HasPrefix(a, "--token="):
			rawTok = strings.TrimPrefix(a, "--token=")
		case a == "--token":
			if i+1 < len(argv) {
				i++
				rawTok = argv[i]
			}
		default:
			rest = append(rest, a)
		}
	}

	if len(rest) == 0 {
		printUsage(stderr)
		return 2
	}

	base := rawURL
	if base == "" {
		base = os.Getenv("BPCTL_URL")
	}
	if base == "" {
		base = defaultBaseURL
	}
	if _, err := url.ParseRequestURI(base); err != nil {
		_, _ = fmt.Fprintf(stderr, "error: 无效的 --url %q: %v\n", base, err)
		return 2
	}
	tok := rawTok
	if tok == "" {
		tok = os.Getenv("BPCTL_TOKEN")
	}

	c := &cli{
		baseURL: strings.TrimRight(base, "/"),
		token:   tok,
		client:  &http.Client{Timeout: 130 * time.Second},
		jsonOut: jsonOut,
		stdout:  stdout,
		stderr:  stderr,
	}

	return c.dispatch(rest)
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `bpctl — Backplane control plane CLI

用法:
  bpctl <command> [子命令] [flags]

命令:
  health                 Master 健康状态
  summary                集群容量聚合
  nodes list             节点列表
  nodes get <id>         单个节点详情
  nodes topo <id>        节点硬件拓扑
  nodes metrics <id>     节点指标历史 [--since-ts <unix>]
  nodes dmesg <id>       节点内核日志（master 持久化视图）
  inspect --group <g>    分组巡检 [--check services,disks,kernel,raid,smart,network,firmware,pressure] [--fail-on warning|error|critical] [--strict] [--allow-partial] [--stream]
  alerts list            告警事件历史
  alerts rules           已配置告警规则
  alerts ack <id>        确认告警事件
  alerts silence list    维护静默窗口列表
  alerts silence preview 维护静默预览（命中节点/规则/事件）
  alerts silence create  创建维护静默窗口
  alerts silence delete  删除维护静默窗口
  tokens list            PAT（个人访问令牌）列表
  tokens create          创建 PAT（--name --role --ttl-days [--permissions --groups --node-ids | --unrestricted]）
  tokens revoke <id>     撤销 PAT
  cmd schema             可用指令动作清单
  cmd run <node> <action> [--param k=v ...] [--params-json '<json>'] 执行节点指令
  files ls <node> <path>        列目录 (fs_list)
  files cat <node> <path>       读文件 (fs_read)
  files mkdir <node> <path>     建目录 (fs_mkdir)
  ai overview            AI 服务总览
  ai endpoints           手工 AI 端点清单
  ai node <id>           节点级 AI 信息
  ai regressions         AI 回归检测（--window --baseline previous [--node-id --service-id --fail-on]）
  ai history             AI 每服务历史（--range --step [--node-id --service-id]）
  versions inventory     固件/驱动版本清单
  versions drift [--group <g>] 版本基线漂移统计
  bmc list               BMC 设备清单
  bmc power              BMC 电源控制（--target-ip --operation on|off|cycle [--confirm] [--wait]）
  bmc operation <id>     BMC 电源操作验证进度查询（可恢复中断的 --wait 巡检）
  audit list             审计事件查询
  docs                   打印本文档
  version                版本信息

全局 flags:
  --json          仅向 stdout 输出紧凑 JSON
  --url <url>     Master 地址 (默认 http://127.0.0.1:8080, 亦可用 BPCTL_URL)
  --token <tok>   Bearer token (亦可用 BPCTL_TOKEN)

环境变量:
  BPCTL_URL, BPCTL_TOKEN

退出码:
  0 请求成功 / 操作完全验证通过
  1 HTTP、网络、解析或服务端执行错误
  2 CLI 参数无效
  3 操作完成但结果未通过验证（未确认/终态失败/CI fail-on 命中）
  4 客户端等待超时（--wait 预算耗尽或 Ctrl+C 取消）
`)
}

func usageForDocs() string {
	var sb strings.Builder
	sb.WriteString("bpctl — Backplane control plane CLI\n\n")
	sb.WriteString("见 `bpctl` 无参数输出或 help。\n")
	return sb.String()
}

// dispatch routes positional args to the subcommand handlers.
func (c *cli) dispatch(args []string) int {
	cmd, sub := args[0], ""
	if len(args) > 1 {
		sub = args[1]
	}
	// 命令族必须先有子命令再切片 args[2:]：len(args)==1 时 args[2:] 会 panic。
	var pos []string
	switch cmd {
	case "nodes", "alerts", "cmd", "files", "ai", "bmc", "audit", "versions", "tokens":
		if len(args) < 2 {
			_, _ = fmt.Fprintf(c.stderr, "error: %s 需要子命令\n", cmd)
			return 2
		}
		pos = args[2:]
	default:
		pos = args[1:]
	}

	switch cmd {
	case "health":
		return c.cmdHealth()
	case "summary":
		return c.cmdSummary()
	case "inspect":
		return c.cmdInspect(pos)
	case "docs":
		_, _ = fmt.Fprint(c.stdout, usageForDocs())
		return 0
	case "version":
		return c.cmdVersion()
	case "nodes":
		return c.cmdNodes(sub, pos)
	case "alerts":
		return c.cmdAlerts(sub, pos)
	case "cmd":
		return c.cmdCmd(sub, pos)
	case "files":
		return c.cmdFiles(sub, pos)
	case "ai":
		return c.cmdAI(sub, pos)
	case "bmc":
		return c.cmdBMC(sub, pos)
	case "audit":
		return c.cmdAudit(sub, pos)
	case "versions":
		return c.cmdVersions(sub, pos)
	case "tokens":
		return c.cmdTokens(sub, pos)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知命令 %q\n", cmd)
		printUsage(c.stderr)
		return 2
	}
}

// cmdFiles maps files subcommands onto agent fs_* actions.
func (c *cli) cmdFiles(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: files 需要子命令 (ls/cat/mkdir)\n")
		return 2
	}
	var action string
	switch sub {
	case "ls":
		action = "fs_list"
	case "cat":
		action = "fs_read"
	case "mkdir":
		action = "fs_mkdir"
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 files 子命令 %q\n", sub)
		return 2
	}
	if len(pos) == 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: files %s 需要节点 ID\n", sub)
		return 2
	}
	nodeID := pos[0]
	pos = pos[1:]
	if len(pos) == 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: files %s 需要路径\n", sub)
		return 2
	}
	path := pos[0]
	var out struct {
		OK     bool           `json:"ok"`
		Output string         `json:"output,omitempty"`
		Data   map[string]any `json:"data,omitempty"`
		Error  string         `json:"error,omitempty"`
	}
	if c.postJSON("/api/v1/nodes/"+url.PathEscape(nodeID)+"/command",
		map[string]any{"action": action, "params": map[string]any{"path": path}}, &out) != 0 {
		return 1
	}
	if !out.OK {
		msg := out.Error
		if msg == "" {
			msg = "文件操作失败 (ok=false)"
		}
		_, _ = fmt.Fprintf(c.stderr, "error: %s\n", msg)
		return 1
	}
	return c.emit(out)
}
