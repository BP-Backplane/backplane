package master

// api_docs_contract_test.go — S4 契约测试：OpenAPI 文档与注册路由/授权函数/
// SKILL.md / llms.txt 的一致性。

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// contractTestServer 复用一个带 admin 会话的测试 Server。
func contractTestServer(t *testing.T) (*Server, *http.Cookie) {
	t.Helper()
	server := newAPIDocsTestServer(t, apiDocsTestPassword)
	return server, apiDocsAdminCookie(t, server)
}

func fetchOpenAPISpec(t *testing.T, server *Server) map[string]any {
	t.Helper()
	w := doAPI(t, server, http.MethodGet, "/api/v1/openapi.json", "", apiDocsAdminCookie(t, server))
	if w.Code != http.StatusOK {
		t.Fatalf("openapi.json: %d %s", w.Code, w.Body.String())
	}
	var spec map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &spec); err != nil {
		t.Fatalf("spec parse: %v", err)
	}
	return spec
}

// contractConcretePath 把 OpenAPI 路径模板替换为可路由的具体路径。
func contractConcretePath(path string) string {
	r := strings.NewReplacer(
		"{id}", "n1",
		"{targetId}", "t1",
		"{username}", "admin",
		"{service_id}", "svc",
		"{filename}", "f",
		"{node_id}", "n1",
		"{path...}", "p",
	)
	return r.Replace(path)
}

// TestOpenAPIRefsResolve 验证规范中全部 $ref 都指向已定义的组件 schema。
func TestOpenAPIRefsResolve(t *testing.T) {
	server, _ := contractTestServer(t)
	spec := fetchOpenAPISpec(t, server)
	components, _ := spec["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	if len(schemas) == 0 {
		t.Fatal("no component schemas")
	}
	// 必备组件 schema（S4 清单）。
	for _, name := range []string{
		"TokenPolicy", "APITokenView", "APITokenCreateRequest", "APITokenCreateResponse",
		"AlertRule", "AlertEvent", "AlertSilenceWindow", "AlertSilenceView", "AlertSilencePreview",
		"BmcPowerRequest", "BmcPowerTracking", "BmcOperationInspect",
		"AIRegressionFinding", "AIRegressionsResponse", "AIHistoryPoint", "AIHistoryResponse",
		"AIIPStat", "AIIPStatsResponse",
		"JobCreateRequest", "BatchJob", "JobNodeResult", "JobProgress",
		"Error",
	} {
		if _, ok := schemas[name]; !ok {
			t.Errorf("missing component schema %q", name)
		}
	}
	// 递归遍历整个 spec 收集 $ref 并校验可解析。
	var walk func(v any)
	refs := map[string]bool{}
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, val := range t {
				if k == "$ref" {
					if s, ok := val.(string); ok {
						refs[s] = true
					}
				}
				walk(val)
			}
		case []any:
			for _, item := range t {
				walk(item)
			}
		}
	}
	walk(spec)
	for ref := range refs {
		const prefix = "#/components/schemas/"
		if !strings.HasPrefix(ref, prefix) {
			t.Errorf("unexpected $ref %q", ref)
			continue
		}
		if _, ok := schemas[strings.TrimPrefix(ref, prefix)]; !ok {
			t.Errorf("unresolved $ref %q", ref)
		}
	}
}

// TestOpenAPIDocumentedMethodsRegistered 验证文档中每个方法都真实注册在
// ServeMux 上（mux.Handler 返回匹配的 pattern），且 patRoutePermissions
// 穷举的受保护路由全部有文档。
func TestOpenAPIDocumentedMethodsRegistered(t *testing.T) {
	server, _ := contractTestServer(t)
	spec := fetchOpenAPISpec(t, server)
	paths, _ := spec["paths"].(map[string]any)
	if len(paths) == 0 {
		t.Fatal("no paths")
	}
	documented := map[string]map[string]bool{} // path -> method -> ok
	for path, item := range paths {
		ops, _ := item.(map[string]any)
		methods := map[string]bool{}
		for method, op := range ops {
			switch method {
			case "get", "post", "put", "delete", "patch":
			default:
				continue
			}
			entry, _ := op.(map[string]any)
			if _, ok := entry["operationId"].(string); !ok {
				t.Errorf("%s %s: missing operationId", method, path)
			}
			methods[method] = true
			// 注册校验：mux.Handler 必须返回匹配该 path+method 的注册 pattern。
			// 无方法前缀的裸通配 pattern（如 ai/proxy）单独处理。
			req := httptest.NewRequest(strings.ToUpper(method), contractConcretePath(path), nil)
			_, pattern := server.mux.Handler(req)
			if pattern == path || pattern == strings.ToUpper(method)+" "+path {
				continue
			}
			t.Errorf("%s %s: registered pattern %q does not match path template", method, path, pattern)
		}
		documented[path] = methods
	}
	// operationId 全局唯一。
	seenOps := map[string]string{}
	var walkOps func(v any, path string)
	walkOps = func(v any, path string) {
		switch val := v.(type) {
		case map[string]any:
			if id, ok := val["operationId"].(string); ok {
				if prev, dup := seenOps[id]; dup {
					t.Errorf("duplicate operationId %q (%s and %s)", id, prev, path)
				}
				seenOps[id] = path
			}
			for k, item := range val {
				walkOps(item, path+"/"+k)
			}
		case []any:
			for _, item := range val {
				walkOps(item, path)
			}
		}
	}
	walkOps(paths, "")

	// 反向：patRoutePermissions 穷举的受保护路由必须全部有文档。
	for pattern := range patRoutePermissions {
		parts := strings.SplitN(pattern, " ", 2)
		path := parts[len(parts)-1]
		methods := documented[path]
		if methods == nil {
			t.Errorf("protected route %q not documented (missing path %q)", pattern, path)
			continue
		}
		if len(parts) == 2 {
			if !methods[strings.ToLower(parts[0])] {
				t.Errorf("protected route %q not documented", pattern)
			}
		} else if len(methods) == 0 {
			t.Errorf("protected route %q not documented", pattern)
		}
	}
}

// TestOpenAPIRoleAndPATMetadataMatchAuthorization 验证每个受保护操作的
// x-required-role / x-pat-permissions 与 consoleRequiredRole /
// patRoutePermissions 实时一致。
func TestOpenAPIRoleAndPATMetadataMatchAuthorization(t *testing.T) {
	server, _ := contractTestServer(t)
	spec := fetchOpenAPISpec(t, server)
	paths, _ := spec["paths"].(map[string]any)
	unauthPaths := map[string]bool{
		"/api/v1/health": true, "/metrics": true, "/api/v1/enroll": true, "/api/v1/agent/connect": true,
		"/api/v1/agent/deregister": true, "/install-agent.sh": true, "/install-agent.ps1": true,
		"/downloads/{filename}": true, "/llms.txt": true, "/docs": true, "/api/docs": true,
		"/api/v1/auth/login": true,
	}
	for path, item := range paths {
		ops, _ := item.(map[string]any)
		for method, op := range ops {
			entry, ok := op.(map[string]any)
			if !ok {
				continue
			}
			pattern := strings.ToUpper(method) + " " + path
			if unauthPaths[path] {
				if _, has := entry["x-required-role"]; has {
					t.Errorf("%s: unauthenticated route carries x-required-role", pattern)
				}
				continue
			}
			gotRole, ok := entry["x-required-role"].(string)
			if !ok {
				t.Errorf("%s: missing x-required-role", pattern)
				continue
			}
			if want := string(consoleRequiredRole(pattern)); gotRole != want {
				t.Errorf("%s: x-required-role %q, authorization enforces %q", pattern, gotRole, want)
			}
			gotPAT, ok := entry["x-pat-permissions"].(string)
			if !ok {
				t.Errorf("%s: missing x-pat-permissions", pattern)
				continue
			}
			wantPAT, mapped := patRoutePermission(pattern)
			if !mapped {
				wantPAT = patRouteDenied
			}
			if gotPAT != wantPAT {
				t.Errorf("%s: x-pat-permissions %q, authorization maps %q", pattern, gotPAT, wantPAT)
			}
		}
	}
}

// TestLLMsTXTAndSkillDocumentNewCommands 验证 /llms.txt 与 SKILL.md 均覆盖
// S4 新增命令族。
func TestLLMsTXTAndSkillDocumentNewCommands(t *testing.T) {
	server, _ := contractTestServer(t)
	w := doAPI(t, server, http.MethodGet, "/llms.txt", "", nil)
	body := w.Body.String()
	for _, want := range []string{
		"bpctl --json tokens list/create/revoke",
		"bpctl --json alerts silence list|preview|create|delete",
		"bpctl --json bmc power",
		"bmc operation",
		"bpctl --json ai regressions|history",
		"/api/v1/bmc/operations/{id}",
		"/api/v1/alerts/silences/preview",
		"/api/v1/ai/regressions",
		"/api/v1/ai/history",
		"/api/v1/auth/tokens/{id}",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("llms.txt missing %q", want)
		}
	}

	skillPath := filepath.Join("..", "..", "docs", "skills", "backplane", "SKILL.md")
	raw, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("read SKILL.md: %v", err)
	}
	skill := string(raw)
	for _, want := range []string{
		"tokens create",
		"tokens revoke",
		"alerts silence preview",
		"alerts silence create",
		"bmc power",
		"bmc operation",
		"ai regressions",
		"ai history",
		"agent_recovery",
		"insufficient_data",
		"--unrestricted",
		"nodes.read",
		"inspections.run",
	} {
		if !strings.Contains(skill, want) {
			t.Errorf("SKILL.md missing %q", want)
		}
	}
}

// TestAIRegressionsBaselineValidation 验证 baseline 仅接受 previous（空值缺省），
// 无限制与受限令牌两条路径共用同一校验。
func TestAIRegressionsBaselineValidation(t *testing.T) {
	server, cookie := contractTestServer(t)
	for _, tc := range []struct {
		query  string
		status int
	}{
		{"", http.StatusOK},
		{"?baseline=previous", http.StatusOK},
		{"?baseline=", http.StatusOK},
		{"?baseline=rolling7d", http.StatusBadRequest},
		{"?baseline=PREVIOUS", http.StatusBadRequest},
	} {
		w := doAPI(t, server, http.MethodGet, "/api/v1/ai/regressions"+tc.query, "", cookie)
		if w.Code != tc.status {
			t.Errorf("baseline%q: got %d, want %d (%s)", tc.query, w.Code, tc.status, w.Body.String())
		}
	}
}

// ---- S4 P1-17：字段级 schema 契约兼容测试 ----

// openAPISchemas 返回规范 components.schemas 映射。
func openAPISchemas(t *testing.T, spec map[string]any) map[string]any {
	t.Helper()
	components, _ := spec["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	if len(schemas) == 0 {
		t.Fatal("no component schemas")
	}
	return schemas
}

// openAPISchemaProps 返回指定组件 schema 的 properties 映射。
func openAPISchemaProps(t *testing.T, schemas map[string]any, name string) map[string]any {
	t.Helper()
	s, ok := schemas[name].(map[string]any)
	if !ok {
		t.Fatalf("missing schema %q", name)
	}
	props, _ := s["properties"].(map[string]any)
	if props == nil {
		t.Fatalf("schema %q has no properties", name)
	}
	return props
}

func f64ptr(v float64) *float64 { return &v }

// TestOpenAPISchemaFieldsMatchImplementation 验证 OpenAPI 组件 schema 覆盖
// 实现结构体的全部 JSON 字段（以真实结构体序列化结果为基准，P1-17 字段级兼容）。
func TestOpenAPISchemaFieldsMatchImplementation(t *testing.T) {
	server, _ := contractTestServer(t)
	spec := fetchOpenAPISpec(t, server)
	schemas := openAPISchemas(t, spec)

	cases := []struct {
		schema string
		sample any
	}{
		{"BatchJob", BatchJob{
			ID: "j1", Type: JobServiceControl, Group: "g1", Status: JobStatusQueued,
			CreatedBy: "admin", CreatedAtUnix: 1, StartedAtUnix: 2, FinishedAtUnix: 3,
			Concurrency: 6, TimeoutSec: 60,
			Params:   JobParams{Unit: "u.service", Operation: "restart", Manager: "apt"},
			Progress: JobProgress{Total: 1, Pending: 1},
			Results:  []JobNodeResult{{NodeID: "n1", Hostname: "h1", Status: JobNodePending, StartedAtUnix: 1, FinishedAtUnix: 2, DurationMs: 3, Output: "out", ErrorCode: "ec", Error: "err", Truncated: true, Data: &JobNodeData{}}},
		}},
		{"JobProgress", JobProgress{Total: 1, Pending: 1, Running: 1, Succeeded: 1, Failed: 1, Completed: 1}},
		{"JobNodeResult", JobNodeResult{NodeID: "n1", Hostname: "h1", Status: JobNodeSucceeded, StartedAtUnix: 1, FinishedAtUnix: 2, DurationMs: 3, Output: "out", ErrorCode: "ec", Error: "err", Truncated: true, Data: &JobNodeData{}}},
		{"JobCreateRequest", BatchJobCreateRequest{Type: JobServiceControl, Group: "g1", Concurrency: 6, TimeoutSec: 60, Params: JobParams{Unit: "u", Operation: "start", Manager: "apt"}, Confirm: true}},
		{"AlertRule", AlertRule{ID: "r1", Name: "n", Enabled: true, Type: "ai_error_rate_high", Severity: "critical", Threshold: 1.5, DurationSec: 2, CooldownSec: 3, Window: "5m", MinRequests: 10, Metric: "ttft", ServiceID: "svc"}},
		{"AIHistoryPoint", aiHistoryPointResponse{
			TimestampUnix: 1, SampleCount: 2, ValidSamples: 1, CoveragePct: 50, Gap: true,
			AvgTTFTMs: 1, MaxTTFTMs: 2, AvgTPOTMs: 3, AvgE2EMs: 4, AvgPrefillMs: 5, AvgQueueMs: 6,
			GenToksPerSec: 7, PromptToksSec: 8, RunAvg: 9, WaitAvg: 10, KVCachePct: 11,
			PrefixHitPct: 12, PreemptTotal: 13, GatewayValidSamples: 14, RequestsDelta: 15,
			RequestErrorsDelta: 16, ErrorRatePct: f64ptr(1.5),
		}},
		{"AIIPStat", protocol.AIIPStat{IP: "10.0.0.1", Requests: 3, LastSeenUnix: 2, Source: "gateway", Errors: 1, PromptTokens: 2, CompletionTokens: 3, Approximate: true}},
		{"AIIPStatsResponse", protocol.AIIPStatsResponse{
			ServiceID: "svc", NodeID: "n1", ProxyBase: "/api/v1/ai/proxy/svc", ProxyEnabled: true,
			Generated: 1, TotalIPs: 1, TotalReqs: 3, Truncated: true,
			Stats:  []protocol.AIIPStat{{IP: "10.0.0.1", Requests: 3, LastSeenUnix: 2}},
			Window: "1h", Source: "proxy", FromUnix: 1, ToUnix: 2, TotalRows: 5, Partial: true,
		}},
	}
	for _, tc := range cases {
		raw, err := json.Marshal(tc.sample)
		if err != nil {
			t.Fatalf("marshal %s sample: %v", tc.schema, err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(raw, &keys); err != nil {
			t.Fatalf("unmarshal %s sample: %v", tc.schema, err)
		}
		props := openAPISchemaProps(t, schemas, tc.schema)
		for k := range keys {
			if _, ok := props[k]; !ok {
				t.Errorf("schema %q missing implementation field %q", tc.schema, k)
			}
		}
	}

	// 关键枚举与字段集合（P1-17 表格逐项）。
	batchProps := openAPISchemaProps(t, schemas, "BatchJob")
	statusEnum, _ := batchProps["status"].(map[string]any)["enum"].([]any)
	gotStatuses := make(map[string]bool, len(statusEnum))
	for _, v := range statusEnum {
		gotStatuses[v.(string)] = true
	}
	for _, want := range []string{JobStatusQueued, JobStatusRunning, JobStatusSucceeded, JobStatusPartial, JobStatusFailed, JobStatusCancelling, JobStatusCancelled, JobStatusInterrupted} {
		if !gotStatuses[want] {
			t.Errorf("BatchJob.status enum missing %q (got %v)", want, statusEnum)
		}
	}
	nodeProps := openAPISchemaProps(t, schemas, "JobNodeResult")
	nodeEnum, _ := nodeProps["status"].(map[string]any)["enum"].([]any)
	gotNode := make(map[string]bool, len(nodeEnum))
	for _, v := range nodeEnum {
		gotNode[v.(string)] = true
	}
	for _, want := range []string{JobNodePending, JobNodeRunning, JobNodeSucceeded, JobNodeFailed, JobNodeTimedOut, JobNodeOffline, JobNodeUnsupported, JobNodeCancelled, JobNodeInterrupted} {
		if !gotNode[want] {
			t.Errorf("JobNodeResult.status enum missing %q (got %v)", want, nodeEnum)
		}
	}
	progressProps := openAPISchemaProps(t, schemas, "JobProgress")
	for _, want := range []string{"total", "pending", "running", "succeeded", "failed", "completed"} {
		if _, ok := progressProps[want]; !ok {
			t.Errorf("JobProgress missing %q", want)
		}
	}
	for _, stale := range []string{"job_id", "done"} {
		if _, ok := progressProps[stale]; ok {
			t.Errorf("JobProgress still carries stale field %q", stale)
		}
	}
	ruleProps := openAPISchemaProps(t, schemas, "AlertRule")
	for _, want := range []string{"window", "min_requests", "metric", "service_id"} {
		if _, ok := ruleProps[want]; !ok {
			t.Errorf("AlertRule missing AI field %q", want)
		}
	}
	histProps := openAPISchemaProps(t, schemas, "AIHistoryPoint")
	for _, want := range []string{"gateway_valid_samples", "requests_delta", "request_errors_delta", "error_rate_pct"} {
		if _, ok := histProps[want]; !ok {
			t.Errorf("AIHistoryPoint missing gateway field %q", want)
		}
	}
	createProps := openAPISchemaProps(t, schemas, "JobCreateRequest")
	for _, want := range []string{"type", "group", "concurrency", "timeout_sec", "params", "confirm"} {
		if _, ok := createProps[want]; !ok {
			t.Errorf("JobCreateRequest missing %q", want)
		}
	}
	if _, ok := createProps["node_ids"]; ok {
		t.Error("JobCreateRequest still carries stale node_ids placeholder")
	}

	// P1-17：IP 统计字段名与 required 集合与线格式（protocol.AIIPStatsResponse）一致。
	ipProps := openAPISchemaProps(t, schemas, "AIIPStatsResponse")
	if _, ok := ipProps["total_requests"]; !ok {
		t.Error("AIIPStatsResponse missing total_requests")
	}
	if _, ok := ipProps["total_reqs"]; ok {
		t.Error("AIIPStatsResponse still carries stale total_reqs")
	}
	ipSchema, _ := schemas["AIIPStatsResponse"].(map[string]any)
	ipRequired := map[string]bool{}
	for _, k := range oaStringList(ipSchema["required"]) {
		ipRequired[k] = true
	}
	for _, want := range []string{"proxy_enabled", "generated_unix", "total_ips", "total_requests", "stats"} {
		if !ipRequired[want] {
			t.Errorf("AIIPStatsResponse required missing %q", want)
		}
	}
	// omitempty 字段不得标记为必填（truncated/partial/total_rows 等）。
	for _, optional := range []string{"total_reqs", "truncated", "partial", "total_rows", "window", "source", "from_unix", "to_unix"} {
		if ipRequired[optional] {
			t.Errorf("AIIPStatsResponse required carries omitempty field %q", optional)
		}
	}

	// P1-17：告警更新请求为字段级补丁（无必填），min_requests 支持显式 null 清除。
	updateSchema, ok := schemas["AlertRuleUpdateRequest"].(map[string]any)
	if !ok {
		t.Fatal("missing AlertRuleUpdateRequest schema")
	}
	if req := updateSchema["required"]; req != nil {
		t.Errorf("AlertRuleUpdateRequest must have no required fields (field-level patch), got %v", req)
	}
	updateProps, _ := updateSchema["properties"].(map[string]any)
	for _, want := range []string{"id", "name", "enabled", "type", "severity", "threshold", "duration_sec", "cooldown_sec", "window", "min_requests", "metric", "service_id"} {
		if _, ok := updateProps[want]; !ok {
			t.Errorf("AlertRuleUpdateRequest missing %q", want)
		}
	}
	minReqSchema, _ := updateProps["min_requests"].(map[string]any)
	hasNull := false
	for _, branch := range minReqSchema["anyOf"].([]any) {
		if m, _ := branch.(map[string]any); m != nil && m["type"] == "null" {
			hasNull = true
		}
	}
	if !hasNull {
		t.Error("AlertRuleUpdateRequest.min_requests must allow explicit null (clear to default)")
	}

	// P1-17：JobExportResponse 信封与导出实现一致。
	exportSchema, ok := schemas["JobExportResponse"].(map[string]any)
	if !ok {
		t.Fatal("missing JobExportResponse schema")
	}
	exportProps, _ := exportSchema["properties"].(map[string]any)
	if _, ok := exportProps["exported_at_unix"]; !ok {
		t.Error("JobExportResponse missing exported_at_unix")
	}
	jobRef, _ := exportProps["job"].(map[string]any)["$ref"].(string)
	if jobRef != "#/components/schemas/BatchJob" {
		t.Errorf("JobExportResponse job = %v, want $ref BatchJob", exportProps["job"])
	}
}

// openAPIOpSchema 返回规范中指定 path/method/status 的 application/json 响应 schema。
func openAPIOpSchema(t *testing.T, spec map[string]any, path, method, status string) map[string]any {
	t.Helper()
	paths, _ := spec["paths"].(map[string]any)
	item, _ := paths[path].(map[string]any)
	op, _ := item[method].(map[string]any)
	responses, _ := op["responses"].(map[string]any)
	resp, _ := responses[status].(map[string]any)
	content, _ := resp["content"].(map[string]any)
	js, _ := content["application/json"].(map[string]any)
	schema, _ := js["schema"].(map[string]any)
	if schema == nil {
		t.Fatalf("%s %s %s: no JSON schema", method, path, status)
	}
	return schema
}

// openAPIResponseContent 返回指定 path/method/status 的响应 content 映射。
func openAPIResponseContent(t *testing.T, spec map[string]any, path, method, status string) map[string]any {
	t.Helper()
	paths, _ := spec["paths"].(map[string]any)
	item, _ := paths[path].(map[string]any)
	op, _ := item[method].(map[string]any)
	responses, _ := op["responses"].(map[string]any)
	resp, _ := responses[status].(map[string]any)
	content, _ := resp["content"].(map[string]any)
	if content == nil {
		t.Fatalf("%s %s %s: no response content", method, path, status)
	}
	return content
}

// TestOpenAPIResponseEnvelopesMatchHandlers 验证响应信封与 handler 实际输出一致：
// 创建/取消 → {job}，列表 → {jobs,count}，详情 → BatchJob，告警规则更新 → {ok,rule}。
func TestOpenAPIResponseEnvelopesMatchHandlers(t *testing.T) {
	server, _ := contractTestServer(t)
	spec := fetchOpenAPISpec(t, server)
	refName := func(schema map[string]any) string {
		t.Helper()
		ref, _ := schema["$ref"].(string)
		return strings.TrimPrefix(ref, "#/components/schemas/")
	}

	// POST /api/v1/jobs 202 → {"job": BatchJob}
	createSchema := openAPIOpSchema(t, spec, "/api/v1/jobs", "post", "202")
	createProps, _ := createSchema["properties"].(map[string]any)
	if refName(createProps["job"].(map[string]any)) != "BatchJob" {
		t.Errorf("POST /api/v1/jobs 202 job = %v, want $ref BatchJob", createProps["job"])
	}
	// POST /api/v1/jobs/{id}/cancel 202 → {"job": BatchJob}
	cancelSchema := openAPIOpSchema(t, spec, "/api/v1/jobs/{id}/cancel", "post", "202")
	cancelProps, _ := cancelSchema["properties"].(map[string]any)
	if refName(cancelProps["job"].(map[string]any)) != "BatchJob" {
		t.Errorf("cancel 202 job = %v, want $ref BatchJob", cancelProps["job"])
	}
	// GET /api/v1/jobs 200 → {"jobs":[BatchJob],"count"}
	listSchema := openAPIOpSchema(t, spec, "/api/v1/jobs", "get", "200")
	listProps, _ := listSchema["properties"].(map[string]any)
	if _, ok := listProps["jobs"]; !ok {
		t.Error("GET /api/v1/jobs 200 missing jobs")
	}
	if _, ok := listProps["count"]; !ok {
		t.Error("GET /api/v1/jobs 200 missing count")
	}
	// GET /api/v1/jobs/{id} 200 → BatchJob
	if got := refName(openAPIOpSchema(t, spec, "/api/v1/jobs/{id}", "get", "200")); got != "BatchJob" {
		t.Errorf("GET /api/v1/jobs/{id} schema = %q, want BatchJob", got)
	}
	// 告警规则更新（两条路径）：请求体为字段级补丁 schema，响应 200 → {ok, rule}
	paths, _ := spec["paths"].(map[string]any)
	for _, path := range []string{"/api/v1/alerts/rules", "/api/v1/alerts/rules/{id}"} {
		schema := openAPIOpSchema(t, spec, path, "put", "200")
		props, _ := schema["properties"].(map[string]any)
		if _, ok := props["ok"]; !ok {
			t.Errorf("%s PUT 200 missing ok", path)
		}
		if refName(props["rule"].(map[string]any)) != "AlertRule" {
			t.Errorf("%s PUT 200 rule = %v, want $ref AlertRule", path, props["rule"])
		}
		item, _ := paths[path].(map[string]any)
		op, _ := item["put"].(map[string]any)
		body, _ := op["requestBody"].(map[string]any)
		bodyContent, _ := body["content"].(map[string]any)
		bodyJS, _ := bodyContent["application/json"].(map[string]any)
		bodySchema, _ := bodyJS["schema"].(map[string]any)
		if refName(bodySchema) != "AlertRuleUpdateRequest" {
			t.Errorf("%s PUT requestBody = %v, want $ref AlertRuleUpdateRequest（字段级补丁）", path, bodySchema)
		}
	}
	// 任务导出 200：同时描述 json 信封与 csv 附件流两种格式。
	exportContent := openAPIResponseContent(t, spec, "/api/v1/jobs/{id}/export", "get", "200")
	if refName(exportContent["application/json"].(map[string]any)["schema"].(map[string]any)) != "JobExportResponse" {
		t.Errorf("export application/json = %v, want $ref JobExportResponse", exportContent["application/json"])
	}
	csvSchema, ok := exportContent["text/csv"].(map[string]any)
	if !ok {
		t.Fatal("export missing text/csv content")
	}
	if desc, _ := csvSchema["description"].(string); !strings.Contains(desc, "job_id") {
		t.Errorf("export text/csv description missing header contract: %q", desc)
	}
}

// ---- S4 P1-17：真实 HTTP 响应体对照已发布 schema 校验 ----

// oaStringList 把 JSON 解码后的 string 数组（[]any/[]string）统一为 []string。
func oaStringList(v any) []string {
	switch list := v.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// oaSchemaTypes 提取 schema 的类型列表（OpenAPI 3.1 允许 string 或数组）。
func oaSchemaTypes(schema map[string]any) []string {
	switch v := schema["type"].(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// oaTypeMatches 判断 value 是否匹配单个 JSON Schema 类型（JSON 数字一律 float64）。
func oaTypeMatches(typ string, value any) bool {
	switch typ {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer":
		f, ok := value.(float64)
		return ok && f == math.Trunc(f)
	case "number":
		_, ok := value.(float64)
		return ok
	case "null":
		return value == nil
	}
	return true
}

// oaCheck 以最小 JSON Schema 语义校验 value：$ref/anyOf/type/required/properties/
// items/enum。properties 缺省时对象视为开放对象（不拒绝未文档化字段），
// 与 OpenAPI/JSON Schema 默认语义一致。
func oaCheck(schemas map[string]any, schema map[string]any, value any) []string {
	if schema == nil {
		return nil
	}
	if ref, ok := schema["$ref"].(string); ok {
		name := strings.TrimPrefix(ref, "#/components/schemas/")
		target, ok := schemas[name].(map[string]any)
		if !ok {
			return []string{"unresolvable $ref " + ref}
		}
		return oaCheck(schemas, target, value)
	}
	var errs []string
	add := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }
	if anyOf, ok := schema["anyOf"].([]any); ok {
		for _, cand := range anyOf {
			cm, _ := cand.(map[string]any)
			if cm != nil && len(oaCheck(schemas, cm, value)) == 0 {
				return nil
			}
		}
		return []string{fmt.Sprintf("value %v matches no anyOf branch", value)}
	}
	if types := oaSchemaTypes(schema); len(types) > 0 {
		matched := ""
		for _, typ := range types {
			if oaTypeMatches(typ, value) {
				matched = typ
				break
			}
		}
		if matched == "" {
			add("expected type %v, got %T (%v)", types, value, value)
			return errs
		}
		switch matched {
		case "object":
			obj, _ := value.(map[string]any)
			for _, k := range oaStringList(schema["required"]) {
				if _, ok := obj[k]; !ok {
					add("missing required field %q", k)
				}
			}
			if props, ok := schema["properties"].(map[string]any); ok {
				for k, v := range obj {
					sub, ok := props[k].(map[string]any)
					if !ok {
						add("undocumented field %q", k)
						continue
					}
					for _, e := range oaCheck(schemas, sub, v) {
						add("%s: %s", k, e)
					}
				}
			}
		case "array":
			arr, _ := value.([]any)
			if items, ok := schema["items"].(map[string]any); ok {
				for i, item := range arr {
					for _, e := range oaCheck(schemas, items, item) {
						add("[%d]: %s", i, e)
					}
				}
			}
		}
	}
	if enum, ok := schema["enum"].([]any); ok && value != nil {
		found := false
		for _, v := range enum {
			if v == value {
				found = true
				break
			}
		}
		if !found {
			add("value %v not in enum %v", value, enum)
		}
	}
	return errs
}

// oaValidate 对单个值执行 oaCheck 并把违规逐条记为测试错误。
func oaValidate(t *testing.T, schemas map[string]any, schema map[string]any, value any, what string) {
	t.Helper()
	for _, e := range oaCheck(schemas, schema, value) {
		t.Errorf("%s: %s", what, e)
	}
}

// TestTruncateJobTextSetsFlag 验证截断函数返回截断标志（P1-17：runner 据此置
// JobNodeResult.truncated），且多字节截断保持 rune 边界安全。
func TestTruncateJobTextSetsFlag(t *testing.T) {
	short, cut := truncateJobText("abc", 8)
	if short != "abc" || cut {
		t.Errorf("short: %q cut=%v", short, cut)
	}
	long, cut := truncateJobText(strings.Repeat("x", 20), 8)
	if !cut || long != strings.Repeat("x", 8)+"…" {
		t.Errorf("long: %q cut=%v", long, cut)
	}
	multi, cut := truncateJobText(strings.Repeat("漢", 10), 8)
	if !cut || len([]rune(multi)) != 3 { // 8 字节 → 2 个完整 rune + 省略号
		t.Errorf("multi: %q cut=%v", multi, cut)
	}
}

// TestOpenAPIActualBodiesMatchSchemas 用真实 HTTP 响应体对照已发布 schema：
// 任务创建/详情/列表/导出（json+csv）、IP 统计、告警规则补丁与列表。
func TestOpenAPIActualBodiesMatchSchemas(t *testing.T) {
	server, cookie := contractTestServer(t)
	exec := newJobTestExecutor()
	server.executor = exec
	server.aiMonitor.SetExecutor(exec)
	if err := server.store.SaveNode(&NodeRecord{
		ID: "n1", Status: graph.StatusOnline,
		Host: protocol.HostSummary{Hostname: "h1"}, Meta: NodeMeta{Group: "prod"},
	}); err != nil {
		t.Fatal(err)
	}
	// 注入两条代理观察，使 ip-stats 响应携带真实行。
	now := time.Now()
	server.aiIPStats.record("n1|svc", "10.0.0.1", now)
	server.aiIPStats.record("n1|svc", "10.0.0.2", now.Add(-time.Minute))

	spec := fetchOpenAPISpec(t, server)
	schemas := openAPISchemas(t, spec)

	// ---- 任务：创建（202）→ 终态 → 详情 → 列表 → 导出（json/csv）----
	// 注入超 64KiB 输出，验证 runner 置 truncated=true（P1-17）。
	exec.mu.Lock()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Output: strings.Repeat("x", jobsMaxNodeOutput+4096)}
	exec.mu.Unlock()

	w := doAPI(t, server, http.MethodPost, "/api/v1/jobs",
		`{"type":"service_control","group":"prod","params":{"unit":"vllm.service","operation":"restart"},"confirm":true,"concurrency":2,"timeout_sec":10}`, cookie)
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v1/jobs: %d %s", w.Code, w.Body.String())
	}
	var createBody map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &createBody); err != nil {
		t.Fatal(err)
	}
	oaValidate(t, schemas, openAPIOpSchema(t, spec, "/api/v1/jobs", "post", "202"), createBody, "POST /api/v1/jobs 202")
	jobID, _ := createBody["job"].(map[string]any)["id"].(string)
	if jobID == "" {
		t.Fatal("created job has no id")
	}

	final := waitForJobTerminal(t, server, jobID)
	if len(final.Results) != 1 || !final.Results[0].Truncated {
		t.Fatalf("expected truncated node result, got %+v", final.Results)
	}

	w = doAPI(t, server, http.MethodGet, "/api/v1/jobs/"+jobID, "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("GET job: %d %s", w.Code, w.Body.String())
	}
	var detail map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	batchSchema, _ := schemas["BatchJob"].(map[string]any)
	if batchSchema == nil {
		t.Fatal("missing BatchJob schema")
	}
	oaValidate(t, schemas, batchSchema, detail, "GET /api/v1/jobs/{id} 200")
	results, _ := detail["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("detail results = %v", detail["results"])
	}
	nodeResult, _ := results[0].(map[string]any)
	if got, _ := nodeResult["truncated"].(bool); !got {
		t.Error("node result truncated != true despite oversized output")
	}
	if out, _ := nodeResult["output"].(string); len(out) != jobsMaxNodeOutput+3 {
		t.Errorf("truncated output length = %d, want %d (64KiB + ellipsis)", len(out), jobsMaxNodeOutput+3)
	}

	w = doAPI(t, server, http.MethodGet, "/api/v1/jobs", "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("GET jobs: %d %s", w.Code, w.Body.String())
	}
	var listBody map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &listBody); err != nil {
		t.Fatal(err)
	}
	oaValidate(t, schemas, openAPIOpSchema(t, spec, "/api/v1/jobs", "get", "200"), listBody, "GET /api/v1/jobs 200")

	w = doAPI(t, server, http.MethodGet, "/api/v1/jobs/"+jobID+"/export?format=json", "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("export json: %d %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("export json content-type = %q", ct)
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Errorf("export json content-disposition = %q", cd)
	}
	var exportBody map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &exportBody); err != nil {
		t.Fatal(err)
	}
	oaValidate(t, schemas, openAPIOpSchema(t, spec, "/api/v1/jobs/{id}/export", "get", "200"), exportBody, "export json 200")

	w = doAPI(t, server, http.MethodGet, "/api/v1/jobs/"+jobID+"/export?format=csv", "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("export csv: %d %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Errorf("export csv content-type = %q", ct)
	}
	csvBody := w.Body.String()
	const csvHeader = "job_id,job_type,group,job_status,node_id,hostname,node_status,duration_ms,summary,error,error_code\n"
	if !strings.HasPrefix(csvBody, csvHeader) {
		t.Errorf("export csv header unexpected: %q", csvBody[:min(len(csvBody), 120)])
	}

	// ---- IP 统计：真实响应体对照 AIIPStatsResponse ----
	w = doAPI(t, server, http.MethodGet, "/api/v1/ai/ip-stats", "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("ip-stats: %d %s", w.Code, w.Body.String())
	}
	var ipBody map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &ipBody); err != nil {
		t.Fatal(err)
	}
	oaValidate(t, schemas, openAPIOpSchema(t, spec, "/api/v1/ai/ip-stats", "get", "200"), ipBody, "GET /api/v1/ai/ip-stats 200")
	if got := ipBody["total_requests"]; got != float64(2) {
		t.Errorf("total_requests = %v, want 2", got)
	}
	if got := ipBody["total_ips"]; got != float64(2) {
		t.Errorf("total_ips = %v, want 2", got)
	}
	if _, ok := ipBody["total_reqs"]; ok {
		t.Error("ip-stats response still carries total_reqs")
	}

	// ---- 告警规则：字段级补丁（min_requests 显式 null 清除）+ 列表 ----
	w = doAPI(t, server, http.MethodPut, "/api/v1/alerts/rules/ar_node_offline", `{"threshold":91,"min_requests":null}`, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT rule: %d %s", w.Code, w.Body.String())
	}
	var ruleBody map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &ruleBody); err != nil {
		t.Fatal(err)
	}
	oaValidate(t, schemas, openAPIOpSchema(t, spec, "/api/v1/alerts/rules/{id}", "put", "200"), ruleBody, "PUT /api/v1/alerts/rules/{id} 200")
	rule, _ := ruleBody["rule"].(map[string]any)
	if got := rule["threshold"]; got != float64(91) {
		t.Errorf("rule threshold = %v, want 91", got)
	}
	if _, ok := rule["min_requests"]; ok {
		t.Error("min_requests should be omitted after explicit null clear")
	}

	w = doAPI(t, server, http.MethodGet, "/api/v1/alerts/rules", "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("GET rules: %d %s", w.Code, w.Body.String())
	}
	var rulesBody map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rulesBody); err != nil {
		t.Fatal(err)
	}
	oaValidate(t, schemas, openAPIOpSchema(t, spec, "/api/v1/alerts/rules", "get", "200"), rulesBody, "GET /api/v1/alerts/rules 200")
}
