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
	//    P0-02：统计键为节点限定身份 nodeID|serviceID。
	srv.aiIPStats.persist()
	raw, err := os.ReadFile(filepath.Join(dir, "ai-ip-stats.json"))
	if err != nil {
		t.Fatalf("read ip-stats file: %v", err)
	}
	var doc aiIPStatsFileDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode ip-stats file: %v", err)
	}
	svcMap, ok := doc.Services["node-proxy|docker:vllm-main"]
	if !ok || len(svcMap) != 2 {
		t.Fatalf("expected persisted stats for node-proxy|docker:vllm-main, got %+v", doc.Services)
	}
	if svcMap["203.0.113.7"].Requests != 1 || svcMap["198.51.100.9"].Requests != 1 {
		t.Fatalf("unexpected persisted counts: %+v", svcMap)
	}
}

// TestAIProxySessionIsolation 验证 AI 反向代理的会话隔离：
//  1. Backplane 控制台会话 Cookie（consoleCookie，path=/）绝不泄漏给上游，
//     同头内其他 Cookie 原样保留，全部为控制台 Cookie 时整个 Cookie 头剔除；
//  2. 上游 Set-Cookie / Set-Cookie2 被剥掉，不会写入浏览器；
//  3. SSE/流式响应逐块透传；
//  4. P0-02：调用方 Authorization（Backplane PAT 或客户端自带 key）绝不转发
//     上游；上游未配置 APIKey 时 Authorization 头为空，配置后注入上游自身 key。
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

	// 2. 真实客户端走完整 HTTP 链路：控制台 Cookie + 其他 Cookie、调用方
	//    Authorization 剔除（上游未配 APIKey → 空）、上游 Set-Cookie 被剥、
	//    SSE 第一块必须在上游阻塞期间到达。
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
	// P0-02：上游无 APIKey → 调用方 Authorization（sk-client-key）绝不透传。
	if gotAuth != "" {
		t.Fatalf("expected empty Authorization upstream (no APIKey configured), got %q", gotAuth)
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
	now := time.Now()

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
	for i := 0; i < maxAIIPStatsPerService; i++ {
		st.data[aiIPSeriesKey{ServiceID: "svc-cap", Source: protocol.AIIPSourceProxy, IP: fmt.Sprintf("10.%d.%d.10", i/250, i%250)}] = &aiIPSeries{
			Requests: uint64(i + 1), LastSeen: now.Unix(), UpdatedAt: now.Unix(),
			Minute: map[int64]aiIPBucketCounts{}, Hour: map[int64]aiIPBucketCounts{},
		}
	}
	st.mu.Unlock()
	st.record("svc-cap", "9.9.9.9", now) // triggers eviction of the smallest (Requests=1)
	st.mu.Lock()
	n := 0
	for k := range st.data {
		if k.ServiceID == "svc-cap" {
			n++
		}
	}
	st.mu.Unlock()
	if n > maxAIIPStatsPerService {
		t.Fatalf("expected cap %d, got %d", maxAIIPStatsPerService, n)
	}
}

// TestAIProxyPATScopeAndAuthStrip 验证 P0-02：
//  1. 受限令牌（policy != nil）经代理转发时，上游解析出的归属节点必须在
//     作用域内：作用域外服务 403，作用域内服务 200；
//  2. 调用方 Authorization（Backplane PAT）绝不透传上游（上游未配 APIKey → 空）；
//  3. ip-stats 受限令牌：service_id 归属越权 403；node_id 越权 403；
//     缺省 service_id 仅保留作用域内服务的计数。
func TestAIProxyPATScopeAndAuthStrip(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatalf("NewConsoleAuth: %v", err)
	}
	for _, n := range []NodeRecord{
		{ID: "node-a", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "gpu-a"}, Meta: NodeMeta{Group: "lab"}},
		{ID: "node-b", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "gpu-b"}, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := store.SaveNode(&n); err != nil {
			t.Fatalf("SaveNode: %v", err)
		}
	}
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	exec := &proxyIPStatsExecutor{
		handlers: map[string]func(req protocol.CommandRequest) (*protocol.CommandResponse, error){
			"node-a": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{
					OK: true,
					Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
						CollectedAtUnix: time.Now().Unix(),
						Services: []protocol.AIServiceRecord{{
							ID: "docker:vllm-a", Name: "vllm-a", Engine: "vllm", Role: "inference",
							Source: "docker", Status: "healthy", Port: 8000, Endpoint: upstream.URL, APIType: "openai",
						}},
					}},
				}, nil
			},
			"node-b": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{
					OK: true,
					Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
						CollectedAtUnix: time.Now().Unix(),
						Services: []protocol.AIServiceRecord{{
							ID: "docker:vllm-b", Name: "vllm-b", Engine: "vllm", Role: "inference",
							Source: "docker", Status: "healthy", Port: 8000, Endpoint: upstream.URL, APIType: "openai",
						}},
					}},
				}, nil
			},
		},
	}
	hub := NewHub(store, nil)
	srv := NewServerWithExecutor(Config{DataDir: dir, ConsoleAuth: auth}, store, hub, exec, nil)
	t.Cleanup(func() { _ = srv.Close() })
	srv.AIMonitor().PollAll(context.Background())
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	admin := patScopeLogin(t, ts)
	// 代理路由 consoleRequiredRole 默认 admin：受限令牌角色须 admin 才能过角色关，
	// 再由 PAT 策略做节点收窄（viewer 令牌会被角色层 403，测不到作用域层）。
	scoped := patCreateToken(t, ts, admin, `{"name":"ai-proxy","role":"admin","ttl_days":7,"policy":{"permissions":["ai.read"],"groups":[],"node_ids":["node-a"]}}`)

	// 1. 受限令牌代理作用域内服务：200，且调用方 PAT 不透传（上游无 APIKey → 空）。
	//    （代理路由 consoleRequiredRole 默认 admin：令牌角色须为 admin。）
	gotAuth = "sentinel"
	resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/ai/proxy/docker:vllm-a/v1/models", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if gotAuth != "" {
		t.Fatalf("caller Authorization leaked upstream: %q", gotAuth)
	}
	// 作用域外服务 403。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/proxy/docker:vllm-b/v1/models", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusForbidden)

	// 计数：两个服务各 1 次（作用域内请求 + 越权探测也计数）。
	srv.aiIPStats.persist()

	// 2. ip-stats 受限令牌：缺省 service_id 仅保留作用域内服务（docker:vllm-a）。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var stats protocol.AIIPStatsResponse
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode ip-stats: %v", err)
	}
	if stats.TotalIPs != 1 {
		t.Fatalf("expected only in-scope service IPs, got %+v", stats)
	}
	// service_id 越权 403。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats?service_id=docker:vllm-b", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusForbidden)
	// node_id 越权 403。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats?node_id=node-b", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusForbidden)
}

// TestAIProxyCollidingServiceIDsNodeQualified 验证 P0-02：发现类服务 ID
// （docker:vllm-main）在 node-a 与 node-b 上碰撞：
//  1. 歧义未消解（无 node_id）→ 400；带 node_id → 精确解析到对应节点端点；
//  2. 受限令牌（node_ids=[node-a]）代理：node-a 实例 200、node-b 实例 403，
//     同一 service_id 无法跨节点越权；
//  3. IP 统计按节点限定键 nodeID|serviceID 分账：受限令牌聚合视图只见 node-a
//     计数，service_id+node_id 明细同理，跨节点不混计不泄露。
func TestAIProxyCollidingServiceIDsNodeQualified(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatalf("NewConsoleAuth: %v", err)
	}
	for _, n := range []NodeRecord{
		{ID: "node-a", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "gpu-a"}, Meta: NodeMeta{Group: "lab"}},
		{ID: "node-b", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "gpu-b"}, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := store.SaveNode(&n); err != nil {
			t.Fatalf("SaveNode: %v", err)
		}
	}

	// 两个节点各自的 upstream 以响应体标记身份（A/B），验证精确路由。
	mkUpstream := func(marker string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"node":"` + marker + `"}`))
		}))
	}
	upA, upB := mkUpstream("A"), mkUpstream("B")
	defer upA.Close()
	defer upB.Close()

	svcRec := func(endpoint string) protocol.AIServiceRecord {
		return protocol.AIServiceRecord{
			ID: "docker:vllm-main", Name: "vllm-main", Engine: "vllm", Role: "inference",
			Source: "docker", Status: "healthy", Port: 8000, Endpoint: endpoint, APIType: "openai",
		}
	}
	exec := &proxyIPStatsExecutor{
		handlers: map[string]func(req protocol.CommandRequest) (*protocol.CommandResponse, error){
			"node-a": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
					CollectedAtUnix: time.Now().Unix(), Services: []protocol.AIServiceRecord{svcRec(upA.URL)},
				}}}, nil
			},
			"node-b": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
					CollectedAtUnix: time.Now().Unix(), Services: []protocol.AIServiceRecord{svcRec(upB.URL)},
				}}}, nil
			},
		},
	}
	hub := NewHub(store, nil)
	srv := NewServerWithExecutor(Config{DataDir: dir, ConsoleAuth: auth}, store, hub, exec, nil)
	t.Cleanup(func() { _ = srv.Close() })
	srv.AIMonitor().PollAll(context.Background())
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	admin := patScopeLogin(t, ts)
	scoped := patCreateToken(t, ts, admin, `{"name":"collide","role":"admin","ttl_days":7,"policy":{"permissions":["ai.read"],"groups":[],"node_ids":["node-a"]}}`)

	// 1. 歧义未消解 → 400（无限制 Cookie 会话同样要求消歧）。
	resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/ai/proxy/docker:vllm-main/v1/models", "", admin)
	patRequireStatus(t, resp, raw, http.StatusBadRequest)
	if !strings.Contains(raw, "node-a") || !strings.Contains(raw, "node-b") {
		t.Fatalf("unrestricted ambiguity must list all candidate nodes, got %s", raw)
	}
	// P2-04（R8-B）：受限令牌（node_ids=[node-a]）的歧义 400 只列作用域内候选
	// 节点——作用域外 node-b 不得借错误消息泄露。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/proxy/docker:vllm-main/v1/models", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusBadRequest)
	if strings.Contains(raw, "node-b") {
		t.Fatalf("scoped ambiguity leaked out-of-scope node, got %s", raw)
	}
	if !strings.Contains(raw, "node-a") {
		t.Fatalf("scoped ambiguity must list in-scope candidate node-a, got %s", raw)
	}

	// node_id 消歧 → 精确转发到对应节点端点。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/proxy/docker:vllm-main/v1/models?node_id=node-a", "", admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if !strings.Contains(raw, `"node":"A"`) {
		t.Fatalf("expected node-a upstream, got %s", raw)
	}
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/proxy/docker:vllm-main/v1/models?node_id=node-b", "", admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if !strings.Contains(raw, `"node":"B"`) {
		t.Fatalf("expected node-b upstream, got %s", raw)
	}

	// 2. 受限令牌（node_ids=[node-a]）：node-a 实例 200，node-b 实例 403。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/proxy/docker:vllm-main/v1/models?node_id=node-a", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if !strings.Contains(raw, `"node":"A"`) {
		t.Fatalf("scoped token expected node-a upstream, got %s", raw)
	}
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/proxy/docker:vllm-main/v1/models?node_id=node-b", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusForbidden)

	// 计数：node-a 实例 2 次（admin + scoped），node-b 实例 2 次（admin + 被拒的
	// scoped 越权探测——计数先于授权，越权探测同样计数）。
	// 全部来自 127.0.0.1（httptest 客户端），按节点限定键分账。

	// 3a. 受限令牌聚合视图：只见 node-a 的 2 次计数。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var stats protocol.AIIPStatsResponse
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode ip-stats: %v", err)
	}
	if stats.TotalReqs != 2 {
		t.Fatalf("scoped aggregate must only see node-a counts (2), got %+v", stats)
	}

	// 3b. 受限令牌明细：node_id=node-a → 2；node_id=node-b → 403。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats?service_id=docker:vllm-main&node_id=node-a", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode ip-stats detail: %v", err)
	}
	if stats.TotalReqs != 2 {
		t.Fatalf("scoped detail node-a expected 2 requests, got %+v", stats)
	}
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats?service_id=docker:vllm-main&node_id=node-b", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusForbidden)

	// 3c. 无限制明细：node_id=node-b 只见 node-b 的 2 次计数（不混入 node-a）。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats?service_id=docker:vllm-main&node_id=node-b", "", admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode ip-stats detail b: %v", err)
	}
	if stats.TotalReqs != 2 {
		t.Fatalf("unrestricted detail node-b expected 2 requests, got %+v", stats)
	}

	// 3d. 无限制聚合：两节点合计 4 次。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats", "", admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode merged: %v", err)
	}
	if stats.TotalReqs != 4 {
		t.Fatalf("unrestricted aggregate expected 4 requests, got %+v", stats)
	}

	// 3e. 持久化分账：两个节点限定键各自独立。
	srv.aiIPStats.persist()
	rawFile, err := os.ReadFile(filepath.Join(dir, "ai-ip-stats.json"))
	if err != nil {
		t.Fatalf("read ip-stats file: %v", err)
	}
	var doc aiIPStatsFileDoc
	if err := json.Unmarshal(rawFile, &doc); err != nil {
		t.Fatalf("decode ip-stats file: %v", err)
	}
	if doc.Services["node-a|docker:vllm-main"]["127.0.0.1"].Requests != 2 {
		t.Fatalf("node-a stats wrong: %+v", doc.Services["node-a|docker:vllm-main"])
	}
	if doc.Services["node-b|docker:vllm-main"]["127.0.0.1"].Requests != 2 {
		t.Fatalf("node-b stats wrong: %+v", doc.Services["node-b|docker:vllm-main"])
	}
}

// TestAIIPStatsLegacyBareKeyHiddenFromScopedPAT 验证 P1-01：旧式裸键（无节点
// 归属的历史统计）在受限令牌下一律排除——裸键可能混有其他节点的历史客户端 IP
// 计数，无法独立确立归属即不展示：
//   - 碰撞服务 ID（node-a/node-b 双候选）：受限令牌仅见自己节点的限定键计数；
//   - 单候选服务：受限令牌同样排除裸键；无限制令牌仍纳入；
//   - 缺省 service_id 聚合视图：裸键 fail-closed 丢弃。
func TestAIIPStatsLegacyBareKeyHiddenFromScopedPAT(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatalf("NewConsoleAuth: %v", err)
	}
	for _, n := range []NodeRecord{
		{ID: "node-a", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "gpu-a"}, Meta: NodeMeta{Group: "lab"}},
		{ID: "node-b", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "gpu-b"}, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := store.SaveNode(&n); err != nil {
			t.Fatalf("SaveNode: %v", err)
		}
	}

	mkUpstream := func(marker string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"node":"` + marker + `"}`))
		}))
	}
	upA, upB := mkUpstream("A"), mkUpstream("B")
	defer upA.Close()
	defer upB.Close()

	svcRec := func(id, endpoint string) protocol.AIServiceRecord {
		return protocol.AIServiceRecord{
			ID: id, Name: id, Engine: "vllm", Role: "inference",
			Source: "docker", Status: "healthy", Port: 8000, Endpoint: endpoint, APIType: "openai",
		}
	}
	exec := &proxyIPStatsExecutor{
		handlers: map[string]func(req protocol.CommandRequest) (*protocol.CommandResponse, error){
			"node-a": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
					CollectedAtUnix: time.Now().Unix(), Services: []protocol.AIServiceRecord{
						svcRec("docker:vllm-main", upA.URL), svcRec("docker:vllm-solo", upA.URL),
					},
				}}}, nil
			},
			"node-b": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
					CollectedAtUnix: time.Now().Unix(), Services: []protocol.AIServiceRecord{svcRec("docker:vllm-main", upB.URL)},
				}}}, nil
			},
		},
	}
	hub := NewHub(store, nil)
	srv := NewServerWithExecutor(Config{DataDir: dir, ConsoleAuth: auth}, store, hub, exec, nil)
	t.Cleanup(func() { _ = srv.Close() })
	srv.AIMonitor().PollAll(context.Background())

	// 遗留混合归属统计：裸键记录来自他节点的历史流量（旧形态无法区分归属），
	// 另有节点限定键供作用域内对照。
	now := time.Now()
	mkSeries := func(nodeID, serviceID, ip string) aiIPSeriesKey {
		return aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceProxy, IP: ip}
	}
	mkLegacy := func(reqs uint64) *aiIPSeries {
		return &aiIPSeries{Requests: reqs, LastSeen: now.Unix(), Approximate: true, Legacy: true, UpdatedAt: now.Unix(), Minute: map[int64]aiIPBucketCounts{}, Hour: map[int64]aiIPBucketCounts{}}
	}
	srv.aiIPStats.mu.Lock()
	srv.aiIPStats.data[mkSeries("", "docker:vllm-main", "10.9.9.9")] = mkLegacy(42)
	srv.aiIPStats.data[mkSeries("", "docker:vllm-main", "10.8.8.8")] = mkLegacy(7)
	srv.aiIPStats.data[mkSeries("node-a", "docker:vllm-main", "10.0.0.1")] = mkLegacy(5)
	srv.aiIPStats.data[mkSeries("node-b", "docker:vllm-main", "10.0.0.2")] = mkLegacy(3)
	// 单候选服务的裸键历史（该服务当前只在 node-a 快照中存在）。
	srv.aiIPStats.data[mkSeries("", "docker:vllm-solo", "10.7.7.7")] = mkLegacy(11)
	srv.aiIPStats.mu.Unlock()

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	admin := patScopeLogin(t, ts)
	scoped := patCreateToken(t, ts, admin, `{"name":"legacy-bare","role":"admin","ttl_days":7,"policy":{"permissions":["ai.read"],"groups":[],"node_ids":["node-a"]}}`)

	// 1. 碰撞服务 ID 明细（无 node_id）：受限令牌仅见 node-a 限定键的 10.0.0.1，
	//    裸键（10.9.9.9 / 10.8.8.8）与 node-b 限定键全部排除。
	resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats?service_id=docker:vllm-main", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	var stats protocol.AIIPStatsResponse
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode ip-stats: %v", err)
	}
	if stats.TotalIPs != 1 || len(stats.Stats) != 1 || stats.Stats[0].IP != "10.0.0.1" || stats.Stats[0].Requests != 5 {
		t.Fatalf("scoped detail must exclude legacy bare keys, got %+v", stats)
	}

	// 2. 受限令牌聚合视图：裸键 fail-closed；node-b 属 prod 分组而令牌无分组
	//    授权（node_ids=[node-a]），其限定键同样排除——仅见 node-a 的 5 次。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode merged: %v", err)
	}
	if stats.TotalReqs != 5 {
		t.Fatalf("scoped aggregate must exclude bare keys and out-of-scope node-b (expect 5), got %+v", stats)
	}

	// 3. 单候选服务明细：受限令牌排除裸键（10.7.7.7）→ 空集（非 403：候选
	//    归属 node-a 在作用域内）；无限制令牌纳入裸键。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats?service_id=docker:vllm-solo", "", nil, scoped)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode solo scoped: %v", err)
	}
	if stats.TotalIPs != 0 {
		t.Fatalf("scoped solo detail must exclude legacy bare key, got %+v", stats)
	}
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats?service_id=docker:vllm-solo", "", admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode solo admin: %v", err)
	}
	if stats.TotalIPs != 1 || stats.Stats[0].IP != "10.7.7.7" {
		t.Fatalf("unrestricted solo detail must include bare key, got %+v", stats)
	}

	// 4. 无限制明细（碰撞服务，双候选）：裸键按单候选规则排除（多候选无法
	//    归属），仅见两节点限定键共 2 个 IP。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/ai/ip-stats?service_id=docker:vllm-main", "", admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode admin detail: %v", err)
	}
	if stats.TotalIPs != 2 {
		t.Fatalf("unrestricted multi-candidate detail must exclude bare key, got %+v", stats)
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
	defer func() { _ = srv.Close() }()
	defer func() { _ = store.Close() }()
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
