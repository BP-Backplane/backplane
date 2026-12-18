package master

// R5-C（P1-04）Server.Close 与并发 HTTP handler 的指针同步竞态测试。
//
// 覆盖三组 handler × Close 的并发组合（go test -race 必须干净）：
//   - 设置 handler（PUT /api/v1/system/settings → applySettingsToRuntime 读 alertEval）；
//   - 节点删除 handler（DELETE /api/v1/nodes/{id} → deleteNodeWithCascade 读
//     alertStore/alertEval 并级联清理）；
//   - 告警 handler（GET/PUT /api/v1/alerts/rules、GET /api/v1/alerts/silences、
//     GET /api/v1/audit → requireAlertStore/requireAlertSilenceStore/readAuditStore）。
//
// 修复前（裸指针字段 + Close 锁内置 nil）这些组合在 -race 下必现 data race；
// 修复后指针均为 atomic.Pointer（Close 在 alertCloseMu 内 Swap(nil)，读点经
// Load 读），并发下无 race：handler 拿到 nil 走降级路径（500/503/静默跳过），
// 拿到非 nil 则 store 尚未落盘（Close 的落盘在摘指针之后），触碰安全。

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// shutdownRaceServer 构造带独立 store/日志的 Server 与 httptest 传输层。
func shutdownRaceServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	srv := NewServer(Config{DataDir: dir}, store, hub, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = srv.Close() })
	return srv, ts
}

// shutdownRaceDo 发起请求并返回状态码（body 丢弃；错误一律吞掉——竞态下
// handler 可能已降级 500/503 或连接被 Close 掐断，均不视为失败）。
func shutdownRaceDo(t *testing.T, ts *httptest.Server, method, path string, body io.Reader) int {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, body)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		return 0 // 连接被强制关闭：竞态预期内，忽略。
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// TestServerShutdownRaceWithHandlers 并发跑设置/节点删除/告警三类 handler
// 与 Server.Close，验证指针同步在 -race 下干净。Close 在全部 handler goroutine
// 启动后、仍在运行期间执行（窗口尽可能覆盖摘指针与落盘阶段）。
func TestServerShutdownRaceWithHandlers(t *testing.T) {
	srv, ts := shutdownRaceServer(t)

	// 预置数据：两个离线节点（删除不触发在线 409）+ 一条静默窗口（列表非空）。
	for _, id := range []string{"n-race-1", "n-race-2"} {
		if err := srv.store.SaveNode(&NodeRecord{
			ID: id, Status: graph.StatusOffline,
			Host: protocol.HostSummary{Hostname: "race-host-" + id},
		}); err != nil {
			t.Fatalf("SaveNode %s: %v", id, err)
		}
	}
	if _, err := srv.alertSilences.Load().AddSilence(AlertSilenceWindow{
		Name: "race", Reason: "r", RuleTypes: []string{"cpu_high"},
		StartsAtUnix: time.Now().Unix() - 60, EndsAtUnix: time.Now().Unix() + 3600,
	}); err != nil {
		t.Fatalf("AddSilence: %v", err)
	}
	// 评估器内存态预置（节点删除级联清理的真实路径）。
	srv.alertEval.Load().RemoveNodeState("n-race-1")

	settingsBody := func() io.Reader {
		cur := srv.settingsStore.Get()
		cur.Intervals.AlertEvalIntervalSec = 5
		raw, _ := json.Marshal(cur)
		return bytesReader(raw)
	}

	const iterations = 40
	var wg sync.WaitGroup
	// 设置 handler：applySettingsToRuntime 读 alertEval（Swap(nil) 竞态点）。
	for i := 0; i < iterations; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = shutdownRaceDo(t, ts, http.MethodPut, "/api/v1/system/settings", settingsBody())
		}()
	}
	// 节点删除 handler：deleteNodeWithCascade 读 alertStore/alertEval。
	for i := 0; i < iterations; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = shutdownRaceDo(t, ts, http.MethodDelete, "/api/v1/nodes/n-race-1", nil)
			_ = shutdownRaceDo(t, ts, http.MethodDelete, "/api/v1/nodes/n-race-2", nil)
		}()
	}
	// 告警 handler：requireAlertStore / requireAlertSilenceStore / readAuditStore。
	for i := 0; i < iterations; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/alerts/rules", nil)
			_ = shutdownRaceDo(t, ts, http.MethodPut, "/api/v1/alerts/rules", bytesReader([]byte(`{"id":"ar_cpu_high","enabled":true}`)))
			_ = shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/alerts/silences", nil)
			_ = shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/audit", nil)
			_ = shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/health", nil)
		}()
	}

	// Close 与全部 handler 并发运行：摘指针（Swap nil）与落盘（锁外）阶段
	// 均可能被在途 handler 撞上。
	var closeErr error
	var closeWG sync.WaitGroup
	closeWG.Add(1)
	go func() {
		defer closeWG.Done()
		closeErr = srv.Close()
	}()
	wg.Wait()
	closeWG.Wait()
	if closeErr != nil {
		t.Fatalf("Close during concurrent handlers: %v", closeErr)
	}

	// Close 完成后：指针已摘除，handler 全部走降级路径且不 panic。
	if srv.alertStore.Load() != nil || srv.alertEval.Load() != nil || srv.webhookQ.Load() != nil ||
		srv.alertSilences.Load() != nil || srv.auditStore.Load() != nil {
		t.Fatal("subsystem pointers must be nil after Close")
	}
	if code := shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/alerts/rules", nil); code != http.StatusInternalServerError {
		t.Fatalf("alerts after Close: expect 500 got %d", code)
	}
	if code := shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/audit", nil); code != http.StatusServiceUnavailable {
		t.Fatalf("audit after Close: expect 503 got %d", code)
	}
}

// TestServerShutdownRaceRepeatedClose 验证 Close 幂等在并发 handler 下同样
// 无 race：两个 Close goroutine 并发 + 一批告警 handler。
func TestServerShutdownRaceRepeatedClose(t *testing.T) {
	srv, ts := shutdownRaceServer(t)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/alerts/rules", nil)
			_ = shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/alerts/webhooks", nil)
			_ = shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/alerts/silences", nil)
			_ = shutdownRaceDo(t, ts, http.MethodGet, "/api/v1/audit", nil)
		}()
	}
	var closeWG sync.WaitGroup
	for i := 0; i < 2; i++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			_ = srv.Close()
		}()
	}
	wg.Wait()
	closeWG.Wait()
	if srv.alertStore.Load() != nil || srv.auditStore.Load() != nil {
		t.Fatal("pointers must be nil after Close")
	}
}
