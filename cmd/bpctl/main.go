// Command bpctl is a zero-dependency CLI control plane for Backplane.
// It talks to the Master HTTP API with net/http + encoding/json only,
// is designed to be driven by AI coding agents, and emits either compact
// JSON (--json) or human-readable text on stdout. Errors go to stderr
// with a non-zero exit code.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/buildinfo"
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
	// Extract global flags before positional dispatch.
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
  nodes metrics <id>     节点指标历史
  nodes dmesg <id>       节点内核日志（master 持久化视图）
  inspect --group <g>    分组巡检 (分组中分组巡检 [--check services,disk,kernel])
  alerts list            告警事件历史
  alerts ack <id>        确认告警事件
  cmd schema             可用指令动作清单
  cmd run <node> <action> [--param k=v ...] 执行节点指令
  files ls <node> <path>        列目录 (fs_list)
  files cat <node> <path>       读文件 (fs_read)
  files mkdir <node> <path>     建目录 (fs_mkdir)
  ai overview            AI 服务总览
  ai endpoints           手工 AI 端点清单
  bmc list               BMC 设备清单
  audit list             审计事件查询
  docs                   打印本文档
  version                版本信息

全局 flags:
  --json          仅向 stdout 输出紧凑 JSON
  --url <url>     Master 地址 (默认 http://127.0.0.1:8080, 亦可用 BPCTL_URL)
  --token <tok>   Bearer token (亦可用 BPCTL_TOKEN)

环境变量:
  BPCTL_URL, BPCTL_TOKEN
`)
}

// dispatch routes positional args to the subcommand handlers.
func (c *cli) dispatch(args []string) int {
	cmd, sub := args[0], ""
	if len(args) > 1 {
		sub = args[1]
	}
	// Strip the consumed command words from positional list.
	pos := args[1:]
	switch cmd {
	case "nodes", "alerts", "cmd", "files", "ai", "bmc", "audit":
		pos = args[2:]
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
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知命令 %q\n", cmd)
		printUsage(c.stderr)
		return 2
	}
}

func usageForDocs() string {
	var sb strings.Builder
	sb.WriteString("bpctl — Backplane control plane CLI\n\n")
	sb.WriteString("见 `bpctl` 无参数输出或 help。\n")
	return sb.String()
}

// ---------------- HTTP helpers ----------------

// apiURL joins the base URL with the given path.
func (c *cli) apiURL(path string) string {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return c.baseURL + path
}

// doRequest issues a request with Bearer auth and decodes the JSON body.
// On any non-2xx response it prints the server error to stderr and
// returns a sentinel so the caller exits non-zero. On 2xx it returns the
// decoded body (map or raw json.RawMessage as appropriate).
func (c *cli) doRequest(method, path string, body any) ([]byte, int, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, c.apiURL(path), rdr)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

// failExit prints a server error and returns exit code 1.
func (c *cli) failExit(status int, data []byte) int {
	msg := strings.TrimSpace(string(data))
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	} else {
		// Best-effort: unwrap {"error":"..."} envelope.
		var env struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &env) == nil && env.Error != "" {
			msg = env.Error
		}
	}
	_, _ = fmt.Fprintf(c.stderr, "error: %s (HTTP %d)\n", msg, status)
	return 1
}

// jsonOut writes compact JSON + newline to stdout.
func (c *cli) jsonWrite(v any) error {
	enc := json.NewEncoder(c.stdout)
	return enc.Encode(v)
}

// getJSON GETs path and returns decoded body, exiting on failure.
func (c *cli) getJSON(path string, out any) int {
	data, status, err := c.doRequest(http.MethodGet, path, nil)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status < 200 || status >= 300 {
		return c.failExit(status, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: 解析响应失败: %v\n", err)
			return 1
		}
	}
	return 0
}

// postJSON POSTs body to path and returns decoded body, exiting on failure.
func (c *cli) postJSON(path string, body, out any) int {
	data, status, err := c.doRequest(http.MethodPost, path, body)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status < 200 || status >= 300 {
		return c.failExit(status, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: 解析响应失败: %v\n", err)
			return 1
		}
	}
	return 0
}

// ---------------- commands ----------------

func (c *cli) cmdHealth() int {
	var out map[string]any
	if code := c.getJSON("/api/v1/health", &out); code != 0 {
		return code
	}
	if c.jsonOut {
		return c.emit(out)
	}
	_, _ = fmt.Fprintf(c.stdout, "status=%v online=%v/%v active_sessions=%v\n",
		out["status"], out["online_nodes"], out["total_nodes"], out["active_sessions"])
	return 0
}

func (c *cli) cmdSummary() int {
	var out map[string]any
	if code := c.getJSON("/api/v1/cluster/summary", &out); code != 0 {
		return code
	}
	if c.jsonOut {
		return c.emit(out)
	}
	_, _ = fmt.Fprintf(c.stdout, "nodes_online=%v nodes_total=%v cpu_cores_total=%v cpu_usage_pct=%v\n",
		out["nodes_online"], out["nodes_total"], out["cpu_cores_total"], out["cpu_usage_pct"])
	_, _ = fmt.Fprintf(c.stdout, "mem_total_bytes=%v mem_used_bytes=%v storage_total_bytes=%v storage_used_bytes=%v net_rx_bps=%v\n",
		out["mem_total_bytes"], out["mem_used_bytes"], out["storage_total_bytes"], out["storage_used_bytes"], out["net_rx_bps"])
	return 0
}

func (c *cli) cmdVersion() int {
	out := map[string]any{
		"name":       "bpctl",
		"version":    buildinfo.Version,
		"commit":     buildinfo.Commit,
		"build_time": buildinfo.BuildTime,
	}
	if c.jsonOut {
		return c.emit(out)
	}
	_, _ = fmt.Fprintf(c.stdout, "bpctl %s (%s %s)\n", buildinfo.Version, buildinfo.Commit, buildinfo.BuildTime)
	return 0
}

// emit writes v compactly in JSON mode, and pretty JSON otherwise.
func (c *cli) emit(v any) int {
	if c.jsonOut {
		if err := c.jsonWrite(v); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(c.stdout, string(b))
	return 0
}

// ---------------- nodes ----------------

func (c *cli) cmdNodes(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: nodes 需要子命令 (list/get/topo/metrics/dmesg)\n")
		return 2
	}
	fs := flag.NewFlagSet("nodes "+sub, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	switch sub {
	case "list":
		return c.cmdNodesList()
	case "get", "topo", "metrics", "dmesg":
		if len(pos) == 0 {
			_, _ = fmt.Fprintf(c.stderr, "error: nodes %s 需要节点 ID\n", sub)
			return 2
		}
		id := pos[0]
		pos = pos[1:]
		_ = fs.Parse(pos)
		switch sub {
		case "get":
			return c.cmdNodeGet(id)
		case "topo":
			return c.cmdNodeTopo(id)
		case "metrics":
			var out map[string]any
			if code := c.getJSON("/api/v1/nodes/"+url.PathEscape(id)+"/metrics/history", &out); code != 0 {
				return code
			}
			return c.emit(out)
		case "dmesg":
			sinceIdx := fs.Int("since-idx", 0, "仅返回 since_idx 之后的增量条目")
			level := fs.String("level", "", "按级别过滤 (error/error/warn等)")
			_ = fs.Parse(pos)
			var out struct {
				OK      bool             `json:"ok"`
				NodeID  string           `json:"node_id"`
				Entries []map[string]any `json:"entries"`
				Total   int              `json:"total"`
				Incr    bool             `json:"incremental"`
			}
			q := url.Values{}
			if *sinceIdx > 0 {
				q.Set("since_idx", fmt.Sprint(*sinceIdx))
			}
			path := "/api/v1/nodes/" + url.PathEscape(id) + "/kernel-logs"
			if len(q) > 0 {
				path += "?" + q.Encode()
			}
			if code := c.getJSON(path, &out); code != 0 {
				return code
			}
			if *level != "" {
				filtered := out.Entries[:0]
				for _, e := range out.Entries {
					lvl, _ := e["level"].(string)
					if lvl == *level {
						filtered = append(filtered, e)
					}
				}
				out.Entries = filtered
			}
			return c.emit(out)
		}
		return 2
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 nodes 子命令 %q\n", sub)
		return 2
	}
}

func (c *cli) cmdNodesList() int {
	// Node host hostname lives under host.hostname; flatten via map.
	var raw struct {
		Nodes []map[string]any `json:"nodes"`
		Count int              `json:"count"`
	}
	if code := c.getJSON("/api/v1/nodes", &raw); code != 0 {
		return code
	}
	type row struct {
		ID       string `json:"id"`
		Hostname string `json:"hostname"`
		Status   string `json:"status"`
		Group    string `json:"group"`
		Agent    string `json:"agent_version"`
	}
	out := struct {
		Nodes []row `json:"nodes"`
		Count int   `json:"count"`
	}{Count: raw.Count}
	for _, n := range raw.Nodes {
		var r row
		r.ID, _ = n["id"].(string)
		r.Status, _ = n["status"].(string)
		r.Agent, _ = n["agent_version"].(string)
		if host, ok := n["host"].(map[string]any); ok {
			r.Hostname, _ = host["hostname"].(string)
		}
		if meta, ok := n["meta"].(map[string]any); ok {
			r.Group, _ = meta["group"].(string)
		}
		out.Nodes = append(out.Nodes, r)
	}
	if out.Nodes == nil {
		out.Nodes = []row{}
	}
	if c.jsonOut {
		return c.emit(out)
	}
	_, _ = fmt.Fprintf(c.stdout, "count=%d\n", out.Count)
	for _, r := range out.Nodes {
		_, _ = fmt.Fprintf(c.stdout, "%s\t%s\t%s\t%s\t%s\n", r.ID, r.Hostname, r.Status, r.Group, r.Agent)
	}
	return 0
}

func (c *cli) cmdNodeGet(id string) int {
	var out map[string]any
	if code := c.getJSON("/api/v1/nodes/"+url.PathEscape(id), &out); code != 0 {
		return code
	}
	return c.emit(out)
}

func (c *cli) cmdNodeTopo(id string) int {
	var out map[string]any
	if code := c.getJSON("/api/v1/nodes/"+url.PathEscape(id)+"/topology", &out); code != 0 {
		return code
	}
	return c.emit(out)
}

// ---------------- inspect ----------------

func (c *cli) cmdInspect(pos []string) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	group := fs.String("group", "", "节点分组")
	checks := fs.String("check", "", "巡检项: services,disk,kernel (逗号分隔)")
	_ = fs.Parse(pos)
	if *group == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: inspect 需要 --group\n")
		return 2
	}
	body := map[string]any{"group": *group}
	if *checks != "" {
		body["checks"] = strings.Split(*checks, ",")
	}
	data, status, err := c.doRequest(http.MethodPost, "/api/v1/inspections", body)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status < 200 || status >= 300 {
		return c.failExit(status, data)
	}
	// NDJSON stream: first line {"total":N}, then nodeOperationResult lines.
	type finding struct {
		Check    string `json:"check"`
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
		Detail   string `json:"detail,omitempty"`
	}
	type nodeResult struct {
		NodeID   string    `json:"node_id"`
		Name     string    `json:"name"`
		Status   string    `json:"status"`
		Message  string    `json:"message,omitempty"`
		Severity string    `json:"severity,omitempty"`
		Findings []finding `json:"findings,omitempty"`
	}
	type resultDoc struct {
		Total   int          `json:"total"`
		Results []nodeResult `json:"results"`
	}
	doc := resultDoc{Results: []nodeResult{}}
	scanner := newLineScanner(data)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var totalEnv struct {
			Total int `json:"total"`
		}
		if err := json.Unmarshal(line, &totalEnv); err == nil && totalEnv.Total > 0 && len(doc.Results) == 0 && doc.Total == 0 {
			// first row carries total
			var row map[string]any
			if json.Unmarshal(line, &row) == nil {
				if _, hasNodeID := row["node_id"]; !hasNodeID {
					doc.Total = totalEnv.Total
					continue
				}
			}
		}
		var nr nodeResult
		if err := json.Unmarshal(line, &nr); err != nil {
			continue
		}
		doc.Results = append(doc.Results, nr)
	}
	if c.jsonOut {
		return c.emit(doc)
	}
	_, _ = fmt.Fprintf(c.stdout, "total=%d\n", doc.Total)
	for _, r := range doc.Results {
		_, _ = fmt.Fprintf(c.stdout, "%s\t%s\t%s\t%s\t%s\n", r.NodeID, r.Name, r.Status, r.Severity, r.Message)
		for _, f := range r.Findings {
			_, _ = fmt.Fprintf(c.stdout, "  finding: %s %s %s\n", f.Severity, f.Check, f.Summary)
		}
	}
	return 0
}

// ---------------- alerts ----------------

func (c *cli) cmdAlerts(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: alerts 需要子命令 (list/ack)\n")
		return 2
	}
	switch sub {
	case "list":
		fs := flag.NewFlagSet("alerts list", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		status := fs.String("status", "", "过滤: firing/resolved/acked")
		_ = fs.Parse(pos)
		path := "/api/v1/alerts/history"
		if *status != "" {
			path += "?status=" + url.QueryEscape(*status)
		}
		var out struct {
			Events      []map[string]any `json:"events"`
			FiringCount int              `json:"firing_count"`
		}
		if code := c.getJSON(path, &out); code != 0 {
			return code
		}
		if out.Events == nil {
			out.Events = []map[string]any{}
		}
		return c.emit(out)
	case "ack":
		if len(pos) == 0 {
			_, _ = fmt.Fprintf(c.stderr, "error: alerts ack 需要事件 ID\n")
			return 2
		}
		var out struct {
			OK    bool           `json:"ok"`
			Event map[string]any `json:"event"`
		}
		if code := c.postJSON("/api/v1/alerts/history/"+url.PathEscape(pos[0])+"/ack", nil, &out); code != 0 {
			return code
		}
		return c.emit(out)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 alerts 子命令 %q\n", sub)
		return 2
	}
}

// ---------------- cmd schema / run ----------------

func (c *cli) cmdCmd(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: cmd 需要子命令 (schema/run)\n")
		return 2
	}
	switch sub {
	case "schema":
		fs := flag.NewFlagSet("cmd schema", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		_ = fs.Parse(pos)
		data, status, err := c.doRequest(http.MethodGet, "/api/v1/commands/schema", nil)
		if err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
			return 1
		}
		if status == http.StatusNotFound {
			// Local static action list harvested from agent registerCommand calls.
			actions := []string{
				"chassis_identify", "self_refresh", "probe_redfish", "probe_snmp", "disk_smart",
				"exec_targets_list",
				"services_snapshot", "service_control", "service_logs",
				"service_unit_read", "service_unit_save", "service_unit_verify",
				"apt_sources_list", "apt_sources_save", "apt_sources_delete",
				"apt_mirror_preview", "apt_mirror_apply", "apt_update",
				"pkg_sources_list", "pkg_sources_save", "pkg_sources_delete",
				"pkg_mirror_preview", "pkg_mirror_apply", "pkg_update",
				"dmesg_logs", "dmesg_errors",
				"fs_list", "fs_read", "fs_write", "fs_create", "fs_mkdir",
				"fs_rename", "fs_delete", "fs_chmod", "fs_get_perms", "fs_set_perms", "fs_identities",
				"bmc_power",
				"ai_services_list", "ai_service_control", "ai_service_logs",
				"ai_service_benchmark", "ai_ollama_action",
				"runtime_list", "runtime_logs", "runtime_control",
				"config_update", "agent_self_update", "agent_self_uninstall",
				"net_probe", "net_firewall_status",
				"perf_deep_snapshot", "perf_diagnose",
				"webservices_discover", "webservices_metrics",
				"webservices_targets_save", "webservices_targets_list",
			}
			return c.emit(map[string]any{"actions": actions})
		}
		if status < 200 || status >= 300 {
			return c.failExit(status, data)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: 解析 schema 响应失败: %v\n", err)
			return 1
		}
		return c.emit(out)
	case "run":
		fs := flag.NewFlagSet("cmd run", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		_ = fs.Parse(nil)
		// Manually extract --param k=v pairs so flags may follow positional args.
		var params []string
		var rest []string
		for i := 0; i < len(pos); i++ {
			switch {
			case pos[i] == "--param" && i+1 < len(pos):
				i++
				params = append(params, pos[i])
			case strings.HasPrefix(pos[i], "--param="):
				params = append(params, strings.TrimPrefix(pos[i], "--param="))
			default:
				rest = append(rest, pos[i])
			}
		}
		if len(rest) == 0 {
			_, _ = fmt.Fprintf(c.stderr, "error: cmd run 需要节点 ID\n")
			return 2
		}
		nodeID := rest[0]
		if len(rest) < 2 {
			_, _ = fmt.Fprintf(c.stderr, "error: cmd run 需要动作名\n")
			return 2
		}
		action := rest[1]
		paramMap := map[string]any{}
		for _, kv := range params {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				_, _ = fmt.Fprintf(c.stderr, "error: 非法 --param %q (期望 k=v)\n", kv)
				return 2
			}
			paramMap[k] = v
		}
		var out struct {
			OK     bool           `json:"ok"`
			Output string         `json:"output,omitempty"`
			Data   map[string]any `json:"data,omitempty"`
			Error  string         `json:"error,omitempty"`
		}
		if code := c.postJSON("/api/v1/nodes/"+url.PathEscape(nodeID)+"/command",
			map[string]any{"action": action, "params": paramMap}, &out); code != 0 {
			return code
		}
		return c.emit(out)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 cmd 子命令 %q\n", sub)
		return 2
	}
}

// ---------------- files ----------------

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
	fs := flag.NewFlagSet("files "+sub, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	_ = fs.Parse(pos)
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
	if code := c.postJSON("/api/v1/nodes/"+url.PathEscape(nodeID)+"/command",
		map[string]any{"action": action, "params": map[string]any{"path": path}}, &out); code != 0 {
		return code
	}
	return c.emit(out)
}

// ---------------- ai ----------------

func (c *cli) cmdAI(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: ai 需要子命令 (overview/endpoints)\n")
		return 2
	}
	var path string
	switch sub {
	case "overview":
		path = "/api/v1/ai/overview"
	case "endpoints":
		path = "/api/v1/ai/endpoints"
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 ai 子命令 %q\n", sub)
		return 2
	}
	fs := flag.NewFlagSet("ai "+sub, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	_ = fs.Parse(pos)
	var out map[string]any
	if code := c.getJSON(path, &out); code != 0 {
		return code
	}
	return c.emit(out)
}

// ---------------- bmc ----------------

func (c *cli) cmdBMC(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: bmc 需要子命令 (list)\n")
		return 2
	}
	switch sub {
	case "list":
		fs := flag.NewFlagSet("bmc list", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		_ = fs.Parse(pos)
		var out struct {
			BMCs []map[string]any `json:"bmcs"`
		}
		if code := c.getJSON("/api/v1/bmc", &out); code != 0 {
			return code
		}
		if out.BMCs == nil {
			out.BMCs = []map[string]any{}
		}
		return c.emit(out)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 bmc 子命令 %q\n", sub)
		return 2
	}
}

// ---------------- audit ----------------

func (c *cli) cmdAudit(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: audit 需要子命令 (list)\n")
		return 2
	}
	switch sub {
	case "list":
		fs := flag.NewFlagSet("audit list", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		nodeID := fs.String("node-id", "", "按节点 ID 过滤")
		category := fs.String("category", "", "按分类过滤")
		status := fs.String("status", "", "按状态过滤: success/failed")
		limit := fs.Int("limit", 50, "返回条数上限")
		offset := fs.Int("offset", 0, "偏移")
		q := fs.String("q", "", "关键词")
		_ = fs.Parse(pos)
		query := url.Values{}
		if *nodeID != "" {
			query.Set("node_id", *nodeID)
		}
		if *category != "" {
			query.Set("category", *category)
		}
		if *status != "" {
			query.Set("status", *status)
		}
		if *limit > 0 {
			query.Set("limit", fmt.Sprint(*limit))
		}
		if *offset > 0 {
			query.Set("offset", fmt.Sprint(*offset))
		}
		if *q != "" {
			query.Set("q", *q)
		}
		path := "/api/v1/audit"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		var out struct {
			Events []map[string]any `json:"events"`
			Total  int              `json:"total"`
		}
		if code := c.getJSON(path, &out); code != 0 {
			return code
		}
		if out.Events == nil {
			out.Events = []map[string]any{}
		}
		return c.emit(out)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 audit 子命令 %q\n", sub)
		return 2
	}
}

// lineScanner scans NDJSON data line by line.
type lineScanner struct {
	data    []byte
	pos     int
	line    []byte
	scanned bool
}

func newLineScanner(data []byte) *lineScanner {
	return &lineScanner{data: data}
}

func (s *lineScanner) Scan() bool {
	if s.pos >= len(s.data) {
		return false
	}
	start := s.pos
	end := start
	for end < len(s.data) && s.data[end] != '\n' {
		end++
	}
	s.line = s.data[start:end]
	s.pos = end
	if s.pos < len(s.data) {
		s.pos++ // consume '\n'
	}
	s.scanned = true
	return true
}

func (s *lineScanner) Bytes() []byte { return s.line }
