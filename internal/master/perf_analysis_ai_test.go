package master

// S5 · perf-analysis AI 证据接线与 PAT 隔离测试：
//   - metrics.read（无 ai.read）受限令牌不得借诊断获得任何 AI 证据/严重度；
//   - 管理员预热缓存后，受限令牌读取同一缓存得到正确过滤副本（缓存本体不被污染）；
//   - alerts.read 缺失剔除「告警事件 」佐证行；
//   - 多个并发诊断请求（在途采集）全部安全完成（多等待方完成通道）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// s5PerfExec 对 perf_deep_snapshot 返回平台支持快照（可注入延迟），其余动作失败。
type s5PerfExec struct {
	mu    sync.Mutex
	delay time.Duration
	snapN int
}

func (e *s5PerfExec) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	e.mu.Lock()
	d := e.delay
	e.mu.Unlock()
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if req.Action == protocol.ActionPerfDeepSnapshot {
		e.mu.Lock()
		e.snapN++
		e.mu.Unlock()
		snap := protocol.PerfSnapshot{PlatformSupported: true, CollectedAtUnix: time.Now().Unix()}
		raw, _ := json.Marshal(snap)
		var data map[string]any
		_ = json.Unmarshal(raw, &data)
		return &protocol.CommandResponse{OK: true, Data: data}, nil
	}
	return &protocol.CommandResponse{OK: false, Error: "节点不支持该动作"}, nil
}
func (e *s5PerfExec) HasSession(nodeID string) bool { return true }
func (e *s5PerfExec) ActiveCount() int              { return 1 }

func (e *s5PerfExec) snapCalls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapN
}

// s5InjectGatewayHistory 注入一个 5 分钟窗口错误率骤升的网关序列与同期高显存观测。
func s5InjectGatewayHistory(t *testing.T, srv *Server) {
	t.Helper()
	now := time.Now().Unix()
	var fine []aiHistSample
	// S1 共享聚合语义：每条采样携带归档期算好的窗口增量（GatewayValid/Requests/Errors）。
	// 基线窗口 [now-600, now-300)：20 采样 × 5 请求 0.05 错误 → 100 请求 1 错误（1%）。
	// 当前窗口 [now-300, now)：20 采样 × 10 请求 2 错误 → 200 请求 40 错误（20%）。
	for i := 0; i < 20; i++ {
		fine = append(fine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 5, GatewayErrors: 0.05})
	}
	for j := 0; j < 20; j++ {
		fine = append(fine, aiHistSample{T: now - 300 + int64(j)*15, Valid: true, GatewayValid: true, GatewayRequests: 10, GatewayErrors: 2})
	}
	srv.aiMonitor.history.mu.Lock()
	srv.aiMonitor.history.data["n1|manual:gw-1"] = &aiHistorySeries{
		NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "DeepSeek Gateway", UpdatedAt: now,
		Fine: fine,
	}
	srv.aiMonitor.history.mu.Unlock()
	srv.aiMonitor.accelHistory.record("n1", []protocol.GPUDynamicMetric{
		{Vendor: "nvidia", Index: 0, BDF: "0000:aa:00.0", MemUsedMB: 62000, MemTotalMB: 64000, TempC: 70},
		{Vendor: "nvidia", Index: 1, BDF: "0000:ab:00.0", MemUsedMB: 61952, MemTotalMB: 64000, TempC: 72},
	}, now, false)
}

func s5PerfEnv(t *testing.T, delay time.Duration) (*Server, *httptest.Server, *s5PerfExec) {
	t.Helper()
	exec := &s5PerfExec{delay: delay}
	srv, ts, _ := patScopeTestServer(t, exec)
	if err := srv.store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.SaveNode(&NodeRecord{ID: "n2", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h2"}}); err != nil {
		t.Fatal(err)
	}
	return srv, ts, exec
}

func s5HasAIFinding(raw string) (bool, string) {
	var rep protocol.PerfAnalysisReport
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		return false, err.Error()
	}
	for _, f := range rep.Findings {
		if f.Category == "ai" {
			return true, rep.OverallSeverity
		}
	}
	return false, rep.OverallSeverity
}

// metrics.read 无 ai.read：诊断结果不得含任何 AI 证据；有 ai.read 则含。
func TestPerfAnalysisPATIsolationAI(t *testing.T) {
	srv, ts, _ := s5PerfEnv(t, 0)
	s5InjectGatewayHistory(t, srv)
	admin := patScopeLogin(t, ts)

	metricsTok := patCreateToken(t, ts, admin, `{"name":"m","role":"viewer","ttl_days":7,"policy":{"permissions":["metrics.read"],"groups":[],"node_ids":["n1"]}}`)
	aiTok := patCreateToken(t, ts, admin, `{"name":"ma","role":"viewer","ttl_days":7,"policy":{"permissions":["metrics.read","ai.read"],"groups":[],"node_ids":["n1"]}}`)

	// 无 ai.read：200 但无 ai finding。
	resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/nodes/n1/perf-analysis", "", nil, metricsTok)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if has, sev := s5HasAIFinding(raw); has {
		t.Fatalf("metrics.read-only token must not see AI findings (sev=%s): %s", sev, raw)
	}
	// 有 ai.read：含 ai finding（骤升 + 高显存 → warning）。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/nodes/n1/perf-analysis?refresh=1", "", nil, aiTok)
	patRequireStatus(t, resp, raw, http.StatusOK)
	has, sev := s5HasAIFinding(raw)
	if !has || sev != "warning" {
		t.Fatalf("expected ai warning finding, has=%v sev=%s: %s", has, sev, raw)
	}
	// 越权节点 403。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/nodes/n2/perf-analysis", "", nil, metricsTok)
	patRequireStatus(t, resp, raw, http.StatusForbidden)
	_ = admin
}

// 管理员预热缓存（完整报告含 AI finding），受限 PAT 读同一新鲜缓存得到过滤副本，
// 且缓存本体不被就地修改。
func TestPerfAnalysisCachedReportFilteredForPAT(t *testing.T) {
	srv, ts, _ := s5PerfEnv(t, 0)
	s5InjectGatewayHistory(t, srv)
	admin := patScopeLogin(t, ts)
	metricsTok := patCreateToken(t, ts, admin, `{"name":"m2","role":"viewer","ttl_days":7,"policy":{"permissions":["metrics.read"],"groups":[],"node_ids":["n1"]}}`)

	// 管理员首次采集并写入缓存。
	resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/nodes/n1/perf-analysis", "", admin)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if has, _ := s5HasAIFinding(raw); !has {
		t.Fatalf("admin report must contain ai finding: %s", raw)
	}
	// 受限 PAT 命中新鲜缓存：无 ai finding。
	resp, raw = patDoJSONBody(t, ts, "GET", "/api/v1/nodes/n1/perf-analysis", "", nil, metricsTok)
	patRequireStatus(t, resp, raw, http.StatusOK)
	if has, _ := s5HasAIFinding(raw); has {
		t.Fatalf("cached report leaked ai findings to metrics.read token: %s", raw)
	}
	// 缓存本体仍含完整 AI finding（未被过滤副本污染）。
	srv.perfMu.Lock()
	cached := srv.perfCache["n1"]
	srv.perfMu.Unlock()
	if cached == nil {
		t.Fatal("cache empty")
	}
	found := false
	for _, f := range cached.Findings {
		if f.Category == "ai" {
			found = true
		}
	}
	if !found {
		t.Fatal("cache report lost ai findings")
	}
}

// 多个并发诊断请求在采集在途时全部安全完成（多等待方完成通道）。
func TestPerfAnalysisConcurrentWaiters(t *testing.T) {
	_, ts, exec := s5PerfEnv(t, 400*time.Millisecond)
	admin := patScopeLogin(t, ts)
	tok := patCreateToken(t, ts, admin, `{"name":"cw","role":"viewer","ttl_days":7,"policy":{"permissions":["metrics.read"],"groups":[],"node_ids":["n1"]}}`)
	var wg sync.WaitGroup
	statuses := make([]int, 6)
	bodies := make([]string, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, raw := patDoJSONBody(t, ts, "GET", "/api/v1/nodes/n1/perf-analysis", "", nil, tok)
			statuses[i] = resp.StatusCode
			bodies[i] = raw
		}(i)
	}
	wg.Wait()
	for i := range statuses {
		if statuses[i] != http.StatusOK {
			t.Fatalf("waiter %d got %d body=%s", i, statuses[i], bodies[i])
		}
		var rep protocol.PerfAnalysisReport
		if err := json.Unmarshal([]byte(bodies[i]), &rep); err != nil || rep.NodeID != "n1" {
			t.Fatalf("waiter %d bad body: %s (%v)", i, bodies[i], err)
		}
	}
	// 防重入：在途等待期间快照动作只派发一次。
	if n := exec.snapCalls(); n != 1 {
		t.Fatalf("expected exactly 1 snapshot dispatch, got %d", n)
	}
}

// P1-21 回归：并发调用方在「无在途任务」判定与任务注册之间不得有竞态窗口。
// 16 个 refresh=1 请求经同一起跑线同时放行：原子注册后快照动作只能派发一次，
// 全部请求拿到 200。旧实现在两次锁获取之间允许重复派发并互相覆盖注册任务。
func TestPerfAnalysisAtomicFlightRegistration(t *testing.T) {
	_, ts, exec := s5PerfEnv(t, 300*time.Millisecond)
	admin := patScopeLogin(t, ts)
	tok := patCreateToken(t, ts, admin, `{"name":"ar","role":"viewer","ttl_days":7,"policy":{"permissions":["metrics.read"],"groups":[],"node_ids":["n1"]}}`)
	const n = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	statuses := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resp, _ := patDoJSONBody(t, ts, "GET", "/api/v1/nodes/n1/perf-analysis?refresh=1", "", nil, tok)
			statuses[i] = resp.StatusCode
		}(i)
	}
	close(start)
	wg.Wait()
	for i := range statuses {
		if statuses[i] != http.StatusOK {
			t.Fatalf("requester %d got %d", i, statuses[i])
		}
	}
	if nSnap := exec.snapCalls(); nSnap != 1 {
		t.Fatalf("expected exactly 1 snapshot dispatch, got %d", nSnap)
	}
}

// R2-P1-01 回归：节点离线且无缓存时，并发请求必须全部安全完成。首个调用方注册
// 任务后走 503 退出路径；已拿到该任务的并发等待方必须被完成例程（关闭 done）唤醒，
// 绝不阻塞到自身请求上下文取消。旧实现只删除任务不关闭 done，等待方会挂死。
// 客户端 5s 超时 + 同一起跑线放行：任何等待方阻塞都会以客户端超时失败。
func TestPerfAnalysisOfflineNoCacheConcurrentWaiters(t *testing.T) {
	srv, ts, exec := s5PerfEnv(t, 0)
	if err := srv.store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOffline, Host: protocol.HostSummary{Hostname: "h1"}}); err != nil {
		t.Fatal(err)
	}
	admin := patScopeLogin(t, ts)
	tok := patCreateToken(t, ts, admin, `{"name":"oc","role":"viewer","ttl_days":7,"policy":{"permissions":["metrics.read"],"groups":[],"node_ids":["n1"]}}`)
	client := &http.Client{Timeout: 5 * time.Second}
	const n = 12
	start := make(chan struct{})
	type res struct {
		status int
		err    error
	}
	results := make(chan res, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/nodes/n1/perf-analysis", nil)
			if err != nil {
				results <- res{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := client.Do(req)
			if err != nil {
				results <- res{err: err}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			results <- res{status: resp.StatusCode}
		}()
	}
	close(start)
	doneCh := make(chan struct{})
	go func() { wg.Wait(); close(doneCh) }()
	select {
	case <-doneCh:
	case <-time.After(15 * time.Second):
		t.Fatal("offline no-cache concurrent waiters blocked (done channel never closed)")
	}
	for i := 0; i < n; i++ {
		r := <-results
		if r.err != nil {
			t.Fatalf("requester %d blocked/timed out: %v", i, r.err)
		}
		// 采集者退出路径返回 503；已注册任务的等待方拿到 nil 结果返回 502。
		if r.status != http.StatusServiceUnavailable && r.status != http.StatusBadGateway {
			t.Fatalf("requester %d: expected 503/502, got %d", i, r.status)
		}
	}
	srv.perfMu.Lock()
	nFlight := len(srv.perfFlight)
	srv.perfMu.Unlock()
	if nFlight != 0 {
		t.Fatalf("perfFlight not drained after offline no-cache exit: %d", nFlight)
	}
	if nSnap := exec.snapCalls(); nSnap != 0 {
		t.Fatalf("offline node must not dispatch snapshot, got %d", nSnap)
	}
}

// perfReportForPAT 单元：alerts.read 缺失剔除告警佐证行；ai.read 缺失剔除 ai finding
// 并重算 overall_severity；无限制令牌原样返回。
func TestPerfReportForPATFiltering(t *testing.T) {
	resolved := int64(1700000000)
	rep := &protocol.PerfAnalysisReport{
		NodeID: "n1",
		Findings: []protocol.DiagFinding{
			{ID: "ai_gateway_accelerator_pressure:gw-1", Category: "ai", Severity: "warning", Title: "t", Summary: "s",
				Evidence: []string{"当前窗口 20/200", "告警事件 ev-1（节点温度过高）佐证同期加速卡高温"},
				Culprits: []string{"gw"}, Suggestions: []string{}},
			{ID: "cpu_aggregate_saturated", Category: "cpu", Severity: "critical", Title: "t2", Summary: "s2",
				Evidence: []string{"busy_pct=95.0"}, Culprits: []string{}, Suggestions: []string{}},
		},
		OverallSeverity: "critical",
	}
	noAI := &TokenPolicy{Permissions: []string{PermMetricsRead}}
	out := perfReportForPAT(rep, tokenPolicyScope{policy: noAI})
	if len(out.Findings) != 1 || out.Findings[0].Category != "cpu" {
		t.Fatalf("ai finding must be dropped without ai.read: %+v", out.Findings)
	}
	// 仅 cpu critical 保留 → overall 仍 critical。
	if out.OverallSeverity != "critical" {
		t.Fatalf("overall severity wrong: %q", out.OverallSeverity)
	}
	// 有 ai.read 无 alerts.read：ai finding 保留但告警佐证行被剔除。
	noAlerts := &TokenPolicy{Permissions: []string{PermMetricsRead, PermAIRead}}
	out2 := perfReportForPAT(rep, tokenPolicyScope{policy: noAlerts})
	if len(out2.Findings) != 2 {
		t.Fatalf("expected both findings, got %+v", out2.Findings)
	}
	for _, e := range out2.Findings[0].Evidence {
		if strings.HasPrefix(e, "告警事件 ") {
			t.Fatalf("alert evidence line must be stripped: %q", e)
		}
	}
	if !strings.Contains(out2.Findings[0].Evidence[0], "当前窗口") {
		t.Fatalf("non-alert evidence must survive: %v", out2.Findings[0].Evidence)
	}
	// 原报告不被就地修改。
	if len(rep.Findings[0].Evidence) != 2 {
		t.Fatalf("source report mutated: %v", rep.Findings[0].Evidence)
	}
	// 无限制令牌原样返回。
	if got := perfReportForPAT(rep, tokenPolicyScope{}); got != rep {
		t.Fatal("unscoped token must get original report pointer")
	}
	_ = resolved
}
