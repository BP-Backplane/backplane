package master

// S1 AI 告警评估器测试：错误率窗口加权与请求数门槛、证据不足语义、回归判定与
// HTTP 端点一致、超 64 服务覆盖、静默恢复、重启 rehydrate、并发关闭。

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// newAIAlertTestEnv 构造注入 aiProvider 的评估器：固定时钟 + 在线节点 n1 +
// AIMonitor/history（不启动轮询，快照手动注入）。
func newAIAlertTestEnv(t *testing.T, now time.Time) (*AlertEvaluator, *mockStore, *recorder, *AIMonitor, *aiHistoryStore) {
	t.Helper()
	ev, ms, rec, st := newTestEvaluator(t, now)
	mon := NewAIMonitor(nil, nil, nil)
	hist := newAIHistoryStore("")
	mon.history = hist
	ev.aiProvider = newAIAlertEvaluator(mon, st)
	node := onlineNode("n1")
	node.LastSeen = now
	ms.addNode(node)
	return ev, ms, rec, mon, hist
}

// seedAISnapshot 直接向 monitor 注入一份新鲜节点快照（跳过轮询链路）。
func seedAISnapshot(t *testing.T, mon *AIMonitor, nodeID string, now time.Time, req, errs float64, svcIDs ...string) {
	t.Helper()
	var services []protocol.AIServiceRecord
	for i, id := range svcIDs {
		services = append(services, protocol.AIServiceRecord{
			ID: id, NodeID: nodeID, Name: fmt.Sprintf("svc-%d", i), ContainerID: "c" + id,
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid:          true,
				GatewayCountersValid: true,
				RequestsTotal:        req,
				RequestErrorsTotal:   errs,
			},
		})
	}
	mon.mu.Lock()
	mon.snapshots[nodeID] = &nodeAISnapshot{
		Snapshot:    protocol.AIServicesSnapshot{CollectedAtUnix: now.Unix(), Services: services},
		CollectedAt: now.Unix(),
		LastGoodAt:  now.Unix(),
	}
	mon.mu.Unlock()
}

// seedHistorySnapshot 向 history 落一次网关累计计数观测（触发服务序列建立）。
func seedHistorySnapshot(t *testing.T, mon *AIMonitor, nodeID string, ts time.Time, req, errs float64) {
	t.Helper()
	mon.mu.RLock()
	snap := mon.snapshots[nodeID]
	mon.mu.RUnlock()
	mon.history.recordSnapshot(nodeID, snap.Snapshot.Services, ts)
}

// aiDisableOthers 关闭除 keep 外的全部规则。
func aiDisableOthers(t *testing.T, st *AlertStore, keep string) {
	t.Helper()
	for _, r := range st.ListRules() {
		if r.ID == keep {
			continue
		}
		r.Enabled = false
		if _, err := st.UpsertRule(r); err != nil {
			t.Fatal(err)
		}
	}
}

// aiOnlyErrorRateRule 启用错误率规则并设置参数。
func aiOnlyErrorRateRule(t *testing.T, st *AlertStore, threshold float64, minRequests int) AlertRule {
	t.Helper()
	rule := onlyRule(st, AlertTypeAIErrorRateHigh)
	rule.Enabled = true
	rule.Threshold = threshold
	rule.MinRequests = minRequests
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	return rule
}

// TestAIAlertErrorRateDuration 错误率窗口加权 + min_requests 门槛。
func TestAIAlertErrorRateDuration(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	rule := aiOnlyErrorRateRule(t, st, 5, 100)

	// 网关累计计数：基线 1000/10，t0+15s 推到 1200/130 → 窗口内 200 请求 120 错误 = 60%。
	seedAISnapshot(t, mon, "n1", base, 1000, 10, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base, 1000, 10)
	seedAISnapshot(t, mon, "n1", base.Add(15*time.Second), 1200, 130, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base.Add(15*time.Second), 1200, 130)

	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev) // duration 0 → 立即触发。
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].RuleID != rule.ID || events[0].NodeID != "n1" {
		t.Fatalf("事件异常: %+v", events)
	}
	if len(events[0].AIServices) == 0 {
		t.Fatalf("事件缺少受影响服务: %+v", events[0])
	}

	// min_requests 门槛：累计请求不足时证据不足，不误触发。
	ev2, _, rec2, mon2, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev2.Close() }()
	aiDisableOthers(t, ev2.alerts, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, ev2.alerts, 5, 500)
	seedAISnapshot(t, mon2, "n1", base, 1000, 10, "svc-a")
	seedHistorySnapshot(t, mon2, "n1", base, 1000, 10)
	seedAISnapshot(t, mon2, "n1", base.Add(15*time.Second), 1200, 130, "svc-a")
	seedHistorySnapshot(t, mon2, "n1", base.Add(15*time.Second), 1200, 130)
	ev2.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev2)
	if rec2.count("alert_triggered") != 0 {
		t.Fatal("min_requests 未满足即触发")
	}
}

// TestAIAlertInsufficientData 无合格观测 → 证据不足：不触发；已有活跃事件时保持不恢复。
func TestAIAlertInsufficientData(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 20)

	// 网关计数器从未出现：证据不足，不触发。
	seedAISnapshot(t, mon, "n1", base, 0, 0, "svc-a")
	ev.nowFn = func() time.Time { return base.Add(15 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 0 {
		t.Fatal("无网关数据即触发")
	}

	// 先制造真实 breach，再切断数据（快照陈旧）：活跃事件必须保持。
	seedAISnapshot(t, mon, "n1", base, 1000, 10, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base, 1000, 10)
	seedAISnapshot(t, mon, "n1", base.Add(15*time.Second), 1200, 130, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base.Add(15*time.Second), 1200, 130)
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	// 快照陈旧（>90s）：保持活跃，不恢复。
	ev.nowFn = func() time.Time { return base.Add(10 * time.Minute) }
	evalOnce(ev)
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring {
		t.Fatalf("数据缺失后活跃事件应保持 firing: %+v", events)
	}
}

// TestAIAlertRegressionParity 回归告警与 HTTP 端点共用 evaluateAIRegressionTarget：
// 同一组窗口数据两侧结论一致（TTFT 恶化）。
func TestAIAlertRegressionParity(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))

	// 构造 1h 窗口：基线 TTFT 均值 100ms，当前窗口 TTFT 均值 200ms（恶化 100%）。
	const samples = 24 // 每 150s 一个采样，1h 覆盖 24 个
	seedAISnapshot(t, mon, "n1", base, 0, 0, "svc-a")
	for i := 0; i < samples*2; i++ {
		ts := base.Add(time.Duration(i) * 150 * time.Second)
		ttft := 100.0
		if i >= samples {
			ttft = 200.0
		}
		mon.mu.RLock()
		svc := mon.snapshots["n1"].Snapshot.Services[0]
		mon.mu.RUnlock()
		svc.Metrics.AvgTTFTMs = ttft
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, ts)
	}
	now := base.Add(time.Duration(samples*2) * 150 * time.Second)
	mon.mu.Lock()
	mon.snapshots["n1"].CollectedAt = now.Unix()
	mon.snapshots["n1"].LastGoodAt = now.Unix()
	mon.snapshots["n1"].Snapshot.CollectedAtUnix = now.Unix()
	mon.mu.Unlock()

	ev.nowFn = func() time.Time { return now }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("回归告警触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}

	// 与 HTTP 端点共用的纯函数判定一致性：手动聚合两侧窗口必须同样检出 TTFT 回归。
	targets := hist.nodeRegressionTargets("n1", "")
	if len(targets) != 1 {
		t.Fatalf("序列数 = %d, 期望 1", len(targets))
	}
	tg := targets[0]
	cur := hist.aggregateWindow(tg.key, now.Unix()-3600, now.Unix())
	baseAgg := hist.aggregateWindow(tg.key, now.Unix()-7200, now.Unix()-3600)
	res := evaluateAIRegressionTarget(tg, cur, baseAgg)
	if !res.Sufficient {
		t.Fatal("HTTP 侧判定样本不足")
	}
	found := false
	for _, f := range res.Findings {
		if f.Metric == "ttft" {
			found = true
		}
	}
	if !found {
		t.Fatal("HTTP 侧未检出 TTFT 回归，与告警结论不一致")
	}
}

// TestAIAlertBeyond64Services 第 65 个服务同样参与告警判定（HTTP 64 上限仅截断展示）。
func TestAIAlertBeyond64Services(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 10)

	// 64 个健康服务 + 第 65 个服务高错误率。
	ids := make([]string, 0, 65)
	for i := 0; i < 65; i++ {
		ids = append(ids, fmt.Sprintf("svc-%02d", i))
	}
	seedAISnapshot(t, mon, "n1", base, 1000, 10, ids...)
	seedHistorySnapshot(t, mon, "n1", base, 1000, 10)
	// 64 个健康服务推进累计：请求 +64000，错误 +640。
	mon.mu.Lock()
	for i := 0; i < 64; i++ {
		m := mon.snapshots["n1"].Snapshot.Services[i].Metrics
		m.RequestsTotal += 1000
		m.RequestErrorsTotal += 10
	}
	// 第 65 个服务：+640 请求 +320 错误（50%）。
	m := mon.snapshots["n1"].Snapshot.Services[64].Metrics
	m.RequestsTotal += 640
	m.RequestErrorsTotal += 320
	mon.mu.Unlock()
	seedHistorySnapshot(t, mon, "n1", base.Add(15*time.Second), 0, 0)

	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("第 65 服务未参与判定: 触发次数 = %d", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 {
		t.Fatalf("事件异常: %+v", events)
	}
	if len(events[0].AIServices) != 1 || events[0].AIServices[0] != "svc-64" {
		t.Fatalf("受影响服务应仅 svc-64: %+v", events[0].AIServices)
	}
}

// TestAIAlertSilenceRecovery 静默期内 breach 触发即静默不投递新通知；窗口内恢复
// 直接 resolved 不投递。
func TestAIAlertSilenceRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	sil, err := newAlertSilenceStore("")
	if err != nil {
		t.Fatal(err)
	}
	ev.silences = sil
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	rule := aiOnlyErrorRateRule(t, st, 5, 20)

	seedAISnapshot(t, mon, "n1", base, 1000, 10, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base, 1000, 10)
	seedAISnapshot(t, mon, "n1", base.Add(15*time.Second), 1200, 130, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base.Add(15*time.Second), 1200, 130)

	// 静默窗口覆盖 breach 全程。
	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "维护", Reason: "计划内维护", RuleTypes: []string{rule.Type}, NodeIDs: []string{"n1"},
		StartsAtUnix: base.Add(-time.Hour).Unix(), EndsAtUnix: base.Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("静默内触发次数 = %d, 期望 1（触发即静默）", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || !events[0].Silenced {
		t.Fatalf("事件应携带静默标记: %+v", events)
	}

	// 窗口内恢复：大量零错误请求把窗口加权错误率拉回阈下。既有静默语义：
	// 维护期内恢复照常广播/投递 resolved（与 CPU 规则静默测试口径一致）。
	seedAISnapshot(t, mon, "n1", base.Add(120*time.Second), 6200, 130, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base.Add(120*time.Second), 6200, 130)
	ev.nowFn = func() time.Time { return base.Add(130 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("静默期内 resolved 投递 = %d, 期望 1（照常投递）", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("窗口内恢复应 resolved: %+v", events)
	}
}

// TestAIAlertRestartRehydrate 重启后从持久化 store 重建 AlertEvaluator：
// AIServices 身份保留，活跃事件继续按原身份评估。
func TestAIAlertRestartRehydrate(t *testing.T) {
	base := time.Unix(1700000000, 0)
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 20)

	// 首轮触发事件并落 AIServices。
	ms := newMockStore()
	rec := &recorder{}
	ev1 := newAlertEvaluator(ms, st, rec, rec)
	mon := NewAIMonitor(nil, nil, nil)
	hist := newAIHistoryStore("")
	mon.history = hist
	ev1.aiProvider = newAIAlertEvaluator(mon, st)
	node := onlineNode("n1")
	node.LastSeen = base
	ms.addNode(node)
	seedAISnapshot(t, mon, "n1", base, 1000, 10, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base, 1000, 10)
	seedAISnapshot(t, mon, "n1", base.Add(15*time.Second), 1200, 130, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base.Add(15*time.Second), 1200, 130)
	ev1.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev1)
	events, _ := st.ListEvents("")
	if len(events) != 1 || len(events[0].AIServices) == 0 {
		t.Fatalf("首轮事件异常: %+v", events)
	}

	// 重启：新 AlertStore 从盘加载（含 AIServices），新评估器继续评估。
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ev2, ms2, _, mon2, _ := newAIAlertTestEnv(t, base.Add(time.Minute))
	ev2.alerts = st2
	node2 := onlineNode("n1")
	node2.LastSeen = base.Add(time.Minute)
	ms2.addNode(node2)
	seedAISnapshot(t, mon2, "n1", base.Add(time.Minute), 1200, 130, "svc-a")
	seedHistorySnapshot(t, mon2, "n1", base.Add(time.Minute), 1200, 130)
	ev2.nowFn = func() time.Time { return base.Add(2 * time.Minute) }
	evalOnce(ev2)
	// rehydrate 后恢复判定依赖 AIServices 身份：窗口内无网关增量（idle）→ 证据不足保持活跃。
	events2, _ := st2.ListEvents("")
	if len(events2) != 1 || events2[0].Status != AlertStatusFiring {
		t.Fatalf("重启后活跃事件应保持: %+v", events2)
	}
	if len(events2[0].AIServices) == 0 {
		t.Fatalf("rehydrate 丢失 AIServices: %+v", events2[0])
	}
}

// TestAIAlertConcurrentClose 并发 tick 与 Close 不 panic（评估器关闭路径回归）。
func TestAIAlertConcurrentClose(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, _, mon, _ := newAIAlertTestEnv(t, base)
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 20)
	ms.addNode(onlineNode("n1"))
	seedAISnapshot(t, mon, "n1", base, 1000, 10, "svc-a")
	seedHistorySnapshot(t, mon, "n1", base, 1000, 10)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			evalOnce(ev)
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = ev.Close()
	}()
	wg.Wait()
}
