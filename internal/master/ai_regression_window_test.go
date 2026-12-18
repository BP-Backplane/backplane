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
	now := time.Now().Unix()
	// 14 天、每 120s 一条：fine(200 条≈6.7h)、minute(24h)、coarse(30d) 三层全部参与。
	svc := protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm",
		Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 100, AvgTTFTMs: 10},
	}
	for i := 0; i < 10081; i++ {
		st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, time.Unix(now-int64(10080-i)*120, 0))
	}
	cur := st.aggregateWindow("n1|docker:cid1", now-7*24*3600, now)
	base := st.aggregateWindow("n1|docker:cid1", now-14*24*3600, now-7*24*3600)
	// 每个窗口约 5040 条采样；三层合计不得明显偏离（无重复计数、无整层缺失）。
	if cur.n < 4900 || cur.n > 5150 {
		t.Fatalf("current 7d window sample count out of range: %d", cur.n)
	}
	if base.n < 4900 || base.n > 5150 {
		t.Fatalf("baseline 7d window sample count out of range: %d", base.n)
	}
	if cur.genSum != 100*float64(cur.n) {
		t.Fatalf("current genSum mismatch (double count?): %v vs %v", cur.genSum, 100*float64(cur.n))
	}
	if base.genSum != 100*float64(base.n) {
		t.Fatalf("baseline genSum mismatch (double count?): %v vs %v", base.genSum, 100*float64(base.n))
	}
	if cur.valid != cur.n || base.valid != base.n {
		t.Fatalf("valid sample accounting mismatch: cur %+v base %+v", cur, base)
	}
}

func TestAIRegressionWindow24hNoDoubleCount(t *testing.T) {
	st := newAIHistoryStore("")
	now := time.Now().Unix()
	// 26 小时、每 15s 一条（真实轮询节奏）：当前窗口 [now-24h, now] 由 minute+fine 拼成。
	svc := protocol.AIServiceRecord{
		NodeID: "n2", ID: "docker:s", ContainerID: "cs",
		Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 10},
	}
	for i := 0; i < 6240; i++ { // 26h / 15s
		st.recordSnapshot("n2", []protocol.AIServiceRecord{svc}, time.Unix(now-int64(6239-i)*15, 0))
	}
	cur := st.aggregateWindow("n2|docker:cs", now-24*3600, now)
	// 窗口内采样 = 24h/15s = 5760（边界 +1）；minute+fine 拼合后允许少量桶边界损耗。
	if cur.n < 5550 || cur.n > 5850 {
		t.Fatalf("24h window sample count out of range: %d", cur.n)
	}
	if cur.genSum != 10*float64(cur.n) {
		t.Fatalf("24h genSum mismatch: %v vs %v", cur.genSum, 10*float64(cur.n))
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
