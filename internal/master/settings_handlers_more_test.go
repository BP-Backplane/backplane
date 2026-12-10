package master

// 系统设置相关 HTTP handler 的单元测试：GET/PUT settings、system info、
// restart、DB 连接测试/迁移的错误路径、intervals 广播、节点指标历史。
// 参考 settings_test.go / server_test.go 风格，全部走 httptest + t.TempDir，不触碰外部服务。

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func newSettingsTestServer(t *testing.T) (*Server, *FileStore) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(func() {
		hub.CloseAll()
		_ = store.Close()
	})
	srv := NewServer(Config{DataDir: dir}, store, hub, log.New(io.Discard, "", 0))
	t.Cleanup(func() { _ = srv.Close() })
	return srv, store
}

func TestMaxInt64AndDBTargetChanged(t *testing.T) {
	if maxInt64(1, 2) != 2 || maxInt64(3, -1) != 3 || maxInt64(7, 7) != 7 {
		t.Fatal("maxInt64 mismatch")
	}
	local := DatabaseSettingsConfig{Driver: "local", Host: "127.0.0.1", Port: 5432, Database: "backplane", TablePrefix: "bp_"}
	pg := DatabaseSettingsConfig{Driver: "postgres", Host: "db", Port: 5432, Database: "bp", TablePrefix: "bp_"}
	cases := []struct {
		name string
		a, b DatabaseSettingsConfig
		want bool
	}{
		{"same local", local, local, false},
		{"driver change", local, pg, true},
		{"host change", pg, withDB(pg, func(c *DatabaseSettingsConfig) { c.Host = "other" }), true},
		{"port change", pg, withDB(pg, func(c *DatabaseSettingsConfig) { c.Port = 5433 }), true},
		{"database change", pg, withDB(pg, func(c *DatabaseSettingsConfig) { c.Database = "other" }), true},
		{"prefix change", pg, withDB(pg, func(c *DatabaseSettingsConfig) { c.TablePrefix = "x_" }), true},
		{"username-only change ignored", pg, withDB(pg, func(c *DatabaseSettingsConfig) { c.Username = "u2" }), false},
		{"local ignores field drift", local, withDB(local, func(c *DatabaseSettingsConfig) { c.Host = "db" }), false},
	}
	for _, c := range cases {
		if got := dbTargetChanged(c.a, c.b); got != c.want {
			t.Errorf("%s: dbTargetChanged = %v, want %v", c.name, got, c.want)
		}
	}
}

func withDB(in DatabaseSettingsConfig, mut func(*DatabaseSettingsConfig)) DatabaseSettingsConfig {
	out := in
	mut(&out)
	return out
}

func TestActiveDBDriver(t *testing.T) {
	srv, _ := newSettingsTestServer(t)
	if got := srv.activeDBDriver(); got != "local" {
		t.Fatalf("default driver = %q, want local", got)
	}
	srv.cfg.ActiveDBDriver = "mysql"
	if got := srv.activeDBDriver(); got != "mysql" {
		t.Fatalf("configured driver = %q, want mysql", got)
	}
}

func doJSON(t *testing.T, srv *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = strings.NewReader(string(raw))
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestGetSystemInfoHandler(t *testing.T) {
	srv, store := newSettingsTestServer(t)
	if err := store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}}); err != nil {
		t.Fatal(err)
	}
	rec := doJSON(t, srv, http.MethodGet, "/api/v1/system/info", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["total_nodes"] != float64(1) || body["online_nodes"] != float64(1) {
		t.Fatalf("unexpected node counts: %+v", body)
	}
	if body["restart_supported"] != false {
		t.Fatalf("restart_supported should be false without RestartFn: %v", body["restart_supported"])
	}
}

func TestGetAndPutSettingsHandlers(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	// GET：脱敏视图。
	rec := doJSON(t, srv, http.MethodGet, "/api/v1/system/settings", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET settings status = %d", rec.Code)
	}
	var view SystemSettingsView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.ActiveDBDriver != "local" || view.Database.Driver != "local" {
		t.Fatalf("unexpected view: %+v", view)
	}

	// PUT：非法 JSON。
	req := httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader("{bad"))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON expected 400, got %d", rec.Code)
	}

	// PUT：校验失败。
	bad := srv.settingsStore.Get()
	bad.Intervals.HeartbeatIntervalSec = 1
	rec = doJSON(t, srv, http.MethodPut, "/api/v1/system/settings", bad)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid settings expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}

	// PUT：合法保存（local 驱动，无迁移），broadcast=false。
	good := srv.settingsStore.Get()
	good.Intervals.HeartbeatIntervalSec = 10
	good.Intervals.HeartbeatTimeoutSec = 40
	rec = doJSON(t, srv, http.MethodPut, "/api/v1/system/settings", good)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid settings expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK        bool               `json:"ok"`
		Settings  SystemSettingsView `json:"settings"`
		Broadcast []BroadcastNodeOutcome
		Migration *SQLMigrationSummary `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || out.Settings.Intervals.HeartbeatIntervalSec != 10 || out.Migration != nil {
		t.Fatalf("unexpected put result: %+v", out)
	}
	// 运行时参数已同步。
	srv.settingsMu.RLock()
	hb := srv.cfg.HeartbeatInterval
	srv.settingsMu.RUnlock()
	if hb != 10*time.Second {
		t.Fatalf("runtime heartbeat interval not applied: %v", hb)
	}

	// PUT：broadcast=true 且无在线节点 → 空广播列表。
	rec = doJSON(t, srv, http.MethodPut, "/api/v1/system/settings", map[string]any{
		"intervals": good.Intervals,
		"updates":   good.Updates,
		"database":  good.Database,
		"retention": good.Retention,
		"broadcast": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("broadcast settings expected 200, got %d", rec.Code)
	}
}

func TestRestartMasterHandler(t *testing.T) {
	srv, _ := newSettingsTestServer(t)
	// 无 RestartFn：501。
	rec := doJSON(t, srv, http.MethodPost, "/api/v1/system/restart", nil)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("without RestartFn expected 501, got %d", rec.Code)
	}

	// 有 RestartFn：202 且异步触发。
	called := make(chan struct{})
	srv.cfg.RestartFn = func() { close(called) }
	rec = doJSON(t, srv, http.MethodPost, "/api/v1/system/restart", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("with RestartFn expected 202, got %d", rec.Code)
	}
	select {
	case <-called:
	case <-time.After(3 * time.Second):
		t.Fatal("RestartFn not invoked within 3s")
	}
}

func TestDBConnectionAndMigrateErrorPaths(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	// 非法 JSON。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/system/db/test", strings.NewReader("{bad"))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("db/test invalid JSON expected 400, got %d", rec.Code)
	}

	// 非法驱动（mergeDraftDBConfig 校验失败）。
	bad := DatabaseSettingsConfig{Driver: "oracle", Host: "h"}
	rec = doJSON(t, srv, http.MethodPost, "/api/v1/system/db/test", bad)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("db/test bad driver expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}

	// local 驱动直接成功。
	rec = doJSON(t, srv, http.MethodPost, "/api/v1/system/db/test", DatabaseSettingsConfig{Driver: "local"})
	if rec.Code != http.StatusOK {
		t.Fatalf("db/test local expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var res SQLConnectionTestResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || !res.OK {
		t.Fatalf("db/test local result unexpected: %+v err=%v", res, err)
	}

	// 迁移路径同样校验输入。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/system/db/migrate", strings.NewReader("{bad"))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("db/migrate invalid JSON expected 400, got %d", rec.Code)
	}
	rec = doJSON(t, srv, http.MethodPost, "/api/v1/system/db/migrate", bad)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("db/migrate bad driver expected 400, got %d", rec.Code)
	}
}

func TestBroadcastIntervalsHandler(t *testing.T) {
	srv, _ := newSettingsTestServer(t)
	rec := doJSON(t, srv, http.MethodPost, "/api/v1/system/intervals/broadcast", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("broadcast status = %d", rec.Code)
	}
	var body struct {
		OK        bool `json:"ok"`
		Total     int  `json:"total"`
		Succeeded int  `json:"succeeded"`
		Outcomes  []BroadcastNodeOutcome
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.OK || body.Total != 0 || body.Succeeded != 0 {
		t.Fatalf("unexpected broadcast body: %+v", body)
	}
}

func TestGetNodeMetricsHistoryHandler(t *testing.T) {
	ms := newMockStore()
	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: 1000, CPUPct: 50}}
	srv := NewServer(Config{}, ms, NewHub(ms, log.New(io.Discard, "", 0)), log.New(io.Discard, "", 0))
	t.Cleanup(func() { _ = srv.Close() })

	rec := doJSON(t, srv, http.MethodGet, "/api/v1/nodes/missing/metrics/history", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing node expected 404, got %d", rec.Code)
	}

	rec = doJSON(t, srv, http.MethodGet, "/api/v1/nodes/n1/metrics/history?since_ts=500", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("history expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		NodeID  string             `json:"node_id"`
		History []HostMetricSample `json:"history"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.NodeID != "n1" || len(body.History) == 0 {
		t.Fatalf("unexpected history body: %+v", body)
	}

	// 非法 since_ts 静默按 0 处理。
	rec = doJSON(t, srv, http.MethodGet, "/api/v1/nodes/n1/metrics/history?since_ts=abc", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("invalid since_ts expected 200, got %d", rec.Code)
	}
}
