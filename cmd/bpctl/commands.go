package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
)

func (c *cli) cmdCmd(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: cmd 需要子命令 (schema/run)\n")
		return 2
	}
	switch sub {
	case "schema":
		return c.cmdCmdSchema(pos)
	case "run":
		return c.cmdCmdRun(pos)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 cmd 子命令 %q\n", sub)
		return 2
	}
}

func (c *cli) cmdCmdSchema(pos []string) int {
	data, status, err := c.doRequest("GET", "/api/v1/commands/schema", nil)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status == 404 {
		// Fallback static action catalog harvested from agent registerCommand calls.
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
		return c.emit(map[string]any{"fallback": true, "actions": actions})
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
}

func (c *cli) cmdCmdRun(pos []string) int {
	var (
		params       []string
		paramsJSON   string
		paramsJSONOK bool
		rest         []string
	)
	for i := 0; i < len(pos); i++ {
		switch {
		case pos[i] == "--param" && i+1 < len(pos):
			i++
			params = append(params, pos[i])
		case strings.HasPrefix(pos[i], "--param="):
			params = append(params, strings.TrimPrefix(pos[i], "--param="))
		case pos[i] == "--params-json" && i+1 < len(pos):
			i++
			paramsJSON = pos[i]
			paramsJSONOK = true
		case strings.HasPrefix(pos[i], "--params-json="):
			paramsJSON = strings.TrimPrefix(pos[i], "--params-json=")
			paramsJSONOK = true
		case strings.HasPrefix(pos[i], "-") && pos[i] != "-":
			_, _ = fmt.Fprintf(c.stderr, "error: 未知 flag %q\n", pos[i])
			return 2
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
	// 显式传入 --params-json 时必须携带非空 JSON 对象；空串按参数错误退出码 2。
	if paramsJSONOK {
		if strings.TrimSpace(paramsJSON) == "" {
			_, _ = fmt.Fprintf(c.stderr, "error: --params-json 需要非空 JSON 对象\n")
			return 2
		}
		decoded, err := decodeParamsJSON(paramsJSON)
		if err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
			return 2
		}
		for k, v := range decoded {
			paramMap[k] = v
		}
	}
	if len(rest) > 2 {
		_, _ = fmt.Fprintf(c.stderr, "error: 多余参数 %v（期望 <node-id> <action>）\n", rest[2:])
		return 2
	}

	var out struct {
		OK     bool           `json:"ok"`
		Output string         `json:"output,omitempty"`
		Data   map[string]any `json:"data,omitempty"`
		Error  string         `json:"error,omitempty"`
	}
	if c.postJSON("/api/v1/nodes/"+url.PathEscape(nodeID)+"/command",
		map[string]any{"action": action, "params": paramMap}, &out) != 0 {
		return 1
	}
	if !out.OK {
		msg := out.Error
		if msg == "" {
			msg = "节点指令执行失败 (ok=false)"
		}
		_, _ = fmt.Fprintf(c.stderr, "error: %s\n", msg)
		return 1
	}
	return c.emit(out)
}

func decodeParamsJSON(s string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("--params-json 不是有效 JSON: %v", err)
	}
	// 严格 EOF 校验：解码对象后必须再解一个 token 且恰好得到 io.EOF。
	// dec.More() 会在尾随内容以 `}` / `]` 等非值起始符开头时提前返回 false，
	// 导致 `{"a":1}}` 这类多余闭合符被静默接受。
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("--params-json 含尾随内容（仅接受单个 JSON 对象）")
		}
		return nil, fmt.Errorf("--params-json 含尾随内容: %v", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("--params-json 必须是 JSON 对象")
	}
	return obj, nil
}
