package master

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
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
			"version":     "1.1.0",
			"description": "Backplane Agent 集群管理/观测 API。认证：控制台会话 Cookie（backplane_session）或 Bearer bp_pat_...。每个受保护操作附 x-required-role（角色 RBAC 最低要求）与 x-pat-permissions（受限 PAT 所需权限；空串=豁免仅角色把关；deny=受限令牌一律 403）。",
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
					"description":  "个人访问令牌（PAT）：POST /api/v1/auth/tokens 生成（name/role/ttl_days[/policy]），以 bp_pat_ 为前缀；Agent 注册口令则走 POST /api/v1/tokens。",
				},
			},
			"schemas": s.buildOpenAPIComponents(),
		},
		"paths": s.buildOpenAPIPaths(),
	}
}

// --- OpenAPI 构建助手 ---

func oaRef(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }

func oaType(typ string) map[string]any { return map[string]any{"type": typ} }

func oaEnum(vals ...string) map[string]any {
	list := make([]any, 0, len(vals))
	for _, v := range vals {
		list = append(list, v)
	}
	return map[string]any{"type": "string", "enum": list}
}

func oaArray(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": items}
}

func oaStringProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func oaIntProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func oaBoolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func oaQueryParam(name string, schema map[string]any, desc string, required bool) map[string]any {
	return map[string]any{"name": name, "in": "query", "required": required, "schema": schema, "description": desc}
}

func oaPathParam(name, desc string) map[string]any {
	return map[string]any{"name": name, "in": "path", "required": true, "schema": oaType("string"), "description": desc}
}

func oaRequestBody(schema map[string]any) map[string]any {
	return map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": schema}}}
}

func oaErrorResponses(codes ...int) map[string]any {
	out := make(map[string]any, len(codes))
	for _, code := range codes {
		out[fmt.Sprint(code)] = map[string]any{
			"description": http.StatusText(code),
			"content":     map[string]any{"application/json": map[string]any{"schema": oaRef("Error")}},
		}
	}
	return out
}

// oaOpSpec 描述单个操作的文档元数据。
type oaOpSpec struct {
	summary        string
	opID           string
	params         []map[string]any
	body           map[string]any
	success        string // 成功状态码（空串 = 无成功响应文档）
	successDesc    string
	successSchema  map[string]any // nil = 无 JSON body（如 204）
	successContent map[string]any // 非 nil 时直接作为响应 content（多媒体类型，如导出 json+csv）
	errors         []int
	noAuth         bool
	extra          map[string]any
}

// oaPathEntry 把一个路径下全部方法组装为 OpenAPI path item，并注入
// x-required-role / x-pat-permissions（与 consoleRequiredRole /
// patRoutePermissions 实时一致）。
func (s *Server) oaPathEntry(path string, ops map[string]oaOpSpec) map[string]any {
	out := make(map[string]any, len(ops))
	for method, op := range ops {
		entry := map[string]any{"summary": op.summary, "operationId": op.opID}
		if len(op.params) > 0 {
			entry["parameters"] = op.params
		}
		if op.body != nil {
			entry["requestBody"] = op.body
		}
		responses := map[string]any{}
		if op.success != "" {
			resp := map[string]any{"description": op.successDesc}
			switch {
			case op.successContent != nil:
				resp["content"] = op.successContent
			case op.successSchema != nil:
				resp["content"] = map[string]any{"application/json": map[string]any{"schema": op.successSchema}}
			}
			responses[op.success] = resp
		}
		for code, resp := range oaErrorResponses(op.errors...) {
			responses[code] = resp
		}
		entry["responses"] = responses
		if !op.noAuth {
			pattern := strings.ToUpper(method) + " " + path
			entry["x-required-role"] = string(consoleRequiredRole(pattern))
			perm, mapped := patRoutePermission(pattern)
			if !mapped {
				perm = patRouteDenied // 未映射的受保护路由对受限令牌默认拒绝
			}
			entry["x-pat-permissions"] = perm
		}
		for k, v := range op.extra {
			entry[k] = v
		}
		out[method] = entry
	}
	return out
}

func (s *Server) buildOpenAPIPaths() map[string]any {
	paths := map[string]any{}
	add := func(path string, ops map[string]oaOpSpec) { paths[path] = s.oaPathEntry(path, ops) }

	// ---- 免认证 ----
	add("/api/v1/health", map[string]oaOpSpec{
		"get": {summary: "Master 存活探测（免认证）", opID: "getHealth", success: "200", successDesc: "OK", successSchema: oaType("object"), noAuth: true},
	})
	add("/metrics", map[string]oaOpSpec{
		"get": {summary: "Prometheus 指标（免认证）", opID: "getMetrics", success: "200", successDesc: "text/plain 指标", noAuth: true},
	})
	add("/api/v1/enroll", map[string]oaOpSpec{
		"post": {summary: "Agent 注册（携带注册口令）", opID: "agentEnroll", success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{400, 401, 500}, noAuth: true},
	})
	add("/api/v1/agent/connect", map[string]oaOpSpec{
		"get": {summary: "Agent SSE 连接", opID: "agentConnect", success: "200", successDesc: "SSE 流", noAuth: true},
	})
	add("/api/v1/agent/deregister", map[string]oaOpSpec{
		"post": {summary: "Agent 注销", opID: "agentDeregister", success: "200", successDesc: "OK", successSchema: oaType("object"), noAuth: true},
	})
	add("/install-agent.sh", map[string]oaOpSpec{
		"get": {summary: "Agent 安装脚本（bash）", opID: "getInstallScriptSh", success: "200", successDesc: "shell 脚本", noAuth: true},
	})
	add("/install-agent.ps1", map[string]oaOpSpec{
		"get": {summary: "Agent 安装脚本（PowerShell）", opID: "getInstallScriptPs1", success: "200", successDesc: "PowerShell 脚本", noAuth: true},
	})
	add("/downloads/{filename}", map[string]oaOpSpec{
		"get": {summary: "下载 Agent 二进制/包", opID: "downloadAgentFile", params: []map[string]any{oaPathParam("filename", "文件名")}, success: "200", successDesc: "文件流", errors: []int{404}, noAuth: true},
	})
	add("/llms.txt", map[string]oaOpSpec{
		"get": {summary: "LLM 上下文纯文本索引（免认证）", opID: "getLlmsTxt", success: "200", successDesc: "text/plain", noAuth: true},
	})
	add("/docs", map[string]oaOpSpec{
		"get": {summary: "自包含 HTML API 文档（免认证）", opID: "getDocsHTML", success: "200", successDesc: "text/html", noAuth: true},
	})
	add("/api/docs", map[string]oaOpSpec{
		"get": {summary: "自包含 HTML API 文档（/docs 别名）", opID: "getDocsHTMLAlias", success: "200", successDesc: "text/html", noAuth: true},
	})

	// ---- 文档目录 ----
	add("/api/v1/openapi.json", map[string]oaOpSpec{
		"get": {summary: "本 OpenAPI 3.1 规范", opID: "getOpenAPISpec", success: "200", successDesc: "OpenAPI 文档", successSchema: oaType("object")},
	})
	add("/api/v1/commands/schema", map[string]oaOpSpec{
		"get": {summary: "节点指令动作目录（action/role/read_only/params）", opID: "getCommandsSchema", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})

	// ---- 认证与账号 ----
	add("/api/v1/auth/login", map[string]oaOpSpec{
		"post": {
			summary: "控制台登录（下发 backplane_session Cookie）", opID: "consoleLogin", noAuth: true,
			body: oaRequestBody(map[string]any{
				"type": "object",
				"properties": map[string]any{
					"username": oaStringProp("用户名"),
					"password": oaStringProp("密码"),
					"remember": oaBoolProp("勾选后签发 30 天长效会话"),
				},
				"required": []string{"username", "password"},
			}),
			success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{400, 401, 429},
		},
	})
	add("/api/v1/auth/session", map[string]oaOpSpec{
		"get": {summary: "当前会话用户", opID: "getAuthSession", success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{401}},
	})
	add("/api/v1/auth/logout", map[string]oaOpSpec{
		"post": {summary: "登出（清除会话 Cookie）", opID: "consoleLogout", success: "204", successDesc: "No Content", errors: []int{401}},
	})
	add("/api/v1/auth/password", map[string]oaOpSpec{
		"post": {
			summary: "修改当前用户密码", opID: "changeConsolePassword",
			body: oaRequestBody(map[string]any{
				"type": "object",
				"properties": map[string]any{
					"current_password": oaStringProp("当前密码"),
					"password":         oaStringProp("新密码（12-256 字节）"),
				},
				"required": []string{"current_password", "password"},
			}),
			success: "204", successDesc: "No Content", errors: []int{400, 401},
		},
	})
	add("/api/v1/auth/users", map[string]oaOpSpec{
		"get":  {summary: "控制台账号列表", opID: "listConsoleUsers", success: "200", successDesc: "OK", successSchema: oaType("object")},
		"post": {summary: "新建控制台账号", opID: "createConsoleUser", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaRef("APITokenCreateRequest")), errors: []int{400}},
	})
	add("/api/v1/auth/users/{username}", map[string]oaOpSpec{
		"put":    {summary: "更新控制台账号（角色/密码）", opID: "updateConsoleUser", params: []map[string]any{oaPathParam("username", "用户名")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{400}},
		"delete": {summary: "删除控制台账号", opID: "deleteConsoleUser", params: []map[string]any{oaPathParam("username", "用户名")}, success: "204", successDesc: "No Content", errors: []int{400}},
	})

	// ---- PAT（个人访问令牌）----
	add("/api/v1/auth/tokens", map[string]oaOpSpec{
		"get": {
			summary: "列出 PAT 令牌（admin；受限令牌 403）", opID: "listAPITokens",
			success: "200", successDesc: "OK", successSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tokens": oaArray(oaRef("APITokenView")),
				},
			},
		},
		"post": {
			summary: "创建 PAT 令牌（admin；secret 仅返回一次；policy 省略=无限制，显式=受限）", opID: "createAPIToken",
			body:    oaRequestBody(oaRef("APITokenCreateRequest")),
			success: "200", successDesc: "OK", successSchema: oaRef("APITokenCreateResponse"), errors: []int{400},
		},
	})
	add("/api/v1/auth/tokens/{id}", map[string]oaOpSpec{
		"delete": {
			summary: "撤销指定 PAT 令牌", opID: "revokeAPIToken",
			params:  []map[string]any{oaPathParam("id", "令牌 ID")},
			success: "204", successDesc: "No Content（空响应体）", errors: []int{404},
		},
	})
	add("/api/v1/tokens", map[string]oaOpSpec{
		"post": {
			summary: "创建 Agent 注册口令（与 PAT 是两套体系）", opID: "createEnrollmentToken",
			body: oaRequestBody(map[string]any{
				"type": "object",
				"properties": map[string]any{
					"reusable":    oaBoolProp("是否可重复使用"),
					"ttl_seconds": oaIntProp("有效期秒数（<=0 永不过期）"),
				},
			}),
			success: "201", successDesc: "Created", successSchema: oaType("object"), errors: []int{400, 500},
		},
	})

	// ---- 节点与集群 ----
	add("/api/v1/nodes", map[string]oaOpSpec{
		"get": {summary: "节点列表（受限 PAT 按 nodes.read + 节点作用域过滤）", opID: "listNodes", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/nodes/{id}", map[string]oaOpSpec{
		"get":    {summary: "单节点详情", opID: "getNode", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
		"delete": {summary: "删除节点（在线节点 409）", opID: "deleteNode", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404, 409}},
	})
	add("/api/v1/nodes/{id}/meta", map[string]oaOpSpec{
		"put": {summary: "更新节点元数据（alias/group/tags/notes）", opID: "updateNodeMeta", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 404}},
	})
	add("/api/v1/cluster/summary", map[string]oaOpSpec{
		"get": {summary: "集群聚合摘要（节点数/在线率/告警数等）", opID: "getClusterSummary", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/ws/events", map[string]oaOpSpec{
		"get": {summary: "控制台事件 WebSocket 流", opID: "wsEvents", success: "101", successDesc: "WebSocket Upgrade"},
	})
	add("/api/v1/topology", map[string]oaOpSpec{
		"get": {summary: "集群拓扑聚合", opID: "getTopology", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/nodes/{id}/topology", map[string]oaOpSpec{
		"get": {summary: "节点硬件拓扑（主机/传感器/磁盘/网络）", opID: "getNodeTopology", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
	})
	add("/api/v1/nodes/{id}/topology/layout", map[string]oaOpSpec{
		"put": {summary: "保存节点拓扑布局", opID: "saveNodeLayout", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 404}},
	})
	add("/api/v1/nodes/{id}/metrics/history", map[string]oaOpSpec{
		"get": {
			summary: "节点历史指标采样（CPU/内存/磁盘/网络/传感器）", opID: "getNodeMetricsHistory",
			params: []map[string]any{
				oaPathParam("id", "节点 ID"),
				oaQueryParam("since_ts", oaIntProp("Unix 秒下限"), "仅返回该时间之后的采样", false),
			},
			success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404},
		},
	})
	add("/api/v1/nodes/{id}/kernel-logs", map[string]oaOpSpec{
		"get": {
			summary: "已持久化的内核日志（dmesg）", opID: "getNodeKernelLogs",
			params: []map[string]any{
				oaPathParam("id", "节点 ID"),
				oaQueryParam("since_idx", oaIntProp("采样索引下限"), "仅返回增量条目", false),
			},
			success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404},
		},
	})
	add("/api/v1/nodes/{id}/command", map[string]oaOpSpec{
		"post": {
			summary: "执行 Agent 指令（action 目录见 /api/v1/commands/schema；动作级角色收敛）", opID: "executeNodeCommand",
			params: []map[string]any{oaPathParam("id", "节点 ID")},
			body: oaRequestBody(map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": oaStringProp("动作名"),
					"params": map[string]any{"type": "object", "description": "动作参数"},
				},
				"required": []string{"action"},
			}),
			success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{400, 403, 404, 413, 502},
		},
	})
	add("/api/v1/nodes/{id}/files/download", map[string]oaOpSpec{
		"get": {summary: "下载节点文件", opID: "downloadNodeFile", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "文件流", errors: []int{400, 404, 502}},
	})
	add("/api/v1/nodes/{id}/files/upload", map[string]oaOpSpec{
		"post": {summary: "上传文件到节点", opID: "uploadNodeFile", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{400, 404, 413, 502}},
	})
	add("/api/v1/nodes/{id}/terminal", map[string]oaOpSpec{
		"get": {summary: "节点终端 WebSocket（经 Agent）", opID: "nodeTerminalWS", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "101", successDesc: "WebSocket Upgrade", errors: []int{404}},
	})
	add("/api/v1/nodes/{id}/blueprint", map[string]oaOpSpec{
		"get": {summary: "节点蓝图（期望配置）", opID: "getNodeBlueprint", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
	})
	add("/api/v1/nodes/{id}/webservices-targets", map[string]oaOpSpec{
		"get": {summary: "节点 Webservices 采集目标列表", opID: "listWebSvcTargets", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
		"put": {summary: "保存节点 Webservices 采集目标", opID: "upsertWebSvcTarget", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 404}},
	})
	add("/api/v1/nodes/{id}/webservices-targets/{targetId}", map[string]oaOpSpec{
		"delete": {summary: "删除节点 Webservices 采集目标", opID: "deleteWebSvcTarget", params: []map[string]any{oaPathParam("id", "节点 ID"), oaPathParam("targetId", "目标 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
	})
	add("/api/v1/nodes/{id}/webservices-metrics", map[string]oaOpSpec{
		"get": {summary: "节点 Webservices 指标", opID: "getWebSvcMetrics", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
	})
	add("/api/v1/nodes/{id}/perf-analysis", map[string]oaOpSpec{
		"get": {summary: "节点性能诊断（perf/PSI）", opID: "getPerfAnalysis", params: []map[string]any{oaPathParam("id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
	})
	add("/api/v1/webservices/overview", map[string]oaOpSpec{
		"get": {summary: "Webservices 集群总览", opID: "getWebServicesOverview", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/inspections", map[string]oaOpSpec{
		"post": {
			summary: "分组巡检（NDJSON：total + 各节点 findings/severity；opt-in 健康类别输出 health[] coverage）", opID: "runGroupInspection",
			body: oaRequestBody(map[string]any{
				"type": "object",
				"properties": map[string]any{
					"group":  oaStringProp("节点分组"),
					"checks": map[string]any{"type": "array", "items": oaEnum("services", "disks", "kernel", "raid", "smart", "network", "firmware", "pressure")},
				},
				"required": []string{"group"},
			}),
			success: "200", successDesc: "NDJSON：首行 {\"total\":N}，随后每节点一行；健康类别 raid/smart/network/firmware/pressure 附 health[] coverage（healthy|degraded|unavailable|unsupported）",
			errors: []int{400, 403, 502},
		},
	})

	// ---- 任务中心（S3 Job Center） ----
	add("/api/v1/jobs", map[string]oaOpSpec{
		"get": {
			summary: "任务中心：任务摘要列表（跨主体监督仅限 Cookie 管理员与无限制 admin PAT；受限 PAT 一律 owner-only；节点结果按当前令牌作用域过滤）", opID: "listJobs",
			extra: map[string]any{
				"description": "任务可见性权威策略（与实现一致）：Cookie 会话管理员与无限制 admin PAT（policy 省略，Policy==nil）跨主体可见全部任务；受限 admin PAT（policy 显式，即使 admin 角色）一律 owner-only，仅见同一凭据创建的任务；无限制 PAT 非管理员仅见同凭据任务；Cookie 非管理员仅见本账号创建的任务。可见即可取消（同一裁决）。受限 PAT 的节点结果另按令牌 node_ids/groups 实时作用域过滤。",
			},
			success: "200", successDesc: "OK", successSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"jobs":  oaArray(oaRef("BatchJob")),
					"count": oaIntProp("任务条数"),
				},
			},
		},
		"post": {
			summary: "创建分组批量任务（service_control/hardware_snapshot/ai_snapshot/package_check；类型级授权见 x-roles-by-type / x-pat-permissions-by-type），持久化后回 202 异步执行", opID: "createJob",
			params: []map[string]any{
				{
					"name": "Idempotency-Key", "in": "header", "required": false,
					"schema": oaType("string"), "description": "可选幂等键：绑定发起主体与请求体，重试返回既有任务",
				},
			},
			body:    oaRequestBody(oaRef("JobCreateRequest")),
			success: "202", successDesc: "已创建（queued）", successSchema: map[string]any{"type": "object", "properties": map[string]any{"job": oaRef("BatchJob")}},
			errors: []int{400, 403, 409, 413, 429, 503},
			extra: map[string]any{
				"description": "类型级授权矩阵（在路由级最低角色 operator 之上按类型收敛）：最低角色 service_control/hardware_snapshot/ai_snapshot=operator、package_check=admin（viewer 一律 403）；受限 PAT（policy 显式）拒绝 service_control 与 package_check；hardware_snapshot 需 inspections.run+nodes.read+topology.read+metrics.read；ai_snapshot 需 inspections.run+ai.read+nodes.read；另受令牌 groups/node_ids 作用域约束（分组不覆盖 403，目标节点按作用域过滤）。",
				"x-roles-by-type": map[string]any{
					"service_control":   "operator",
					"hardware_snapshot": "operator",
					"ai_snapshot":       "operator",
					"package_check":     "admin",
				},
				"x-pat-permissions-by-type": map[string]any{
					"service_control":   patRouteDenied,
					"hardware_snapshot": "inspections.run+nodes.read+topology.read+metrics.read",
					"ai_snapshot":       "inspections.run+ai.read+nodes.read",
					"package_check":     patRouteDenied,
				},
			},
		},
	})
	add("/api/v1/jobs/{id}", map[string]oaOpSpec{
		"get": {summary: "任务详情（元数据、进度与节点结果；可见性同任务列表：Cookie/无限制 admin PAT 管理员监督，受限 PAT owner-only）", opID: "getJob", params: []map[string]any{oaPathParam("id", "作业 ID")}, success: "200", successDesc: "OK", successSchema: oaRef("BatchJob"), errors: []int{403, 404}},
	})
	add("/api/v1/jobs/{id}/nodes/{node_id}", map[string]oaOpSpec{
		"get": {summary: "单节点执行输出（可见性同任务详情）", opID: "getJobNode", params: []map[string]any{oaPathParam("id", "作业 ID"), oaPathParam("node_id", "节点 ID")}, success: "200", successDesc: "OK", successSchema: oaRef("JobNodeResult"), errors: []int{403, 404}},
	})
	add("/api/v1/jobs/{id}/cancel", map[string]oaOpSpec{
		"post": {summary: "请求取消任务（提交者本人，或 Cookie 管理员/无限制 admin PAT；受限 PAT 仅本人任务；pending 节点不再启动）", opID: "cancelJob", params: []map[string]any{oaPathParam("id", "作业 ID")}, success: "202", successDesc: "cancelling", successSchema: map[string]any{"type": "object", "properties": map[string]any{"job": oaRef("BatchJob")}}, errors: []int{403, 404, 409, 500}},
	})
	add("/api/v1/jobs/{id}/export", map[string]oaOpSpec{
		"get": {
			summary: "导出任务（format=json|csv，默认 json；均为附件流；可见性同任务详情）", opID: "exportJob",
			params: []map[string]any{
				oaPathParam("id", "作业 ID"),
				oaQueryParam("format", oaEnum("json", "csv"), "导出格式，默认 json", false),
			},
			success: "200", successDesc: "附件流（format=json → application/json 信封；format=csv → text/csv，encoding/csv 转义并中和公式前缀）",
			successContent: map[string]any{
				"application/json": map[string]any{"schema": oaRef("JobExportResponse")},
				"text/csv": map[string]any{
					"schema": map[string]any{
						"type":        "string",
						"description": "CSV 附件流：表头 job_id,job_type,group,job_status,node_id,hostname,node_status,duration_ms,summary,error,error_code；不可信字段公式前缀中和（=、+、-、@ 前置单引号）",
					},
				},
			},
			errors: []int{400, 403, 404},
		},
	})

	// ---- 蓝图目录 ----
	add("/api/v1/blueprints/catalog", map[string]oaOpSpec{
		"get": {summary: "蓝图目录", opID: "getBlueprintCatalog", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/blueprints/item/{path...}", map[string]oaOpSpec{
		"get": {summary: "蓝图条目内容", opID: "getBlueprintItem", params: []map[string]any{oaPathParam("path", "条目路径")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
	})
	add("/api/v1/blueprints/sync", map[string]oaOpSpec{
		"post": {summary: "同步蓝图到节点", opID: "syncBlueprints", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 502}},
	})

	// ---- 版本 ----
	add("/api/v1/versions/inventory", map[string]oaOpSpec{
		"get": {summary: "固件/驱动版本清单（observations）", opID: "getVersionInventory", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/versions/baseline", map[string]oaOpSpec{
		"put": {summary: "设置版本基线（key/version）", opID: "setVersionBaseline", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400}},
	})

	// ---- AI ----
	add("/api/v1/ai/overview", map[string]oaOpSpec{
		"get": {summary: "AI 服务总览（本地发现 + 手工维护端点）", opID: "getAIOverview", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/nodes/{id}/ai", map[string]oaOpSpec{
		"get": {
			summary: "节点级 AI 服务详情", opID: "getNodeAI",
			params:  []map[string]any{oaPathParam("id", "节点 ID"), oaQueryParam("refresh", oaStringProp("1"), "传 1 强制刷新", false)},
			success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404},
		},
	})
	add("/api/v1/ai/endpoints", map[string]oaOpSpec{
		"get":  {summary: "手工维护 AI 端点列表（脱敏）", opID: "listAIEndpoints", success: "200", successDesc: "OK", successSchema: oaType("object")},
		"post": {summary: "新增/更新手工 AI 端点", opID: "upsertAIEndpoint", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400}},
	})
	add("/api/v1/ai/endpoints/{id}", map[string]oaOpSpec{
		"delete": {summary: "删除指定 AI 端点", opID: "deleteAIEndpoint", params: []map[string]any{oaPathParam("id", "端点 ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
	})
	add("/api/v1/ai/ip-stats", map[string]oaOpSpec{
		"get": {
			summary: "AI 服务客户端 IP 统计（代理/网关来源区分 + 滚动窗口；受限 PAT 需 ai.read 且按节点作用域过滤）", opID: "getAIIPStats",
			params: []map[string]any{
				oaQueryParam("node_id", oaType("string"), "按节点限定统计键过滤", false),
				oaQueryParam("service_id", oaType("string"), "精确服务或手工端点身份", false),
				oaQueryParam("ip", oaType("string"), "精确归一化 IPv4/IPv6 地址", false),
				oaQueryParam("source", oaEnum("proxy", "gateway"), "来源过滤；缺省双来源", false),
				oaQueryParam("window", oaEnum("30m", "1h", "24h", "7d", "all"), "滚动窗口，默认 all（lifetime）", false),
				oaQueryParam("group_by", oaEnum("ip", "ip_source"), "聚合维度，默认 ip", false),
				oaQueryParam("limit", oaIntProp("结果上限 1-10000"), "默认 10000", false),
			},
			success: "200", successDesc: "OK", successSchema: oaRef("AIIPStatsResponse"), errors: []int{400, 403},
		},
	})
	add("/api/v1/ai/history", map[string]oaOpSpec{
		"get": {
			summary: "AI 每服务历史时序（受限 PAT 需 ai.read；Master 按最大 2016 点可能上调 step）", opID: "getAIHistory",
			params: []map[string]any{
				oaQueryParam("node_id", oaType("string"), "按节点精确过滤", false),
				oaQueryParam("service_id", oaType("string"), "按服务精确过滤", false),
				oaQueryParam("range", oaEnum("30m", "1h", "6h", "24h", "7d", "30d"), "查询范围，默认 1h", false),
				oaQueryParam("step", oaIntProp("步长秒（正整数）"), "缺省按范围自适应（约 180 点）", false),
			},
			success: "200", successDesc: "OK", successSchema: oaRef("AIHistoryResponse"), errors: []int{400, 403},
		},
	})
	add("/api/v1/ai/regressions", map[string]oaOpSpec{
		"get": {
			summary: "AI 回归检测（当前窗口 vs 前一等长窗口；样本不足返回 insufficient_data，属成功查询）", opID: "getAIRegressions",
			params: []map[string]any{
				oaQueryParam("node_id", oaType("string"), "按节点精确过滤", false),
				oaQueryParam("service_id", oaType("string"), "按服务精确过滤", false),
				oaQueryParam("window", oaEnum("30m", "1h", "6h", "24h", "7d"), "当前窗口，默认 1h", false),
				oaQueryParam("baseline", oaEnum("previous"), "基线，仅支持 previous（默认）", false),
			},
			success: "200", successDesc: "OK", successSchema: oaRef("AIRegressionsResponse"), errors: []int{400, 403},
		},
	})
	add("/api/v1/ai/proxy/{service_id}/{path...}", map[string]oaOpSpec{
		"get":    {summary: "AI 服务透明代理（不泄漏控制台会话 Cookie）", opID: "proxyAIService", params: []map[string]any{oaPathParam("service_id", "服务身份"), oaPathParam("path", "透传子路径（不透明原样转发）")}, success: "200", successDesc: "OK", errors: []int{400, 403, 404, 502}},
		"post":   {summary: "AI 服务透明代理（POST）", opID: "proxyAIServicePOST", params: []map[string]any{oaPathParam("service_id", "服务身份"), oaPathParam("path", "透传子路径（不透明原样转发）")}, success: "200", successDesc: "OK", errors: []int{400, 403, 404, 502}},
		"put":    {summary: "AI 服务透明代理（PUT）", opID: "proxyAIServicePUT", params: []map[string]any{oaPathParam("service_id", "服务身份"), oaPathParam("path", "透传子路径（不透明原样转发）")}, success: "200", successDesc: "OK", errors: []int{400, 403, 404, 502}},
		"delete": {summary: "AI 服务透明代理（DELETE）", opID: "proxyAIServiceDELETE", params: []map[string]any{oaPathParam("service_id", "服务身份"), oaPathParam("path", "透传子路径（不透明原样转发）")}, success: "200", successDesc: "OK", errors: []int{400, 403, 404, 502}},
	})

	// ---- 告警 ----
	ruleEnvelope := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ok":   oaBoolProp("是否成功"),
			"rule": oaRef("AlertRule"),
		},
		"required": []string{"ok", "rule"},
	}
	add("/api/v1/alerts/rules", map[string]oaOpSpec{
		"get": {summary: "列出已配置告警规则", opID: "listAlertRules", success: "200", successDesc: "OK", successSchema: map[string]any{"type": "object", "properties": map[string]any{"rules": oaArray(oaRef("AlertRule"))}}},
		"put": {summary: "更新告警规则（字段级补丁；集合路径 id 必填，body 是唯一来源）", opID: "upsertAlertRule", success: "200", successDesc: "OK", successSchema: ruleEnvelope, body: oaRequestBody(oaRef("AlertRuleUpsertRequest")), errors: []int{400, 404}},
	})
	add("/api/v1/alerts/rules/{id}", map[string]oaOpSpec{
		"put": {summary: "更新指定告警规则（主路径，字段级补丁；路径 id 为准，body id 忽略）", opID: "upsertAlertRuleAtPath", params: []map[string]any{oaPathParam("id", "规则 ID")}, success: "200", successDesc: "OK", successSchema: ruleEnvelope, body: oaRequestBody(oaRef("AlertRuleUpdateRequest")), errors: []int{400, 404}},
	})
	add("/api/v1/alerts/history", map[string]oaOpSpec{
		"get": {
			summary: "告警事件历史", opID: "listAlertEvents",
			params: []map[string]any{
				oaQueryParam("status", oaEnum("firing", "resolved", "acked"), "按状态过滤", false),
				oaQueryParam("limit", oaIntProp("返回条数上限"), "默认 50", false),
			},
			success: "200", successDesc: "OK", successSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"events":       oaArray(oaRef("AlertEvent")),
					"firing_count": oaIntProp("当前 firing 事件数"),
				},
			},
			errors: []int{400},
		},
	})
	add("/api/v1/alerts/history/{id}/ack", map[string]oaOpSpec{
		"post": {summary: "确认（ack）告警事件", opID: "ackAlertEvent", params: []map[string]any{oaPathParam("id", "事件 ID")}, success: "200", successDesc: "OK", successSchema: map[string]any{"type": "object", "properties": map[string]any{"ok": oaBoolProp("是否成功"), "event": oaRef("AlertEvent")}}, errors: []int{404}},
	})
	add("/api/v1/alerts/webhooks", map[string]oaOpSpec{
		"get":  {summary: "Webhook 目标列表（脱敏视图）", opID: "listAlertWebhooks", success: "200", successDesc: "OK", successSchema: oaType("object")},
		"put":  {summary: "更新 Webhook 目标（body 带 id）", opID: "upsertAlertWebhook", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 404}},
		"post": {summary: "新建 Webhook 目标", opID: "createAlertWebhook", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400}},
	})
	add("/api/v1/alerts/webhooks/{id}", map[string]oaOpSpec{
		"put":    {summary: "更新指定 Webhook 目标", opID: "upsertAlertWebhookAtPath", params: []map[string]any{oaPathParam("id", "Webhook ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 404}},
		"delete": {summary: "删除指定 Webhook 目标", opID: "deleteAlertWebhook", params: []map[string]any{oaPathParam("id", "Webhook ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404}},
	})
	add("/api/v1/alerts/webhooks/{id}/test", map[string]oaOpSpec{
		"post": {summary: "对指定 Webhook 目标发送同步连通性探测", opID: "testAlertWebhook", params: []map[string]any{oaPathParam("id", "Webhook ID")}, success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{404, 502}},
	})
	add("/api/v1/alerts/silences", map[string]oaOpSpec{
		"get": {
			summary: "维护静默窗口列表（受限 PAT 需 alerts.read；全集群窗口对受限令牌不可见）", opID: "listAlertSilences",
			success: "200", successDesc: "OK", successSchema: map[string]any{"type": "object", "properties": map[string]any{"silences": oaArray(oaRef("AlertSilenceView"))}},
		},
		"post": {
			summary: "创建维护静默窗口（operator；name/reason 必填，至少一个范围维度）", opID: "createAlertSilence",
			body:    oaRequestBody(oaRef("AlertSilenceWindow")),
			success: "200", successDesc: "OK", successSchema: map[string]any{"type": "object", "properties": map[string]any{"ok": oaBoolProp("是否成功"), "silence": oaRef("AlertSilenceWindow")}},
			errors: []int{400},
		},
	})
	add("/api/v1/alerts/silences/preview", map[string]oaOpSpec{
		"post": {
			summary: "预览静默窗口命中范围（节点/规则类型/当前 firing 事件；建议创建前先 preview）", opID: "previewAlertSilence",
			body:    oaRequestBody(oaRef("AlertSilenceWindow")),
			success: "200", successDesc: "OK", successSchema: oaRef("AlertSilencePreview"),
			errors: []int{400},
		},
	})
	add("/api/v1/alerts/silences/{id}", map[string]oaOpSpec{
		"delete": {summary: "删除维护静默窗口", opID: "deleteAlertSilence", params: []map[string]any{oaPathParam("id", "窗口 ID")}, success: "200", successDesc: "OK", successSchema: map[string]any{"type": "object", "properties": map[string]any{"ok": oaBoolProp("是否成功")}}, errors: []int{404}},
	})

	// ---- BMC ----
	add("/api/v1/bmc", map[string]oaOpSpec{
		"get": {summary: "BMC 设备清单（发现 + 手工 + Redfish 缓存 + 凭据状态）", opID: "listBMCs", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/bmc/credentials", map[string]oaOpSpec{
		"put": {summary: "更新 BMC 凭据（scope=default|host）", opID: "updateBMCCredentials", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 500}},
	})
	add("/api/v1/bmc/probe-batch", map[string]oaOpSpec{
		"post": {summary: "批量探测 BMC（Redfish，最多 64 IP，有界并发）", opID: "batchProbeBMC", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 502}},
	})
	add("/api/v1/appliances/probe", map[string]oaOpSpec{
		"post": {summary: "单目标 BMC 探测（Redfish/SNMP）", opID: "probeAppliance", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 502, 503}},
	})
	add("/api/v1/bmc/power", map[string]oaOpSpec{
		"post": {
			summary: "BMC 电源控制（on/off/cycle；off/cycle 必须 confirm:true；每目标 IP 同时仅一个验证中操作）", opID: "bmcPowerControl",
			body:    oaRequestBody(oaRef("BmcPowerRequest")),
			success: "200", successDesc: "OK（含 operation_id/dispatch_status/verification_status 追踪字段）", successSchema: map[string]any{"allOf": []any{oaType("object"), oaRef("BmcPowerTracking")}},
			errors: []int{400, 409, 502, 503},
		},
	})
	add("/api/v1/bmc/operations/{id}", map[string]oaOpSpec{
		"get": {
			summary: "BMC 电源操作验证进度（cycle 附 agent_recovery: waiting|recovered|unavailable）", opID: "getBmcOperation",
			params:  []map[string]any{oaPathParam("id", "operation_id")},
			success: "200", successDesc: "OK", successSchema: oaRef("BmcOperationInspect"), errors: []int{404},
		},
	})

	// ---- 审计 / 系统 ----
	add("/api/v1/audit", map[string]oaOpSpec{
		"get": {
			summary: "审计事件六维过滤查询", opID: "listAuditEvents",
			params: []map[string]any{
				oaQueryParam("category", oaType("string"), "按分类过滤", false),
				oaQueryParam("node_id", oaType("string"), "按节点过滤", false),
				oaQueryParam("status", oaEnum("success", "failed"), "按状态过滤", false),
				oaQueryParam("q", oaType("string"), "关键词", false),
				oaQueryParam("limit", oaIntProp("条数上限"), "默认 50", false),
				oaQueryParam("offset", oaIntProp("偏移"), "默认 0", false),
			},
			success: "200", successDesc: "OK", successSchema: oaType("object"),
		},
	})
	add("/api/v1/system/info", map[string]oaOpSpec{
		"get": {summary: "系统信息", opID: "getSystemInfo", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/system/settings", map[string]oaOpSpec{
		"get": {summary: "读取系统设置", opID: "getSystemSettings", success: "200", successDesc: "OK", successSchema: oaType("object")},
		"put": {summary: "更新系统设置", opID: "putSystemSettings", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400}},
	})
	add("/api/v1/system/intervals/broadcast", map[string]oaOpSpec{
		"post": {summary: "广播采样间隔设置到全部 Agent", opID: "broadcastIntervals", success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{502}},
	})
	add("/api/v1/system/restart", map[string]oaOpSpec{
		"post": {summary: "重启 Master 进程", opID: "restartMaster", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/system/update/check", map[string]oaOpSpec{
		"get": {summary: "检查 Master/Agent 更新", opID: "checkUpdates", success: "200", successDesc: "OK", successSchema: oaType("object")},
	})
	add("/api/v1/system/update/master", map[string]oaOpSpec{
		"post": {summary: "升级 Master 二进制并重启", opID: "updateMaster", success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{502}},
	})
	add("/api/v1/system/update/agents", map[string]oaOpSpec{
		"post": {summary: "批量升级 Agent", opID: "batchUpdateAgents", success: "200", successDesc: "OK", successSchema: oaType("object"), body: oaRequestBody(oaType("object")), errors: []int{400, 502}},
	})
	add("/api/v1/system/db/test", map[string]oaOpSpec{
		"post": {summary: "测试数据库连接", opID: "testDBConnection", success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{502}},
	})
	add("/api/v1/system/db/migrate", map[string]oaOpSpec{
		"post": {summary: "执行数据库迁移", opID: "migrateDB", success: "200", successDesc: "OK", successSchema: oaType("object"), errors: []int{500}},
	})

	return paths
}

// --- OpenAPI components ---

func (s *Server) buildOpenAPIComponents() map[string]any {
	// 告警规则补丁字段（集合路径与 /{id} 路径共享，P1-17）。min_requests 三态：
	// 缺省 = 保留；显式 null = 清除回落默认；显式正整数（1-1000000）= 覆盖，0 非法 400。
	rulePatchProps := map[string]any{
		"name":         oaStringProp("规则名"),
		"enabled":      oaBoolProp("是否启用"),
		"type":         oaStringProp("规则类型（node_offline/cpu_high/ai_error_rate_high/ai_regression/...）"),
		"severity":     oaEnum("info", "warning", "critical"),
		"threshold":    map[string]any{"type": "number"},
		"duration_sec": oaIntProp("持续秒数"),
		"cooldown_sec": oaIntProp("冷却秒数"),
		"window":       oaStringProp("AI 评估窗口（错误率 1m/5m/15m/30m/1h；回归 30m/1h/6h/24h/7d）"),
		"min_requests": map[string]any{
			"anyOf": []any{
				map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000, "description": "网关错误率最低请求数门槛（正整数）"},
				map[string]any{"type": "null"},
			},
			"description": "显式 null = 清除（回落默认）；显式正整数 = 覆盖；0 非法（400）",
		},
		"metric":     oaStringProp("回归关注指标（空串 = 全部）"),
		"service_id": oaStringProp("节点内精确服务过滤（空串 = 全部服务）"),
	}
	ruleUpdateProps := map[string]any{"id": oaStringProp("规则 ID（/{id} 路径忽略，以路径为准）")}
	for k, v := range rulePatchProps {
		ruleUpdateProps[k] = v
	}
	ruleUpsertProps := map[string]any{"id": oaStringProp("规则 ID（集合路径必填，路径无 id 时以 body 为准）")}
	for k, v := range rulePatchProps {
		ruleUpsertProps[k] = v
	}
	return map[string]any{
		"Error": map[string]any{
			"type":        "object",
			"description": "统一错误信封。writeJSONError 仅返回 {\"error\":...}，部分端点（如 BMC 派发失败）额外携带 ok:false，故 ok 不作通用必填。",
			"properties": map[string]any{
				"error": oaStringProp("错误消息"),
				"ok":    oaBoolProp("部分失败响应附带的 ok:false"),
			},
			"required": []string{"error"},
		},
		"TokenPolicy": map[string]any{
			"type":        "object",
			"description": "PAT 显式受限策略。省略/null=角色 RBAC 内无限制；显式（含空结构体）=三维度同时收窄：permissions 空集合不授予任何受保护权限；node_ids 与 groups 命中为 OR，双维度均空匹配 0 个节点；分组成员实时解析。",
			"properties": map[string]any{
				"permissions": map[string]any{"type": "array", "items": oaEnum("nodes.read", "topology.read", "metrics.read", "ai.read", "alerts.read", "alerts.ack", "inspections.run"), "maxItems": 7},
				"groups":      map[string]any{"type": "array", "items": oaType("string"), "maxItems": 64},
				"node_ids":    map[string]any{"type": "array", "items": oaType("string"), "maxItems": 256},
			},
		},
		"APITokenView": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":              oaStringProp("令牌 ID"),
				"name":            oaStringProp("名称（≤64 字节）"),
				"prefix":          oaStringProp("明文前缀（bp_pat_ 起 12 字符）"),
				"role":            oaEnum("viewer", "operator", "admin"),
				"created_by":      oaStringProp("创建者"),
				"created_at_unix": oaIntProp("创建时间（Unix 秒）"),
				"expires_at_unix": oaIntProp("过期时间（0=永不过期）"),
				"last_used_unix":  oaIntProp("最近使用（Unix 秒）"),
				"policy":          oaRef("TokenPolicy"),
			},
			"required": []string{"id", "name", "prefix", "role", "created_by", "created_at_unix", "expires_at_unix", "last_used_unix"},
		},
		"APITokenCreateRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":     map[string]any{"type": "string", "maxLength": 64},
				"role":     oaEnum("viewer", "operator", "admin"),
				"ttl_days": map[string]any{"type": "integer", "minimum": 0, "maximum": 3650, "description": "0=永不过期"},
				"policy": map[string]any{
					"anyOf":       []any{oaRef("TokenPolicy"), map[string]any{"type": "null"}},
					"description": "省略/null=无限制；显式对象=受限（三维度空集合即该维度全拒绝）",
				},
			},
			"required": []string{"name", "role"},
		},
		"APITokenCreateResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"token":  oaRef("APITokenView"),
				"secret": map[string]any{"type": "string", "description": "bp_pat_ 明文密钥，仅本次返回，丢失只能撤销重建"},
			},
			"required": []string{"token", "secret"},
		},
		"AlertRule": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":           oaStringProp("规则 ID"),
				"name":         oaStringProp("规则名"),
				"enabled":      oaBoolProp("是否启用"),
				"type":         oaStringProp("规则类型（node_offline/cpu_high/ai_error_rate_high/ai_regression/...）"),
				"severity":     oaEnum("info", "warning", "critical"),
				"threshold":    map[string]any{"type": "number"},
				"duration_sec": oaIntProp("持续秒数"),
				"cooldown_sec": oaIntProp("冷却秒数"),
				// S1 AI 规则专属字段（仅 ai_error_rate_high / ai_regression 生效）。
				"window":       oaStringProp("AI 评估窗口（错误率 1m/5m/15m/30m/1h；回归 30m/1h/6h/24h/7d）"),
				"min_requests": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000, "description": "网关错误率最低请求数门槛（0 时省略；更新时显式传 null 清除回落默认）"},
				"metric":       oaStringProp("回归关注指标（空 = 全部）"),
				"service_id":   oaStringProp("节点内精确服务过滤（空 = 全部服务）"),
			},
			"required": []string{"id", "name", "enabled", "type", "severity"},
		},
		"AlertRuleUpdateRequest": map[string]any{
			"type":        "object",
			"description": "PUT /api/v1/alerts/rules/{id} 字段级补丁：路径 id 为准（body id 忽略）；仅显式出现的字段覆盖既有值，缺省字段保留。min_requests 显式 null = 清除（回落默认）。",
			"properties":  ruleUpdateProps,
		},
		"AlertRuleUpsertRequest": map[string]any{
			"type":        "object",
			"description": "PUT /api/v1/alerts/rules（集合路径）字段级补丁：id 必填（路径无 id，body 是唯一来源）；仅显式出现的字段覆盖既有值，缺省字段保留。min_requests 显式 null = 清除（回落默认）。",
			"properties":  ruleUpsertProps,
			"required":    []string{"id"},
		},
		"AlertEvent": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":                oaStringProp("事件 ID"),
				"rule_id":           oaStringProp("规则 ID"),
				"rule_type":         oaStringProp("规则类型"),
				"node_id":           oaStringProp("节点 ID"),
				"hostname":          oaStringProp("主机名"),
				"severity":          oaEnum("info", "warning", "critical"),
				"title":             oaStringProp("标题"),
				"detail":            oaStringProp("详情"),
				"status":            oaEnum("firing", "resolved", "acked"),
				"triggered_at_unix": oaIntProp("触发时间"),
				"resolved_at_unix":  map[string]any{"type": []string{"integer", "null"}},
				"acked_at_unix":     map[string]any{"type": []string{"integer", "null"}},
				"silenced":          oaBoolProp("通知是否被维护窗口静默"),
				"silence_id":        oaStringProp("命中的静默窗口 ID"),
				"silence_name":      oaStringProp("命中的静默窗口名"),
				"delivery_state":    oaEnum("pending", "suppressed", "delivered", "failed"),
			},
			"required": []string{"id", "rule_id", "rule_type", "node_id", "hostname", "severity", "title", "status", "triggered_at_unix"},
		},
		"AlertSilenceWindow": map[string]any{
			"type":        "object",
			"description": "维护静默窗口。维度 AND 匹配（未配置维度通配）；weekly 重复按 RecurTimezone 本地日历展开（DST 安全），recur_hour/recur_minute 显式 0 保留。",
			"properties": map[string]any{
				"id":              oaStringProp("窗口 ID（创建时可省略，服务端生成）"),
				"name":            oaStringProp("名称（必填）"),
				"reason":          oaStringProp("原因（必填）"),
				"node_ids":        oaArray(oaType("string")),
				"groups":          oaArray(oaType("string")),
				"rule_types":      oaArray(oaType("string")),
				"starts_at_unix":  oaIntProp("开始 Unix 秒（必填，>0）"),
				"ends_at_unix":    oaIntProp("结束 Unix 秒（必填，>starts）"),
				"created_by":      oaStringProp("创建者"),
				"created_at_unix": oaIntProp("创建时间"),
				"recur":           oaEnum("weekly"),
				"recur_weekday":   oaEnum("mon", "tue", "wed", "thu", "fri", "sat", "sun"),
				"recur_hour":      map[string]any{"type": "integer", "minimum": 0, "maximum": 23},
				"recur_minute":    map[string]any{"type": "integer", "minimum": 0, "maximum": 59},
				"recur_timezone":  oaStringProp("IANA 时区（weekly 必填）"),
			},
			"required": []string{"name", "reason", "starts_at_unix", "ends_at_unix"},
		},
		"AlertSilenceView": map[string]any{
			"allOf": []any{
				oaRef("AlertSilenceWindow"),
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"state": oaEnum("scheduled", "active", "expired"),
					},
					"required": []string{"state"},
				},
			},
		},
		"AlertSilencePreview": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ok":         oaBoolProp("是否成功"),
				"nodes":      oaArray(map[string]any{"type": "object", "properties": map[string]any{"node_id": oaType("string"), "hostname": oaType("string"), "group": oaType("string")}}),
				"rule_types": oaArray(oaType("string")),
				"events":     oaArray(oaRef("AlertEvent")),
				"counts":     map[string]any{"type": "object", "properties": map[string]any{"nodes": oaIntProp("命中节点数"), "events": oaIntProp("命中 firing 事件数")}},
			},
			"required": []string{"ok", "nodes", "rule_types", "events", "counts"},
		},
		"BmcPowerRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"target_ip": oaStringProp("BMC 目标 IP（合法 IPv4/IPv6）"),
				"operation": oaEnum("on", "off", "cycle"),
				"confirm":   oaBoolProp("off/cycle 必须为 true"),
				"username":  oaStringProp("显式 BMC 用户名（缺省用 Master 已存凭据）"),
				"password":  oaStringProp("显式 BMC 密码（建议经代理注入，勿留 shell 历史）"),
			},
			"required": []string{"target_ip", "operation"},
		},
		"BmcPowerTracking": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"operation_id":        oaStringProp("操作 ID（用于 GET /api/v1/bmc/operations/{id} 轮询）"),
				"dispatch_status":     oaEnum("pending", "dispatched", "failed"),
				"verification_status": oaEnum("requested", "dispatched", "verifying", "verified", "waiting_agent", "timed_out", "indeterminate"),
			},
			"required": []string{"operation_id", "dispatch_status", "verification_status"},
		},
		"BmcOperationInspect": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"operation_id":          oaStringProp("操作 ID"),
				"target_ip":             oaStringProp("目标 IP"),
				"operation":             oaEnum("on", "off", "cycle"),
				"reset_type":            oaStringProp("实际下发的 ResetType"),
				"dispatch_status":       oaEnum("pending", "dispatched", "failed"),
				"dispatch_error":        oaStringProp("派发错误"),
				"verification_status":   oaEnum("requested", "dispatched", "verifying", "verified", "waiting_agent", "timed_out", "indeterminate"),
				"verified_at_unix":      oaIntProp("物理验证完成时间"),
				"elapsed_ms":            oaIntProp("已耗时毫秒"),
				"via_node":              oaStringProp("代理节点 ID"),
				"last_power_state":      oaStringProp("最近一次新鲜 PowerState 观测（On/Off/Unknown）"),
				"last_observed_at_unix": oaIntProp("最近观测时间"),
				"agent_recovery":        oaEnum("waiting", "recovered", "unavailable"),
			},
			"required": []string{"operation_id", "target_ip", "operation", "dispatch_status", "verification_status", "elapsed_ms"},
		},
		"AIRegressionFinding": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"service_id":            oaStringProp("服务身份"),
				"service_name":          oaStringProp("服务名"),
				"node_id":               oaStringProp("节点 ID"),
				"metric":                oaEnum("ttft", "tpot", "throughput", "queue", "preemption", "cache_hit", "telemetry"),
				"severity":              oaEnum("info", "warn", "critical"),
				"current":               map[string]any{"type": "number"},
				"baseline":              map[string]any{"type": "number"},
				"change_pct":            map[string]any{"type": "number"},
				"message":               oaStringProp("人类可读结论"),
				"current_coverage_pct":  map[string]any{"type": "number"},
				"baseline_coverage_pct": map[string]any{"type": "number"},
			},
			"required": []string{"service_id", "metric", "severity", "current", "baseline", "change_pct", "message"},
		},
		"AIRegressionsResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"window":            oaStringProp("当前窗口"),
				"baseline":          oaEnum("previous"),
				"generated_unix":    oaIntProp("生成时间"),
				"insufficient_data": oaBoolProp("样本覆盖/流量不足（信息性结果，仍是成功查询）"),
				"message":           oaStringProp("insufficient_data 时的说明"),
				"findings":          oaArray(oaRef("AIRegressionFinding")),
			},
			"required": []string{"window", "baseline", "generated_unix", "findings"},
		},
		"AIHistoryPoint": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"timestamp_unix":            oaIntProp("采样时间"),
				"sample_count":              oaIntProp("采样数"),
				"valid_samples":             oaIntProp("有效采样数"),
				"coverage_pct":              map[string]any{"type": "number"},
				"gap":                       oaBoolProp("该桶为遥测缺口"),
				"avg_ttft_ms":               map[string]any{"type": "number"},
				"max_ttft_ms":               map[string]any{"type": "number"},
				"avg_tpot_ms":               map[string]any{"type": "number"},
				"avg_e2e_ms":                map[string]any{"type": "number"},
				"avg_prefill_ms":            map[string]any{"type": "number"},
				"avg_queue_time_ms":         map[string]any{"type": "number"},
				"gen_toks_per_sec":          map[string]any{"type": "number"},
				"prompt_toks_per_sec":       map[string]any{"type": "number"},
				"requests_running":          map[string]any{"type": "number"},
				"requests_waiting":          map[string]any{"type": "number"},
				"kv_cache_usage_pct":        map[string]any{"type": "number"},
				"prefix_cache_hit_rate_pct": map[string]any{"type": "number"},
				"preemption_total":          map[string]any{"type": "number"},
				// S1 网关窗口增量与错误率（gateway_valid_samples=0 时三项均缺省）。
				"gateway_valid_samples": oaIntProp("网关有效采样数（窗口内网关累计计数可用的采样个数）"),
				"requests_delta":        map[string]any{"type": "number", "description": "窗口内网关请求数增量（累计计数器差分，复位区间不计入）"},
				"request_errors_delta":  map[string]any{"type": "number", "description": "窗口内网关错误数增量"},
				"error_rate_pct":        map[string]any{"type": []string{"number", "null"}, "description": "网关错误率百分比（分母为零缺省，区分零错误率与无网关数据）"},
			},
			"required": []string{"timestamp_unix", "sample_count", "valid_samples", "coverage_pct"},
		},
		"AIHistoryResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node_id":        oaStringProp("节点过滤（回显）"),
				"service_id":     oaStringProp("服务过滤（回显）"),
				"range":          oaEnum("30m", "1h", "6h", "24h", "7d", "30d"),
				"step_sec":       oaIntProp("生效步长秒（Master 可能上调以限制最大 2016 点）"),
				"generated_unix": oaIntProp("生成时间"),
				"points":         oaArray(oaRef("AIHistoryPoint")),
			},
			"required": []string{"range", "step_sec", "generated_unix", "points"},
		},
		"AIIPStat": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ip":                oaStringProp("客户端 IP"),
				"requests":          oaIntProp("请求数（合并计数为观察数）"),
				"last_seen_unix":    oaIntProp("最近出现时间"),
				"source":            oaEnum("proxy", "gateway"),
				"errors":            oaIntProp("失败请求数"),
				"prompt_tokens":     oaIntProp("prompt token 数"),
				"completion_tokens": oaIntProp("completion token 数"),
				"approximate":       oaBoolProp("估算值（旧版网关高水位/旧持久化导入）"),
			},
			"required": []string{"ip", "requests", "last_seen_unix"},
		},
		"AIIPStatsResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"service_id":     oaStringProp("服务过滤（回显）"),
				"node_id":        oaStringProp("节点过滤（回显）"),
				"proxy_base":     oaStringProp("代理入口（proxy 关闭时省略）"),
				"proxy_enabled":  oaBoolProp("AI 代理是否启用"),
				"generated_unix": oaIntProp("生成时间"),
				"total_ips":      oaIntProp("去重 IP 总数"),
				"total_requests": oaIntProp("请求总数"),
				"truncated":      oaBoolProp("结果是否被 limit 截断（false 时省略）"),
				"stats":          oaArray(oaRef("AIIPStat")),
				"window":         oaStringProp("生效窗口（all=lifetime）"),
				"source":         oaStringProp("生效来源过滤"),
				"from_unix":      oaIntProp("窗口起点"),
				"to_unix":        oaIntProp("窗口终点"),
				"total_rows":     oaIntProp("聚合前行数"),
				"partial":        oaBoolProp("窗口历史不完整（旧版导入/桶被逐出）"),
			},
			"required": []string{"proxy_enabled", "generated_unix", "total_ips", "total_requests", "stats"},
		},
		"JobCreateRequest": map[string]any{
			"type":        "object",
			"description": "S3 作业中心创建请求（BatchJobCreateRequest，严格解析：未知字段 400）。group 必须为已有节点分组；service_control 的 stop/restart 必须 confirm=true。类型级授权：最低角色 service_control/hardware_snapshot/ai_snapshot=operator、package_check=admin；受限 PAT（policy 显式）拒绝 service_control 与 package_check，hardware_snapshot 需 inspections.run+nodes.read+topology.read+metrics.read，ai_snapshot 需 inspections.run+ai.read+nodes.read（另受 groups/node_ids 作用域约束）。",
			"properties": map[string]any{
				"type":        oaEnum("service_control", "hardware_snapshot", "ai_snapshot", "package_check"),
				"group":       oaStringProp("目标分组（必填，≤128 字节，须存在且含节点）"),
				"concurrency": map[string]any{"type": "integer", "minimum": 1, "maximum": 16, "description": "并发度，缺省 6"},
				"timeout_sec": map[string]any{"type": "integer", "minimum": 5, "maximum": 300, "description": "单节点超时秒，缺省 60"},
				"params": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"unit":      oaStringProp("服务单元（service_control 必填，≤256 字节）"),
						"operation": oaEnum("start", "stop", "restart"),
						"manager":   oaStringProp("包管理器（package_check 可选：apt/dnf/pacman/apk/zypper/brew）"),
					},
				},
				"confirm": oaBoolProp("stop/restart 必须显式 true"),
			},
			"required": []string{"type", "group"},
		},
		"BatchJob": map[string]any{
			"type":        "object",
			"description": "任务公共 API 对象（不含授权元数据）。终态：succeeded/partial/failed/cancelled/interrupted；Master 重启后运行中任务标 interrupted，变更不自动重放。",
			"properties": map[string]any{
				"id":               oaStringProp("任务 ID"),
				"type":             oaEnum("service_control", "hardware_snapshot", "ai_snapshot", "package_check"),
				"group":            oaStringProp("目标分组"),
				"status":           oaEnum("queued", "running", "succeeded", "partial", "failed", "cancelling", "cancelled", "interrupted"),
				"created_by":       oaStringProp("创建者"),
				"created_at_unix":  oaIntProp("创建时间"),
				"started_at_unix":  oaIntProp("开始执行时间"),
				"finished_at_unix": oaIntProp("结束时间"),
				"concurrency":      oaIntProp("并发度（1-16）"),
				"timeout_sec":      oaIntProp("单节点超时秒（5-300）"),
				"params":           map[string]any{"type": "object", "description": "任务参数（unit/operation/manager，按类型取用）"},
				"progress":         oaRef("JobProgress"),
				"results":          oaArray(oaRef("JobNodeResult")),
			},
			"required": []string{"id", "type", "group", "status", "created_by", "created_at_unix", "concurrency", "timeout_sec", "progress"},
		},
		"JobNodeResult": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node_id":          oaStringProp("节点 ID"),
				"hostname":         oaStringProp("主机名"),
				"status":           oaEnum("pending", "running", "succeeded", "failed", "timed_out", "offline", "unsupported", "cancelled", "interrupted"),
				"started_at_unix":  oaIntProp("开始时间"),
				"finished_at_unix": oaIntProp("结束时间"),
				"duration_ms":      oaIntProp("耗时毫秒"),
				"output":           oaStringProp("节点级输出（≤64KiB，含截断省略号标记；超出 truncated=true；各节点隔离，不互相污染）"),
				"error_code":       oaStringProp("机器可读错误码"),
				"error":            oaStringProp("错误说明"),
				"truncated":        oaBoolProp("输出是否被截断"),
				"data":             map[string]any{"type": "object", "description": "按任务类型的结构化载荷（service/hardware/ai/package），已脱敏"},
			},
			"required": []string{"node_id", "status"},
		},
		"JobProgress": map[string]any{
			"type":        "object",
			"description": "任务进度计数（completed = 已结束节点数）。",
			"properties": map[string]any{
				"total":     oaIntProp("目标节点总数"),
				"pending":   oaIntProp("待启动节点数"),
				"running":   oaIntProp("执行中节点数"),
				"succeeded": oaIntProp("成功节点数"),
				"failed":    oaIntProp("失败节点数（含 timed_out/offline/unsupported/cancelled/interrupted）"),
				"completed": oaIntProp("已结束节点数"),
			},
			"required": []string{"total", "pending", "running", "succeeded", "failed", "completed"},
		},
		"JobExportResponse": map[string]any{
			"type":        "object",
			"description": "GET /api/v1/jobs/{id}/export?format=json（默认）响应信封；format=csv 返回 text/csv 附件流（见操作 responses）。",
			"properties": map[string]any{
				"exported_at_unix": oaIntProp("导出时间"),
				"job":              oaRef("BatchJob"),
			},
			"required": []string{"exported_at_unix", "job"},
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
		{action: "pkg_check_updates", desc: "只读可升级包检查（apt list --upgradable / dnf -C check-update / pacman -Qu / apk version / zypper list-updates / brew outdated）", role: "viewer", readOnly: true, params: map[string]any{"type": "object", "properties": map[string]any{"manager": map[string]any{"type": "string", "enum": []any{"apt", "dnf", "pacman", "apk", "zypper", "brew"}}}}},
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
		{action: "bmc_power", desc: "BMC 电源控制（on/off/cycle；off/cycle 必须 confirm:true；专用轮询端点 GET /api/v1/bmc/operations/{id}）", role: "admin", readOnly: false, params: map[string]any{"type": "object", "properties": map[string]any{"target_ip": map[string]any{"type": "string"}, "operation": map[string]any{"type": "string", "enum": []any{"on", "off", "cycle"}}, "username": map[string]any{"type": "string"}, "password": map[string]any{"type": "string"}, "confirm": map[string]any{"type": "boolean"}}, "required": []string{"target_ip", "operation"}}},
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

Backplane：局域网 Agent 集群管理与观测系统（Master + Agent）。

## Base URL 与认证
- http://srv-backplane.lan:8080 （内网直连）
- 认证：Cookie backplane_session=<token>（登录下发，HttpOnly）或 Bearer PAT: Authorization: Bearer bp_pat_...（POST /api/v1/auth/tokens 生成，name/role/ttl_days[/policy]）
- Agent 注册口令走 POST /api/v1/tokens，与 PAT 两套体系。
- PAT policy 省略=角色 RBAC 内无限制；显式（含空对象）=受限：permissions/groups/node_ids 空集合即该维度全拒绝。
- 免认证：/api/v1/health、/llms.txt、/docs

## 只读排障工作流
1. GET /api/v1/nodes 节点列表；GET /api/v1/nodes/{id}、/topology、/metrics/history、/kernel-logs
2. POST /api/v1/inspections {"group","checks"} 巡检（NDJSON）
3. GET /api/v1/alerts/rules、/alerts/history；POST /api/v1/alerts/history/{id}/ack 确认
4. 静默：GET /api/v1/alerts/silences；POST /alerts/silences/preview 预览后创建；DELETE /alerts/silences/{id}
5. GET /api/v1/versions/inventory；PUT /api/v1/versions/baseline

## AI 观测
- GET /api/v1/ai/overview、/ai/endpoints、/nodes/{id}/ai
- GET /api/v1/ai/ip-stats?source=proxy|gateway&window=30m..all&group_by=ip|ip_source
- GET /api/v1/ai/history?range=30m..30d&step=<秒>（生效 step_sec，最大 2016 点）
- GET /api/v1/ai/regressions?window=30m..7d&baseline=previous（insufficient_data 为信息性成功）

## BMC 电源
- POST /api/v1/bmc/power {target_ip,operation:on|off|cycle,confirm:true(off/cycle 必须)}
- GET /api/v1/bmc/operations/{id} 轮询验证：verified(on/off)=成功；cycle 看 agent_recovery waiting/recovered/unavailable（缺失=旧服务器）；waiting_agent/timed_out/indeterminate=失败
- 失败派发保留 operation_id 可续查，勿盲目重发

## 任务中心（S3 Job Center）
- POST /api/v1/jobs {"type":"service_control|hardware_snapshot|ai_snapshot|package_check","group":"<分组>","concurrency":1-16,"timeout_sec":5-300,"params":{...},"confirm":true} → 202 {"job":{...}}；stop/restart 必须 confirm=true；可选 Idempotency-Key 头
- 类型级授权：最低角色 service_control/hardware_snapshot/ai_snapshot=operator、package_check=admin（viewer 403）；受限 PAT 拒绝 service_control/package_check；hardware_snapshot 需 inspections.run+nodes.read+topology.read+metrics.read；ai_snapshot 需 inspections.run+ai.read+nodes.read；分组/节点受令牌作用域约束
- GET /api/v1/jobs → {"jobs":[...],"count":N}（跨主体监督仅限 Cookie 管理员与无限制 admin PAT；受限 PAT 一律 owner-only，仅见同凭据任务；结果按令牌作用域过滤）；GET /api/v1/jobs/{id} 详情；GET /api/v1/jobs/{id}/nodes/{node_id} 单节点输出；POST /api/v1/jobs/{id}/cancel → 202（提交者本人或 Cookie/无限制 admin PAT 管理员）；GET /api/v1/jobs/{id}/export?format=json|csv
- 状态 queued/running/succeeded/partial/failed/cancelling/cancelled/interrupted；progress={total,pending,running,succeeded,failed,completed}
- 保留 30 天/500 条终态；重启后运行中标 interrupted（不自动重放）；老 Agent package_check 记 unsupported

## CLI（bpctl，零依赖，--json 单文档 stdout）
- bpctl --json tokens list/create/revoke <id>（admin）
- bpctl --json alerts silence list|preview|create|delete <id>（preview POST /api/v1/alerts/silences/preview）
- bpctl --json bmc power --target-ip <ip> --operation cycle --confirm --wait [--timeout 180s --interval 5s]；bmc operation <id> 续查
- bpctl --json ai regressions|history；health/summary/nodes/inspect/cmd/files/audit/versions 同 REST
- 机器可读：GET /api/v1/openapi.json、/api/v1/commands/schema、/docs
- 退出码：0 成功/验证通过；1 传输/服务端错误；2 参数无效；3 终态未验证或 fail-on 命中；4 等待超时/取消

## 响应格式
- 失败 JSON：{"error":"..."}（部分端点附 ok:false）；巡检 NDJSON；成功 HTTP 2xx
- DELETE /api/v1/auth/tokens/{id} 撤销 PAT，204 空响应
- POST /api/v1/auth/tokens {name,role,ttl_days} → {token,secret}（secret 仅一次）
`
