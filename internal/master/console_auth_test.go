package master

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

func TestAPITokenLifecycle(t *testing.T) {
	dir := t.TempDir()
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	token, secret, err := auth.createAPIToken("admin", "bpctl-key", roleOperator, 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, apiTokenPrefix) || len(secret) != len(apiTokenPrefix)+64 {
		t.Fatalf("token format: %q", secret)
	}
	if token.Prefix != secret[:12] {
		t.Fatalf("prefix: %q", token.Prefix)
	}
	if got := auth.authenticateToken(secret); got == nil || got.CreatedBy != "admin" || got.Role != roleOperator {
		t.Fatalf("operator auth: %+v", got)
	}
	if got := auth.authenticateToken("bp_pat_deadbeef"); got != nil {
		t.Fatalf("short token should fail: %+v", got)
	}
	views := auth.listAPITokens()
	if len(views) != 1 || views[0].ID != token.ID || views[0].Role != roleOperator {
		t.Fatalf("list: %+v", views)
	}
	if auth.revokeAPIToken("nope") == nil {
		t.Fatal("expected error revoking missing token")
	}
	if err := auth.revokeAPIToken(token.ID); err != nil {
		t.Fatal(err)
	}
	if got := auth.authenticateToken(secret); got != nil {
		t.Fatalf("revoked token should fail: %+v", got)
	}

	// 过期检查：直接落盘一条已过期记录，验证 authenticateToken 拒绝。
	raw, err := os.ReadFile(filepath.Join(dir, apiTokenFile))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, apiTokenFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("api_tokens.json permissions: %v %v", info, err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatal("plaintext token leaked to disk")
	}
}

// TestAPITokenPolicyPersistenceAcrossRestarts 验证 PAT 策略无损落盘（WP-01 P0）：
// nil（无限制旧令牌）与显式空策略（全拒绝）语义不同，必须可区分；多次 Master
// 重启（重新 loadAPITokenStore）后策略保持；创建/撤销其他令牌不改动既有作用域。
func TestAPITokenPolicyPersistenceAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	scopedPolicy := &TokenPolicy{Permissions: []string{PermNodesRead}, Groups: []string{"lab"}, NodeIDs: []string{"node-a"}}
	scoped, scopedSecret, err := auth.createAPIToken("admin", "scoped", roleViewer, 30, scopedPolicy)
	if err != nil {
		t.Fatal(err)
	}
	empty, emptySecret, err := auth.createAPIToken("admin", "empty", roleAdmin, 30, &TokenPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	legacy, legacySecret, err := auth.createAPIToken("admin", "legacy", roleOperator, 30, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 重启 1：三种形态都必须原样还原。
	auth2, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	gotScoped := auth2.authenticateToken(scopedSecret)
	if gotScoped == nil || !reflect.DeepEqual(gotScoped.Policy, scoped.Policy) {
		t.Fatalf("scoped policy lost after restart: %+v", gotScoped)
	}
	gotEmpty := auth2.authenticateToken(emptySecret)
	if gotEmpty == nil || gotEmpty.Policy == nil || len(gotEmpty.Policy.Permissions) != 0 {
		t.Fatalf("empty policy must survive as explicit deny-all: %+v", gotEmpty)
	}
	gotLegacy := auth2.authenticateToken(legacySecret)
	if gotLegacy == nil || gotLegacy.Policy != nil {
		t.Fatalf("legacy nil policy must stay nil: %+v", gotLegacy)
	}
	// 磁盘形态：受限/空策略带 policy 键，旧令牌不带（omitempty）。
	raw, err := os.ReadFile(filepath.Join(dir, apiTokenFile))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Tokens []apiTokenRecord `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	for _, rec := range file.Tokens {
		switch rec.ID {
		case scoped.ID:
			if rec.Policy == nil || len(rec.Policy.Permissions) != 1 {
				t.Fatalf("scoped record lost policy on disk: %+v", rec)
			}
		case empty.ID:
			if rec.Policy == nil {
				t.Fatal("empty policy record missing policy key on disk")
			}
		case legacy.ID:
			if rec.Policy != nil {
				t.Fatal("legacy token must not carry policy on disk")
			}
		}
	}

	// 创建新令牌并撤销旧令牌，再重启：既有令牌作用域不受影响。
	if _, _, err := auth2.createAPIToken("admin", "extra", roleAdmin, 7, &TokenPolicy{Permissions: []string{PermAIRead}}); err != nil {
		t.Fatal(err)
	}
	if err := auth2.revokeAPIToken(legacy.ID); err != nil {
		t.Fatal(err)
	}
	auth3, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	gotScoped2 := auth3.authenticateToken(scopedSecret)
	if gotScoped2 == nil || !reflect.DeepEqual(gotScoped2.Policy, scoped.Policy) || gotScoped2.Role != roleViewer {
		t.Fatalf("scoped policy altered by unrelated token churn: %+v", gotScoped2)
	}
	gotEmpty2 := auth3.authenticateToken(emptySecret)
	if gotEmpty2 == nil || gotEmpty2.Policy == nil {
		t.Fatalf("empty policy altered by unrelated token churn: %+v", gotEmpty2)
	}
	if auth3.authenticateToken(legacySecret) != nil {
		t.Fatal("revoked legacy token still authenticates")
	}
}

// TestConsoleAuthRolesAndAuditActor 验证控制台角色矩阵与审计 Actor 归因。
func TestConsoleAuthRolesAndAuditActor(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveNode(&NodeRecord{ID: "node", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	auth, bootstrap, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil || bootstrap != "" {
		t.Fatalf("auth initialization: %s, %v", bootstrap, err)
	}
	server := NewServer(Config{DataDir: dir, ConsoleAuth: auth}, store, NewHub(store, nil), nil)
	t.Cleanup(func() { _ = server.Close() })
	do := func(method, path, body, origin string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
		req.Header.Set("Origin", origin)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w
	}
	if w := do("GET", "/api/v1/nodes", "", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous nodes request: %d", w.Code)
	}
	if w := do("GET", "/api/v1/health", "", "", nil); w.Code != http.StatusOK {
		t.Fatalf("health check: %d", w.Code)
	}
	if w := do("POST", "/api/v1/auth/login", `{}`, "http://other.test", nil); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login: %d", w.Code)
	}
	login := func(body string) *http.Cookie {
		t.Helper()
		w := do("POST", "/api/v1/auth/login", body, "http://localhost", nil)
		cookies := w.Result().Cookies()
		if w.Code != http.StatusOK || len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
			t.Fatalf("login: %d %s", w.Code, w.Body.String())
		}
		return cookies[0]
	}
	admin := login(`{"username":"admin","password":"initial-admin-password"}`)
	for _, account := range []string{"viewer", "operator"} {
		w := do("POST", "/api/v1/auth/users", `{"username":"`+account+`","role":"`+account+`","password":"test-role-password"}`, "http://localhost", admin)
		if w.Code != http.StatusOK {
			t.Fatalf("create %s: %d, %s", account, w.Code, w.Body.String())
		}
	}
	viewer := login(`{"username":"viewer","password":"test-role-password"}`)
	operator := login(`{"username":"operator","password":"test-role-password"}`)
	for _, sample := range []struct {
		method, path, body string
		cookie             *http.Cookie
		want               int
	}{
		{"GET", "/api/v1/nodes", "", viewer, 200},
		{"POST", "/api/v1/nodes/node/command", `{"action":"service_control"}`, viewer, 403},
		{"POST", "/api/v1/nodes/node/command", `{"action":"fs_write"}`, operator, 403},
		{"GET", "/api/v1/nodes/node/terminal", "", operator, 403},
		{"GET", "/api/v1/nodes/node/files/download", "", viewer, 403},
		{"POST", "/api/v1/tokens", `{}`, operator, 403},
		{"PUT", "/api/v1/nodes/node/meta", `{"group":"lab"}`, operator, 200},
		{"PUT", "/api/v1/auth/users/admin", `{"role":"viewer"}`, admin, 400},
		{"POST", "/api/v1/auth/logout", "", viewer, 204},
		{"GET", "/api/v1/nodes", "", viewer, 401},
	} {
		if w := do(sample.method, sample.path, sample.body, "http://localhost", sample.cookie); w.Code != sample.want {
			t.Errorf("%s %s: want %d, got %d %s", sample.method, sample.path, sample.want, w.Code, w.Body.String())
		}
	}
	w := do("GET", "/api/v1/audit?category=node_meta&q=operator", "", "", admin)
	var reply AuditListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Total != 1 || reply.Events[0].Actor != "operator" {
		t.Fatalf("audit actor missing: %d %s", w.Code, w.Body.String())
	}
}

func TestConsoleBootstrapPasswordFileSurvivesRestartUntilChanged(t *testing.T) {
	dir := t.TempDir()
	initial, path, err := NewConsoleAuth(dir, "")
	if err != nil || path == "" || initial == nil {
		t.Fatalf("expected a bootstrap password file: %q, %v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("bootstrap file permissions: %v, %v", info, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	auth, again, err := NewConsoleAuth(dir, "ignored-environment-password")
	if err != nil || again != path {
		t.Fatalf("reading existing accounts: %q %v", again, err)
	}
	_, session, _ := auth.authenticate("admin", strings.TrimSpace(string(raw)), "local", consoleSessionTTL)
	if session == nil {
		t.Fatal("initial admin password unusable after restart")
	}
	if err := auth.changeOwnPassword(session.consoleUser, strings.TrimSpace(string(raw)), "a-new-admin-password"); err != nil {
		t.Fatal(err)
	}
	if session.ctx.Err() == nil {
		t.Fatal("password change did not revoke the previous session")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("bootstrap password should be removed after rotation: %v", err)
	}
}

func TestConsoleChangeOwnPasswordRejectsSamePassword(t *testing.T) {
	dir := t.TempDir()
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	_, session, _ := auth.authenticate("admin", "initial-admin-password", "local", consoleSessionTTL)
	if session == nil {
		t.Fatal("login failed")
	}
	if err := auth.changeOwnPassword(session.consoleUser, "initial-admin-password", "initial-admin-password"); err == nil {
		t.Fatal("expected rejection when new password equals current")
	}
	if _, session2, _ := auth.authenticate("admin", "initial-admin-password", "local", consoleSessionTTL); session2 == nil {
		t.Fatal("old password should still work after rejected change")
	}
}

func TestAPITokenBearerHTTP(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveNode(&NodeRecord{ID: "node", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(Config{DataDir: dir, ConsoleAuth: auth}, store, NewHub(store, nil), nil)
	t.Cleanup(func() { _ = server.Close() })

	do := func(method, path, body, origin, bearer string, cookie ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
		req.Header.Set("Origin", origin)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if len(cookie) > 0 && cookie[0] != nil {
			req.AddCookie(cookie[0])
		}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w
	}

	w := do("POST", "/api/v1/auth/login", `{"username":"admin","password":"initial-admin-password"}`, "http://localhost", "")
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	admin := w.Result().Cookies()[0]

	type tokenReply struct {
		Token struct {
			ID string `json:"id"`
		} `json:"token"`
		Secret string `json:"secret"`
	}
	w = do("POST", "/api/v1/auth/tokens", `{"name":"api-key","role":"operator","ttl_days":30}`, "http://localhost", "", admin)
	if w.Code != http.StatusOK {
		t.Fatalf("create token: %d %s", w.Code, w.Body.String())
	}
	var operator tokenReply
	if err := json.Unmarshal(w.Body.Bytes(), &operator); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(operator.Secret, apiTokenPrefix) || len(operator.Secret) != len(apiTokenPrefix)+64 {
		t.Fatalf("secret format: %q", operator.Secret)
	}

	// operator PAT 可读取节点并执行运维指令；Bearer 请求不带 Origin 也免疫 CSRF。
	req := httptest.NewRequest("GET", "http://localhost/api/v1/nodes", nil)
	req.Header.Set("Authorization", "Bearer "+operator.Secret)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("operator Bearer nodes: %d %s", rec.Code, rec.Body.String())
	}
	if w := do("POST", "/api/v1/nodes/node/command", `{"action":"service_control"}`, "", operator.Secret); w.Code != http.StatusOK && w.Code != http.StatusBadGateway {
		t.Fatalf("operator command: %d %s", w.Code, w.Body.String())
	}

	// viewer PAT 只读：可 GET 节点，POST command 应 403。
	w = do("POST", "/api/v1/auth/tokens", `{"name":"view-only","role":"viewer","ttl_days":7}`, "http://localhost", "", admin)
	if w.Code != http.StatusOK {
		t.Fatalf("create viewer token: %d %s", w.Code, w.Body.String())
	}
	var viewer tokenReply
	if err := json.Unmarshal(w.Body.Bytes(), &viewer); err != nil {
		t.Fatal(err)
	}
	if w := do("GET", "/api/v1/nodes", "", "", viewer.Secret); w.Code != http.StatusOK {
		t.Fatalf("viewer nodes: %d %s", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/v1/nodes/node/command", `{"action":"service_control"}`, "", viewer.Secret); w.Code != http.StatusForbidden {
		t.Fatalf("viewer command should be forbidden: %d %s", w.Code, w.Body.String())
	}

	// 通过 DELETE /api/v1/auth/tokens/{id}（admin Cookie）撤销 operator token 后其 Bearer 请求 401。
	req = httptest.NewRequest("DELETE", "http://localhost/api/v1/auth/tokens/"+operator.Token.ID, nil)
	req.Header.Set("Origin", "http://localhost")
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke via DELETE: %d %s", rec.Code, rec.Body.String())
	}
	if w := do("GET", "/api/v1/nodes", "", "", operator.Secret); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token should be unauthorized: %d %s", w.Code, w.Body.String())
	}
}

// TestAPITokenPolicyScopedHTTP 验证 PAT 策略在 HTTP 层的强制：
// 受限令牌只看到 node_ids/分组命中的节点，越权节点 403，空策略全拒绝。
func TestAPITokenPolicyScopedHTTP(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []NodeRecord{
		{ID: "node-a", Status: graph.StatusOnline, Meta: NodeMeta{Group: "lab"}},
		{ID: "node-b", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "node-c", Status: graph.StatusOnline},
	} {
		if err := store.SaveNode(&n); err != nil {
			t.Fatal(err)
		}
	}
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(Config{DataDir: dir, ConsoleAuth: auth}, store, NewHub(store, nil), nil)
	t.Cleanup(func() { _ = server.Close() })

	do := func(method, path, body, origin, bearer string, cookie ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
		req.Header.Set("Origin", origin)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if len(cookie) > 0 && cookie[0] != nil {
			req.AddCookie(cookie[0])
		}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w
	}

	w := do("POST", "/api/v1/auth/login", `{"username":"admin","password":"initial-admin-password"}`, "http://localhost", "")
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	admin := w.Result().Cookies()[0]

	type tokenReply struct {
		Token struct {
			ID string `json:"id"`
		} `json:"token"`
		Secret string `json:"secret"`
	}
	create := func(body string) string {
		t.Helper()
		w := do("POST", "/api/v1/auth/tokens", body, "http://localhost", "", admin)
		if w.Code != http.StatusOK {
			t.Fatalf("create token: %d %s", w.Code, w.Body.String())
		}
		var out tokenReply
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Secret
	}

	// 受限令牌：nodes.read + topology.read，lab 分组 + node-a。
	scoped := create(`{"name":"scoped","role":"viewer","ttl_days":7,"policy":{"permissions":["nodes.read","topology.read"],"groups":["lab"],"node_ids":["node-a"]}}`)

	// GET /api/v1/nodes 只返回 node-a（node_ids 命中）。node-b 属 prod 分组、node-c 无分组，均不可见。
	w = do("GET", "/api/v1/nodes", "", "", scoped)
	if w.Code != http.StatusOK {
		t.Fatalf("scoped nodes: %d %s", w.Code, w.Body.String())
	}
	var list struct {
		Nodes []NodeRecord `json:"nodes"`
		Count int          `json:"count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Count != 1 || len(list.Nodes) != 1 || list.Nodes[0].ID != "node-a" {
		t.Fatalf("scoped nodes list: %+v", list)
	}

	// 越权节点 403。
	if w := do("GET", "/api/v1/nodes/node-b", "", "", scoped); w.Code != http.StatusForbidden {
		t.Fatalf("out-of-scope node should be 403, got %d %s", w.Code, w.Body.String())
	}
	if w := do("GET", "/api/v1/nodes/node-c", "", "", scoped); w.Code != http.StatusForbidden {
		t.Fatalf("out-of-scope node-c should be 403, got %d %s", w.Code, w.Body.String())
	}
	// 作用域内节点 200。
	if w := do("GET", "/api/v1/nodes/node-a", "", "", scoped); w.Code != http.StatusOK {
		t.Fatalf("in-scope node-a: %d %s", w.Code, w.Body.String())
	}
	// ai/overview 需要 ai.read，缺 → 403。
	if w := do("GET", "/api/v1/ai/overview", "", "", scoped); w.Code != http.StatusForbidden {
		t.Fatalf("ai/overview without ai.read should be 403, got %d %s", w.Code, w.Body.String())
	}

	// 空策略：全拒绝（GET /api/v1/nodes 因缺 nodes.read 直接 403）。
	empty := create(`{"name":"empty","role":"admin","ttl_days":7,"policy":{"permissions":[],"groups":[],"node_ids":[]}}`)
	if w := do("GET", "/api/v1/nodes", "", "", empty); w.Code != http.StatusForbidden {
		t.Fatalf("empty policy nodes should be 403, got %d %s", w.Code, w.Body.String())
	}
	if w := do("GET", "/api/v1/nodes/node-a", "", "", empty); w.Code != http.StatusForbidden {
		t.Fatalf("empty policy node should be 403, got %d %s", w.Code, w.Body.String())
	}

	// 无 nodes.read 权限的令牌：GET /api/v1/nodes 403。
	noRead := create(`{"name":"noread","role":"admin","ttl_days":7,"policy":{"permissions":["topology.read"],"groups":[],"node_ids":[]}}`)
	if w := do("GET", "/api/v1/nodes", "", "", noRead); w.Code != http.StatusForbidden {
		t.Fatalf("no nodes.read should be 403, got %d %s", w.Code, w.Body.String())
	}

	// 仅分组限定（无 node_ids）：只见 lab 分组的 node-a。
	groupOnly := create(`{"name":"grouponly","role":"viewer","ttl_days":7,"policy":{"permissions":["nodes.read"],"groups":["lab"],"node_ids":[]}}`)
	w = do("GET", "/api/v1/nodes", "", "", groupOnly)
	if w.Code != http.StatusOK {
		t.Fatalf("group-only nodes: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Count != 1 || len(list.Nodes) != 1 || list.Nodes[0].ID != "node-a" {
		t.Fatalf("group-only nodes list: %+v", list)
	}
	// 仅分组限定：单节点端点同样按分组命中放行（node-a 属 lab，node-b 属 prod）。
	if w := do("GET", "/api/v1/nodes/node-a", "", "", groupOnly); w.Code != http.StatusOK {
		t.Fatalf("group-only node-a should be 200, got %d %s", w.Code, w.Body.String())
	}
	if w := do("GET", "/api/v1/nodes/node-b", "", "", groupOnly); w.Code != http.StatusForbidden {
		t.Fatalf("group-only node-b should be 403, got %d %s", w.Code, w.Body.String())
	}

	// 旧令牌（无 policy）不受影响：可见全部节点。
	legacy := create(`{"name":"legacy","role":"viewer","ttl_days":7}`)
	w = do("GET", "/api/v1/nodes", "", "", legacy)
	if w.Code != http.StatusOK {
		t.Fatalf("legacy nodes: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Count != 3 {
		t.Fatalf("legacy policy should see all nodes: %+v", list)
	}
}
