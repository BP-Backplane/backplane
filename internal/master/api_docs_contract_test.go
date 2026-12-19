package master

// api_docs_contract_test.go — S4 契约测试：OpenAPI 文档与注册路由/授权函数/
// SKILL.md / llms.txt 的一致性。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
}

// TestOpenAPIResponseEnvelopesMatchHandlers 验证响应信封与 handler 实际输出一致：
// 创建/取消 → {job}，列表 → {jobs,count}，详情 → BatchJob，告警规则更新 → {ok,rule}。
func TestOpenAPIResponseEnvelopesMatchHandlers(t *testing.T) {
	server, _ := contractTestServer(t)
	spec := fetchOpenAPISpec(t, server)
	paths, _ := spec["paths"].(map[string]any)

	// opSchema(path, method, status) 返回对应响应的 JSON schema。
	opSchema := func(path, method, status string) map[string]any {
		t.Helper()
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
	refName := func(schema map[string]any) string {
		t.Helper()
		ref, _ := schema["$ref"].(string)
		return strings.TrimPrefix(ref, "#/components/schemas/")
	}

	// POST /api/v1/jobs 202 → {"job": BatchJob}
	createSchema := opSchema("/api/v1/jobs", "post", "202")
	createProps, _ := createSchema["properties"].(map[string]any)
	if refName(createProps["job"].(map[string]any)) != "BatchJob" {
		t.Errorf("POST /api/v1/jobs 202 job = %v, want $ref BatchJob", createProps["job"])
	}
	// POST /api/v1/jobs/{id}/cancel 202 → {"job": BatchJob}
	cancelSchema := opSchema("/api/v1/jobs/{id}/cancel", "post", "202")
	cancelProps, _ := cancelSchema["properties"].(map[string]any)
	if refName(cancelProps["job"].(map[string]any)) != "BatchJob" {
		t.Errorf("cancel 202 job = %v, want $ref BatchJob", cancelProps["job"])
	}
	// GET /api/v1/jobs 200 → {"jobs":[BatchJob],"count"}
	listSchema := opSchema("/api/v1/jobs", "get", "200")
	listProps, _ := listSchema["properties"].(map[string]any)
	if _, ok := listProps["jobs"]; !ok {
		t.Error("GET /api/v1/jobs 200 missing jobs")
	}
	if _, ok := listProps["count"]; !ok {
		t.Error("GET /api/v1/jobs 200 missing count")
	}
	// GET /api/v1/jobs/{id} 200 → BatchJob
	if got := refName(opSchema("/api/v1/jobs/{id}", "get", "200")); got != "BatchJob" {
		t.Errorf("GET /api/v1/jobs/{id} schema = %q, want BatchJob", got)
	}
	// 告警规则更新（两条路径）200 → {ok, rule}
	for _, path := range []string{"/api/v1/alerts/rules", "/api/v1/alerts/rules/{id}"} {
		schema := opSchema(path, "put", "200")
		props, _ := schema["properties"].(map[string]any)
		if _, ok := props["ok"]; !ok {
			t.Errorf("%s PUT 200 missing ok", path)
		}
		if refName(props["rule"].(map[string]any)) != "AlertRule" {
			t.Errorf("%s PUT 200 rule = %v, want $ref AlertRule", path, props["rule"])
		}
	}
}
