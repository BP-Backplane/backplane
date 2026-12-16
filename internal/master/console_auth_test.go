package master

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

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
