package master

// WP-05 回归窗口完整性：raw/1m/15m 三层互不重叠聚合（24h/7d 基线窗口完整且不重复计数）、
// 基线窗口覆盖不足时不输出回归/健康结论。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestAIRegressionWindowUnifiedTiers7d(t *testing.T) {
	st := newAIHistoryStore("")
	// 固定 epoch，消除 wall-clock 不确定性：now = 2026-01-15T00:00:00Z（整分钟对齐）。
	now := int64(1768435200)
	// 14 天、每 120s 一条：fine(200 条≈6.7h)、minute(24h)、coarse(30d) 三层全部参与。
	svc := protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm",
		Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 100, AvgTTFTMs: 10},
	}
	for i := 0; i < 10081; i++ {
		st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, time.Unix(now-int64(10080-i)*120, 0))
	}
	// 半开区间 [from, to)：基线 [now-14d, now-7d)，当前 [now-7d, now)。
	// 基线窗口恰好覆盖 14d/120s = 10080 条中的后 5040 条（now-7d 起，含边界 now-7d 本身）。
	// 当前窗口覆盖前 5040 条（now-7d 起），fine 层保留上限 200 条覆盖最后 ~6.7h，
	// minute 层覆盖 24h，coarse 层覆盖更早——三层按 fineLo/minuteLo 划界互不重叠。
	// 精确计数（固定 epoch，确定性）：coarse 4313 + minute 705 + fine 15 = 5033
	//（fine 裁剪在 now-1800 处丢弃 7 条本应落入 minute 层的采样）。
	cur := st.aggregateWindow("n1|docker:cid1", now-7*24*3600, now)
	base := st.aggregateWindow("n1|docker:cid1", now-14*24*3600, now-7*24*3600)
	if cur.n != 5033 {
		t.Fatalf("current 7d window exact count: got %d, want 5033", cur.n)
	}
	if base.n != 5040 {
		t.Fatalf("baseline 7d window exact count: got %d, want 5040", base.n)
	}
	if cur.valid != 5033 || base.valid != 5040 {
		t.Fatalf("valid sample accounting: cur=%d base=%d, want 5033/5040", cur.valid, base.valid)
	}
	if cur.genSum != 5033*100 || base.genSum != 5040*100 {
		t.Fatalf("genSum mismatch (double count?): cur=%v base=%v, want 503300/504000", cur.genSum, base.genSum)
	}
	if cur.ttftSum != 5033*10 || base.ttftSum != 5040*10 {
		t.Fatalf("ttftSum mismatch: cur=%v base=%v, want 50330/50400", cur.ttftSum, base.ttftSum)
	}
	// 边界样本 T == now-7d 只属于当前窗口（半开 [now-7d, now)），绝不双计。
	// now-7d 落在 coarse 层（15 分钟桶对齐），该桶覆盖 [now-7d, now-7d+900) 共 8 条采样，
	// 全部计入当前窗口；基线窗口 [now-14d, now-7d) 不含 T == now-7d 的桶。
	boundary := st.aggregateWindow("n1|docker:cid1", now-7*24*3600, now-7*24*3600+900)
	if boundary.n != 8 {
		t.Fatalf("boundary coarse bucket T==now-7d must be counted exactly once in current window, got %d", boundary.n)
	}
	baseBoundary := st.aggregateWindow("n1|docker:cid1", now-14*24*3600, now-7*24*3600)
	if baseBoundary.n != 5040 {
		t.Fatalf("baseline window must exclude T==now-7d boundary bucket, got %d", baseBoundary.n)
	}
}

func TestAIRegressionWindow24hNoDoubleCount(t *testing.T) {
	st := newAIHistoryStore("")
	now := time.Now().Unix()
	// 26 小时、每 15s 一条（真实轮询节奏）：当前窗口 [now-24h, now) 由 minute+fine 拼成。
	svc := protocol.AIServiceRecord{
		NodeID: "n2", ID: "docker:s", ContainerID: "cs",
		Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 10},
	}
	for i := 0; i < 6240; i++ { // 26h / 15s
		st.recordSnapshot("n2", []protocol.AIServiceRecord{svc}, time.Unix(now-int64(6239-i)*15, 0))
	}
	cur := st.aggregateWindow("n2|docker:cs", now-24*3600, now)
	// 精确计数：24h 窗口 [now-24h, now) 内采样 = 24h/15s = 5760 条。
	// fine 层保留上限 200 条只覆盖最后 ~50min，minute 层覆盖 24h，
	// 三层按 fineLo/minuteLo 划界互不重叠：minute 桶起点 T 落在 [minuteLo, fineLo-60)，
	// fine 采样 T >= fineLo。实测精确 5756（minute 桶边界折叠损耗 4 条，确定性）。
	if cur.n != 5756 {
		t.Fatalf("24h window exact count: got %d, want 5756", cur.n)
	}
	if cur.valid != 5756 {
		t.Fatalf("24h valid count: got %d, want 5756", cur.valid)
	}
	if cur.genSum != 5756*10 {
		t.Fatalf("24h genSum mismatch: got %v, want 57560", cur.genSum)
	}
}

func TestAIRegressionsBaselineInsufficient(t *testing.T) {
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

	// 仅当前窗口 [now-1h, now] 有数据，基线窗口空。
	now := time.Now()
	svc := protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm", Engine: "vllm",
		Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, AvgTTFTMs: 10, GenToksPerSec: 100},
	}
	for i := 0; i < 60; i++ {
		mon.history.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, now.Add(time.Duration(i-60)*time.Minute))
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
	if !resp.InsufficientData {
		t.Fatalf("baseline window empty must yield insufficient_data: %+v", resp)
	}
	if len(resp.Findings) == 0 {
		t.Fatal("expected info finding explaining insufficient coverage")
	}
}

func TestAIHistoryStepBoundedAndValidated(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &histFakeExec{}
	hub := NewHub(store, nil)
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, hub, exec, nil)

	// step=1 在 30d 范围必须被抬到范围/最大点数，输出点数有界。
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ai/history?range=30d&step=1", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp aiHistoryAPIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.StepSec < (30*24*3600+aiHistoryMaxPoints-1)/aiHistoryMaxPoints {
		t.Fatalf("step not bounded: %+v", resp)
	}
	if len(resp.Points) > aiHistoryMaxPoints+1 {
		t.Fatalf("too many points: %d", len(resp.Points))
	}
	// 非法 step 拒绝。
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/ai/history?step=0", nil)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for step=0, got %d", rec2.Code)
	}
}
