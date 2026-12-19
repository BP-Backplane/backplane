package master

import (
	"encoding/json"
	"net/http"
)

// api_docs.go — 供 AI Agent 与开发者使用的机器可读 API 文档。
//
// 暴露的路由：
//
//	GET /api/v1/openapi.json      — OpenAPI 3.1.0 JSON 规范
//	GET /api/v1/commands/schema   — 全部 POST /api/v1/nodes/{id}/command 动作目录
//	GET /llms.txt                 — LLM 上下文优化纯文本索引
//	GET /docs (与 /api/docs)      — 零 CDN 依赖的自包含 HTML 文档页
const openAPIVersion = "3.1.0"

type commandSchemaEntry struct {
	Action      string         `json:"action"`
	Description string         `json:"description"`
	Role        string         `json:"role"` // "viewer" / "operator" / "admin"
	ReadOnly    bool           `json:"read_only"`
	Params      map[string]any `json:"params"` // JSON Schema
}

func (s *Server) handlerOpenAPI(w http.ResponseWriter, r *http.Request) {
	s.emitJSON(w, http.StatusOK, s.buildOpenAPISpec())
}

func (s *Server) handlerCommandsSchema(w http.ResponseWriter, r *http.Request) {
	s.emitJSON(w, http.StatusOK, s.buildCommandsSchemaCatalog())
}

func (s *Server) handlerLlmsTXT(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(llmsTXTBody))
}

func (s *Server) handlerDocsHTML(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(docsHTMLBody))
}

func (s *Server) emitJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// --- OpenAPI 3.1 spec ---

func (s *Server) buildOpenAPISpec() map[string]any {
	return map[string]any{
		"openapi": openAPIVersion,
		"info": map[string]any{
			"title":       "Backplane Master API",
			"version":     "1.0.0",
			"description": "Backplane Agent 集群管理/观测 API。认证：控制台会话 Cookie（backplane_session）或 Bearer bp_pat_...",
		},
		"servers": []map[string]any{
			{"url": "http://srv-backplane.lan:8080", "description": "Backplane Master（内网）"},
			{"url": "https://backplane.lan", "description": "Backplane Master（TLS 反代）"},
		},
		"security": []map[string]any{{"cookieAuth": []string{}}, {"bearerAuth": []string{}}},
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"cookieAuth": map[string]any{
					"type":        "apiKey",
					"in":          "cookie",
					"name":        "backplane_session",
					"description": "控制台登录会话 Cookie，HttpOnly + SameSite=Strict。",
				},
				"bearerAuth": map[string]any{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "bp_pat_",
					"description":  "个人访问令牌（PAT）：POST /api/v1/auth/tokens 生成（name/role/ttl_days），以 bp_pat_ 为前缀；Agent 注册口令则走 POST /api/v1/tokens。",
				},
			},
			"schemas": map[string]any{
				"Error": map[string]any{
					"type":       "object",
					"properties": map[string]any{"ok": map[string]any{"type": "boolean", "enum": []any{false}}, "error": map[string]any{"type": "string"}},
					"required":   []string{"ok", "error"},
				},
			},
		},
		"paths": s.buildOpenAPIPaths(),
	}
}

func (s *Server) buildOpenAPIPaths() map[string]any {
	return map[string]any{
		"/api/v1/health": map[string]any{
			"get": map[string]any{
				"summary":     "Master 存活探测（免认证）",
				"operationId": "getHealth",
				"responses":   map[string]any{"200": map[string]any{"description": "OK", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}}}},
			},
		},
		"/api/v1/cluster/summary": map[string]any{
			"get": map[string]any{
				"summary":     "集群聚合摘要（节点数/在线率/告警数等）",
				"operationId": "getClusterSummary",
				"responses":   map[string]any{"200": map[string]any{"description": "OK", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}}}},
			},
		},
		"/api/v1/nodes": map[string]any{
			"get": map[string]any{
				"summary":     "节点列表",
				"operationId": "listNodes",
				"responses":   map[string]any{"200": map[string]any{"description": "OK", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}}}},
			},
			"post": map[string]any{
				"summary":     "创建注册口令（Agent 注册用）",
				"operationId": "createEnrollmentToken",
				"responses":   map[string]any{"201": map[string]any{"description": "OK", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}}}},
			},
		},
		"/api/v1/nodes/{id}": map[string]any{
			"get": map[string]any{
				"summary":     "单节点详情",
				"operationId": "getNode",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
				"delete": map[string]any{
					"summary":     "删除节点",
					"operationId": "deleteNode",
					"responses":   map[string]any{"204": map[string]any{"description": "OK"}},
				},
				"put": map[string]any{
					"summary":     "更新节点元数据（meta）",
					"operationId": "updateNodeMeta",
					"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
		},
		"/api/v1/nodes/{id}/topology": map[string]any{
			"get": map[string]any{
				"summary":     "节点硬件拓扑（主机/传感器/磁盘/网络）",
				"operationId": "getNodeTopology",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/nodes/{id}/metrics/history": map[string]any{
			"get": map[string]any{
				"summary":     "节点历史指标采样（CPU/内存/磁盘/网络/传感器）",
				"operationId": "getNodeMetricsHistory",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/nodes/{id}/kernel-logs": map[string]any{
			"get": map[string]any{
				"summary":     "已持久化的内核日志（dmesg）",
				"operationId": "getNodeKernelLogs",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
			"post": map[string]any{
				"summary":     "触发 Agent 拉取内核日志增量并合并入库",
				"operationId": "syncKernelLogs",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/nodes/{id}/command": map[string]any{
			"post": map[string]any{
				"summary":     "执行 Agent 指令（action 见 /api/v1/commands/schema）",
				"operationId": "executeNodeCommand",
				"requestBody": map[string]any{
					"required": true,
					"content": map[string]any{"application/json": map[string]any{
						"schema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"action": map[string]any{"type": "string"}, "params": map[string]any{"type": "object"}},
							"required":   []string{"action"},
						},
					}},
				},
				"responses": map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/nodes/{id}/files/download": map[string]any{
			"get": map[string]any{
				"summary":     "下载节点文件",
				"operationId": "downloadNodeFile",
				"responses":   map[string]any{"200": map[string]any{"description": "文件流"}},
			},
		},
		"/api/v1/nodes/{id}/files/upload": map[string]any{
			"post": map[string]any{
				"summary":     "上传文件到节点",
				"operationId": "uploadNodeFile",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/inspections": map[string]any{
			"post": map[string]any{
				"summary":     "分组巡检（NDJSON：total + 各节点 findings/severity；opt-in 健康类别输出 health[] coverage）",
				"operationId": "runGroupInspection",
				"requestBody": map[string]any{
					"content": map[string]any{"application/json": map[string]any{
						"schema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"group": map[string]any{"type": "string"}, "checks": map[string]any{"type": "array", "items": map[string]any{"enum": []any{"services", "disks", "kernel", "raid", "smart", "network", "firmware", "pressure"}}}},
							"required":   []string{"group"},
						},
					}},
				},
				"responses": map[string]any{"200": map[string]any{"description": "NDJSON：首行 {\"total\":N}，随后每节点一行；健康类别 raid/smart/network/firmware/pressure 附 health[] coverage（healthy|degraded|unavailable|unsupported）"}},
			},
		},
		"/api/v1/ai/overview": map[string]any{
			"get": map[string]any{
				"summary":     "AI 服务总览（本地发现 + 手工维护端点）",
				"operationId": "getAIOverview",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/ai/endpoints": map[string]any{
			"get": map[string]any{
				"summary":     "手工维护 AI 端点列表",
				"operationId": "listAIEndpoints",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
			"post": map[string]any{
				"summary":     "新增/更新手工 AI 端点",
				"operationId": "upsertAIEndpoint",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
			"delete": map[string]any{
				"summary":     "删除指定 AI 端点",
				"operationId": "deleteAIEndpoint",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/ai/ip-stats": map[string]any{
			"get": map[string]any{
				"summary":     "AI 服务 IP 统计（代理/网关来源区分 + 滚动窗口）",
				"operationId": "getAIIPStats",
				"parameters": []any{
					map[string]any{"name": "node_id", "in": "query", "schema": map[string]any{"type": "string"}, "description": "按节点限定统计键过滤"},
					map[string]any{"name": "service_id", "in": "query", "schema": map[string]any{"type": "string"}, "description": "精确服务或手工端点身份"},
					map[string]any{"name": "ip", "in": "query", "schema": map[string]any{"type": "string"}, "description": "精确归一化 IPv4/IPv6 地址"},
					map[string]any{"name": "source", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"proxy", "gateway"}}, "description": "来源过滤；缺省双来源"},
					map[string]any{"name": "window", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"30m", "1h", "24h", "7d", "all"}}, "description": "滚动窗口，默认 all（lifetime）"},
					map[string]any{"name": "group_by", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"ip", "ip_source"}}, "description": "聚合维度，默认 ip"},
					map[string]any{"name": "limit", "in": "query", "schema": map[string]any{"type": "integer", "maximum": 10000}, "description": "结果上限，默认 10000"},
				},
				"responses": map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/ai/proxy/{service_id}/{path...}": map[string]any{
			"get": map[string]any{
				"summary":     "AI 服务透明代理（不泄漏控制台会话 Cookie）",
				"operationId": "proxyAIService",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
			"post": map[string]any{
				"summary":     "AI 服务透明代理（POST）",
				"operationId": "proxyAIServicePOST",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/bmc": map[string]any{
			"get": map[string]any{
				"summary":     "BMC 列表（含发现与手工维护）",
				"operationId": "listBMCs",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
			"put": map[string]any{
				"summary":     "批量更新 BMC 凭据",
				"operationId": "updateBMCCredentials",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/bmc/probe-batch": map[string]any{
			"post": map[string]any{
				"summary":     "批量探测 BMC（Redfish/IPMI/SNMP）",
				"operationId": "batchProbeBMC",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/bmc/power": map[string]any{
			"post": map[string]any{
				"summary":     "BMC 电源控制（on/off/cycle）",
				"operationId": "bmcPowerControl",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/audit": map[string]any{
			"get": map[string]any{
				"summary":     "审计事件六维过滤查询（category/node_id/status/q/limit/offset）",
				"operationId": "listAuditEvents",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/tokens": map[string]any{
			"post": map[string]any{
				"summary":     "创建 Agent 注册口令（reusable/ttl_seconds）",
				"operationId": "createEnrollmentToken",
				"responses":   map[string]any{"201": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/auth/tokens": map[string]any{
			"get": map[string]any{
				"summary":     "列出 PAT 令牌",
				"operationId": "listAPITokens",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
			"post": map[string]any{
				"summary":     "创建 PAT 令牌（name/role/ttl_days，返回 bp_pat_ 密钥）",
				"operationId": "createAPIToken",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
			"delete": map[string]any{
				"summary":     "撤销指定 PAT 令牌",
				"operationId": "revokeAPIToken",
				"responses":   map[string]any{"204": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/alerts/rules": map[string]any{
			"get": map[string]any{
				"summary":     "列出已配置告警规则",
				"operationId": "listAlertRules",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
			"put": map[string]any{
				"summary":     "更新告警规则（body 读 id）",
				"operationId": "upsertAlertRule",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/alerts/rules/{id}": map[string]any{
			"put": map[string]any{
				"summary":     "更新指定告警规则",
				"operationId": "upsertAlertRuleAtPath",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/versions/inventory": map[string]any{
			"get": map[string]any{
				"summary":     "固件/驱动版本清单（observations）",
				"operationId": "getVersionInventory",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/versions/baseline": map[string]any{
			"put": map[string]any{
				"summary":     "设置版本基线（key/version）",
				"operationId": "setVersionBaseline",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
		"/api/v1/nodes/{id}/ai": map[string]any{
			"get": map[string]any{
				"summary":     "节点级 AI 服务详情（可选 ?refresh=1）",
				"operationId": "getNodeAI",
				"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
			},
		},
	}
}

// --- commands/schema catalog ---

func (s *Server) buildCommandsSchemaCatalog() map[string]any {
	return map[string]any{
		"catalog": s.buildCommandSchemaEntries(),
	}
}

func (s *Server) buildCommandSchemaEntries() []commandSchemaEntry {
	type entry struct {
		action   string
		desc     string
		role     string
		readOnly bool
		params   map[string]any
	}
	entries := []entry{
		{action: "services_snapshot", desc: "拉取全部 systemd/launchd/OpenRC 服务状态快照", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "service_logs", desc: "拉取指定服务单元日志", role: "viewer", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"unit": map[string]any{"type": "string"}, "lines": map[string]any{"type": "integer"}}, "required": []string{"unit"}}},
		{action: "disk_smart", desc: "采集磁盘 SMART 健康与温度", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "dmesg_logs", desc: "拉取内核日志（dmesg）增量", role: "viewer", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"since_idx": map[string]any{"type": "integer"}, "tail": map[string]any{"type": "integer"}}}},
		{action: "dmesg_errors", desc: "提取内核日志中的错误行", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "pkg_sources_list", desc: "列出包管理器软件源（dnf/pacman/zypper/apk/brew）", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "apt_sources_list", desc: "列出 APT 软件源（sources.list 与 sources.list.d）", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "ai_services_list", desc: "枚举本机已安装的 AI 服务（Ollama 等）", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "ai_service_logs", desc: "拉取 AI 服务日志", role: "viewer", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}, "lines": map[string]any{"type": "integer"}}}},
		{action: "net_firewall_status", desc: "只读防火墙状态诊断", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "perf_deep_snapshot", desc: "深度性能快照（perf/fd/进程）", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "runtime_list", desc: "枚举运行时实例（docker/docker compose/podman 等）", role: "viewer", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"engine": map[string]any{"enum": []any{"docker", "podman", "nerdctl"}}}}},
		{action: "runtime_logs", desc: "拉取运行时实例日志", role: "viewer", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"engine": map[string]any{"type": "string"}, "instance": map[string]any{"type": "string"}, "lines": map[string]any{"type": "integer"}}}},
		{action: "webservices_discover", desc: "发现本机 Web 服务（端口/进程探测）", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "exec_targets_list", desc: "列出可执行目标（容器/容器名）", role: "viewer", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "self_refresh", desc: "触发 Agent 自刷新（重新注册上报）", role: "operator", readOnly: false, params: map[string]any{"type": "object"}},
		{action: "service_control", desc: "服务控制：start/stop/restart/enable/disable 等", role: "operator", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"unit": map[string]any{"type": "string"}, "operation": map[string]any{"type": "string"}, "action": map[string]any{"type": "string"}}, "required": []string{"unit"}}},
		{action: "runtime_control", desc: "运行时实例控制：start/stop/restart/recreate 等", role: "operator", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"engine": map[string]any{"type": "string"}, "op": map[string]any{"type": "string"}, "instance": map[string]any{"type": "string"}}, "required": []string{"engine", "op", "instance"}}},
		{action: "fs_list", desc: "列出目录内容", role: "admin", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}},
		{action: "fs_read", desc: "读取文件内容", role: "admin", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}},
		{action: "fs_write", desc: "写入文件", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, "required": []string{"path", "content"}}},
		{action: "fs_create", desc: "创建文件", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}},
		{action: "fs_mkdir", desc: "创建目录", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}},
		{action: "fs_delete", desc: "递归删除文件/目录", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}},
		{action: "fs_rename", desc: "重命名/移动文件", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"from": map[string]any{"type": "string"}, "to": map[string]any{"type": "string"}}, "required": []string{"from", "to"}}},
		{action: "fs_chmod", desc: "修改文件权限位", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string"}}, "required": []string{"path"}}},
		{action: "fs_get_perms", desc: "查询文件权限", role: "admin", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}},
		{action: "fs_set_perms", desc: "设置属主/属组", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "uid": map[string]any{"type": "integer"}, "gid": map[string]any{"type": "integer"}}, "required": []string{"path"}}},
		{action: "fs_identities", desc: "枚举用户/组身份", role: "admin", readOnly: true, params: map[string]any{"type": "object"}},
		{action: "apt_update", desc: "执行 apt-get update", role: "admin", readOnly: false, params: map[string]any{"type": "object"}},
		{action: "apt_mirror_preview", desc: "预览切换 APT 镜像源", role: "admin", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"mirror": map[string]any{"type": "string"}}, "required": []string{"mirror"}}},
		{action: "apt_mirror_apply", desc: "应用切换 APT 镜像源", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"mirror": map[string]any{"type": "string"}, "run_update": map[string]any{"type": "boolean"}}, "required": []string{"mirror"}}},
		{action: "apt_sources_save", desc: "保存 APT 源配置", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"content": map[string]any{"type": "string"}, "path": map[string]any{"type": "string"}, "run_update": map[string]any{"type": "boolean"}}}},
		{action: "apt_sources_delete", desc: "删除 APT 源文件", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}},
		{action: "pkg_update", desc: "执行包管理器更新", role: "admin", readOnly: false, params: map[string]any{"type": "object"}},
		{action: "pkg_mirror_preview", desc: "预览切换包镜像源", role: "admin", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"mirror": map[string]any{"type": "string"}}, "required": []string{"mirror"}}},
		{action: "pkg_mirror_apply", desc: "应用切换包镜像源", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"mirror": map[string]any{"type": "string"}, "run_update": map[string]any{"type": "boolean"}}, "required": []string{"mirror"}}},
		{action: "pkg_sources_save", desc: "保存包源配置", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"content": map[string]any{"type": "string"}, "path": map[string]any{"type": "string"}, "run_update": map[string]any{"type": "boolean"}}}},
		{action: "pkg_sources_delete", desc: "删除包源文件", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}},
		{action: "service_unit_read", desc: "读取 systemd 单元文件全文", role: "admin", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"unit": map[string]any{"type": "string"}}, "required": []string{"unit"}}},
		{action: "service_unit_save", desc: "保存 systemd 单元文件全文", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"unit": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, "required": []string{"unit", "content"}}},
		{action: "service_unit_verify", desc: "校验 systemd 单元文件语法", role: "admin", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"unit": map[string]any{"type": "string"}}, "required": []string{"unit"}}},
		{action: "ai_service_control", desc: "AI 服务控制（start/stop/restart）", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}, "operation": map[string]any{"type": "string"}}, "required": []string{"name"}}},
		{action: "ai_service_benchmark", desc: "对 AI 端点执行基准测试", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"manual_id": map[string]any{"type": "string"}, "api_key": map[string]any{"type": "string"}, "prompt": map[string]any{"type": "string"}}}},
		{action: "ai_ollama_action", desc: "Ollama 服务动作（pull/pull model 等）", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"sub_action": map[string]any{"type": "string"}, "model": map[string]any{"type": "string"}}, "required": []string{"sub_action"}}},
		{action: "net_probe", desc: "网络连通性探测（tcp/http/dns/ping）", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"host": map[string]any{"type": "string"}, "port": map[string]any{"type": "integer"}, "mode": map[string]any{"type": "string"}}, "required": []string{"host"}}},
		{action: "probe_redfish", desc: "Redfish BMC 探测", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"host": map[string]any{"type": "string"}, "user": map[string]any{"type": "string"}, "password": map[string]any{"type": "string"}}, "required": []string{"host"}}},
		{action: "probe_snmp", desc: "SNMP 探测 BMC", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"host": map[string]any{"type": "string"}, "community": map[string]any{"type": "string"}}, "required": []string{"host"}}},
		{action: "bmc_power", desc: "BMC 电源控制（on/off/cycle）", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"target_ip": map[string]any{"type": "string"}, "operation": map[string]any{"type": "string", "enum": []any{"on", "off", "cycle"}}, "username": map[string]any{"type": "string"}, "password": map[string]any{"type": "string"}, "confirm": map[string]any{"type": "boolean"}}, "required": []string{"target_ip", "operation"}}},
		{action: "chassis_identify", desc: "点亮机箱定位灯", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"host": map[string]any{"type": "string"}}, "required": []string{"host"}}},
		{action: "config_update", desc: "更新 Agent 配置（自升级相关）", role: "admin", readOnly: false, params: map[string]any{"type": "object"}},
		{action: "agent_self_update", desc: "Agent 自升级（下载并替换二进制）", role: "admin", readOnly: false, params: map[string]any{"type": "object"}},
		{action: "agent_self_uninstall", desc: "Agent 自卸载", role: "admin", readOnly: false, params: map[string]any{"type": "object"}},
	}
	out := make([]commandSchemaEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, commandSchemaEntry{Action: e.action, Description: e.desc, Role: e.role, ReadOnly: e.readOnly, Params: e.params})
	}
	return out
}

// llmsTXTBody — LLM 上下文优化纯文本索引（约 2-4KB）。
const llmsTXTBody = `# Backplane API for AI Agents

Backplane 是局域网内的 Agent 集群管理与观测系统（Master + Agent，Go 实现）。

## Base URL 与认证
- http://srv-backplane.lan:8080 （内网直连）
- 认证二选一：
  1. 控制台会话 Cookie: Cookie: backplane_session=<token>（登录后下发，HttpOnly）
  2. Bearer PAT: Authorization: Bearer bp_pat_...（POST /api/v1/auth/tokens 生成，name/role/ttl_days）
- Agent 注册口令走 POST /api/v1/tokens（reusable/ttl_seconds），与 PAT 是两套体系。
- 免认证端点：GET /api/v1/health、GET /llms.txt、GET /docs

## 只读排障工作流（推荐顺序）
1. GET /api/v1/nodes 拿节点列表（id/hostname/状态/在线率）
2. GET /api/v1/nodes/{id}/metrics/history 查历史指标（CPU/内存/磁盘/网络/传感器）
3. GET /api/v1/nodes/{id}/kernel-logs（或 POST 触发增量拉取）查内核错误
4. GET /api/v1/nodes/{id}/topology 查硬件拓扑；GET /api/v1/nodes/{id} 查详情
5. POST /api/v1/inspections {"group":"<分组>","checks":["services","disks","kernel"]} 分组巡检（NDJSON）；opt-in 健康类别 raid/smart/network/firmware/pressure 复用 Master 观测，每节点附 health[] coverage（healthy|degraded|unavailable|unsupported）
6. GET /api/v1/alerts/rules 查规则；GET /api/v1/alerts/history 查告警；POST /api/v1/alerts/history/{id}/ack 确认
7. GET /api/v1/versions/inventory 查固件/驱动版本；PUT /api/v1/versions/baseline 设基线

## 机器可读目录
- OpenAPI 3.1 规范: GET /api/v1/openapi.json
- 命令动作目录（action/role/params）: GET /api/v1/commands/schema
- HTML 文档: GET /docs

## CLI
- bpctl --json 输出机器可读结果（节点/告警/巡检/版本等子命令同 REST 语义）。

## 常用动作速查
- services_snapshot / service_logs / disk_smart / dmesg_errors / perf_deep_snapshot：只读诊断
- service_control {unit, operation} / runtime_control {engine, op, instance}：控制类
- net_probe {host, mode} / probe_redfish / probe_snmp / bmc_power {target_ip, operation}：网络与 BMC
- fs_list / fs_read / fs_write {path, content} / fs_delete {path}：文件系统
- webservices_discover / exec_targets_list / runtime_list：服务与容器枚举

## 响应格式
- 成功 JSON：HTTP 2xx，结构依端点而定（节点列表为数组，详情为对象）
- 失败 JSON：{"ok": false, "error": "..."}，审计端点降级回 503
- 巡检为 NDJSON：首行 {"total":N}，随后每节点一行 {node_id,name,status,severity,findings,message,health?}

## 节点与告警示例
- POST /api/v1/auth/tokens {"name":"ci","role":"admin","ttl_days":30} → {"token":{...},"secret":"bp_pat_..."}
- POST /api/v1/nodes/{id}/command {"action":"dmesg_errors"} → CommandResponse {ok,output,data}
- GET /api/v1/alerts/history?limit=50 → 事件列表（rule/node/severity/状态）
`
