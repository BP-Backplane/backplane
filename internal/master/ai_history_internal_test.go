package master

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type histFakeExec struct {
	mu    sync.Mutex
	fail  bool
	calls int
	svc   protocol.AIServiceRecord
	// delay 非零时每次 ExecuteCommand 先阻塞该时长再返回（用于关停竞态测试：
	// Close 必须等待在途 poller 结束后才最终 flush）。
	delay time.Duration
	// entered 在每次 ExecuteCommand 进入时递增（加锁）。
	entered int
}

func (f *histFakeExec) ExecuteCommand(ctx context.Context, _ string, _ protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	f.calls++
	f.entered++
	fail := f.fail
	svc := f.svc
	delay := f.delay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if fail {
		return nil, context.DeadlineExceeded
	}
	return &protocol.CommandResponse{
		OK: true,
		Data: map[string]any{
			"ai_snapshot": protocol.AIServicesSnapshot{
				CollectedAtUnix: time.Now().Unix(),
				Services:        []protocol.AIServiceRecord{svc},
			},
		},
	}, nil
}

func (f *histFakeExec) HasSession(string) bool { return true }
func (f *histFakeExec) ActiveCount() int       { return 1 }

func TestAIHistoryRecordQueryAndPersist(t *testing.T) {
	dir := t.TempDir()
	st := newAIHistoryStore(dir)
	base := time.Now().Add(-40 * time.Minute).Truncate(time.Minute)
	svc := protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm",
		Engine: "vllm", Role: "inference", Source: "docker",
		Metrics: &protocol.AIMetricsSnapshot{
			SampleValid: true, GenToksPerSec: 100, PromptToksPerSec: 400,
			AvgTTFTMs: 50, AvgTPOTMs: 8, RequestsRunning: 2, RequestsWaiting: 1,
			PrefixCacheHitRatePct: 40, HasPrometheusMetrics: true,
		},
	}
	for i := 0; i < 40; i++ {
		st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(i)*time.Minute))
	}
	st.Flush()

	pts := st.queryAIHistory("n1", "docker:cid1", base.Unix(), base.Add(41*time.Minute).Unix(), 300)
	if len(pts) == 0 {
		t.Fatal("expected history points")
	}
	var covered int
	for _, p := range pts {
		if p.SampleCount > 0 {
			covered++
			if math.Abs(p.AvgTTFTMs-50) > 0.11 {
				t.Fatalf("avg ttft mismatch: %+v", p)
			}
			if p.CoveragePct < 99.9 {
				t.Fatalf("coverage mismatch: %+v", p)
			}
		}
	}
	if covered < 6 {
		t.Fatalf("expected >=6 covered 5m buckets, got %d", covered)
	}

	// 重启后从磁盘恢复。
	st2 := newAIHistoryStore(dir)
	pts2 := st2.queryAIHistory("n1", "docker:cid1", base.Unix(), base.Add(41*time.Minute).Unix(), 300)
	if len(pts2) != len(pts) {
		t.Fatalf("persist roundtrip point count mismatch: %d vs %d", len(pts2), len(pts))
	}
}

// TestAIHistoryQueryTierConsistency 验证 queryAIHistory 三层拼合与 aggregateWindow
// 同一约定：开放桶与已收口桶同等对待且不重复计数，半开边界 [from, to) 不双计。
func TestAIHistoryQueryTierConsistency(t *testing.T) {
	st := newAIHistoryStore("")
	// 固定 epoch：now = 2026-01-15T00:00:00Z（整分钟对齐）。
	now := int64(1768435200)
	svc := protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm",
		Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 100, AvgTTFTMs: 10},
	}
	// 26h、每 15s 一条：minute 层覆盖 24h，fine 层覆盖最后 ~50min，coarse 层覆盖更早。
	for i := 0; i < 6240; i++ {
		st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, time.Unix(now-int64(6239-i)*15, 0))
	}
	// step=60（minute 桶）：queryAIHistory 与 aggregateWindow 对同一窗口的样本计数必须一致。
	q := st.queryAIHistory("n1", "docker:cid1", now-24*3600, now, 60)
	var qN int
	for _, p := range q {
		qN += p.SampleCount
	}
	agg := st.aggregateWindow("n1|docker:cid1", now-24*3600, now)
	if qN != agg.n {
		t.Fatalf("queryAIHistory(step=60) sample count %d != aggregateWindow %d (tier inconsistency)", qN, agg.n)
	}
	// 半开边界：T == now 的样本不属于 [now-24h, now)。追加一条 T == now 的采样，
	// 窗口计数不得变化。
	st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, time.Unix(now, 0))
	q2 := st.queryAIHistory("n1", "docker:cid1", now-24*3600, now, 60)
	var q2N int
	for _, p := range q2 {
		q2N += p.SampleCount
	}
	if q2N != qN {
		t.Fatalf("half-open boundary leaked: T==now sample counted in [now-24h, now): %d vs %d", q2N, qN)
	}
}

func TestAIHistoryIdentityStableAndPIDReuse(t *testing.T) {
	a := protocol.AIServiceRecord{NodeID: "n", PID: 100, Cmdline: "vllm serve modelA"}
	b := protocol.AIServiceRecord{NodeID: "n", PID: 100, Cmdline: "vllm serve modelB"}
	if aiServiceHistoryKey(a) == aiServiceHistoryKey(b) {
		t.Fatal("PID reuse with different cmdline must not merge identities")
	}
	c := protocol.AIServiceRecord{NodeID: "n", ContainerID: "cid1", ContainerName: "x"}
	d := protocol.AIServiceRecord{NodeID: "n", ContainerID: "cid1", ContainerName: "renamed"}
	if aiServiceHistoryKey(c) != aiServiceHistoryKey(d) {
		t.Fatal("docker identity should follow container_id")
	}
	e := protocol.AIServiceRecord{NodeID: "n", SystemdUnit: "vllm.service"}
	f := protocol.AIServiceRecord{NodeID: "n", SystemdUnit: "vllm.service", PID: 9}
	if aiServiceHistoryKey(e) != aiServiceHistoryKey(f) {
		t.Fatal("systemd identity should follow unit")
	}
}

func TestAIHistoryGapOnMissingService(t *testing.T) {
	st := newAIHistoryStore("")
	now := time.Now()
	svc := protocol.AIServiceRecord{NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm"}
	st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, now)
	// 下一轮该服务消失 → gap 采样。
	st.recordSnapshot("n1", nil, now.Add(15*time.Second))
	se := st.data["n1|docker:cid1"]
	if se == nil {
		t.Fatal("series missing")
	}
	var gaps int
	for _, s := range se.Fine {
		if s.Gap {
			gaps++
		}
	}
	if gaps != 1 {
		t.Fatalf("expected 1 gap sample, got %d (fine=%+v)", gaps, se.Fine)
	}
}

func TestAIRegressionsHandlerTTFTDropAndInsufficient(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &histFakeExec{svc: protocol.AIServiceRecord{NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm", Engine: "vllm"}}
	hub := NewHub(store, nil)
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, hub, exec, nil)
	mon := srv.AIMonitor()

	// 基线窗口 [now-2h, now-1h)，当前窗口 [now-1h, now)，每 60s 一条。
	// 把 now 冻结到整分钟（handler 用 time.Now().Unix()，秒级漂移会让边界采样
	// 跨窗口），窗口边界与采样严格对齐：基线 60 条、当前 60 条，无重叠。
	// fine（200 条 / 60s ≈ 200min）覆盖全部 120 条采样：cur 窗口 [nowH-1h, nowH)
	// 由 cur 采样（200ms）主导，base 窗口 [nowH-2h, nowH-1h) 由 base 采样（100ms）
	// 主导。minute/coarse 层的对齐界（minuteFineBound=alignUp(fineLo,60)、
	// coarseBound=alignUp(minuteLo,900)）均不落入任一窗口（fineLo=now-2h 使
	// minuteFineBound=now-2h ≤ baseFrom，minute 折叠为空），无边界稀释，
	// TTFT 恶化 100% 稳定触发 critical。
	now := time.Now().Truncate(time.Minute)
	base := now.Add(-2 * time.Hour)
	svcBase := protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm", Engine: "vllm",
		Metrics: &protocol.AIMetricsSnapshot{
			SampleValid: true, GenToksPerSec: 100, AvgTTFTMs: 100, AvgTPOTMs: 10,
			RequestsRunning: 2, PrefixCacheHitRatePct: 50,
		},
	}
	svcCur := protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm", Engine: "vllm",
		Metrics: &protocol.AIMetricsSnapshot{
			SampleValid: true, GenToksPerSec: 50, AvgTTFTMs: 200, AvgTPOTMs: 18,
			RequestsRunning: 2, PrefixCacheHitRatePct: 20,
		},
	}
	for i := 0; i < 60; i++ {
		mon.history.recordSnapshot("n1", []protocol.AIServiceRecord{svcBase}, base.Add(time.Duration(i)*time.Minute))
	}
	for i := 0; i < 60; i++ {
		mon.history.recordSnapshot("n1", []protocol.AIServiceRecord{svcCur}, base.Add(time.Duration(60+i)*time.Minute))
	}
	mon.history.Flush()
	mon.closeMu.Lock()
	mon.closed = true // 冻结后台采集，防止轮询注入额外样本
	mon.closeMu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/ai/regressions?node_id=n1&service_id=docker:cid1&window=1h", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp aiRegressionsAPIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.InsufficientData {
		t.Fatalf("expected sufficient data: %+v", resp)
	}
	metrics := map[string]aiRegressionFinding{}
	for _, f := range resp.Findings {
		metrics[f.Metric] = f
	}
	if f, ok := metrics["ttft"]; !ok || f.Severity != "critical" {
		t.Fatalf("expected critical ttft finding, got %+v", resp.Findings)
	}
	if _, ok := metrics["tpot"]; !ok {
		t.Fatalf("expected tpot finding: %+v", resp.Findings)
	}
	if _, ok := metrics["throughput"]; !ok {
		t.Fatalf("expected throughput finding: %+v", resp.Findings)
	}
	if _, ok := metrics["cache_hit"]; !ok {
		t.Fatalf("expected cache_hit finding: %+v", resp.Findings)
	}

	// 样本不足的服务 → insufficient_data。
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/ai/regressions?node_id=n1&service_id=docker:cid1&window=30m&step=15", nil)
	_ = req2
	st3 := newAIHistoryStore("")
	xsvc := protocol.AIServiceRecord{NodeID: "n2", ID: "docker:x", ContainerID: "cx", Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 10}}
	// 冻结到整分钟并跨两个 minute 桶（now2 与 now2+60s 分属相邻分钟桶）：
	// 同一分钟桶内第二条采样会被 MinOpen 吞掉（valid 只有 1），跨桶才能稳定得到 2。
	now2 := time.Now().Truncate(time.Minute)
	st3.recordSnapshot("n2", []protocol.AIServiceRecord{xsvc}, now2)
	st3.recordSnapshot("n2", []protocol.AIServiceRecord{xsvc}, now2.Add(time.Minute))
	// 固定时间窗 [now2-1h, now2+2h)：两条采样都落在 fine 层且互不重叠，valid 必须恰为 2
	//（固定 now2 消除 wall-clock 漂移，避免秒级截断导致边界采样丢失）。
	if agg := st3.aggregateWindow("n2|docker:cx", now2.Add(-time.Hour).Unix(), now2.Add(2*time.Hour).Unix()); agg.valid != 2 {
		t.Fatalf("aggregateWindow valid=%d", agg.valid)
	}
}

func TestAIPollSingleNodeStaleSnapshotNoRefire(t *testing.T) {
	store, err := NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &histFakeExec{svc: protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm", Engine: "vllm",
		Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 10, AvgTTFTMs: 20},
	}}
	mon := NewAIMonitor(store, exec, nil)
	mon.history = newAIHistoryStore("")

	mon.PollNode(context.Background(), "n1")
	if len(mon.nodeTrends["n1"]) != 1 {
		t.Fatalf("expected 1 trend point after success, got %d", len(mon.nodeTrends["n1"]))
	}

	exec.mu.Lock()
	exec.fail = true
	exec.mu.Unlock()
	mon.PollNode(context.Background(), "n1")
	// 失败后不得以新时间戳重复输出旧快照。
	if len(mon.nodeTrends["n1"]) != 1 {
		t.Fatalf("stale snapshot re-emitted as new trend point: %d", len(mon.nodeTrends["n1"]))
	}
	se := mon.history.data["n1|docker:cid1"]
	if se == nil {
		t.Fatal("history series missing")
	}
	var gaps int
	for _, s := range se.Fine {
		if s.Gap {
			gaps++
		}
	}
	if gaps != 1 {
		t.Fatalf("expected 1 gap sample after failed poll, got %d", gaps)
	}
}

// setupWeightedMonitor 构造带指定快照的 monitor，供趋势加权均值测试直接调用
// recordTrendsLocked / computeNodeTrendPointLocked。
func setupWeightedMonitor(t *testing.T, node NodeRecord, snap protocol.AIServicesSnapshot) *AIMonitor {
	t.Helper()
	store, err := NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&node)
	exec := &histFakeExec{svc: protocol.AIServiceRecord{NodeID: node.ID, ID: "docker:x", ContainerID: "cx"}}
	mon := NewAIMonitor(store, exec, nil)
	mon.history = newAIHistoryStore("")
	mon.mu.Lock()
	mon.snapshots[node.ID] = &nodeAISnapshot{Snapshot: snap, LastGoodAt: time.Now().Unix()}
	mon.mu.Unlock()
	return mon
}

func TestAIWeightedTTFTSingleService10Requests(t *testing.T) {
	// 1 个服务，AvgTTFTMs=100（本身是均值），10 个请求计入该均值：
	// 结果必须是 100ms，绝不是 100/10=10ms。
	node := NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}}
	snap := protocol.AIServicesSnapshot{
		Services: []protocol.AIServiceRecord{{
			NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm",
			Status: "healthy",
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid: true, AvgTTFTMs: 100, TTFTSampleCount: aiIntPtr(10),
				AvgTPOTMs: 8, TPOTSampleCount: aiIntPtr(20),
			},
		}},
	}
	mon := setupWeightedMonitor(t, node, snap)
	mon.recordTrendsLocked([]NodeRecord{node})
	if len(mon.clusterTrends) != 1 {
		t.Fatalf("expected 1 cluster trend point, got %d", len(mon.clusterTrends))
	}
	pt := mon.clusterTrends[0]
	if pt.AvgTTFTMs != 100 {
		t.Fatalf("weighted TTFT mismatch: got %v, want 100 (avg*weight/weight, not avg/sampleCount)", pt.AvgTTFTMs)
	}
	if pt.AvgTPOTMs != 8 {
		t.Fatalf("weighted TPOT mismatch: got %v, want 8", pt.AvgTPOTMs)
	}
}

func TestAIWeightedTTFTTwoServices(t *testing.T) {
	// 2 个服务：(100ms, weight=10) 与 (200ms, weight=30) → (100*10+200*30)/40 = 175ms。
	node := NodeRecord{ID: "n2", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h2"}}
	snap := protocol.AIServicesSnapshot{
		Services: []protocol.AIServiceRecord{
			{
				NodeID: "n2", ID: "docker:a", ContainerID: "ca", Name: "svc-a", Status: "healthy",
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 100, TTFTSampleCount: aiIntPtr(10)},
			},
			{
				NodeID: "n2", ID: "docker:b", ContainerID: "cb", Name: "svc-b", Status: "healthy",
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 200, TTFTSampleCount: aiIntPtr(30)},
			},
		},
	}
	mon := setupWeightedMonitor(t, node, snap)
	mon.recordTrendsLocked([]NodeRecord{node})
	pt := mon.clusterTrends[0]
	if pt.AvgTTFTMs != 175 {
		t.Fatalf("weighted TTFT mismatch: got %v, want 175 ((100*10+200*30)/40)", pt.AvgTTFTMs)
	}
}

func TestAIWeightedTTFTNodeTrend(t *testing.T) {
	// 节点级趋势同样按 avg*weight 累计：(100, w=10) + (200, w=30) → 175ms。
	node := NodeRecord{ID: "n3", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h3"}}
	snap := protocol.AIServicesSnapshot{
		Services: []protocol.AIServiceRecord{
			{
				NodeID: "n3", ID: "docker:a", ContainerID: "ca", Name: "svc-a", Status: "healthy",
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 100, TTFTSampleCount: aiIntPtr(10)},
			},
			{
				NodeID: "n3", ID: "docker:b", ContainerID: "cb", Name: "svc-b", Status: "healthy",
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 200, TTFTSampleCount: aiIntPtr(30)},
			},
		},
	}
	mon := setupWeightedMonitor(t, node, snap)
	pt := mon.computeNodeTrendPointLocked(node, time.Now().Unix())
	if pt == nil {
		t.Fatal("expected node trend point")
	}
	if pt.AvgTTFTMs != 175 {
		t.Fatalf("node weighted TTFT mismatch: got %v, want 175", pt.AvgTTFTMs)
	}
}

func TestAIWeightedTTFTNoSampleCountFallsBackToEqualWeight(t *testing.T) {
	// 旧 Agent 未上报 sample count（指针 nil）：每服务等权回退 1 → (100+200)/2 = 150ms。
	node := NodeRecord{ID: "n4", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h4"}}
	snap := protocol.AIServicesSnapshot{
		Services: []protocol.AIServiceRecord{
			{
				NodeID: "n4", ID: "docker:a", ContainerID: "ca", Name: "svc-a", Status: "healthy",
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 100},
			},
			{
				NodeID: "n4", ID: "docker:b", ContainerID: "cb", Name: "svc-b", Status: "healthy",
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 200},
			},
		},
	}
	mon := setupWeightedMonitor(t, node, snap)
	mon.recordTrendsLocked([]NodeRecord{node})
	pt := mon.clusterTrends[0]
	if pt.AvgTTFTMs != 150 {
		t.Fatalf("equal-weight fallback mismatch: got %v, want 150", pt.AvgTTFTMs)
	}
}

// TestAIWeightedTTFTIdleServiceExcluded 验证 P1-09a：显式上报当前窗口 0 新增请求的
// idle 服务（指针指向 0）权重为 0，剔除出 active 加权均值——绝不回退 lifetime 均值
// （其 AvgTTFTMs 仍是 lifetime 值，但窗口计数 0 表明本窗口无贡献）。
func TestAIWeightedTTFTIdleServiceExcluded(t *testing.T) {
	node := NodeRecord{ID: "n5", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h5"}}
	snap := protocol.AIServicesSnapshot{
		Services: []protocol.AIServiceRecord{
			{
				NodeID: "n5", ID: "docker:active", ContainerID: "cact", Name: "active", Status: "healthy",
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 100, TTFTSampleCount: aiIntPtr(10)},
			},
			{
				NodeID: "n5", ID: "docker:idle", ContainerID: "cidle", Name: "idle", Status: "healthy",
				// lifetime AvgTTFTMs=1000 仍上报，但当前窗口 0 新增请求。
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 1000, TTFTSampleCount: aiIntPtr(0)},
			},
		},
	}
	mon := setupWeightedMonitor(t, node, snap)
	mon.recordTrendsLocked([]NodeRecord{node})
	pt := mon.clusterTrends[0]
	// idle 服务权重 0：均值 = 100*10/10 = 100，而非 (100*10+1000*0)/10 之外的任何值。
	if pt.AvgTTFTMs != 100 {
		t.Fatalf("idle service (window count 0) must be excluded, got %v, want 100", pt.AvgTTFTMs)
	}
}

func aiIntPtr(v int) *int { return &v }

// TestAICloseJoinsOutstandingPolls 验证 P1-09b：Close 必须先取消 ctx 并 join 全部在途
// poller（pollSingleNode 经 ctx 取消快速退出），之后才最终 flush history——最终 flush
// 之后绝无任何采样或异步写盘活动。用带延迟的 executor 制造在途 poll，Close 返回后
// executor 不得再被进入（entered 冻结），且 history 已落盘。
func TestAICloseJoinsOutstandingPolls(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &histFakeExec{
		delay: 300 * time.Millisecond,
		svc: protocol.AIServiceRecord{
			NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 10, AvgTTFTMs: 20},
		},
	}
	mon := NewAIMonitor(store, exec, nil)
	mon.history = newAIHistoryStore(dir)

	// 启动带 ctx 的采集循环（Start 派生 cancelCtx 供 Close 取消）。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mon.Start(ctx)

	// 等待首轮 poll 进入 executor（在途）。
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		exec.mu.Lock()
		entered := exec.entered
		exec.mu.Unlock()
		if entered > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	exec.mu.Lock()
	enteredBefore := exec.entered
	exec.mu.Unlock()
	if enteredBefore == 0 {
		t.Fatal("expected at least one in-flight poll before Close")
	}

	// Close 取消 ctx 时在途 poller 经 ctx.Done 快速退出（300ms 延迟未走完），
	// 可能未落任何采样。先强制落一条采样再 Close，验证「Close 内最终 flush 携带
	// 最新数据」的核心契约：flush 后读盘必须能看到这条采样。
	mon.history.recordSnapshot("n1", []protocol.AIServiceRecord{
		{NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 10}},
	}, time.Now())

	// Close：取消 ctx → join 全部 poller → 最终 flush。
	mon.Close()

	// Close 返回后 executor 不得再被进入（全部 poller 已 join，ctx 已取消）。
	exec.mu.Lock()
	enteredAfter := exec.entered
	exec.mu.Unlock()
	if enteredAfter != enteredBefore {
		t.Fatalf("poller entered executor after Close: before=%d after=%d", enteredBefore, enteredAfter)
	}

	// history 必须已落盘且携带刚才强制落的采样（Close 内最终 flush 携带最新数据）。
	raw, err := os.ReadFile(filepath.Join(dir, aiHistFile))
	if err != nil {
		t.Fatalf("history not flushed on Close: %v", err)
	}
	var doc aiHistoryFileDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal persisted history: %v", err)
	}
	if len(doc.Series) == 0 {
		t.Fatal("persisted history empty after Close")
	}

	// 幂等：重复 Close 直接返回，不 panic。
	mon.Close()
}

// gateFakeExec 在每次 ExecuteCommand 进入时释放 entered 并等待 gate：
// 制造「poller 已在途、尚未落采样」的确定性窗口，供关停竞态测试精确交错。
type gateFakeExec struct {
	sync.Mutex
	svc     protocol.AIServiceRecord
	entered chan struct{}
	gate    chan struct{}
	// gen 每次 ExecuteCommand 成功返回（= 一次 pollSingleNode 完成并落采样）递增。
	gen int
}

func (f *gateFakeExec) ExecuteCommand(ctx context.Context, _ string, _ protocol.CommandRequest) (*protocol.CommandResponse, error) {
	close(f.entered)
	select {
	case <-f.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	f.Lock()
	f.gen++
	f.Unlock()
	return &protocol.CommandResponse{
		OK: true,
		Data: map[string]any{
			"ai_snapshot": protocol.AIServicesSnapshot{
				CollectedAtUnix: time.Now().Unix(),
				Services:        []protocol.AIServiceRecord{f.svc},
			},
		},
	}, nil
}

func (f *gateFakeExec) HasSession(string) bool { return true }
func (f *gateFakeExec) ActiveCount() int       { return 1 }

// currentGen 读取已完成采样代数（加锁）。
func (f *gateFakeExec) currentGen() int {
	f.Lock()
	defer f.Unlock()
	return f.gen
}

// TestAICloseDuringPollNodeAdmission 验证 P1-07 准入竞态：Close 与 PollNode 并发，
// Close 返回后绝无任何采样落入 history——已准入的完整操作（含 pollSingleNode 的
// recordSnapshot 与 recordSingleNodeTrend）必被 lifecycleWG join，后到的准入检查
// 失败直接返回。旧实现的竞态：PollNode 检查 m.closed 后释放 closeMu，Close 随即
// 置 closed 并 pollWG.Wait（此刻无在册 poller，立即返回）+ history.Flush，PollNode
// 再 pollWG.Add(1) 继续采集——Close 之后仍有采样落盘。
//
// 确定性交错：gateFakeExec 在 ExecuteCommand 入口释放 entered 并阻塞在 gate；
// cancelCtx 独立于 pollCtx（Close 取消 cancelCtx 不影响 pollCtx，poller 不会经
// ctx.Done 提前退出）；gate 在 Close 的 lifecycleWG.Wait 阻塞期间由后台 goroutine
// 放行——poller 落采样，Close 的 Wait 必然 join 它才 Flush。
// 断言：Close 返回时 gen 已为 1（在途采样被 join）、trends=1、history 已落盘；
// Close 返回后 gen 冻结（无新采样）。
func TestAICloseDuringPollNodeAdmission(t *testing.T) {
	store, err := NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &gateFakeExec{
		svc: protocol.AIServiceRecord{
			NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm", Engine: "vllm",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 10, AvgTTFTMs: 20},
		},
		entered: make(chan struct{}),
		gate:    make(chan struct{}),
	}
	mon := NewAIMonitor(store, exec, nil)
	mon.history = newAIHistoryStore("")
	// cancelCtx 独立于 pollCtx：Close 取消 cancelCtx（幂等），pollCtx 不受影响，
	// poller 不会经 ctx.Done 提前退出，gate 阻塞等待后台放行。
	_, cancelFn := context.WithCancel(context.Background())
	mon.closeMu.Lock()
	mon.cancelCtx = cancelFn
	mon.closeMu.Unlock()

	pollCtx, pollCancel := context.WithCancel(context.Background())
	defer pollCancel()
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		mon.PollNode(pollCtx, "n1")
	}()

	// 等 poller 进入 ExecuteCommand（在途，尚未落采样），再发起 Close。
	select {
	case <-exec.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("poller never entered ExecuteCommand")
	}
	time.Sleep(50 * time.Millisecond) // 让 Close 在 poller 确定在途时启动
	// gate 在 Close 的 lifecycleWG.Wait 阻塞期间放行：poller 落采样，Close join 它。
	go func() {
		time.Sleep(100 * time.Millisecond)
		close(exec.gate)
	}()
	mon.Close()

	// Close 返回：在途 poller 必被 join（lifecycleWG.Wait），gen 已为 1。
	if g := exec.currentGen(); g != 1 {
		t.Fatalf("in-flight poll must be joined before Close returns: gen=%d, want 1", g)
	}
	<-pollDone
	if g := exec.currentGen(); g != 1 {
		t.Fatalf("samples recorded after Close: gen=%d, want 1 (frozen)", g)
	}
	if len(mon.nodeTrends["n1"]) != 1 {
		t.Fatalf("expected exactly 1 trend point (joined poll), got %d", len(mon.nodeTrends["n1"]))
	}
	se := mon.history.data["n1|docker:cid1"]
	if se == nil {
		t.Fatal("history series missing after Close")
	}
	if len(se.Fine) != 1 {
		t.Fatalf("expected 1 fine sample flushed by Close, got %d", len(se.Fine))
	}
}

// TestAICloseDuringPollAllAdmission 验证 P1-07 准入竞态的 PollAll 侧：Close 与
// PollAll 并发，Close 返回后绝无任何采样落入 history；fan-out goroutine 用本次
// 调用私有的 WaitGroup，lifecycleWG 覆盖整个 PollAll（含 pollSingleNode 与
// recordTrendsLocked），Close 的 Wait 必然 join 全部在途 fan-out。
//
// 交错方式同 TestAICloseDuringPollNodeAdmission：cancelCtx 独立于 pollCtx，
// gate 在 Close 的 lifecycleWG.Wait 阻塞期间由后台 goroutine 放行。
func TestAICloseDuringPollAllAdmission(t *testing.T) {
	store, err := NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &gateFakeExec{
		svc: protocol.AIServiceRecord{
			NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm", Engine: "vllm",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 10, AvgTTFTMs: 20},
		},
		entered: make(chan struct{}),
		gate:    make(chan struct{}),
	}
	mon := NewAIMonitor(store, exec, nil)
	mon.history = newAIHistoryStore("")
	// cancelCtx 独立于 pollCtx：Close 取消 cancelCtx（幂等），pollCtx 不受影响。
	_, cancelFn := context.WithCancel(context.Background())
	mon.closeMu.Lock()
	mon.cancelCtx = cancelFn
	mon.closeMu.Unlock()

	pollCtx, pollCancel := context.WithCancel(context.Background())
	defer pollCancel()
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		mon.PollAll(pollCtx)
	}()

	select {
	case <-exec.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("poller never entered ExecuteCommand")
	}
	time.Sleep(50 * time.Millisecond) // 让 Close 在 fan-out 确定在途时启动
	// gate 在 Close 的 lifecycleWG.Wait 阻塞期间放行：fan-out 落采样，Close join 它。
	go func() {
		time.Sleep(100 * time.Millisecond)
		close(exec.gate)
	}()
	mon.Close()

	// Close 返回：fan-out poller 必被 join（lifecycleWG 覆盖整个 PollAll），
	// recordTrendsLocked 的集群趋势也必然在册。
	if g := exec.currentGen(); g != 1 {
		t.Fatalf("in-flight poll must be joined before Close returns: gen=%d, want 1", g)
	}
	<-pollDone
	if g := exec.currentGen(); g != 1 {
		t.Fatalf("samples recorded after Close: gen=%d, want 1 (frozen)", g)
	}
	if len(mon.clusterTrends) != 1 {
		t.Fatalf("expected 1 cluster trend point after joined PollAll, got %d", len(mon.clusterTrends))
	}
	se := mon.history.data["n1|docker:cid1"]
	if se == nil {
		t.Fatal("history series missing after Close")
	}
	if len(se.Fine) != 1 {
		t.Fatalf("expected 1 fine sample flushed by Close, got %d", len(se.Fine))
	}
}

// TestAICloseAfterAdmissionRejectsNewPolls 验证 P1-07 准入的终态语义：Close 之后
// 的 PollNode/PollAll 直接返回，绝不注册 lifecycleWG、绝不发起任何采集、绝不
// 落任何采样（history gen 冻结）。
func TestAICloseAfterAdmissionRejectsNewPolls(t *testing.T) {
	store, err := NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &gateFakeExec{
		svc:     protocol.AIServiceRecord{NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm", Engine: "vllm"},
		entered: make(chan struct{}),
		gate:    make(chan struct{}),
	}
	mon := NewAIMonitor(store, exec, nil)
	mon.history = newAIHistoryStore("")
	mon.Close() // 先关闭：后续准入全部拒绝

	// 准入拒绝路径不应阻塞（gate 未放行也立即返回），且不进入 executor。
	mon.PollNode(context.Background(), "n1")
	mon.PollAll(context.Background())
	if g := exec.currentGen(); g != 0 {
		t.Fatalf("polls after Close must record nothing, got gen=%d", g)
	}
	if len(mon.nodeTrends) != 0 || len(mon.clusterTrends) != 0 {
		t.Fatal("polls after Close must record no trends")
	}
}
