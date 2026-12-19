package master

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// newAPIDocsTestServer builds a server for the AI docs routes with console auth on.
func newAPIDocsTestServer(t *testing.T, password string) *Server {
	t.Helper()
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	auth, _, err := NewConsoleAuth(dir, password)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(Config{DataDir: dir, ConsoleAuth: auth}, store, NewHub(store, nil), nil)
	t.Cleanup(func() { _ = server.Close() })
	return server
}

const apiDocsTestPassword = "initial-admin-password"

// apiDocsAdminCookie logs in as admin once per test server and returns the session cookie.
func apiDocsAdminCookie(t *testing.T, server *Server) *http.Cookie {
	t.Helper()
	w := doAPI(t, server, http.MethodPost, "/api/v1/auth/login", `{"username":"admin","password":"`+apiDocsTestPassword+`"}`, nil)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	return cookies[0]
}

func doAPI(t *testing.T, server *Server, method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	req.Header.Set("Origin", "http://localhost")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	return w
}

func TestAPIDocRoutesRegistered(t *testing.T) {
	server := newAPIDocsTestServer(t, apiDocsTestPassword)
	cookie := apiDocsAdminCookie(t, server)
	for _, sample := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/openapi.json"},
		{http.MethodGet, "/api/v1/commands/schema"},
		{http.MethodGet, "/llms.txt"},
		{http.MethodGet, "/docs"},
		{http.MethodGet, "/api/docs"},
	} {
		w := doAPI(t, server, sample.method, sample.path, "", cookie)
		if w.Code != http.StatusOK {
			t.Errorf("%s %s: want 200, got %d %s", sample.method, sample.path, w.Code, w.Body.String())
		}
	}
}

func TestOpenAPISpecShape(t *testing.T) {
	server := newAPIDocsTestServer(t, apiDocsTestPassword)
	cookie := apiDocsAdminCookie(t, server)
	w := doAPI(t, server, http.MethodGet, "/api/v1/openapi.json", "", cookie)
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("unexpected content-type: %s", ct)
	}
	var spec struct {
		OpenAPI string `json:"openapi"`
		Info    struct {
			Title string `json:"title"`
		} `json:"info"`
		Paths      map[string]json.RawMessage `json:"paths"`
		Components struct {
			SecuritySchemes map[string]struct {
				Type string `json:"type"`
				In   string `json:"in"`
				Name string `json:"name"`
			} `json:"securitySchemes"`
		} `json:"components"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &spec); err != nil {
		t.Fatalf("spec parse: %v", err)
	}
	if spec.OpenAPI != "3.1.0" {
		t.Errorf("openapi version: %q", spec.OpenAPI)
	}
	if spec.Components.SecuritySchemes["bearerAuth"].Type != "http" {
		t.Errorf("bearerAuth scheme: %+v", spec.Components.SecuritySchemes["bearerAuth"])
	}
	if got := spec.Components.SecuritySchemes["cookieAuth"]; got.Type != "apiKey" || got.In != "cookie" || got.Name != "backplane_session" {
		t.Errorf("cookieAuth scheme: %+v", got)
	}
	for _, path := range []string{
		"/api/v1/health",
		"/metrics",
		"/api/v1/enroll",
		"/api/v1/agent/connect",
		"/api/v1/agent/deregister",
		"/install-agent.sh",
		"/install-agent.ps1",
		"/downloads/{filename}",
		"/llms.txt",
		"/docs",
		"/api/docs",
		"/api/v1/openapi.json",
		"/api/v1/commands/schema",
		"/api/v1/auth/login",
		"/api/v1/auth/session",
		"/api/v1/auth/logout",
		"/api/v1/auth/password",
		"/api/v1/auth/users",
		"/api/v1/auth/users/{username}",
		"/api/v1/cluster/summary",
		"/api/v1/nodes",
		"/api/v1/nodes/{id}",
		"/api/v1/nodes/{id}/meta",
		"/api/v1/nodes/{id}/topology",
		"/api/v1/nodes/{id}/topology/layout",
		"/api/v1/nodes/{id}/metrics/history",
		"/api/v1/nodes/{id}/kernel-logs",
		"/api/v1/nodes/{id}/command",
		"/api/v1/nodes/{id}/files/download",
		"/api/v1/nodes/{id}/files/upload",
		"/api/v1/nodes/{id}/terminal",
		"/api/v1/nodes/{id}/blueprint",
		"/api/v1/nodes/{id}/webservices-targets",
		"/api/v1/nodes/{id}/webservices-targets/{targetId}",
		"/api/v1/nodes/{id}/webservices-metrics",
		"/api/v1/nodes/{id}/perf-analysis",
		"/api/v1/webservices/overview",
		"/api/v1/inspections",
		"/api/v1/jobs",
		"/api/v1/jobs/{id}",
		"/api/v1/jobs/{id}/nodes/{node_id}",
		"/api/v1/jobs/{id}/cancel",
		"/api/v1/jobs/{id}/export",
		"/api/v1/blueprints/catalog",
		"/api/v1/blueprints/item/{path...}",
		"/api/v1/blueprints/sync",
		"/api/v1/versions/inventory",
		"/api/v1/versions/baseline",
		"/api/v1/ai/overview",
		"/api/v1/nodes/{id}/ai",
		"/api/v1/ai/endpoints",
		"/api/v1/ai/endpoints/{id}",
		"/api/v1/ai/ip-stats",
		"/api/v1/ai/history",
		"/api/v1/ai/regressions",
		"/api/v1/ai/proxy/{service_id}/{path...}",
		"/api/v1/alerts/rules",
		"/api/v1/alerts/rules/{id}",
		"/api/v1/alerts/history",
		"/api/v1/alerts/history/{id}/ack",
		"/api/v1/alerts/webhooks",
		"/api/v1/alerts/webhooks/{id}",
		"/api/v1/alerts/webhooks/{id}/test",
		"/api/v1/alerts/silences",
		"/api/v1/alerts/silences/preview",
		"/api/v1/alerts/silences/{id}",
		"/api/v1/bmc",
		"/api/v1/bmc/credentials",
		"/api/v1/bmc/probe-batch",
		"/api/v1/appliances/probe",
		"/api/v1/bmc/power",
		"/api/v1/bmc/operations/{id}",
		"/api/v1/audit",
		"/api/v1/topology",
		"/api/v1/ws/events",
		"/api/v1/system/info",
		"/api/v1/system/settings",
		"/api/v1/system/intervals/broadcast",
		"/api/v1/system/restart",
		"/api/v1/system/update/check",
		"/api/v1/system/update/master",
		"/api/v1/system/update/agents",
		"/api/v1/system/db/test",
		"/api/v1/system/db/migrate",
		"/api/v1/tokens",
		"/api/v1/auth/tokens",
		"/api/v1/auth/tokens/{id}",
	} {
		if _, ok := spec.Paths[path]; !ok {
			t.Errorf("missing path %q", path)
		}
	}
	// PAT 撤销必须文档在 /{id} 路径下（历史缺陷：挂在集合路径的 delete）。
	var authTokens struct {
		Delete json.RawMessage `json:"delete"`
	}
	if err := json.Unmarshal(spec.Paths["/api/v1/auth/tokens"], &authTokens); err != nil {
		t.Fatalf("parse /api/v1/auth/tokens path item: %v", err)
	}
	if authTokens.Delete != nil {
		t.Errorf("DELETE 必须挂在 /api/v1/auth/tokens/{id}，不应在集合路径")
	}
	var authTokenID struct {
		Delete json.RawMessage `json:"delete"`
	}
	if err := json.Unmarshal(spec.Paths["/api/v1/auth/tokens/{id}"], &authTokenID); err != nil {
		t.Fatalf("parse /api/v1/auth/tokens/{id} path item: %v", err)
	}
	if authTokenID.Delete == nil {
		t.Errorf("missing DELETE /api/v1/auth/tokens/{id}")
	}
	// 共享错误信封：writeJSONError 只回 {"error":...}，ok 不得通用必填。
	var specFull struct {
		Components struct {
			Schemas map[string]struct {
				Required []string `json:"required"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &specFull); err != nil {
		t.Fatalf("spec parse: %v", err)
	}
	errSchema := specFull.Components.Schemas["Error"]
	if len(errSchema.Required) != 1 || errSchema.Required[0] != "error" {
		t.Errorf("Error schema required = %v, want [error]", errSchema.Required)
	}
	// inspections endpoint documents checks enum services/disks/kernel + opt-in health categories
	raw := spec.Paths["/api/v1/inspections"]
	for _, want := range []string{"services", "disks", "kernel", "raid", "smart", "network", "firmware", "pressure", "NDJSON", "health"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("inspections raw missing %q: %s", want, raw)
		}
	}
}

func TestLLMsTXTContent(t *testing.T) {
	server := newAPIDocsTestServer(t, apiDocsTestPassword)
	w := doAPI(t, server, http.MethodGet, "/llms.txt", "", nil)
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("content-type: %s", ct)
	}
	body := w.Body.String()
	for _, want := range []string{
		"Authorization: Bearer bp_pat_",
		"/api/v1/openapi.json",
		"/api/v1/commands/schema",
		"bpctl --json",
		"inspections",
		// S4 新增契约：tokens / alerts silence / bmc power+operations / ai regressions+history。
		"tokens list/create/revoke",
		"alerts silence list|preview|create|delete",
		"bmc power --target-ip",
		"/api/v1/bmc/operations/{id}",
		"agent_recovery",
		"/api/v1/alerts/silences/preview",
		"/api/v1/ai/regressions",
		"/api/v1/ai/history",
		"insufficient_data",
		"退出码",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("llms.txt missing %q", want)
		}
	}
	if len(body) < 2000 || len(body) > 4200 {
		t.Errorf("llms.txt size out of 2-4KB range: %d", len(body))
	}
}

func TestCommandSchemaCatalog(t *testing.T) {
	server := newAPIDocsTestServer(t, apiDocsTestPassword)
	cookie := apiDocsAdminCookie(t, server)
	w := doAPI(t, server, http.MethodGet, "/api/v1/commands/schema", "", cookie)
	var reply struct {
		Catalog []struct {
			Action      string                 `json:"action"`
			Description string                 `json:"description"`
			Role        string                 `json:"role"`
			ReadOnly    bool                   `json:"read_only"`
			Params      map[string]interface{} `json:"params"`
		} `json:"catalog"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(reply.Catalog) < 20 {
		t.Fatalf("catalog too small: %d", len(reply.Catalog))
	}
	byAction := map[string]struct {
		Role     string
		ReadOnly bool
	}{}
	for _, e := range reply.Catalog {
		if e.Action == "" || e.Description == "" || e.Params == nil {
			t.Errorf("entry missing fields: %+v", e)
		}
		if e.Role != "viewer" && e.Role != "operator" && e.Role != "admin" {
			t.Errorf("bad role %q for %s", e.Role, e.Action)
		}
		byAction[e.Action] = struct {
			Role     string
			ReadOnly bool
		}{e.Role, e.ReadOnly}
	}
	want := map[string]struct {
		Role     string
		ReadOnly bool
	}{
		"services_snapshot":    {"viewer", true},
		"service_logs":         {"viewer", true},
		"disk_smart":           {"viewer", true},
		"dmesg_logs":           {"viewer", true},
		"dmesg_errors":         {"viewer", true},
		"net_firewall_status":  {"viewer", true},
		"runtime_list":         {"viewer", true},
		"runtime_logs":         {"viewer", true},
		"webservices_discover": {"viewer", true},
		"self_refresh":         {"operator", false},
		"service_control":      {"operator", false},
		"runtime_control":      {"operator", false},
		"fs_write":             {"admin", false},
		"fs_delete":            {"admin", false},
		"net_probe":            {"admin", false},
		"bmc_power":            {"admin", false},
		"agent_self_update":    {"admin", false},
		"agent_self_uninstall": {"admin", false},
	}
	for action, w2 := range want {
		got, ok := byAction[action]
		if !ok {
			t.Errorf("missing action %q", action)
			continue
		}
		if got.Role != w2.Role || got.ReadOnly != w2.ReadOnly {
			t.Errorf("%s: want %+v, got %+v", action, w2, got)
		}
	}
}

// TestCommandSchemaRolesMatchConsole verifies every advertised catalog role
// equals the role enforced by consoleCommandRole for that action.
func TestCommandSchemaRolesMatchConsole(t *testing.T) {
	server := newAPIDocsTestServer(t, apiDocsTestPassword)
	cookie := apiDocsAdminCookie(t, server)
	w := doAPI(t, server, http.MethodGet, "/api/v1/commands/schema", "", cookie)
	var reply struct {
		Catalog []struct {
			Action string `json:"action"`
			Role   string `json:"role"`
		} `json:"catalog"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, e := range reply.Catalog {
		want := consoleCommandRole(protocol.CommandRequest{Action: e.Action})
		if e.Role != string(want) {
			t.Errorf("%s: advertised role %q, console enforces %q", e.Action, e.Role, want)
		}
	}
}
