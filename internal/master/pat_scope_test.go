package master

// WP-01 · PAT 作用域强制测试：
//   - TestPATScopeRouteCoverage：穷举全部已注册受保护路由 vs patRequiredPermission；
//   - TestPATScopeDefaultDenyHTTP：受限令牌对未映射/未开放路由默认 403；
//   - TestPATScopeAlertsScopedHTTP：告警历史/计数/ack 按 node_ids/分组收窄；
//   - TestPATScopeAIScopedHTTP：AI 历史/回归按节点作用域过滤与 403；
//   - TestPATScopeBMCPowerGate：通用指令通道 bmc_power 收敛到专用验证端点；
//   - TestPATScopeWSEventsScoped：WS 事件流按受限令牌 node_ids 过滤；
//   - TestPATScopeRoleMatrix：维护窗口（viewer/operator）与 AI 历史查询角色矩阵。
//
// R4-A · 指令授权测试：
//   - TestPATScopeCommandStrictParseHTTP：P0-01 指令体严格解析（尾部数据/畸形 JSON
//     400，受限令牌 bmc_power 403，中间件与 handler 双重收敛）；
//   - TestAIBenchmarkEndpointBindingHTTP：P0-03 ai_service_benchmark 存储端点绑定
//     （节点归属/URL 一致/受限令牌端点作用域，杜绝存储凭据引流外部地址）。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// patScopeTestServer 构造带 ConsoleAuth、在线节点与可注入执行器的测试 Master。
func patScopeTestServer(t *testing.T, exec CommandExecutor) (*Server, *httptest.Server, *ConsoleAuth) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	var srv *Server
	if exec != nil {
		srv = NewServerWithExecutor(Config{DataDir: dir, ConsoleAuth: auth}, store, hub, exec, log.New(io.Discard, "", 0))
	} else {
		srv = NewServer(Config{DataDir: dir, ConsoleAuth: auth}, store, hub, log.New(io.Discard, "", 0))
	}
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, auth
}

// patScopeLogin 以 admin 登录并返回会话 Cookie。
func patScopeLogin(t *testing.T, ts *httptest.Server) *http.Cookie {
	t.Helper()
	resp, raw := patDoJSON(t, ts, http.MethodPost, "/api/v1/auth/login", `{"username":"admin","password":"initial-admin-password"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %d %s", resp.StatusCode, raw)
	}
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Fatalf("login returned no cookie: %s", raw)
	}
	return cookies[0]
}

// patCreateToken 经管理端创建 PAT 并返回明文 secret。
func patCreateToken(t *testing.T, ts *httptest.Server, admin *http.Cookie, body string) string {
	t.Helper()
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/auth/tokens", body, admin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create token: %d %s", resp.StatusCode, raw)
	}
	var out struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Secret == "" {
		t.Fatalf("decode token create: %v %s", err, raw)
	}
	return out.Secret
}

func patDoJSON(t *testing.T, ts *httptest.Server, method, path, body string) (*http.Response, string) {
	t.Helper()
	return patDoJSONBody(t, ts, method, path, body, nil)
}

func patDoJSONBody(t *testing.T, ts *httptest.Server, method, path, body string, cookie *http.Cookie, bearer ...string) (*http.Response, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for _, b := range bearer {
		if b != "" {
			req.Header.Set("Authorization", "Bearer "+b)
		}
	}
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(raw)
}

func patRequireStatus(t *testing.T, resp *http.Response, raw string, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("expected %d, got %d body=%s", want, resp.StatusCode, raw)
	}
}

func patRequireCode(t *testing.T, code int, want int) {
	t.Helper()
	if code != want {
		t.Fatalf("expected %d, got %d", want, code)
	}
}

// ---------------- 路由穷举覆盖 ----------------

// patProtectedPatterns 穷举全部经 withConsoleAuth 把关的已注册受保护路由
// （不含 withConsoleAuth 前置放行的 enroll/agent connect/deregister/health 与 login）。
var patProtectedPatterns = []string{
	"GET /api/v1/auth/session", "POST /api/v1/auth/logout", "POST /api/v1/auth/password",
	"GET /api/v1/auth/users", "POST /api/v1/auth/users", "PUT /api/v1/auth/users/{username}", "DELETE /api/v1/auth/users/{username}",
	"GET /api/v1/auth/tokens", "POST /api/v1/auth/tokens", "DELETE /api/v1/auth/tokens/{id}",
	"GET /api/v1/cluster/summary", "GET /api/v1/ws/events", "GET /api/v1/nodes", "GET /api/v1/nodes/{id}",
	"GET /api/v1/nodes/{id}/topology", "GET /api/v1/nodes/{id}/blueprint",
	"GET /api/v1/blueprints/catalog", "GET /api/v1/blueprints/item/{path...}", "POST /api/v1/blueprints/sync",
	"GET /api/v1/nodes/{id}/metrics/history", "GET /api/v1/versions/inventory", "PUT /api/v1/versions/baseline",
	"GET /api/v1/nodes/{id}/kernel-logs", "GET /api/v1/nodes/{id}/ai", "GET /api/v1/nodes/{id}/terminal",
	"GET /api/v1/nodes/{id}/files/download", "POST /api/v1/nodes/{id}/files/upload", "PUT /api/v1/nodes/{id}/topology/layout",
	"POST /api/v1/nodes/{id}/command", "POST /api/v1/inspections",
	"POST /api/v1/jobs", "GET /api/v1/jobs", "GET /api/v1/jobs/{id}",
	"GET /api/v1/jobs/{id}/nodes/{node_id}", "POST /api/v1/jobs/{id}/cancel", "GET /api/v1/jobs/{id}/export",
	"GET /api/v1/ai/overview", "GET /api/v1/ai/endpoints", "GET /api/v1/ai/ip-stats",
	"GET /api/v1/ai/history", "GET /api/v1/ai/regressions", "/api/v1/ai/proxy/{service_id}/{path...}",
	"POST /api/v1/ai/endpoints", "DELETE /api/v1/ai/endpoints/{id}",
	"GET /api/v1/audit", "POST /api/v1/appliances/probe",
	"POST /api/v1/bmc/probe-batch", "POST /api/v1/bmc/power", "GET /api/v1/bmc/operations/{id}",
	"GET /api/v1/bmc", "PUT /api/v1/bmc/credentials",
	"GET /api/v1/topology", "POST /api/v1/tokens",
	"GET /api/v1/openapi.json", "GET /api/v1/commands/schema", "GET /api/docs",
	"GET /api/v1/nodes/{id}/webservices-targets", "PUT /api/v1/nodes/{id}/webservices-targets",
	"DELETE /api/v1/nodes/{id}/webservices-targets/{targetId}",
	"GET /api/v1/nodes/{id}/webservices-metrics", "GET /api/v1/nodes/{id}/perf-analysis",
	"GET /api/v1/webservices/overview",
	"GET /api/v1/alerts/rules", "PUT /api/v1/alerts/rules", "PUT /api/v1/alerts/rules/{id}",
	"GET /api/v1/alerts/history", "POST /api/v1/alerts/history/{id}/ack",
	"GET /api/v1/alerts/webhooks", "PUT /api/v1/alerts/webhooks", "POST /api/v1/alerts/webhooks",
	"PUT /api/v1/alerts/webhooks/{id}", "DELETE /api/v1/alerts/webhooks/{id}", "POST /api/v1/alerts/webhooks/{id}/test",
	"GET /api/v1/alerts/silences", "POST /api/v1/alerts/silences", "POST /api/v1/alerts/silences/preview", "DELETE /api/v1/alerts/silences/{id}",
	"PUT /api/v1/nodes/{id}/meta", "DELETE /api/v1/nodes/{id}",
	"GET /api/v1/system/info", "GET /api/v1/system/settings", "PUT /api/v1/system/settings",
	"POST /api/v1/system/intervals/broadcast", "POST /api/v1/system/restart",
	"GET /api/v1/system/update/check", "POST /api/v1/system/update/master", "POST /api/v1/system/update/agents",
	"POST /api/v1/system/db/test",
}

func TestPATScopeRouteCoverage(t *testing.T) {
	valid := map[string]bool{"": true, patRouteDenied: true}
	for _, perm := range tokenPermissionCatalog {
		valid[perm] = true
	}
	inMap := make(map[string]bool, len(patRoutePermissions))
	for pattern, perm := range patRoutePermissions {
		inMap[pattern] = true
		if !valid[perm] {
			t.Errorf("route %q mapped to invalid value %q", pattern, perm)
		}
		if got := patRequiredPermission(pattern); got != perm {
			t.Errorf("patRequiredPermission(%q) = %q, map has %q", pattern, got, perm)
		}
	}
	for _, pattern := range patProtectedPatterns {
		perm, mapped := patRoutePermission(pattern)
		if !mapped {
			t.Errorf("protected route %q not registered in patRoutePermissions (scoped PAT would default-deny without explicit intent)", pattern)
			continue
		}
		_ = perm
	}
	for pattern := range patRoutePermissions {
		found := false
		for _, p := range patProtectedPatterns {
			if p == pattern {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("patRoutePermissions entry %q not among protected patterns (stale mapping?)", pattern)
		}
	}
	// 角色矩阵关键锚点：维护窗口查看 = viewer，创建/删除 = operator；AI 历史查询 = viewer。
	for _, c := range []struct {
		pattern string
		role    consoleRole
	}{
		{"GET /api/v1/alerts/silences", roleViewer},
		{"POST /api/v1/alerts/silences", roleOperator},
		{"POST /api/v1/alerts/silences/preview", roleOperator},
		{"DELETE /api/v1/alerts/silences/{id}", roleOperator},
		{"GET /api/v1/ai/history", roleViewer},
		{"GET /api/v1/ai/regressions", roleViewer},
		{"GET /api/v1/ai/endpoints", roleViewer},
		{"GET /api/v1/ai/ip-stats", roleViewer},
	} {
		if got := consoleRequiredRole(c.pattern); got != c.role {
			t.Errorf("consoleRequiredRole(%q) = %q, want %q", c.pattern, got, c.role)
		}
	}
}

// ---------------- 默认拒绝 ----------------

func TestPATScopeDefaultDenyHTTP(t *testing.T) {
	srv, ts, _ := patScopeTestServer(t, nil)
	for _, n := range []NodeRecord{{ID: "node-a", Status: graph.StatusOnline, Meta: NodeMeta{Group: "lab"}}} {
		if err := srv.store.SaveNode(&n); err != nil {
			t.Fatal(err)
		}
	}
	admin := patScopeLogin(t, ts)

	// 空策略 admin 令牌：映射路由缺权限 403，未开放/未映射路由一律 403，豁免路由可用。
	empty := patCreateToken(t, ts, admin, `{"name":"empty","role":"admin","ttl_days":7,"policy":{"permissions":[],"groups":[],"node_ids":["node-a"]}}`)
	patRequireCode(t, patDoStatus(t, ts, "GET", "/api/v1/nodes", empty), http.StatusForbidden)
	patRequireCode(t, patDoStatus(t, ts, "GET", "/api/v1/system/info", empty), http.StatusForbidden)
	patRequireCode(t, patDoStatus(t, ts, "GET", "/api/v1/auth/tokens", empty), http.StatusForbidden)
	patRequireCode(t, patDoStatus(t, ts, "GET", "/api/v1/audit", empty), http.StatusForbidden)
	patRequireCode(t, patDoStatus(t, ts, "GET", "/api/v1/auth/session", empty), http.StatusOK)
	// 指令通道豁免 PAT 权限：admin 空策略可下发普通动作（无代理会话 → 502，绝非 403）。
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command", `{"action":"service_control"}`, empty), http.StatusBadGateway)
	// P0-01：action=bmc_power 收敛到 POST /api/v1/bmc/power 语义——空策略（含
	// admin 角色）受限令牌一律 403，绝不放行进专用 BMC 电源链路。
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command", `{"action":"bmc_power","params":{"target_ip":"192.0.2.10","operation":"off","confirm":true}}`, empty), http.StatusForbidden)

	// nodes.read-only admin 令牌：已映射权限路由按权限放行/拒绝。
	reader := patCreateToken(t, ts, admin, `{"name":"reader","role":"admin","ttl_days":7,"policy":{"permissions":["nodes.read"],"groups":[],"node_ids":[]}}`)
	patRequireCode(t, patDoStatus(t, ts, "GET", "/api/v1/nodes", reader), http.StatusOK)
	patRequireCode(t, patDoStatus(t, ts, "GET", "/api/v1/topology", reader), http.StatusForbidden)
	patRequireCode(t, patDoStatus(t, ts, "GET", "/api/v1/versions/inventory", reader), http.StatusOK)
	patRequireCode(t, patDoStatus(t, ts, "GET", "/api/v1/ai/history", reader), http.StatusForbidden)
	// bmc_power 对受限令牌一律 403（权限目录外动作）。
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command", `{"action":"bmc_power","params":{"target_ip":"192.0.2.10","operation":"off","confirm":true}}`, reader), http.StatusForbidden)
}

func patDoStatus(t *testing.T, ts *httptest.Server, method, path, bearer string) int {
	t.Helper()
	resp, _ := patDoJSONBody(t, ts, method, path, "", nil, bearer)
	return resp.StatusCode
}

func patDoStatusBody(t *testing.T, ts *httptest.Server, method, path, body, bearer string) int {
	t.Helper()
	resp, _ := patDoJSONBody(t, ts, method, path, body, nil, bearer)
	return resp.StatusCode
}

// ---------------- 告警作用域 ----------------

func TestPATScopeAlertsScopedHTTP(t *testing.T) {
	srv, ts, _ := patScopeTestServer(t, nil)
	for _, n := range []NodeRecord{
		{ID: "node-a", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "a"}, Meta: NodeMeta{Group: "lab"}},
		{ID: "node-b", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "b"}, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := srv.store.SaveNode(&n); err != nil {
			t.Fatal(err)
		}
	}
	as := srv.alertStore.Load()
	rules := as.ListRules()
	if len(rules) == 0 {
		t.Fatal("no default alert rules")
	}
	rule := rules[0]
	now := time.Now().Unix()
	evA, _, err := as.TriggerEvent(rule, "node-a", "a", "CPU 高", "detail", now)
	if err != nil {
		t.Fatal(err)
	}
	evB, _, err := as.TriggerEvent(rule, "node-b", "b", "CPU 高", "detail", now)
	if err != nil {
		t.Fatal(err)
	}

	admin := patScopeLogin(t, ts)
	scoped := patCreateToken(t, ts, admin, `{"name":"alerts","role":"operator","ttl_days":7,"policy":{"permissions":["alerts.read","alerts.ack"],"groups":[],"node_ids":["node-a"]}}`)

	// 历史：只回 node-a 事件，firing_count 基于过滤结果。
	resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/alerts/history", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var hist struct {
		Events      []AlertEvent `json:"events"`
		FiringCount int          `json:"firing_count"`
	}
	if err := json.Unmarshal([]byte(raw), &hist); err != nil {
		t.Fatal(err)
	}
	if len(hist.Events) != 1 || hist.Events[0].NodeID != "node-a" || hist.Events[0].ID != evA.ID {
		t.Fatalf("scoped alert history: %+v", hist.Events)
	}
	if hist.FiringCount != 1 {
		t.Fatalf("scoped firing_count: %d", hist.FiringCount)
	}

	// ack：越权节点事件 403（无 ack 副作用），作用域内事件 200。
	resp, raw = patDoJSONBody(t, ts, "POST", "/api/v1/alerts/history/"+evB.ID+"/ack", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusForbidden)
	resp, raw = patDoJSONBody(t, ts, "POST", "/api/v1/alerts/history/"+evA.ID+"/ack", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
}

// TestPATScopeAlertSilencesScoped 验证 P1-01 维护窗口作用域：
//   - 全集群窗口（双维度空）对受限令牌不可见；
//   - 仅节点令牌（groups 空）不再因 allowsGroup「空分组=不限」语义对全部分组
//     静默可见：分组窗口仅对 groups 非空的令牌可见；
//   - 混合作用域窗口剔除作用域外目标（节点/分组）后输出。
func TestPATScopeAlertSilencesScoped(t *testing.T) {
	srv, ts, _ := patScopeTestServer(t, nil)
	for _, n := range []NodeRecord{
		{ID: "node-a", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "a"}, Meta: NodeMeta{Group: "lab"}},
		{ID: "node-b", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "b"}, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := srv.store.SaveNode(&n); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().Unix()
	addSilence := func(w AlertSilenceWindow) {
		w.StartsAtUnix = now - 60
		w.EndsAtUnix = now + 3600
		if _, err := srv.alertSilences.Load().AddSilence(w); err != nil {
			t.Fatal(err)
		}
	}
	addSilence(AlertSilenceWindow{Name: "cluster-wide", Reason: "r", RuleTypes: []string{"cpu_high"}})
	addSilence(AlertSilenceWindow{Name: "mixed-nodes", Reason: "r", NodeIDs: []string{"node-a", "node-b"}, RuleTypes: []string{"cpu_high"}})
	addSilence(AlertSilenceWindow{Name: "lab-group", Reason: "r", Groups: []string{"lab"}, RuleTypes: []string{"cpu_high"}})
	addSilence(AlertSilenceWindow{Name: "prod-group", Reason: "r", Groups: []string{"prod"}, RuleTypes: []string{"cpu_high"}})

	admin := patScopeLogin(t, ts)
	listSilences := func(bearer string) map[string]AlertSilenceView {
		t.Helper()
		resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/alerts/silences", "", nil, bearer)
		patRequireStatus(t, resp, raw, http.StatusOK)
		var out struct {
			Silences []AlertSilenceView `json:"silences"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		byName := make(map[string]AlertSilenceView, len(out.Silences))
		for _, v := range out.Silences {
			byName[v.Name] = v
		}
		return byName
	}

	// 仅节点令牌（groups 空，node_ids=[node-a]）：只见 mixed-nodes（NodeIDs 已
	// 剔除 node-b）；全集群/lab/prod 分组窗口全部不可见。
	nodeOnly := patCreateToken(t, ts, admin, `{"name":"node-only","role":"viewer","ttl_days":7,"policy":{"permissions":["alerts.read"],"groups":[],"node_ids":["node-a"]}}`)
	got := listSilences(nodeOnly)
	if len(got) != 1 {
		t.Fatalf("node-only token should see exactly mixed-nodes, got %+v", got)
	}
	mixed := got["mixed-nodes"]
	if len(mixed.NodeIDs) != 1 || mixed.NodeIDs[0] != "node-a" {
		t.Fatalf("mixed window not trimmed to in-scope nodes: %+v", mixed.NodeIDs)
	}

	// 分组令牌（groups=[lab]，node_ids 空）：mixed-nodes 可见且 NodeIDs 仅保留
	// 分组命中的 node-a（node-b 属 prod 剔除）；lab-group 可见；prod-group 与
	// 全集群窗口不可见。
	groupTok := patCreateToken(t, ts, admin, `{"name":"grp","role":"viewer","ttl_days":7,"policy":{"permissions":["alerts.read"],"groups":["lab"],"node_ids":[]}}`)
	got = listSilences(groupTok)
	if len(got) != 2 {
		t.Fatalf("group token should see mixed-nodes + lab-group, got %+v", got)
	}
	mixed = got["mixed-nodes"]
	if len(mixed.NodeIDs) != 1 || mixed.NodeIDs[0] != "node-a" {
		t.Fatalf("mixed window not trimmed for group token: %+v", mixed.NodeIDs)
	}
	if len(got["lab-group"].Groups) != 1 || got["lab-group"].Groups[0] != "lab" {
		t.Fatalf("lab window unexpected: %+v", got["lab-group"])
	}

	// P1-02：混合窗口（节点 + 分组双维度）——仅节点令牌（groups 空）可见该窗口
	// （NodeIDs 有命中），但分组维度必须整体剔除（不得借 allowsGroup 的
	// 「空分组=不限」语义看到无关分组名）；分组令牌则反向：节点维度剔除。
	addSilence(AlertSilenceWindow{Name: "mixed-both", Reason: "r", NodeIDs: []string{"node-a", "node-b"}, Groups: []string{"lab", "prod"}, RuleTypes: []string{"cpu_high"}})
	got = listSilences(nodeOnly)
	if len(got) != 2 {
		t.Fatalf("node-only token should see mixed-nodes + mixed-both, got %+v", got)
	}
	both := got["mixed-both"]
	if len(both.NodeIDs) != 1 || both.NodeIDs[0] != "node-a" {
		t.Fatalf("mixed-both nodes not trimmed to node-a: %+v", both.NodeIDs)
	}
	if len(both.Groups) != 0 {
		t.Fatalf("node-only token must not see any group names in mixed window, got %+v", both.Groups)
	}
	got = listSilences(groupTok)
	if len(got) != 3 {
		t.Fatalf("group token should see mixed-nodes + mixed-both + lab-group, got %+v", got)
	}
	both = got["mixed-both"]
	if len(both.NodeIDs) != 1 || both.NodeIDs[0] != "node-a" {
		t.Fatalf("mixed-both nodes not trimmed for group token: %+v", both.NodeIDs)
	}
	if len(both.Groups) != 1 || both.Groups[0] != "lab" {
		t.Fatalf("mixed-both groups not trimmed to lab: %+v", both.Groups)
	}
}

// ---------------- AI 作用域 ----------------

func TestPATScopeAIScopedHTTP(t *testing.T) {
	srv, ts, _ := patScopeTestServer(t, nil)
	for _, n := range []NodeRecord{
		{ID: "node-a", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "a"}, Meta: NodeMeta{Group: "lab"}},
		{ID: "node-b", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "b"}, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := srv.store.SaveNode(&n); err != nil {
			t.Fatal(err)
		}
	}
	// 注入两个节点的历史序列（分钟桶，落在默认 1h 窗口内）。
	now := time.Now().Unix()
	minute := now - (now % 60)
	srv.aiMonitor.history.mu.Lock()
	for node, gen := range map[string]float64{"node-a": 100, "node-b": 900} {
		srv.aiMonitor.history.data[node+"|svc1"] = &aiHistorySeries{
			NodeID: node, Key: node + "|svc1", RecordID: "svc1", Name: "vllm-" + node,
			UpdatedAt: now,
			Minute: []aiHistBucket{{
				T: minute, N: 4, Valid: 4, SumGen: gen * 4, SumTTFT: 40, SumTPOT: 8,
				SumE2E: 100, SumQTime: 2, SumPrefill: 10, SumKV: 20, SumPrefix: 30, SumPre: 1,
				RunSum: 2, WaitSum: 1, MaxTTFT: 50,
			}},
		}
	}
	srv.aiMonitor.history.mu.Unlock()

	admin := patScopeLogin(t, ts)
	scoped := patCreateToken(t, ts, admin, `{"name":"ai","role":"viewer","ttl_days":7,"policy":{"permissions":["ai.read"],"groups":[],"node_ids":["node-a"]}}`)

	// 无 node_id：仅聚合作用域内节点（node-a 的 gen=100，node-b 不可见）。
	resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/ai/history", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var hist aiHistoryAPIResponse
	if err := json.Unmarshal([]byte(raw), &hist); err != nil {
		t.Fatal(err)
	}
	if len(hist.Points) == 0 {
		t.Fatalf("scoped ai history empty: %s", raw)
	}
	for _, p := range hist.Points {
		if p.SampleCount > 0 && p.GenToksPerSec > 200 {
			t.Fatalf("node-b data leaked into scoped history: %+v", p)
		}
	}
	// 指定越权节点 403。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/history?node_id=node-b", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusForbidden)
	// 指定作用域内节点 200 且仅含该节点数据。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/history?node_id=node-a", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	// P1-02/P2-01（R5-E P2 统一口径）：step=1 在 30d 范围被抬到 ceil(30d/2015)
	//（queryAIHistory 输出 floor(range/step)+1 个点，点数有界 ≤2016）——响应
	// step_sec 必须为该值。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/history?range=30d&step=1", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var bounded aiHistoryAPIResponse
	if err := json.Unmarshal([]byte(raw), &bounded); err != nil {
		t.Fatal(err)
	}
	wantStep := int64((30*24*3600 + aiHistoryMaxPoints - 2) / (aiHistoryMaxPoints - 1))
	if bounded.StepSec != wantStep {
		t.Fatalf("scoped history step not bounded: got %d, want %d", bounded.StepSec, wantStep)
	}
	if len(bounded.Points) > aiHistoryMaxPoints {
		t.Fatalf("scoped history points unbounded: %d > %d", len(bounded.Points), aiHistoryMaxPoints)
	}

	// 回归：越权节点 403；无 node_id 时 findings 全部落在作用域内。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/regressions?node_id=node-b", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusForbidden)
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/regressions", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var reg aiRegressionsAPIResponse
	if err := json.Unmarshal([]byte(raw), &reg); err != nil {
		t.Fatal(err)
	}
	for _, f := range reg.Findings {
		if f.NodeID != "" && f.NodeID != "node-a" {
			t.Fatalf("out-of-scope regression finding leaked: %+v", f)
		}
	}
}

// TestPATScopeAIRegressionTruncationBeforeFilter 验证 P1-02（R8-B）：受限令牌的
// 回归检测必须在目标选择阶段（排序/64 截断/sufficientCount 之前）做作用域过滤。
// 构造 70 个作用域外健康序列（确定性排序后 key 全部排在授权序列之前）+ 1 个
// 授权的低覆盖序列：
//   - 修复前：70 个作用域外序列占满 64 上限，授权序列被截断丢弃 → findings 为空
//     且 sufficientCount>0 → InsufficientData=false（假健康）；
//   - 修复后：授权序列在截断前进入目标集 → telemetry info finding + 低覆盖
//     warn，InsufficientData=true。
func TestPATScopeAIRegressionTruncationBeforeFilter(t *testing.T) {
	srv, ts, _ := patScopeTestServer(t, nil)
	if err := srv.store.SaveNode(&NodeRecord{ID: "node-a", Status: graph.StatusOnline, Meta: NodeMeta{Group: "lab"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	minute := now - (now % 60)
	// 健康序列：N=10 全有效、覆盖率 100%（sufficient）；基线窗口（前一小时）
	// 也须有覆盖（回归检测要求当前+基线双窗口充分）。
	healthyBucket := func(t0 int64) aiHistBucket {
		return aiHistBucket{
			T: t0, N: 10, Valid: 10, SumGen: 1000, SumTTFT: 40, SumTPOT: 8,
			SumE2E: 100, SumQTime: 2, SumPrefill: 10, SumKV: 20, SumPrefix: 30, SumPre: 0,
			RunSum: 2, WaitSum: 1, MaxTTFT: 50,
		}
	}
	// 低覆盖序列：N=10 仅 2 有效（覆盖率 20% < 30% → insufficient）。
	curMinute := minute - 120
	lowBucket := aiHistBucket{
		T: curMinute, N: 10, Valid: 2, SumGen: 200, SumTTFT: 20, SumTPOT: 4,
		SumE2E: 50, SumQTime: 1, SumPrefill: 5, SumKV: 10, SumPrefix: 15, SumPre: 0,
		RunSum: 1, WaitSum: 0, MaxTTFT: 25,
	}
	baseMinute := minute - 4200
	srv.aiMonitor.history.mu.Lock()
	for i := 0; i < 70; i++ {
		node := fmt.Sprintf("node-o-%02d", i)
		key := node + "|svc"
		srv.aiMonitor.history.data[key] = &aiHistorySeries{
			NodeID: node, Key: key, RecordID: "svc", Name: "healthy-" + node,
			UpdatedAt: now,
			Minute:    []aiHistBucket{healthyBucket(baseMinute), healthyBucket(curMinute)},
		}
	}
	srv.aiMonitor.history.data["node-a|svc-auth"] = &aiHistorySeries{
		NodeID: "node-a", Key: "node-a|svc-auth", RecordID: "svc-auth", Name: "low-cov",
		UpdatedAt: now,
		Minute:    []aiHistBucket{lowBucket},
	}
	srv.aiMonitor.history.mu.Unlock()

	admin := patScopeLogin(t, ts)
	scoped := patCreateToken(t, ts, admin, `{"name":"reg-trunc","role":"viewer","ttl_days":7,"policy":{"permissions":["ai.read"],"groups":[],"node_ids":["node-a"]}}`)

	// 受限令牌：授权序列必须存活过 64 截断且如实报覆盖不足（绝非假健康）。
	resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/ai/regressions", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var reg aiRegressionsAPIResponse
	if err := json.Unmarshal([]byte(raw), &reg); err != nil {
		t.Fatal(err)
	}
	if !reg.InsufficientData {
		t.Fatalf("scoped regression with only low-coverage authorized series must report insufficient_data, got %+v", reg)
	}
	if len(reg.Findings) == 0 {
		t.Fatalf("authorized low-coverage series was truncated away before coverage calc: %+v", reg)
	}
	found := false
	for _, f := range reg.Findings {
		if f.NodeID != "node-a" {
			t.Fatalf("out-of-scope regression finding leaked: %+v", f)
		}
		if f.ServiceID == "svc-auth" && f.Metric == "telemetry" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected telemetry finding for authorized svc-auth, got %+v", reg.Findings)
	}

	// 对照：无限制 Cookie 会话全量序列在 64 截断内，健康序列计入 sufficientCount。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/regressions", "", admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var full aiRegressionsAPIResponse
	if err := json.Unmarshal([]byte(raw), &full); err != nil {
		t.Fatal(err)
	}
	if full.InsufficientData {
		t.Fatalf("unrestricted regressions with healthy series should not be insufficient: %+v", full)
	}
}

// ---------------- bmc_power 旁路收敛 ----------------

type patBMCFakeExecutor struct {
	mu    sync.Mutex
	calls []protocol.CommandRequest
	nodes []string
}

func (f *patBMCFakeExecutor) ExecuteCommand(_ context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodes = append(f.nodes, nodeID)
	f.calls = append(f.calls, req)
	if req.Action == "bmc_power" {
		return &protocol.CommandResponse{OK: true, Data: map[string]any{"bmc_power": map[string]any{"reset_type": "ForceOff", "operation": "off"}}}, nil
	}
	if req.Action == "bmc_power_state" {
		return &protocol.CommandResponse{OK: true, Data: map[string]any{"bmc_power_state": map[string]any{
			"target_ip": "192.0.2.10", "power_state": "Off", "observed_at_unix": time.Now().Unix(), "verified": true,
		}}}, nil
	}
	return &protocol.CommandResponse{OK: true}, nil
}

func (f *patBMCFakeExecutor) HasSession(string) bool { return true }
func (f *patBMCFakeExecutor) ActiveCount() int       { return 1 }

func (f *patBMCFakeExecutor) powerCalls() []protocol.CommandRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []protocol.CommandRequest
	for _, c := range f.calls {
		if c.Action == "bmc_power" {
			out = append(out, c)
		}
	}
	return out
}

func TestPATScopeBMCPowerGate(t *testing.T) {
	fake := &patBMCFakeExecutor{}
	srv, ts, _ := patScopeTestServer(t, fake)
	if err := srv.store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "n1"}}); err != nil {
		t.Fatal(err)
	}
	admin := patScopeLogin(t, ts)

	// 通用指令通道（无限制 Cookie 会话）off 未带 confirm：被专用端点门禁拦截（400），且未下发。
	resp, raw := patDoJSONBody(t, ts, "POST", "/api/v1/nodes/n1/command",
		`{"action":"bmc_power","params":{"target_ip":"192.0.2.10","operation":"off"}}`, admin)
	patRequireStatus(t, resp, raw, http.StatusBadRequest)
	if len(fake.powerCalls()) != 0 {
		t.Fatalf("off without confirm must not dispatch: %+v", fake.powerCalls())
	}

	// 带 confirm：收敛到专用端点链路（bmcVerifier 跟踪 + 嵌套参数下发）。
	resp, raw = patDoJSONBody(t, ts, "POST", "/api/v1/nodes/n1/command",
		`{"action":"bmc_power","params":{"target_ip":"192.0.2.10","operation":"off","confirm":true}}`, admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	calls := fake.powerCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 bmc_power dispatch, got %d", len(calls))
	}
	nested, ok := calls[0].Params["bmc_power_request"].(map[string]any)
	if !ok || nested["target_ip"] != "192.0.2.10" || nested["operation"] != "off" || nested["confirm"] != true {
		t.Fatalf("generic bmc_power must forward nested bmc_power_request: %+v", calls[0].Params)
	}

	// P0-01：受限令牌（policy != nil，即使 admin 角色）经通用指令通道下发
	// bmc_power 一律 403，绝不进入专用 BMC 电源链路（无下发副作用）。
	scoped := patCreateToken(t, ts, admin, `{"name":"scoped-bmc","role":"admin","ttl_days":7,"policy":{"permissions":["nodes.read"],"groups":[],"node_ids":["n1"]}}`)
	before := len(fake.powerCalls())
	resp, raw = patDoJSONBody(t, ts, "POST", "/api/v1/nodes/n1/command",
		`{"action":"bmc_power","params":{"target_ip":"192.0.2.10","operation":"reset","confirm":true}}`, nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusForbidden)
	if len(fake.powerCalls()) != before {
		t.Fatalf("scoped PAT bmc_power must not dispatch: %+v", fake.powerCalls())
	}
	// 对照：同令牌普通动作不受影响（fake 执行器有会话 → 200，绝非 403）。
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", `{"action":"service_control"}`, scoped), http.StatusOK)
}

// ---------------- BMC 清单作用域 ----------------

// TestPATScopeBMCListScoped 验证 P1-01 BMC 清单的受限令牌收窄：
//   - 仅保留 ManagedNodeID 落在作用域内的条目（无归属的手工探测条目剔除）；
//   - SeenBy 剔除作用域外节点的主机名（ARP 观测跨节点不泄露）；
//   - 全局默认凭据元数据（default_auth）对受限令牌整体省略。
func TestPATScopeBMCListScoped(t *testing.T) {
	srv, ts, _ := patScopeTestServer(t, nil)
	if err := srv.store.SaveNode(&NodeRecord{
		ID: "node-a", Status: graph.StatusOnline,
		Host: protocol.HostSummary{Hostname: "gpu-a", BMC: protocol.BMCInfo{IP: "192.0.2.10", MAC: "aa:bb:cc:dd:ee:01"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.SaveNode(&NodeRecord{
		ID: "node-b", Status: graph.StatusOnline,
		Host: protocol.HostSummary{Hostname: "gpu-b"},
	}); err != nil {
		t.Fatal(err)
	}
	// 两节点 ARP 都发现同一 BMC → SeenBy 含两个主机名。
	arpReport := func(nodeID string) protocol.NodeTopologyReport {
		return protocol.NodeTopologyReport{
			NodeID: nodeID,
			Graph: graph.TopologyGraph{Nodes: []graph.Node{{
				ID:   nodeID,
				Name: nodeID,
				Metadata: map[string]any{"arp_neighbors": []any{
					map[string]any{"role": "BMC", "ip": "192.0.2.10", "mac": "aa:bb:cc:dd:ee:01", "vendor": "acme"},
				}},
			}}},
		}
	}
	if err := srv.store.SaveTopologyReport("node-a", arpReport("node-a")); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.SaveTopologyReport("node-b", arpReport("node-b")); err != nil {
		t.Fatal(err)
	}
	// 手工探测的无归属 BMC + 全局默认凭据。
	srv.applianceMu.Lock()
	srv.applianceCache["192.0.2.99"] = map[string]any{"redfish": map[string]any{"target_ip": "192.0.2.99"}}
	srv.bmcAuth.DefaultAuth = BmcCredential{Username: "root", Password: "calvin"}
	srv.applianceMu.Unlock()

	admin := patScopeLogin(t, ts)
	scoped := patCreateToken(t, ts, admin, `{"name":"bmc","role":"viewer","ttl_days":7,"policy":{"permissions":["nodes.read"],"groups":[],"node_ids":["node-a"]}}`)

	type bmcListResponse struct {
		BMCs        []BmcDeviceRecord `json:"bmcs"`
		DefaultAuth map[string]any    `json:"default_auth"`
	}
	// 受限令牌：仅 node-a 归属条目保留，SeenBy 只剩 gpu-a，default_auth 省略。
	resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/bmc", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var scopedOut bmcListResponse
	if err := json.Unmarshal([]byte(raw), &scopedOut); err != nil {
		t.Fatal(err)
	}
	if len(scopedOut.BMCs) != 1 || scopedOut.BMCs[0].IP != "192.0.2.10" || scopedOut.BMCs[0].ManagedNodeID != "node-a" {
		t.Fatalf("scoped BMC list unexpected: %+v", scopedOut.BMCs)
	}
	if len(scopedOut.BMCs[0].SeenBy) != 1 || scopedOut.BMCs[0].SeenBy[0] != "gpu-a" {
		t.Fatalf("SeenBy not trimmed to in-scope hosts: %+v", scopedOut.BMCs[0].SeenBy)
	}
	if scopedOut.DefaultAuth != nil {
		t.Fatalf("scoped BMC list must omit default_auth, got %+v", scopedOut.DefaultAuth)
	}

	// 无限制：两条目都在（含无归属手工条目），SeenBy 全量，default_auth 在。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/bmc", "", admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var fullOut bmcListResponse
	if err := json.Unmarshal([]byte(raw), &fullOut); err != nil {
		t.Fatal(err)
	}
	if len(fullOut.BMCs) != 2 {
		t.Fatalf("unrestricted BMC list expected 2 entries, got %+v", fullOut.BMCs)
	}
	for _, b := range fullOut.BMCs {
		if b.IP == "192.0.2.10" && (len(b.SeenBy) != 2 || b.SeenBy[0] != "gpu-a" || b.SeenBy[1] != "gpu-b") {
			t.Fatalf("unrestricted SeenBy unexpected: %+v", b.SeenBy)
		}
	}
	if fullOut.DefaultAuth == nil || fullOut.DefaultAuth["username"] != "root" {
		t.Fatalf("unrestricted default_auth unexpected: %+v", fullOut.DefaultAuth)
	}
}

// ---------------- WebSocket 事件流作用域 ----------------

// TestPATScopeWSEventsScoped 验证 GET /api/v1/ws/events 的受限令牌过滤：
// 订阅者只收到 node_id 落在作用域内的事件；作用域外节点事件与无 node_id 的
// 集群级事件一律丢弃；无限制 Cookie 会话全量透传。
func TestPATScopeWSEventsScoped(t *testing.T) {
	srv, ts, _ := patScopeTestServer(t, nil)
	for _, n := range []NodeRecord{
		{ID: "node-a", Status: graph.StatusOnline, Meta: NodeMeta{Group: "lab"}},
		{ID: "node-b", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := srv.store.SaveNode(&n); err != nil {
			t.Fatal(err)
		}
	}
	admin := patScopeLogin(t, ts)
	scoped := patCreateToken(t, ts, admin, `{"name":"ws","role":"viewer","ttl_days":7,"policy":{"permissions":["nodes.read"],"groups":[],"node_ids":["node-a"]}}`)

	dial := func(bearer string) *websocket.Conn {
		t.Helper()
		wsURL, _ := url.Parse(ts.URL)
		wsURL.Scheme = "ws"
		wsURL.Path = "/api/v1/ws/events"
		hdr := http.Header{}
		if bearer != "" {
			hdr.Set("Authorization", "Bearer "+bearer)
		}
		conn, _, err := websocket.DefaultDialer.Dial(wsURL.String(), hdr)
		if err != nil {
			t.Fatalf("dial events ws: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	dialCookie := func(cookie *http.Cookie) *websocket.Conn {
		t.Helper()
		wsURL, _ := url.Parse(ts.URL)
		wsURL.Scheme = "ws"
		wsURL.Path = "/api/v1/ws/events"
		hdr := http.Header{}
		if cookie != nil {
			hdr.Set("Cookie", cookie.Name+"="+cookie.Value)
		}
		conn, _, err := websocket.DefaultDialer.Dial(wsURL.String(), hdr)
		if err != nil {
			t.Fatalf("dial events ws (cookie): %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}

	// patWSReader 以单 goroutine 持续读取 WS 帧（避免读进行中反复
	// SetReadDeadline 触发 gorilla/websocket 内部竞态 panic），通过 channel
	// 交给断言方。
	type wsFrame struct {
		evt Event
		err error
	}
	patWSRead := func(conn *websocket.Conn) <-chan wsFrame {
		out := make(chan wsFrame, 64)
		go func() {
			defer close(out)
			for {
				_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
				_, msg, err := conn.ReadMessage()
				if err != nil {
					out <- wsFrame{err: err}
					return
				}
				var evt Event
				if err := json.Unmarshal(msg, &evt); err != nil {
					out <- wsFrame{err: fmt.Errorf("decode ws frame: %w", err)}
					return
				}
				out <- wsFrame{evt: evt}
			}
		}()
		return out
	}

	waitSubscribers := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			srv.events.mu.RLock()
			n := len(srv.events.clients)
			srv.events.mu.RUnlock()
			if n >= want {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d ws event subscriber(s)", want)
	}

	// 受限令牌订阅：node-a 事件放行，node-b 事件与集群级事件丢弃。
	// P1-01：appliance 事件按目标 BMC 归属节点（payload.owner_node_id）判定——
	// owner=node-a 放行（即使代理节点是 scope 外的 node-proxy-x），owner=node-b
	// 与无归属（owner 缺省）一律丢弃。
	conn := dial(scoped)
	waitSubscribers(1)
	frames := patWSRead(conn)
	srv.events.Publish("node_updated", "node-b", map[string]any{"x": 1})
	srv.events.Publish("cluster_reset", "", nil)
	srv.events.Publish("node_updated", "node-a", map[string]any{"x": 2})
	srv.events.Publish("appliance_updated", "node-proxy-x", map[string]any{
		"target_ip": "192.0.2.10", "owner_node_id": "node-a", "data": map[string]any{},
	})
	srv.events.Publish("appliance_updated", "node-proxy-x", map[string]any{
		"target_ip": "192.0.2.99", "owner_node_id": "node-b", "data": map[string]any{},
	})
	srv.events.Publish("appliance_updated", "node-proxy-x", map[string]any{
		"target_ip": "192.0.2.77", "data": map[string]any{},
	})
	// P1-02：作用域外代理节点的 appliance 事件——owner=node-a 放行，但顶层
	// node_id（node-proxy-x）必须在净化后置空，代理节点身份不得泄露。
	srv.events.Publish("appliance_updated", "node-proxy-x", map[string]any{
		"target_ip": "192.0.2.55", "owner_node_id": "node-a", "data": map[string]any{"serial": "SN-55"},
	})
	gotA, gotAppliance, gotProxyNodeID, gotProxyAppliance := false, false, false, false
	deadline := time.After(5 * time.Second)
loop:
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				break loop
			}
			if f.err != nil {
				t.Fatalf("scoped PAT ws read: %v", f.err)
			}
			switch f.evt.Type {
			case "node_updated":
				if f.evt.NodeID != "node-a" {
					t.Fatalf("out-of-scope event leaked to scoped PAT: %+v", f.evt)
				}
				gotA = true
			case "appliance_updated":
				payload, _ := f.evt.Payload.(map[string]any)
				owner, _ := payload["owner_node_id"].(string)
				if owner != "node-a" {
					t.Fatalf("out-of-scope appliance event leaked to scoped PAT: %+v", f.evt)
				}
				serial, _ := payload["data"].(map[string]any)["serial"].(string)
				if serial == "SN-55" {
					// 净化断言：越权代理节点 ID 置空，授权侧遥测保留。
					if f.evt.NodeID != "" {
						t.Fatalf("out-of-scope proxy node_id leaked to scoped PAT: %+v", f.evt)
					}
					gotProxyNodeID = true
					gotProxyAppliance = true
				} else {
					target, _ := payload["target_ip"].(string)
					if target == "192.0.2.10" {
						gotAppliance = true
					}
				}
			default:
				t.Fatalf("out-of-scope event leaked to scoped PAT: %+v", f.evt)
			}
		case <-deadline:
			break loop
		}
		if gotA && gotAppliance && gotProxyAppliance {
			break loop
		}
	}
	if !gotA {
		t.Fatal("scoped PAT did not receive in-scope node-a event")
	}
	if !gotAppliance {
		t.Fatal("scoped PAT did not receive appliance event owned by node-a")
	}
	if !gotProxyAppliance {
		t.Fatal("scoped PAT did not receive sanitized out-of-scope-proxy appliance event")
	}
	if !gotProxyNodeID {
		t.Fatal("scoped PAT did not receive sanitized proxy node_id frame")
	}

	// 无限制 Cookie 会话：全量透传（含集群级事件）。携带 admin 会话 Cookie。
	cookieConn := dialCookie(admin)
	waitSubscribers(2)
	cookieFrames := patWSRead(cookieConn)
	srv.events.Publish("node_updated", "node-b", map[string]any{"x": 3})
	srv.events.Publish("cluster_reset", "", nil)
	gotB, gotCluster := false, false
	deadline = time.After(5 * time.Second)
cookieLoop:
	for {
		select {
		case f, ok := <-cookieFrames:
			if !ok {
				break cookieLoop
			}
			if f.err != nil {
				t.Fatalf("unrestricted ws read: %v", f.err)
			}
			if f.evt.NodeID == "node-b" {
				gotB = true
			}
			if f.evt.NodeID == "" && f.evt.Type == "cluster_reset" {
				gotCluster = true
			}
		case <-deadline:
			break cookieLoop
		}
		if gotB && gotCluster {
			break cookieLoop
		}
	}
	if !gotB || !gotCluster {
		t.Fatalf("unrestricted session should see all events, gotB=%v gotCluster=%v", gotB, gotCluster)
	}
}

// ---------------- 角色矩阵（维护窗口 / AI 历史） ----------------

func TestPATScopeRoleMatrix(t *testing.T) {
	srv, ts, _ := patScopeTestServer(t, nil)
	if err := srv.store.SaveNode(&NodeRecord{ID: "node-a", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	admin := patScopeLogin(t, ts)
	for _, account := range []string{"viewer", "operator"} {
		resp, raw := patDoJSONBody(t, ts, "POST", "/api/v1/auth/users",
			`{"username":"`+account+`","role":"`+account+`","password":"test-role-password"}`, admin)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("create %s: %d %s", account, resp.StatusCode, raw)
		}
	}
	login := func(name string) *http.Cookie {
		t.Helper()
		resp, raw := patDoJSON(t, ts, "POST", "/api/v1/auth/login", `{"username":"`+name+`","password":"test-role-password"}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login %s: %d %s", name, resp.StatusCode, raw)
		}
		return resp.Cookies()[0]
	}
	viewer, operator := login("viewer"), login("operator")

	// 维护窗口：查看 = viewer，创建 = operator。
	patRequireCode(t, patCookieStatus(t, ts, "GET", "/api/v1/alerts/silences", viewer), http.StatusOK)
	patRequireCode(t, patCookieStatus(t, ts, "POST", "/api/v1/alerts/silences", viewer), http.StatusForbidden)
	now := time.Now().Unix()
	silenceBody := `{"name":"mw","reason":"维护","node_ids":["node-a"],"starts_at_unix":` + strconv.FormatInt(now, 10) + `,"ends_at_unix":` + strconv.FormatInt(now+3600, 10) + `}`
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/alerts/silences", silenceBody, operator), http.StatusOK)
	// AI 历史查询 = viewer。
	patRequireCode(t, patCookieStatus(t, ts, "GET", "/api/v1/ai/history", viewer), http.StatusOK)
	patRequireCode(t, patCookieStatus(t, ts, "GET", "/api/v1/ai/regressions", viewer), http.StatusOK)
}

func patCookieStatus(t *testing.T, ts *httptest.Server, method, path string, cookie *http.Cookie) int {
	t.Helper()
	resp, _ := patDoJSONBody(t, ts, method, path, "", cookie)
	return resp.StatusCode
}

func patCookieStatusBody(t *testing.T, ts *httptest.Server, method, path, body string, cookie *http.Cookie) int {
	t.Helper()
	resp, _ := patDoJSONBody(t, ts, method, path, body, cookie)
	return resp.StatusCode
}

// ---------------- R4-A P0-01 · 指令体严格解析 ----------------

// TestPATScopeCommandStrictParseHTTP 验证 P0-01：通用指令通道两级解析均为
// "单个 JSON 对象 + EOF"——尾部数据/畸形 JSON 一律 400，受限令牌 bmc_power
// 一律 403；中间件（withConsoleAuth）与 handler（handleNodeCommand，经无
// ConsoleAuth 的裸 mux 直接验证）看到完全相同的命令体，杜绝
// "中间件宽松解析失败=放行、handler 解码首个对象成功" 的旁路。
func TestPATScopeCommandStrictParseHTTP(t *testing.T) {
	fake := &patBMCFakeExecutor{}
	srv, ts, _ := patScopeTestServer(t, fake)
	if err := srv.store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	admin := patScopeLogin(t, ts)
	scoped := patCreateToken(t, ts, admin, `{"name":"strict","role":"admin","ttl_days":7,"policy":{"permissions":[],"groups":[],"node_ids":["n1"]}}`)

	trailingBMC := `{"action":"bmc_power","params":{"target_ip":"192.0.2.10","operation":"off","confirm":true}}{"extra":1}`
	// Cookie 会话：尾部数据 bmc_power → 中间件严格解析 400，绝不下发。
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", trailingBMC, admin), http.StatusBadRequest)
	if len(fake.powerCalls()) != 0 {
		t.Fatalf("trailing-data bmc_power must not dispatch: %+v", fake.powerCalls())
	}
	// 畸形 JSON → 400。
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", `{"action":"service_control"`, admin), http.StatusBadRequest)
	// 尾部数据普通动作同样严格 400（严格解析对所有动作生效）。
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", `{"action":"service_control"}{"x":1}`, admin), http.StatusBadRequest)
	// 尾部闭合定界符（Decoder.More() 盲区——对 } / ] 返回 false）：同样严格 400。
	trailingBrace := `{"action":"bmc_power","params":{"target_ip":"192.0.2.10","operation":"off","confirm":true}}}`
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", trailingBrace, admin), http.StatusBadRequest)
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", `{"action":"service_control"]`, admin), http.StatusBadRequest)
	if len(fake.powerCalls()) != 0 {
		t.Fatalf("trailing-brace bmc_power must not dispatch: %+v", fake.powerCalls())
	}
	// 受限令牌：干净 bmc_power → 403（PAT 动作级收敛）；尾部数据/闭合定界符变体 → 400（严格解析先行）。
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command",
		`{"action":"bmc_power","params":{"target_ip":"192.0.2.10","operation":"off","confirm":true}}`, scoped), http.StatusForbidden)
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", trailingBMC, scoped), http.StatusBadRequest)
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", trailingBrace, scoped), http.StatusBadRequest)
	if len(fake.powerCalls()) != 0 {
		t.Fatalf("scoped PAT bmc_power must not dispatch: %+v", fake.powerCalls())
	}
	// 对照：同令牌干净普通动作不受影响（fake 有会话 → 200）。
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", `{"action":"service_control"}`, scoped), http.StatusOK)

	// handler 级严格解析（无 ConsoleAuth 的裸 mux 直达 handleNodeCommand）：
	// 尾部数据 → 400（handler 自身的 EOF 校验，防御纵深）。
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	bare := NewServerWithExecutor(Config{DataDir: dir}, store, hub, fake, log.New(io.Discard, "", 0))
	bareTS := httptest.NewServer(bare.Handler())
	t.Cleanup(bareTS.Close)
	patRequireCode(t, patDoStatusBody(t, bareTS, "POST", "/api/v1/nodes/n1/command", trailingBMC, ""), http.StatusBadRequest)
	patRequireCode(t, patDoStatusBody(t, bareTS, "POST", "/api/v1/nodes/n1/command", trailingBrace, ""), http.StatusBadRequest)
	before := len(fake.powerCalls())
	patRequireCode(t, patDoStatusBody(t, bareTS, "POST", "/api/v1/nodes/n1/command",
		`{"action":"bmc_power","params":{"target_ip":"192.0.2.10","operation":"off","confirm":true}}`, ""), http.StatusOK)
	if len(fake.powerCalls()) != before+1 {
		t.Fatalf("bare handler clean bmc_power must dispatch: %+v", fake.powerCalls())
	}
}

// ---------------- R5-A P2 · 指令体超限显式拒绝 ----------------

// TestPATScopeCommandOversizedBodyRejected 验证 P2：指令通道请求体超过 256KB
// 上限时显式 413（不再静默截断后放行截断体）；恰在限额内的请求正常处理。
func TestPATScopeCommandOversizedBodyRejected(t *testing.T) {
	fake := &patBMCFakeExecutor{}
	srv, ts, _ := patScopeTestServer(t, fake)
	if err := srv.store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	admin := patScopeLogin(t, ts)
	scoped := patCreateToken(t, ts, admin, `{"name":"oversize","role":"admin","ttl_days":7,"policy":{"permissions":[],"groups":[],"node_ids":["n1"]}}`)

	// 超限体：256KB + 1 字节（超长 JSON 字符串值，证明拒绝来自大小检测而非
	// 格式）。Cookie 会话与受限令牌同口径。
	pad := func(n int) string { return strings.Repeat("a", n) }
	oversize := `{"action":"service_control","params":{"command":"` + pad(256*1024+1-45) + `"}}`
	if len(oversize) <= 256*1024 {
		t.Fatalf("test body must exceed 256KB, got %d bytes", len(oversize))
	}
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", oversize, admin), http.StatusRequestEntityTooLarge)
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", oversize, scoped), http.StatusRequestEntityTooLarge)

	// 对照：恰在限额内（256KB）的体不触发 413——超长 JSON 值整体通过大小
	// 检测并正常处理（fake 执行器有会话 → 200，未截断放行）。
	fits := `{"action":"service_control","params":{"command":"` + pad(256*1024-len(`{"action":"service_control","params":{"command":"`)-len(`"}}`)) + `"}}`
	if len(fits) != 256*1024 {
		t.Fatalf("test body must be exactly 256KB, got %d bytes", len(fits))
	}
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/n1/command", fits, admin), http.StatusOK)
}

// ---------------- R4-A P0-03 · ai_service_benchmark 存储端点绑定 ----------------

// TestAIBenchmarkEndpointBindingHTTP 验证 P0-03：manual_id 引用的存储端点必须
// 属于目标节点（节点绑定时），目标地址必须与存储端点一致（为空时以存储 URL
// 绑定覆写），受限令牌还须命中端点归属节点作用域——杜绝调用方携任意 endpoint
// 把存储 API Key 引流到外部地址。
func TestAIBenchmarkEndpointBindingHTTP(t *testing.T) {
	fake := &patBMCFakeExecutor{}
	srv, ts, _ := patScopeTestServer(t, fake)
	for _, n := range []NodeRecord{
		{ID: "node-a", Status: graph.StatusOnline, Meta: NodeMeta{Group: "lab"}},
		{ID: "node-b", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := srv.store.SaveNode(&n); err != nil {
			t.Fatal(err)
		}
	}
	admin := patScopeLogin(t, ts)

	createEP := func(body string) protocol.ManualAIEndpoint {
		t.Helper()
		resp, raw := patDoJSONBody(t, ts, "POST", "/api/v1/ai/endpoints", body, admin)
		patRequireStatus(t, resp, raw, http.StatusOK)
		var out struct {
			Endpoint protocol.ManualAIEndpoint `json:"endpoint"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		if out.Endpoint.ID == "" {
			t.Fatalf("create endpoint: %s", raw)
		}
		return out.Endpoint
	}
	epA := createEP(`{"node_id":"node-a","name":"gpu-a","engine":"vllm","url":"http://127.0.0.1:9000","api_key":"sk-a"}`)
	epB := createEP(`{"node_id":"node-b","name":"gpu-b","engine":"vllm","url":"http://127.0.0.2:9000","api_key":"sk-b"}`)
	// 非节点绑定端点（直接写 store，模拟遗留/全局数据）：受限令牌必须 403。
	epG, err := srv.store.UpsertManualAIEndpoint(protocol.ManualAIEndpoint{
		ID: "ai_ep_global", NodeID: "", Name: "global", Engine: "openai",
		URL: "http://127.0.0.3:9000", APIKey: "sk-g",
	})
	if err != nil {
		t.Fatal(err)
	}

	benchCalls := func() []protocol.CommandRequest {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		var out []protocol.CommandRequest
		for _, c := range fake.calls {
			if c.Action == "ai_service_benchmark" {
				out = append(out, c)
			}
		}
		return out
	}
	lastBench := func() protocol.CommandRequest {
		calls := benchCalls()
		if len(calls) == 0 {
			t.Fatal("no benchmark dispatch recorded")
		}
		return calls[len(calls)-1]
	}
	// benchBody 构造 ai_service_benchmark 指令体（endpoint/model 可选）。
	benchBody := func(endpoint, manualID string) string {
		params := map[string]any{"model": "qwen-test", "manual_id": manualID}
		if endpoint != "" {
			params["endpoint"] = endpoint
		}
		raw, _ := json.Marshal(protocol.CommandRequest{Action: "ai_service_benchmark", Params: params})
		return string(raw)
	}

	// 1. Cookie + 目标地址与存储端点一致：200，存储 API Key 注入，地址不变。
	before := len(benchCalls())
	resp, raw := patDoJSONBody(t, ts, "POST", "/api/v1/nodes/node-a/command",
		benchBody("http://127.0.0.1:9000", epA.ID), admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if len(benchCalls()) != before+1 {
		t.Fatalf("benchmark must dispatch once: %+v", benchCalls())
	}
	got := lastBench()
	if got.Params["api_key"] != "sk-a" || got.Params["endpoint"] != "http://127.0.0.1:9000" {
		t.Fatalf("stored key/endpoint mismatch: %+v", got.Params)
	}

	// 2. 调用方携任意目标地址：400（URL 不一致），不下发——存储凭据无法引流外部。
	before = len(benchCalls())
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command",
		benchBody("http://evil.example/collect", epA.ID), admin), http.StatusBadRequest)
	if len(benchCalls()) != before {
		t.Fatalf("mismatched destination must not dispatch: %+v", benchCalls())
	}

	// 3. 端点绑定其他节点：403，不下发。
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command",
		benchBody("http://127.0.0.2:9000", epB.ID), admin), http.StatusForbidden)
	if len(benchCalls()) != before {
		t.Fatalf("cross-node endpoint must not dispatch: %+v", benchCalls())
	}

	// 4. 未携带 endpoint：以存储 URL 绑定覆写后下发。
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command",
		benchBody("", epA.ID), admin), http.StatusOK)
	got = lastBench()
	if got.Params["endpoint"] != "http://127.0.0.1:9000" || got.Params["api_key"] != "sk-a" {
		t.Fatalf("endpoint not bound to stored URL or key missing: %+v", got.Params)
	}

	// 5. 不存在的端点：404。
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command",
		benchBody("http://127.0.0.1:9000", "ai_ep_missing"), admin), http.StatusNotFound)

	// 6. 受限令牌（admin 角色，node_ids=[node-a]）：作用域内端点可用。
	scoped := patCreateToken(t, ts, admin, `{"name":"bench","role":"admin","ttl_days":7,"policy":{"permissions":["ai.read"],"groups":[],"node_ids":["node-a"]}}`)
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command",
		benchBody("http://127.0.0.1:9000", epA.ID), scoped), http.StatusOK)
	got = lastBench()
	if got.Params["api_key"] != "sk-a" {
		t.Fatalf("scoped PAT stored key mismatch: %+v", got.Params)
	}

	// 7. 受限令牌 + 其他节点端点：403。
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command",
		benchBody("http://127.0.0.2:9000", epB.ID), scoped), http.StatusForbidden)

	// 8. 受限令牌 + 非节点绑定端点：403（无法归属，宁缺勿泄露）。
	patRequireCode(t, patDoStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command",
		benchBody("http://127.0.0.3:9000", epG.ID), scoped), http.StatusForbidden)

	// 9. 对照：Cookie 会话 + 非节点绑定端点（地址一致）：200，Key 注入。
	patRequireCode(t, patCookieStatusBody(t, ts, "POST", "/api/v1/nodes/node-a/command",
		benchBody("http://127.0.0.3:9000", epG.ID), admin), http.StatusOK)
	got = lastBench()
	if got.Params["api_key"] != "sk-g" || got.Params["endpoint"] != "http://127.0.0.3:9000" {
		t.Fatalf("global endpoint binding mismatch: %+v", got.Params)
	}
}
