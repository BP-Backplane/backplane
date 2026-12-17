package master

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ---- proxyIPStatsExecutor: 快照里带 endpoint 的 vLLM 服务，供代理解析 ----

type proxyIPStatsExecutor struct {
	mu       sync.Mutex
	handlers map[string]func(req protocol.CommandRequest) (*protocol.CommandResponse, error)
}

func (f *proxyIPStatsExecutor) ExecuteCommand(_ context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	h := f.handlers[nodeID]
	f.mu.Unlock()
	if h != nil {
		return h(req)
	}
	return &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{}}}, nil
}

func (f *proxyIPStatsExecutor) HasSession(nodeID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.handlers[nodeID]
	return ok
}

func (f *proxyIPStatsExecutor) ActiveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.handlers)
}

func newProxyIPStatsServer(t *testing.T, dataDir string, upstreamURL string) *Server {
	t.Helper()
	store, err := NewFileStore(dataDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&NodeRecord{
		ID:     "node-proxy",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "gpu-proxy"},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	exec := &proxyIPStatsExecutor{
		handlers: map[string]func(req protocol.CommandRequest) (*protocol.CommandResponse, error){
			"node-proxy": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{
					OK: true,
					Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
						CollectedAtUnix: time.Now().Unix(),
						Services: []protocol.AIServiceRecord{{
							ID:       "docker:vllm-main",
							Name:     "vllm-main",
							Engine:   "vllm",
							Role:     "inference",
							Source:   "docker",
							Status:   "healthy",
							Port:     8000,
							Endpoint: upstreamURL,
							APIType:  "openai",
							Metrics: &protocol.AIMetricsSnapshot{
								HasPrometheusMetrics:  true,
								AvgTTFTMs:             120.5,
								AvgTPOTMs:             12.25,
								AvgQueueTimeMs:        3.4,
								PrefixCacheHitRatePct: 62.5,
								KVOffloadTokensTotal:  900,
								PreemptionTotal:       2,
								GenToksPerSec:         50,
								RequestsRunning:       1,
							},
						}},
					}},
				}, nil
			},
		},
	}
	hub := NewHub(store, nil)
	return NewServerWithExecutor(Config{DataDir: dataDir}, store, hub, exec, nil)
}

func TestAIProxyForwardsAndRecordsClientIP(t *testing.T) {
	dir := t.TempDir()
	var gotXFF string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotXFF = r.Header.Get("X-Forwarded-For")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"path":"` + r.URL.Path + `"}`))
	}))
	defer upstream.Close()

	srv := newProxyIPStatsServer(t, dir, upstream.URL)
	srv.AIMonitor().PollAll(context.Background())

	// 1. Proxy forwards path + method and records caller IP (from RemoteAddr).
	pReq := httptest.NewRequest(http.MethodPost, "/api/v1/ai/proxy/docker:vllm-main/v1/chat/completions?stream=1", strings.NewReader(`{"model":"qwen4"}`))
	pReq.RemoteAddr = "203.0.113.7:54321"
	pRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK {
		t.Fatalf("proxy status=%d body=%s", pRec.Code, pRec.Body.String())
	}
	if !strings.Contains(pRec.Body.String(), `"path":"/v1/chat/completions"`) {
		t.Fatalf("expected upstream path passthrough, got %s", pRec.Body.String())
	}
	if !strings.Contains(gotXFF, "203.0.113.7") {
		t.Fatalf("expected X-Forwarded-For appended, got %q", gotXFF)
	}

	// 2. Second request from another IP; X-Forwarded-For chain is preserved & appended.
	pReq2 := httptest.NewRequest(http.MethodGet, "/api/v1/ai/proxy/docker:vllm-main/v1/models", nil)
	pReq2.RemoteAddr = "198.51.100.9:1234"
	pReq2.Header.Set("X-Forwarded-For", "198.51.100.9")
	pRec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pRec2, pReq2)
	if pRec2.Code != http.StatusOK {
		t.Fatalf("proxy2 status=%d body=%s", pRec2.Code, pRec2.Body.String())
	}
	if !strings.Contains(gotXFF, "198.51.100.9, 198.51.100.9") {
		t.Fatalf("expected XFF chain append, got %q", gotXFF)
	}

	// 3. Unknown service → 404.
	pReq3 := httptest.NewRequest(http.MethodGet, "/api/v1/ai/proxy/nope:vllm/v1/models", nil)
	pRec3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pRec3, pReq3)
	if pRec3.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown service, got %d", pRec3.Code)
	}

	// 4. ip-stats reflects both IPs with correct counts.
	iReq := httptest.NewRequest(http.MethodGet, "/api/v1/ai/ip-stats?service_id=docker:vllm-main", nil)
	iRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(iRec, iReq)
	if iRec.Code != http.StatusOK {
		t.Fatalf("ip-stats status=%d body=%s", iRec.Code, iRec.Body.String())
	}
	var stats protocol.AIIPStatsResponse
	if err := json.Unmarshal(iRec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode ip-stats: %v", err)
	}
	if stats.TotalIPs != 2 || stats.TotalReqs != 2 {
		t.Fatalf("unexpected ip stats: %+v", stats)
	}
	if stats.Stats[0].Requests != 1 || stats.Stats[1].Requests != 1 {
		t.Fatalf("expected 1 request per IP, got %+v", stats.Stats)
	}
	if stats.ProxyBase != "/api/v1/ai/proxy/docker:vllm-main" {
		t.Fatalf("unexpected proxy base: %q", stats.ProxyBase)
	}

	// 5. Persistence: force flush, reload store, verify file contains counts.
	srv.aiIPStats.persist()
	raw, err := os.ReadFile(filepath.Join(dir, "ai-ip-stats.json"))
	if err != nil {
		t.Fatalf("read ip-stats file: %v", err)
	}
	var doc aiIPStatsFileDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode ip-stats file: %v", err)
	}
	svcMap, ok := doc.Services["docker:vllm-main"]
	if !ok || len(svcMap) != 2 {
		t.Fatalf("expected persisted stats for docker:vllm-main, got %+v", doc.Services)
	}
	if svcMap["203.0.113.7"].Requests != 1 || svcMap["198.51.100.9"].Requests != 1 {
		t.Fatalf("unexpected persisted counts: %+v", svcMap)
	}
}

// TestAIProxySessionIsolation 验证 AI 反向代理的会话隔离：
//  1. Backplane 控制台会话 Cookie（consoleCookie，path=/）绝不泄漏给上游，
//     同头内其他 Cookie 原样保留，全部为控制台 Cookie 时整个 Cookie 头剔除；
//  2. 上游 Set-Cookie / Set-Cookie2 被剥掉，不会写入浏览器；
//  3. SSE/流式响应逐块透传，Authorization 直通（快照端点未配 APIKey）。
func TestAIProxySessionIsolation(t *testing.T) {
	var (
		gotCookies []string
		gotAuth    string
	)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookies = r.Header.Values("Cookie")
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Set-Cookie", "backplane_session=stolen; Path=/; HttpOnly")
		w.Header().Add("Set-Cookie", "other=abc; Path=/")
		w.Header().Add("Set-Cookie2", "legacy=1; Path=/")
		if strings.Contains(r.URL.Path, "chat") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintln(w, "data: one")
			w.(http.Flusher).Flush()
			<-release
			_, _ = fmt.Fprintln(w, "data: two")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	srv := newProxyIPStatsServer(t, t.TempDir(), upstream.URL)
	srv.AIMonitor().PollAll(context.Background())

	// 1. 仅带控制台会话 Cookie 的请求：上游必须收不到任何 Cookie 头。
	only := httptest.NewRequest(http.MethodGet, "/api/v1/ai/proxy/docker:vllm-main/v1/models", nil)
	only.RemoteAddr = "203.0.113.30:43210"
	only.AddCookie(&http.Cookie{Name: consoleCookie, Value: strings.Repeat("a", 64)})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, only)
	if rec.Code != http.StatusOK {
		t.Fatalf("models status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(gotCookies) != 0 {
		t.Fatalf("console session cookie leaked upstream, got %q", gotCookies)
	}

	// 2. 真实客户端走完整 HTTP 链路：控制台 Cookie + 其他 Cookie、Authorization 直通、
	//    上游 Set-Cookie 被剥、SSE 第一块必须在上游阻塞期间到达。
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	streamReq, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/ai/proxy/docker:vllm-main/v1/chat/completions?stream=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	streamReq.AddCookie(&http.Cookie{Name: consoleCookie, Value: strings.Repeat("a", 64)})
	streamReq.AddCookie(&http.Cookie{Name: "upstream_pref", Value: "keep"})
	streamReq.Header.Set("Authorization", "Bearer sk-client-key")
	resp, err := ts.Client().Do(streamReq)
	if err != nil {
		t.Fatalf("stream proxy request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status=%d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	if !scanner.Scan() || scanner.Text() != "data: one" {
		t.Fatalf("expected first SSE chunk before upstream released, got err=%v", scanner.Err())
	}
	close(release)
	if !scanner.Scan() || scanner.Text() != "data: two" {
		t.Fatalf("expected second SSE chunk, got err=%v", scanner.Err())
	}
	for _, line := range gotCookies {
		if strings.Contains(line, consoleCookie+"=") {
			t.Fatalf("console session cookie forwarded upstream: %q", gotCookies)
		}
	}
	if len(gotCookies) != 1 || gotCookies[0] != "upstream_pref=keep" {
		t.Fatalf("expected only upstream_pref cookie upstream, got %q", gotCookies)
	}
	if gotAuth != "Bearer sk-client-key" {
		t.Fatalf("expected Authorization passthrough, got %q", gotAuth)
	}
	if vals := resp.Header.Values("Set-Cookie"); len(vals) != 0 {
		t.Fatalf("upstream Set-Cookie leaked to browser: %q", vals)
	}
	if vals := resp.Header.Values("Set-Cookie2"); len(vals) != 0 {
		t.Fatalf("upstream Set-Cookie2 leaked to browser: %q", vals)
	}
	if len(resp.Cookies()) != 0 {
		t.Fatalf("browser got cookies: %q", resp.Cookies())
	}
}

func TestAIIPStatsMergesAcrossServicesAndEvictsOverflow(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, NewHub(store, nil), nil, nil)

	// Same IP hitting two services merges in the aggregated (no service_id) view.
	srv.aiIPStats.record("svc-a", "10.1.1.1", time.Now())
	srv.aiIPStats.record("svc-a", "10.1.1.1", time.Now())
	srv.aiIPStats.record("svc-b", "10.1.1.1", time.Now())
	srv.aiIPStats.record("svc-b", "10.1.1.2", time.Now())

	mReq := httptest.NewRequest(http.MethodGet, "/api/v1/ai/ip-stats", nil)
	mRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("ip-stats merged status=%d", mRec.Code)
	}
	var merged protocol.AIIPStatsResponse
	if err := json.Unmarshal(mRec.Body.Bytes(), &merged); err != nil {
		t.Fatalf("decode merged: %v", err)
	}
	if merged.TotalIPs != 2 || merged.TotalReqs != 4 {
		t.Fatalf("unexpected merged totals: %+v", merged)
	}
	if merged.Stats[0].IP != "10.1.1.1" || merged.Stats[0].Requests != 3 {
		t.Fatalf("expected top IP 10.1.1.1 with 3 requests, got %+v", merged.Stats)
	}

	// Overflow eviction: fill one service beyond the cap, smallest-request IP is dropped.
	st := srv.aiIPStats
	st.mu.Lock()
	st.data["svc-cap"] = make(map[string]*aiIPStatEntry, maxAIIPStatsPerService+1)
	for i := 0; i < maxAIIPStatsPerService; i++ {
		st.data["svc-cap"][string(rune('A'+i%26))+strings.Repeat("x", i)+".10"] = &aiIPStatEntry{Requests: uint64(i + 1)}
	}
	st.mu.Unlock()
	st.record("svc-cap", "9.9.9.9", time.Now()) // triggers eviction of the smallest (Requests=1)
	st.mu.Lock()
	n := len(st.data["svc-cap"])
	st.mu.Unlock()
	if n > maxAIIPStatsPerService {
		t.Fatalf("expected cap %d, got %d", maxAIIPStatsPerService, n)
	}
}

func TestAIMonitorTrendDeepInferenceFields(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&NodeRecord{
		ID:     "node-deep",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "gpu-deep"},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	exec := &proxyIPStatsExecutor{
		handlers: map[string]func(req protocol.CommandRequest) (*protocol.CommandResponse, error){
			"node-deep": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{
					OK: true,
					Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
						CollectedAtUnix: time.Now().Unix(),
						Services: []protocol.AIServiceRecord{{
							ID: "docker:vllm-deep", Name: "vllm-deep", Engine: "vllm", Role: "inference",
							Source: "docker", Status: "healthy",
							Metrics: &protocol.AIMetricsSnapshot{
								HasPrometheusMetrics:  true,
								AvgTTFTMs:             100,
								AvgTPOTMs:             20,
								AvgQueueTimeMs:        5,
								PrefixCacheHitRatePct: 50,
								KVOffloadTokensTotal:  777,
								PreemptionTotal:       3,
							},
						}, {
							ID: "docker:vllm-deep2", Name: "vllm-deep2", Engine: "vllm", Role: "inference",
							Source: "docker", Status: "healthy",
							Metrics: &protocol.AIMetricsSnapshot{
								HasPrometheusMetrics: true,
								AvgTTFTMs:            300,
								AvgTPOTMs:            40,
								KVOffloadTokensTotal: 223,
								PreemptionTotal:      1,
							},
						}},
					}},
				}, nil
			},
		},
	}
	hub := NewHub(store, nil)
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, hub, exec, nil)
	srv.AIMonitor().PollAll(context.Background())

	ovReq := httptest.NewRequest(http.MethodGet, "/api/v1/ai/overview", nil)
	ovRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ovRec, ovReq)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("overview status=%d", ovRec.Code)
	}
	var ov AIOverviewResponse
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(ov.Trends) == 0 {
		t.Fatal("expected trend points")
	}
	last := ov.Trends[len(ov.Trends)-1]
	// Means over the 2 services reporting each metric.
	if last.AvgTTFTMs != 200 || last.AvgTPOTMs != 30 {
		t.Fatalf("expected avg TTFT 200 / TPOT 30, got %+v", last)
	}
	if last.PrefixCacheHitRatePct != 50 { // only one service reported it
		t.Fatalf("expected prefix cache hit 50, got %.1f", last.PrefixCacheHitRatePct)
	}
	if last.KVOffloadTokensTotal != 1000 || last.PreemptionTotal != 4 {
		t.Fatalf("expected summed offload 1000 / preemption 4, got %+v", last)
	}
}

func TestAIProxyDisabledBySettings(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	srv := newProxyIPStatsServer(t, t.TempDir(), upstream.URL)
	srv.AIMonitor().PollAll(context.Background())

	proxyReq := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/ai/proxy/docker:vllm-main/v1/models", nil)
		req.RemoteAddr = "203.0.113.9:1111"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 默认开启：转发成功并计数。
	if rec := proxyReq(); rec.Code != http.StatusOK {
		t.Fatalf("default: expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 关闭开关（模拟 PUT /api/v1/system/settings）。
	cur := srv.settingsStore.Get()
	cur.AI.ProxyEnabled = false
	saved, err := srv.settingsStore.Update(cur)
	if err != nil {
		t.Fatalf("update settings: %v", err)
	}
	srv.applySettingsToRuntime(saved)

	if rec := proxyReq(); rec.Code != http.StatusForbidden {
		t.Fatalf("disabled: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}

	// ip-stats 仍返回历史计数，但不再暴露代理入口。
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/ai/ip-stats?service_id=docker:vllm-main", nil))
	var stats protocol.AIIPStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if stats.ProxyEnabled || stats.ProxyBase != "" {
		t.Fatalf("expected proxy disabled in response, got %+v", stats)
	}
	if stats.TotalReqs != 1 {
		t.Fatalf("disabled proxy must not record requests; total=%d", stats.TotalReqs)
	}

	// 重新开启后恢复。
	cur.AI.ProxyEnabled = true
	saved, _ = srv.settingsStore.Update(cur)
	srv.applySettingsToRuntime(saved)
	if rec := proxyReq(); rec.Code != http.StatusOK {
		t.Fatalf("re-enabled: expected 200, got %d", rec.Code)
	}
}

func TestPutSettingsWithoutAISectionKeepsProxyEnabled(t *testing.T) {
	dir := t.TempDir()
	store, err := LoadOrInitSettings(dir, 0, 0)
	if err != nil {
		t.Fatalf("load settings: %v", err)
	}
	cur := store.Get()
	cur.AI.ProxyEnabled = true
	if _, err := store.Update(cur); err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	// 旧版前端 payload：没有 ai 段。
	body, _ := json.Marshal(map[string]any{
		"intervals": cur.Intervals,
		"updates":   cur.Updates,
		"database":  cur.Database,
		"retention": cur.Retention,
	})
	srv := &Server{settingsStore: store}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	srv.handlePutSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !store.Get().AI.ProxyEnabled {
		t.Fatal("legacy payload without ai section must keep proxy enabled")
	}
}

func TestLoadSettingsLegacyFileWithoutAISectionDefaultsEnabled(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"intervals":{"heartbeat_interval_sec":5,"heartbeat_timeout_sec":15,"topology_interval_sec":30,"ai_poll_interval_sec":15,"alert_eval_interval_sec":10,"web_overview_cache_ttl_sec":10,"perf_cache_ttl_sec":60},"updates":{"channel":"latest","repo_base_url":"https://git.itouc.cn","repo_owner":"Backplane","repo_name":"backplane"},"database":{"driver":"local","host":"127.0.0.1","port":5432,"database":"backplane","username":"backplane","ssl_mode":"disable","table_prefix":"bp_","max_open_conns":20,"max_idle_conns":5,"conn_max_lifetime_sec":300},"retention":{"metrics_hours":168,"sensor_hours":24,"kernel_lines":100000,"audit_max_rows":2000,"alert_max_rows":1000}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := LoadOrInitSettings(dir, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !store.Get().AI.ProxyEnabled {
		t.Fatal("legacy settings.json without ai section must default proxy_enabled=true")
	}
}
