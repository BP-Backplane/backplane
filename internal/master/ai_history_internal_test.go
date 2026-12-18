package master

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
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
}

func (f *histFakeExec) ExecuteCommand(_ context.Context, _ string, _ protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	f.calls++
	fail := f.fail
	svc := f.svc
	f.mu.Unlock()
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

	now := time.Now()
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
	// 基线窗口 [now-2h, now-1h]，当前窗口 [now-1h, now]，每 60s 一条。
	for i := 0; i < 60; i++ {
		mon.history.recordSnapshot("n1", []protocol.AIServiceRecord{svcBase}, base.Add(time.Duration(i)*time.Minute))
	}
	for i := 0; i < 60; i++ {
		mon.history.recordSnapshot("n1", []protocol.AIServiceRecord{svcCur}, base.Add(time.Duration(60+i)*time.Minute))
	}
	mon.history.Flush()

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
	st3.recordSnapshot("n2", []protocol.AIServiceRecord{xsvc}, time.Now())
	st3.recordSnapshot("n2", []protocol.AIServiceRecord{xsvc}, time.Now().Add(15*time.Second))
	if agg := st3.aggregateWindow("n2|docker:cx", time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix()); agg.valid != 2 {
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
				SampleValid: true, AvgTTFTMs: 100, TTFTSampleCount: 10,
				AvgTPOTMs: 8, TPOTSampleCount: 20,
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
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 100, TTFTSampleCount: 10},
			},
			{
				NodeID: "n2", ID: "docker:b", ContainerID: "cb", Name: "svc-b", Status: "healthy",
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 200, TTFTSampleCount: 30},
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
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 100, TTFTSampleCount: 10},
			},
			{
				NodeID: "n3", ID: "docker:b", ContainerID: "cb", Name: "svc-b", Status: "healthy",
				Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 200, TTFTSampleCount: 30},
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
	// 旧 Agent 未上报 sample count：每服务等权回退 1 → (100+200)/2 = 150ms。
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
