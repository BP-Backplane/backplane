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
	// minUpdatedAt=0：不启用退役序列过滤，全量历史序列参与。
	targets := hist.nodeRegressionTargets("n1", "", 0)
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
	if len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|docker:csvc-64" {
		t.Fatalf("受影响服务应仅 svc-64（history key 身份）: %+v", events[0].AIServices)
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

// seedAISnapshotCustom 注入按服务自定义累计计数的快照并落 history（P1-01/P1-02 测试用）。
// counters 按服务 ID 给出 [requests, errors] 累计值；服务名固定取服务 ID，
// 保证同一服务跨快照身份稳定（恢复证据核对依赖稳定身份）。
func seedAISnapshotCustom(t *testing.T, mon *AIMonitor, nodeID string, ts time.Time, ids []string, counters map[string][2]float64) {
	t.Helper()
	var services []protocol.AIServiceRecord
	for _, id := range ids {
		c := counters[id]
		services = append(services, protocol.AIServiceRecord{
			ID: id, NodeID: nodeID, Name: id, ContainerID: "c" + id,
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid:          true,
				GatewayCountersValid: true,
				RequestsTotal:        c[0],
				RequestErrorsTotal:   c[1],
			},
		})
	}
	mon.mu.Lock()
	mon.snapshots[nodeID] = &nodeAISnapshot{
		Snapshot:    protocol.AIServicesSnapshot{CollectedAtUnix: ts.Unix(), Services: services},
		CollectedAt: ts.Unix(),
		LastGoodAt:  ts.Unix(),
	}
	mon.mu.Unlock()
	mon.history.recordSnapshot(nodeID, services, ts)
}

// setAISnapshotFresh 把节点 AI 快照的新鲜度标记推到 ts（nodeAIFresh 判定用）。
func setAISnapshotFresh(mon *AIMonitor, nodeID string, ts time.Time) {
	mon.mu.Lock()
	defer mon.mu.Unlock()
	snap := mon.snapshots[nodeID]
	if snap == nil {
		snap = &nodeAISnapshot{}
		mon.snapshots[nodeID] = snap
	}
	snap.CollectedAt = ts.Unix()
	snap.LastGoodAt = ts.Unix()
	snap.Snapshot.CollectedAtUnix = ts.Unix()
}

// TestAIAlertMissingGatewayNoFalseRecovery P1-01：触发事件的网关消失后，
// 其余健康网关不得单独 resolve 活跃事件；受影响网关重新出现并给出新鲜
// 健康证据后才恢复。
func TestAIAlertMissingGatewayNoFalseRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	rule := aiOnlyErrorRateRule(t, st, 5, 10)
	rule.Window = "1m" // 短窗口：让触发流量快速滑出窗口，构造「受影响网关消失」阶段
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	both := []string{"svc-a", "svc-b"}
	// t0：双网关建立累计基线。
	seedAISnapshotCustom(t, mon, "n1", base, both, map[string][2]float64{
		"svc-a": {1000, 10}, "svc-b": {1000, 10},
	})
	// t0+15s：svc-a 错误率 60% 超阈（200 请求 120 错误），svc-b 健康（2.5%）。
	seedAISnapshotCustom(t, mon, "n1", base.Add(15*time.Second), both, map[string][2]float64{
		"svc-a": {1200, 130}, "svc-b": {1200, 15},
	})
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|docker:csvc-a" {
		t.Fatalf("事件/受影响服务异常: %+v", events)
	}

	// t0+40s：svc-a 消失（不再出现在快照），svc-b 继续健康大量流量。
	seedAISnapshotCustom(t, mon, "n1", base.Add(40*time.Second), []string{"svc-b"}, map[string][2]float64{
		"svc-b": {6200, 25},
	})
	// t0+80s：svc-a 的触发流量（t0+15s）已滑出 1m 窗口，窗口内 svc-a 无网关
	// 增量（仅 gap）→ 证据不足；svc-b 健康。活跃事件必须保持，不得误恢复。
	ev.nowFn = func() time.Time { return base.Add(80 * time.Second) }
	evalOnce(ev)
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring {
		t.Fatalf("受影响网关消失后活跃事件应保持 firing: %+v", events)
	}
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("svc-a 消失时不得误恢复: resolved = %d", rec.count("alert_resolved"))
	}

	// t0+100s：svc-a 重新出现且健康（100 请求 1 错误），svc-b 继续健康。
	seedAISnapshotCustom(t, mon, "n1", base.Add(100*time.Second), both, map[string][2]float64{
		"svc-a": {1300, 131}, "svc-b": {6300, 26},
	})
	ev.nowFn = func() time.Time { return base.Add(110 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("受影响网关恢复证据齐备后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("事件应 resolved: %+v", events)
	}
}

// TestAIAlertRegressionRetiredHistoryNoBlock P1-02：历史保留期内已退役的无关
// 服务（最后观测早于比较窗口）不得阻塞当前健康服务的回归恢复。
func TestAIAlertRegressionRetiredHistoryNoBlock(t *testing.T) {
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

	svcLive := protocol.AIServiceRecord{ID: "live", NodeID: "n1", Name: "live-svc", Metrics: &protocol.AIMetricsSnapshot{SampleValid: true}}
	svcRetired := protocol.AIServiceRecord{ID: "retired", NodeID: "n1", Name: "retired-svc", Metrics: &protocol.AIMetricsSnapshot{SampleValid: true}}

	// 退役服务：最后观测早于基线窗口起点（baseFrom = now-7200 = base）。
	hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcRetired}, base.Add(-time.Hour))

	// 活跃服务：第一小时基线 TTFT 100ms，第二小时 200ms（100% 回归）。
	const samples = 24
	for i := 0; i < samples*2; i++ {
		ts := base.Add(time.Duration(i) * 150 * time.Second)
		svcLive.Metrics.AvgTTFTMs = 100.0
		if i >= samples {
			svcLive.Metrics.AvgTTFTMs = 200.0
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcLive}, ts)
	}
	now := base.Add(time.Duration(samples*2) * 150 * time.Second)
	setAISnapshotFresh(mon, "n1", now)

	ev.nowFn = func() time.Time { return now }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("回归告警触发次数 = %d, 期望 1（退役服务不得阻塞触发）", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|live" {
		t.Fatalf("事件/受影响服务异常: %+v", events)
	}

	// 恢复阶段：活跃服务继续健康 100ms 采样铺满新窗口；退役服务保持陈旧。
	// 末次新鲜观测（>90s 陈旧不得作为恢复证据，P1-01 R2 case 3）。
	now2 := now.Add(time.Hour)
	for i := 0; i < samples; i++ {
		svcLive.Metrics.AvgTTFTMs = 100.0
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcLive}, now.Add(time.Duration(i)*150*time.Second))
	}
	hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcLive}, now2.Add(-10*time.Second))
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("退役服务不得阻塞恢复: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|live" {
		t.Fatalf("事件/受影响服务异常（history key 身份）: %+v", events)
	}
}

// gwSeed 单个网关观测种子：id（容器 ID 后缀）、自定义显示名、累计 (requests, errors)。
type gwSeed struct {
	id   string
	name string
	req  float64
	errs float64
}

// seedGwSnapshot 注入自定义显示名与累计计数的网关节点快照并落 history。
// 容器 ID = "c"+id，history key = n1|docker:<id>（aiServiceHistoryKey 模型）。
func seedGwSnapshot(t *testing.T, mon *AIMonitor, nodeID string, ts time.Time, svcs []gwSeed) {
	t.Helper()
	var services []protocol.AIServiceRecord
	for _, s := range svcs {
		services = append(services, protocol.AIServiceRecord{
			ID: s.id, NodeID: nodeID, Name: s.name, ContainerID: "c" + s.id,
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid:          true,
				GatewayCountersValid: true,
				RequestsTotal:        s.req,
				RequestErrorsTotal:   s.errs,
			},
		})
	}
	mon.mu.Lock()
	mon.snapshots[nodeID] = &nodeAISnapshot{
		Snapshot:    protocol.AIServicesSnapshot{CollectedAtUnix: ts.Unix(), Services: services},
		CollectedAt: ts.Unix(),
		LastGoodAt:  ts.Unix(),
	}
	mon.mu.Unlock()
	mon.history.recordSnapshot(nodeID, services, ts)
}

// TestAIAlertStableIdentityRenameAndCollision P1-01（R2 case 1/2）：
//  1. 显示名相同的两个网关以 history key 区分受影响身份（不互相吞并）；
//  2. 受影响网关 A 消失、同显示名网关 B 超阈时，活跃刷新保留 A 的未解析身份
//     并并入 B（不丢弃 A）；
//  3. A 改名后容器 ID 不变 → 身份稳定，A/B 均给出新鲜健康证据后恢复。
func TestAIAlertStableIdentityRenameAndCollision(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	rule := aiOnlyErrorRateRule(t, st, 5, 20)
	rule.Window = "1m" // 短窗口：让 A 的触发流量快速滑出窗口，构造「A 消失 + B 超阈」阶段
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	// t0：两个网关共享显示名 "gw"（容器 ID ca/cb）。
	seedGwSnapshot(t, mon, "n1", base, []gwSeed{
		{id: "a", name: "gw", req: 1000, errs: 10},
		{id: "b", name: "gw", req: 1000, errs: 10},
	})
	// t0+15s：cA 错误率 60% 超阈（200 请求 120 错误），cB 健康（2.5%）。
	seedGwSnapshot(t, mon, "n1", base.Add(15*time.Second), []gwSeed{
		{id: "a", name: "gw", req: 1200, errs: 130},
		{id: "b", name: "gw", req: 1200, errs: 15},
	})
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|docker:ca" {
		t.Fatalf("同显示名网关应以 history key 区分受影响身份: %+v", events[0].AIServices)
	}

	// t0+40s：cA 消失（改名 "gw-renamed" 后从快照移除），cB 超阈（400 请求 190 错误）。
	seedGwSnapshot(t, mon, "n1", base.Add(40*time.Second), []gwSeed{
		{id: "b", name: "gw", req: 1400, errs: 200},
	})
	// t0+80s：cA 的触发流量（t0+15s）已滑出 1m 窗口。刷新必须保留未恢复的 cA
	// 身份并并入新超阈的 cB，不得用当前超阈集合整体替换。
	ev.nowFn = func() time.Time { return base.Add(80 * time.Second) }
	evalOnce(ev)
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring {
		t.Fatalf("活跃事件应保持 firing: %+v", events)
	}
	if len(events[0].AIServices) != 2 || events[0].AIServices[0] != "n1|docker:ca" || events[0].AIServices[1] != "n1|docker:cb" {
		t.Fatalf("刷新必须保留未恢复的 cA 并并入新超阈的 cB: %+v", events[0].AIServices)
	}

	// t0+100s：cA 以新显示名 "gw-renamed" 重新出现（容器 ID 不变 → 身份稳定）
	// 且健康（100 请求 1 错误），cB 恢复健康（100 请求 4 错误 = 4% < 5%）。
	seedGwSnapshot(t, mon, "n1", base.Add(100*time.Second), []gwSeed{
		{id: "a", name: "gw-renamed", req: 1300, errs: 131},
		{id: "b", name: "gw", req: 1500, errs: 204},
	})
	ev.nowFn = func() time.Time { return base.Add(110 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("改名后身份稳定，恢复证据齐备应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("事件应 resolved: %+v", events)
	}
}

// TestAIAlertStaleObservationNotRecoveryEvidence P1-01（R2 case 3）：节点快照
// 新鲜但受影响服务最近一次观测已超新鲜度上限（90s）时，窗口内的残留合格流量
// 不得作为该身份的恢复证据；出现新鲜健康观测后才恢复。
func TestAIAlertStaleObservationNotRecoveryEvidence(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 20) // 默认 5m 窗口

	seedGwSnapshot(t, mon, "n1", base, []gwSeed{{id: "a", name: "gw-a", req: 1000, errs: 10}})
	// t0+20s：错误率 11.8% 超阈（5000 请求 590 错误）。
	seedGwSnapshot(t, mon, "n1", base.Add(20*time.Second), []gwSeed{{id: "a", name: "gw-a", req: 6000, errs: 600}})
	ev.nowFn = func() time.Time { return base.Add(25 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}

	// t0+320s：a 给出最后一次健康观测（1000 请求 10 错误）后静默。
	seedGwSnapshot(t, mon, "n1", base.Add(320*time.Second), []gwSeed{{id: "a", name: "gw-a", req: 7000, errs: 610}})
	// t0+420s：节点快照新鲜，但 a 最近观测在 100s 前（>90s）：窗口内残留
	// 合格流量（1000 请求，1% 错误率）不构成新鲜恢复证据 → 保持活跃。
	setAISnapshotFresh(mon, "n1", base.Add(420*time.Second))
	ev.nowFn = func() time.Time { return base.Add(420 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("陈旧观测不得作为恢复证据: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring {
		t.Fatalf("恢复证据不新鲜时事件应保持 firing: %+v", events)
	}

	// t0+500s：a 给出新鲜健康观测 → 恢复。
	seedGwSnapshot(t, mon, "n1", base.Add(500*time.Second), []gwSeed{{id: "a", name: "gw-a", req: 7200, errs: 612}})
	ev.nowFn = func() time.Time { return base.Add(505 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("新鲜健康证据齐备后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
}

// TestAIAlertRegressionStaleNoRecovery P1-01（R2 case 3，回归规则）：当前比较
// 窗口内有充足健康样本但最近一次观测超新鲜度上限（90s）时不得恢复；补一条
// 新鲜观测后恢复。
func TestAIAlertRegressionStaleNoRecovery(t *testing.T) {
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

	svcLive := protocol.AIServiceRecord{ID: "live", NodeID: "n1", Name: "live-svc", Metrics: &protocol.AIMetricsSnapshot{SampleValid: true}}
	const samples = 24 // 每 150s 一个采样，1h 覆盖 24 个
	for i := 0; i < samples*2; i++ {
		ts := base.Add(time.Duration(i) * 150 * time.Second)
		svcLive.Metrics.AvgTTFTMs = 100.0
		if i >= samples {
			svcLive.Metrics.AvgTTFTMs = 200.0
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcLive}, ts)
	}
	now := base.Add(time.Duration(samples*2) * 150 * time.Second)
	setAISnapshotFresh(mon, "n1", now)
	ev.nowFn = func() time.Time { return now }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("回归告警触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|live" {
		t.Fatalf("事件/受影响服务异常（history key 身份）: %+v", events)
	}

	// 恢复阶段：新窗口铺满健康 100ms 采样，但最近一次观测在 150s 前（>90s，
	// 陈旧）：不得作为恢复证据，事件保持 firing。
	now2 := now.Add(time.Hour)
	for i := 0; i < samples; i++ {
		svcLive.Metrics.AvgTTFTMs = 100.0
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcLive}, now.Add(time.Duration(i)*150*time.Second))
	}
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("陈旧观测不得作为回归恢复证据: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring {
		t.Fatalf("恢复证据不新鲜时事件应保持 firing: %+v", events)
	}

	// 补一条新鲜健康观测 → 恢复。
	hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcLive}, now2.Add(-10*time.Second))
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("新鲜健康证据齐备后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
}
