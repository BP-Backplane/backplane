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
		"JobCreateRequest", "JobSummary", "JobNodeResult", "JobProgress",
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
