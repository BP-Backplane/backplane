package master

import (
	"context"
	"encoding/json"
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
