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
	aip := newAIAlertEvaluator(mon, st)
	ev.aiProvider = aip
	ev.aiKeyResolver = aip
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

// seedRawSnapshot 注入完全自定义的服务记录列表（Metrics 可为 nil：构造「记录
// 出现但无有效指标观测」的轮次，P1-01 R3）并落 history。
func seedRawSnapshot(t *testing.T, mon *AIMonitor, nodeID string, ts time.Time, records []protocol.AIServiceRecord) {
	t.Helper()
	mon.mu.Lock()
	mon.snapshots[nodeID] = &nodeAISnapshot{
		Snapshot:    protocol.AIServicesSnapshot{CollectedAtUnix: ts.Unix(), Services: records},
		CollectedAt: ts.Unix(),
		LastGoodAt:  ts.Unix(),
	}
	mon.mu.Unlock()
	mon.history.recordSnapshot(nodeID, records, ts)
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

// TestAIAlertRecoveryRequiresPresentService P1-01（R3）：最近消失的服务不得凭
// 历史流量与旧时间戳充当恢复证据。受影响网关从最近一次快照消失，但其最后有效
// 观测仍在新鲜窗口内且触发流量仍在评估窗口内（eligible 但不在场）时事件保持
// firing；服务重新出现并健康后才 resolve。
func TestAIAlertRecoveryRequiresPresentService(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	rule := aiOnlyErrorRateRule(t, st, 5, 10)
	rule.Window = "1m"
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	// t0：双网关基线。
	seedAISnapshotCustom(t, mon, "n1", base, []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1000, 10}, "svc-b": {1000, 10},
	})
	// t0+15s：svc-a 错误率 60% 超阈（100 请求 60 错误），svc-b 健康。
	seedAISnapshotCustom(t, mon, "n1", base.Add(15*time.Second), []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1100, 70}, "svc-b": {1200, 15},
	})
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}

	// t0+30s：svc-a 给出最后一次健康观测（50 请求 2 错误）；t0+40s 从快照消失。
	seedAISnapshotCustom(t, mon, "n1", base.Add(30*time.Second), []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1150, 72}, "svc-b": {1250, 16},
	})
	seedAISnapshotCustom(t, mon, "n1", base.Add(40*time.Second), []string{"svc-b"}, map[string][2]float64{
		"svc-b": {6200, 25},
	})
	// t0+80s：svc-a 最后有效观测（t0+30s，50s 前）仍新鲜，其流量（t0+30s 采样）
	// 仍在 1m 窗口内（eligible），但 svc-a 不在最近一次快照（snapTS=t0+40s）→
	// 不构成恢复证据；事件保持 firing。
	ev.nowFn = func() time.Time { return base.Add(80 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("消失服务不得凭历史流量充当恢复证据: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|docker:csvc-a" {
		t.Fatalf("事件应保持 firing 且保留消失的受影响身份: %+v", events)
	}

	// t0+100s：svc-a 重新出现且健康（50 请求 1 错误）→ 恢复证据齐备，resolve。
	seedAISnapshotCustom(t, mon, "n1", base.Add(100*time.Second), []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1200, 73}, "svc-b": {6300, 26},
	})
	ev.nowFn = func() time.Time { return base.Add(110 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("重新出现并健康后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
}

// TestAIAlertRecoveryWithoutValidGatewayMetrics P1-01（R3/R4/R5）：UpdatedAt 随服务
// 记录出现即推进（含无指标载荷轮次），不得单独作为恢复新鲜度证据。两个证据缺口
// 独立验证（互不掩盖）：(1) svc-a 在最新快照在场，但最近一次有效网关观测已超
// 90s（非 nil 且 SampleValid=false / GatewayCountersValid=false 的载荷不推进有效
// 观测时间），期间没有任何更晚的有效样本；(2) svc-a 有新鲜有效观测，但在同一
// Unix 秒的两份快照中从最新一份消失（在场判定按快照代号）。事件全程保持 firing，
// svc-a 重新出现并给出有效健康观测后恢复。
func TestAIAlertRecoveryWithoutValidGatewayMetrics(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 10) // 默认 5m 窗口

	seedAISnapshotCustom(t, mon, "n1", base, []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1000, 10}, "svc-b": {1000, 10},
	})
	seedAISnapshotCustom(t, mon, "n1", base.Add(15*time.Second), []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1100, 70}, "svc-b": {1200, 15},
	})
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}

	// t0+40s：svc-a 最后一次有效网关观测（健康 50 请求 2 错误）。
	seedAISnapshotCustom(t, mon, "n1", base.Add(40*time.Second), []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1150, 72}, "svc-b": {1250, 16},
	})
	// t0+100..250s：svc-a 载荷非 nil 但 SampleValid=false 且
	// GatewayCountersValid=false（累计计数器缓慢爬升）：不得推进 LastValidTS /
	// LastGwValidTS；svc-b 持续健康推进计数。
	bCounter := map[float64]float64{100: 6200, 150: 6250, 200: 6300, 250: 6350}
	bErr := map[float64]float64{100: 25, 150: 26, 200: 27, 250: 28}
	aCounter := map[float64]float64{100: 1155, 150: 1160, 200: 1165, 250: 1170}
	for _, off := range []float64{100, 150, 200, 250} {
		seedRawSnapshot(t, mon, "n1", base.Add(time.Duration(off)*time.Second), []protocol.AIServiceRecord{
			{
				ID: "svc-a", NodeID: "n1", Name: "svc-a", ContainerID: "csvc-a",
				Metrics: &protocol.AIMetricsSnapshot{
					SampleValid: false, GatewayCountersValid: false,
					RequestsTotal: aCounter[off], RequestErrorsTotal: 72,
				},
			},
			{
				ID: "svc-b", NodeID: "n1", Name: "svc-b", ContainerID: "csvc-b",
				Metrics: &protocol.AIMetricsSnapshot{
					SampleValid: true, GatewayCountersValid: true,
					RequestsTotal: bCounter[off], RequestErrorsTotal: bErr[off],
				},
			},
		})
	}
	// t0+320s 评估：svc-a 在最新快照（t0+250）在场，但最近一次有效网关观测停在
	// t0+40s（280s 前 > 90s 新鲜度上限，无效载荷未推进），且 t0+40s 之后没有任何
	// 更晚的有效样本；触发流量已滑出 5m 窗口（窗口内 svc-a 健康），svc-b 健康。
	// 独立验证「在场但无新鲜有效观测」不构成恢复证据。
	ev.nowFn = func() time.Time { return base.Add(320 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("在场但无新鲜有效网关观测不得 resolve: resolved = %d", rec.count("alert_resolved"))
	}

	// t0+330s 同一 Unix 秒内两份快照：快照 A 含 svc-a（有效健康观测 60 请求
	// 1 错误，有效观测时间新鲜），快照 B 仅 svc-b（svc-a 本轮消失）。在场判定按
	// 快照代号：svc-a 停在快照 A 的代号，不得凭 UpdatedAt==snapTS 的秒级相等充当
	// 在场证据。
	seedRawSnapshot(t, mon, "n1", base.Add(330*time.Second), []protocol.AIServiceRecord{
		{
			ID: "svc-a", NodeID: "n1", Name: "svc-a", ContainerID: "csvc-a",
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid: true, GatewayCountersValid: true,
				RequestsTotal: 1230, RequestErrorsTotal: 73,
			},
		},
		{
			ID: "svc-b", NodeID: "n1", Name: "svc-b", ContainerID: "csvc-b",
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid: true, GatewayCountersValid: true,
				RequestsTotal: 6400, RequestErrorsTotal: 29,
			},
		},
	})
	seedRawSnapshot(t, mon, "n1", base.Add(330*time.Second), []protocol.AIServiceRecord{
		{
			ID: "svc-b", NodeID: "n1", Name: "svc-b", ContainerID: "csvc-b",
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid: true, GatewayCountersValid: true,
				RequestsTotal: 6400, RequestErrorsTotal: 29,
			},
		},
	})
	// t0+340s 评估：svc-a 有新鲜有效观测（t0+330）但在最新快照（同秒快照 B）中
	// 消失 → 不构成恢复证据；svc-b 健康。独立验证「新鲜有效观测但已消失」不
	// 构成恢复证据（与上一阶段的新鲜度缺口互不掩盖）。
	ev.nowFn = func() time.Time { return base.Add(340 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("新鲜有效观测但已从最新快照消失不得 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring {
		t.Fatalf("证据不全时事件应保持 firing: %+v", events)
	}

	// t0+350s：svc-a 重新出现并给出有效健康观测（10 请求 1 错误）→ 恢复。
	seedRawSnapshot(t, mon, "n1", base.Add(350*time.Second), []protocol.AIServiceRecord{
		{
			ID: "svc-a", NodeID: "n1", Name: "svc-a", ContainerID: "csvc-a",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GatewayCountersValid: true, RequestsTotal: 1240, RequestErrorsTotal: 74},
		},
		{
			ID: "svc-b", NodeID: "n1", Name: "svc-b", ContainerID: "csvc-b",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GatewayCountersValid: true, RequestsTotal: 6410, RequestErrorsTotal: 29},
		},
	})
	ev.nowFn = func() time.Time { return base.Add(360 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("有效健康观测后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
}

// TestAIAlertLegacyAgentGatewayRecovers R10-P1-01：旧 Agent（pre-S1，无
// GatewayCountersValid 字段，SampleValid=true + 非零累计计数器）以累计计数器
// 触发错误率告警后，持续旧格式健康流量：LastGwValidTS 经兼容性资格谓词正常
// 推进，breach 样本滑出 5m 窗口后事件自动恢复（不得永久 firing）。显式无效
// 遥测（SampleValid=false / 累计全零 / 无效增量）不推进 LastGwValidTS 的语义
// 由 TestAIAlertRecoveryWithoutValidGatewayMetrics 独立覆盖。
func TestAIAlertLegacyAgentGatewayRecovers(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 20) // 默认 5m 窗口

	// 旧 Agent 载荷：GatewayCountersValid 缺省（false），SampleValid=true。
	legacy := func(req, errs float64) []protocol.AIServiceRecord {
		return []protocol.AIServiceRecord{{
			ID: "svc-a", NodeID: "n1", Name: "svc-a", ContainerID: "csvc-a",
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid: true, RequestsTotal: req, RequestErrorsTotal: errs,
			},
		}}
	}

	// 基线 1000/10 → 15s 后 1200/130：窗口内 200 请求 120 错误 = 60% ≥ 5% → 触发。
	seedRawSnapshot(t, mon, "n1", base, legacy(1000, 10))
	seedRawSnapshot(t, mon, "n1", base.Add(15*time.Second), legacy(1200, 130))
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}

	// 持续旧格式健康流量（每 60s 200 请求 3 错误），breach 样本逐步滑出窗口。
	seedRawSnapshot(t, mon, "n1", base.Add(60*time.Second), legacy(1400, 133))
	seedRawSnapshot(t, mon, "n1", base.Add(120*time.Second), legacy(1600, 136))
	seedRawSnapshot(t, mon, "n1", base.Add(180*time.Second), legacy(1800, 139))
	seedRawSnapshot(t, mon, "n1", base.Add(240*time.Second), legacy(2000, 142))

	// t0+320s 评估：窗口 [t0+20, t0+320) 只含健康样本（800 请求 12 错误 = 1.5%），
	// 且 LastGwValidTS 已被旧格式健康流量推进到 t0+240（80s ≤ 90s 新鲜度上限）
	// → 自动恢复。
	ev.nowFn = func() time.Time { return base.Add(320 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("旧 Agent 持续健康流量后应自动 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("事件状态异常: %+v", events)
	}
}

// TestAIAlertTerminalResolvePersistFailureKeepsAffected P1-01（R5）：空集终态
// 恢复的 resolve 落盘失败时，内存受影响集合必须保留（事件 AIServices 同步保留）。
// 否则内存 affectedServices 被提前清空后，aiRecoveryEvidenceComplete 对空集恒为
// true：svc-a 随后消失时 svc-b 的健康证据即可在无 A 新证据的情况下 resolve 事件
// （重启前后行为分叉）。resolve 持久化恢复且 svc-a 重新出现并给出新鲜健康证据后
// 才真正恢复。
func TestAIAlertTerminalResolvePersistFailureKeepsAffected(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, rec, mon, _ := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	rule := aiOnlyErrorRateRule(t, st, 5, 10) // 默认 5m 窗口

	seedAISnapshotCustom(t, mon, "n1", base, []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1000, 10}, "svc-b": {1000, 10},
	})
	// t0+15s：svc-a 错误率 60% 超阈，svc-b 健康 → 触发，受影响身份 [svc-a]。
	seedAISnapshotCustom(t, mon, "n1", base.Add(15*time.Second), []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1100, 70}, "svc-b": {1200, 15},
	})
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}

	// t0+40s：svc-a 最后有效观测；t0+100..250s 无效载荷爬升（不推进有效观测时间）；
	// t0+316s：svc-a 重新给出新鲜有效健康观测（10 请求 0 错误），且 t0+15s 超阈
	// 样本已滑出 5m 评估窗口（窗口起点 t0+20s）→ svc-a 在场、健康、有效观测
	// 新鲜 → 空集终态恢复条件齐备。
	seedAISnapshotCustom(t, mon, "n1", base.Add(40*time.Second), []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1150, 72}, "svc-b": {1250, 16},
	})
	bCounter := map[float64]float64{100: 6200, 150: 6250, 200: 6300, 250: 6350}
	bErr := map[float64]float64{100: 25, 150: 26, 200: 27, 250: 28}
	aCounter := map[float64]float64{100: 1155, 150: 1160, 200: 1165, 250: 1170}
	for _, off := range []float64{100, 150, 200, 250} {
		seedRawSnapshot(t, mon, "n1", base.Add(time.Duration(off)*time.Second), []protocol.AIServiceRecord{
			{
				ID: "svc-a", NodeID: "n1", Name: "svc-a", ContainerID: "csvc-a",
				Metrics: &protocol.AIMetricsSnapshot{
					SampleValid: false, GatewayCountersValid: false,
					RequestsTotal: aCounter[off], RequestErrorsTotal: 72,
				},
			},
			{
				ID: "svc-b", NodeID: "n1", Name: "svc-b", ContainerID: "csvc-b",
				Metrics: &protocol.AIMetricsSnapshot{
					SampleValid: true, GatewayCountersValid: true,
					RequestsTotal: bCounter[off], RequestErrorsTotal: bErr[off],
				},
			},
		})
	}
	seedAISnapshotCustom(t, mon, "n1", base.Add(316*time.Second), []string{"svc-a", "svc-b"}, map[string][2]float64{
		"svc-a": {1180, 72}, "svc-b": {1300, 17},
	})

	// t0+320s 评估：5m 窗口 [t0+20s, t0+320s) 不再包含 t0+15s 超阈样本，本轮无
	// 超阈 → 空集终态恢复（pruned 为空）触发 resolve，落盘失败。事件保持 firing
	// 且 AIServices 仍为 [svc-a key]；内存 affectedServices 不得前移为空。必须
	// 验证 resolved 状态写盘确实被尝试（且失败）。
	resolveWriteAttempts := 0
	st.persistEventsFn = func(events []AlertEvent) error {
		for _, e := range events {
			if e.Status == AlertStatusResolved {
				resolveWriteAttempts++
			}
		}
		return fmt.Errorf("磁盘写失败")
	}
	ev.nowFn = func() time.Time { return base.Add(320 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("resolve 落盘失败不得报告恢复: resolved = %d", rec.count("alert_resolved"))
	}
	if resolveWriteAttempts != 1 {
		t.Fatalf("终态恢复必须实际尝试一次 resolved 状态写盘: attempts = %d", resolveWriteAttempts)
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|docker:csvc-a" {
		t.Fatalf("resolve 落盘失败后事件应保留受影响身份: %+v", events)
	}
	rst := ev.state["n1"][rule.ID]
	if rst == nil || len(rst.affectedServices) != 1 || rst.affectedServices[0] != "n1|docker:csvc-a" {
		t.Fatalf("resolve 落盘失败后内存 affectedServices 应保留 svc-a: %+v", rst)
	}

	// t0+340s 快照 + t0+350s 评估：持久化已恢复；svc-a 消失（最新快照仅
	// svc-b），svc-b 健康。内存受影响集合保留 [svc-a] → 恢复证据不全，事件
	// 保持 firing（不得凭 svc-b 单独 resolve）。
	st.persistEventsFn = nil
	seedRawSnapshot(t, mon, "n1", base.Add(340*time.Second), []protocol.AIServiceRecord{
		{
			ID: "svc-b", NodeID: "n1", Name: "svc-b", ContainerID: "csvc-b",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GatewayCountersValid: true, RequestsTotal: 6400, RequestErrorsTotal: 29},
		},
	})
	ev.nowFn = func() time.Time { return base.Add(350 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("svc-a 消失后不得凭 svc-b 健康证据 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|docker:csvc-a" {
		t.Fatalf("svc-a 消失后事件 AIServices 应仍为 svc-a: %+v", events)
	}
	if rst := ev.state["n1"][rule.ID]; rst == nil || len(rst.affectedServices) != 1 || rst.affectedServices[0] != "n1|docker:csvc-a" {
		t.Fatalf("svc-a 消失后内存 affectedServices 应仍为 svc-a: %+v", rst)
	}

	// t0+360s：svc-a 重新出现并给出有效健康观测（10 请求 1 错误，窗口错误率
	// 2.5%）→ 终态恢复提交成功。
	seedRawSnapshot(t, mon, "n1", base.Add(360*time.Second), []protocol.AIServiceRecord{
		{
			ID: "svc-a", NodeID: "n1", Name: "svc-a", ContainerID: "csvc-a",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GatewayCountersValid: true, RequestsTotal: 1190, RequestErrorsTotal: 73},
		},
		{
			ID: "svc-b", NodeID: "n1", Name: "svc-b", ContainerID: "csvc-b",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GatewayCountersValid: true, RequestsTotal: 6410, RequestErrorsTotal: 29},
		},
	})
	ev.nowFn = func() time.Time { return base.Add(370 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("svc-a 重新给出新鲜健康证据后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("事件应 resolved: %+v", events)
	}
}

// TestAIAlertRegressionPartialRecoveryPersists P1-01（R3）：回归规则部分恢复且
// 本轮无超阈时，已恢复身份必须增量移除并持久化（事件 AIServices），不再要求
// 全部先前受影响服务同时健康；证据不足的序列不得充当健康证据。
func TestAIAlertRegressionPartialRecoveryPersists(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.DurationSec = 0
	rule.Window = "30m"
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))

	svcA := protocol.AIServiceRecord{ID: "ra", NodeID: "n1", Name: "svc-a", Metrics: &protocol.AIMetricsSnapshot{SampleValid: true}}
	svcB := protocol.AIServiceRecord{ID: "rb", NodeID: "n1", Name: "svc-b", Metrics: &protocol.AIMetricsSnapshot{SampleValid: true}}

	// [base, base+60m)：每分钟一采样。前 30m 基线 a/b=100ms；后 30m a=200ms、
	// b=300ms（双双回归超阈）。
	for i := 0; i < 60; i++ {
		svcA.Metrics.AvgTTFTMs = 100
		svcB.Metrics.AvgTTFTMs = 100
		if i >= 30 {
			svcA.Metrics.AvgTTFTMs = 200
			svcB.Metrics.AvgTTFTMs = 300
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcA, svcB}, base.Add(time.Duration(i)*time.Minute))
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || len(events[0].AIServices) != 2 || events[0].AIServices[0] != "n1|ra" || events[0].AIServices[1] != "n1|rb" {
		t.Fatalf("受影响身份异常: %+v", events)
	}

	// [base+60m, base+90m)：a 恢复健康（100ms，每分钟采样）；b 仅 61m/62m 两条
	// 采样（当前窗口 [60m,90m) 内有效样本 <5 → 证据不足，无可行动发现）。
	for i := 0; i < 30; i++ {
		svcA.Metrics.AvgTTFTMs = 100
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcA}, base.Add(60*time.Minute+time.Duration(i)*time.Minute))
	}
	svcB.Metrics.AvgTTFTMs = 100
	hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcB}, base.Add(61*time.Minute))
	hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcB}, base.Add(62*time.Minute))
	now2 := base.Add(90 * time.Minute)
	svcA.Metrics.AvgTTFTMs = 100
	hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcA}, now2.Add(-10*time.Second))
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("b 证据不足不得整体 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	// a 已恢复：增量移除并持久化（AIServices=[n1|rb]，版本 2）；b 仍无证据，
	// 事件保持 firing。
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|rb" || events[0].AIServicesVer != aiAIServicesIdentityVer {
		t.Fatalf("部分恢复必须增量持久化受影响集合: %+v", events)
	}

	// [base+90m, base+120m)：b 铺满健康采样（基线 [60m,90m) 与当前窗口均充分）
	// → 恢复证据齐备，resolve。
	for i := 0; i < 60; i++ {
		svcA.Metrics.AvgTTFTMs = 100
		svcB.Metrics.AvgTTFTMs = 100
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcA, svcB}, base.Add(90*time.Minute+time.Duration(i)*time.Minute))
	}
	now3 := base.Add(150 * time.Minute)
	svcA.Metrics.AvgTTFTMs = 100
	svcB.Metrics.AvgTTFTMs = 100
	hist.recordSnapshot("n1", []protocol.AIServiceRecord{svcA, svcB}, now3.Add(-10*time.Second))
	setAISnapshotFresh(mon, "n1", now3)
	ev.nowFn = func() time.Time { return now3 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("全部恢复证据齐备后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
}

// TestAIAlertLegacyDisplayNameRestartMigration R3-P1-01：跨版本重启 fixture。
// Round-2 持久化的受影响身份是显示名（AIServicesVer=0）；重启 rehydrate 经
// aiKeyResolver 把无歧义显示名迁移为稳定 history key 后，服务恢复健康即正常
// resolve（旧实现显示名与 history key 永不匹配，事件永久悬挂）。重启使用完全
// 独立的 AlertStore / AIMonitor / history（启动时 history 为空）：首个 tick 无
// 法解析显示名时必须保留 affectedLegacy 待后续 tick 重试（R4），延迟的首个服务
// 观测落地后完成迁移并恢复。
func TestAIAlertLegacyDisplayNameRestartMigration(t *testing.T) {
	base := time.Unix(1700000000, 0)
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 20)

	ms := newMockStore()
	rec := &recorder{}
	ev1 := newAlertEvaluator(ms, st, rec, rec)
	mon := NewAIMonitor(nil, nil, nil)
	hist := newAIHistoryStore("")
	mon.history = hist
	aip1 := newAIAlertEvaluator(mon, st)
	ev1.aiProvider = aip1
	ev1.aiKeyResolver = aip1
	node := onlineNode("n1")
	node.LastSeen = base
	ms.addNode(node)
	seedAISnapshotCustom(t, mon, "n1", base, []string{"a"}, map[string][2]float64{"a": {1000, 10}})
	seedAISnapshotCustom(t, mon, "n1", base.Add(15*time.Second), []string{"a"}, map[string][2]float64{"a": {1200, 130}})
	ev1.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev1)
	events, _ := st.ListEvents("")
	if len(events) != 1 || len(events[0].AIServices) != 1 || events[0].AIServices[0] != "n1|docker:ca" {
		t.Fatalf("首轮触发事件异常: %+v", events)
	}

	// 跨版本 fixture：把持久化事件改写为 Round-2 遗留显示名（ver 0）。
	st.mu.Lock()
	st.events[0].AIServices = []string{"a"}
	st.events[0].AIServicesVer = 0
	err = st.persistEventsLocked()
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	// 重启：全新 AlertStore 从盘加载遗留事件，全新评估器 rehydrate；AIMonitor /
	// history 同样独立重建（启动时为空）。
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ms2 := newMockStore()
	rec2 := &recorder{}
	ev2 := newAlertEvaluator(ms2, st2, rec2, rec2)
	mon2 := NewAIMonitor(nil, nil, nil)
	hist2 := newAIHistoryStore("")
	mon2.history = hist2
	aip2 := newAIAlertEvaluator(mon2, st2)
	ev2.aiProvider = aip2
	ev2.aiKeyResolver = aip2
	node2 := onlineNode("n1")
	node2.LastSeen = base.Add(5 * time.Minute)
	ms2.addNode(node2)

	// 重启后首个 tick（t0+30s）：history 为空，显示名 "a" 无匹配序列 → 身份未
	// 解析，affectedLegacy 保留；无快照数据不构成恢复。事件保持 firing。
	ev2.nowFn = func() time.Time { return base.Add(30 * time.Second) }
	evalOnce(ev2)
	if rec2.count("alert_resolved") != 0 {
		t.Fatalf("history 为空时不得 resolve: resolved = %d", rec2.count("alert_resolved"))
	}
	events2, _ := st2.ListEvents("")
	if len(events2) != 1 || events2[0].Status != AlertStatusFiring {
		t.Fatalf("首个 tick 后事件应保持 firing: %+v", events2)
	}

	// t0+315s：延迟的首个服务观测落地（建立网关计数器基线）；t0+330s 第二条
	// 观测给出健康流量（50 请求 2 错误，4% < 5%），t0+15s 触发流量已滑出 5m
	// 窗口。后续 tick 重试解析：显示名 "a" 唯一匹配 n1|docker:ca → 迁移完成，
	// 恢复证据齐备 → resolve。
	seedAISnapshotCustom(t, mon2, "n1", base.Add(315*time.Second), []string{"a"}, map[string][2]float64{"a": {1200, 130}})
	seedAISnapshotCustom(t, mon2, "n1", base.Add(330*time.Second), []string{"a"}, map[string][2]float64{"a": {1250, 132}})
	ev2.nowFn = func() time.Time { return base.Add(340 * time.Second) }
	evalOnce(ev2)
	if rec2.count("alert_resolved") != 1 {
		t.Fatalf("遗留显示名延迟解析后应 resolve: resolved = %d", rec2.count("alert_resolved"))
	}
	events2, _ = st2.ListEvents("")
	if len(events2) != 1 || events2[0].Status != AlertStatusResolved {
		t.Fatalf("事件应 resolved: %+v", events2)
	}
}

// TestAIAlertLegacyDisplayNameTwoStageRestart R3-P1-01（R5）：部分迁移期间的
// 第二次重启。遗留事件含两个显示名 [a, b]；第一次重启后 a 的序列出现并解析、
// 增量恢复持久化 AIServices=[b]（b 仍未解析）——混合集合必须保留遗留版本
// （AIServicesVer=0），否则第二次重启 rehydrate 会误判迁移已完成，b 的显示名
// 永久无法匹配恢复证据。b 的序列在第二次重启后出现：解析为稳定 key 并正常恢复。
func TestAIAlertLegacyDisplayNameTwoStageRestart(t *testing.T) {
	base := time.Unix(1700000000, 0)
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 20)

	ms := newMockStore()
	rec := &recorder{}
	ev1 := newAlertEvaluator(ms, st, rec, rec)
	mon := NewAIMonitor(nil, nil, nil)
	hist := newAIHistoryStore("")
	mon.history = hist
	aip1 := newAIAlertEvaluator(mon, st)
	ev1.aiProvider = aip1
	ev1.aiKeyResolver = aip1
	node := onlineNode("n1")
	node.LastSeen = base
	ms.addNode(node)
	// t0+15s：a（60%）与 b（40%）双双超阈 → 受影响身份 [ca, cb]。
	seedAISnapshotCustom(t, mon, "n1", base, []string{"a", "b"}, map[string][2]float64{
		"a": {1000, 10}, "b": {1000, 10},
	})
	seedAISnapshotCustom(t, mon, "n1", base.Add(15*time.Second), []string{"a", "b"}, map[string][2]float64{
		"a": {1100, 70}, "b": {1200, 90},
	})
	ev1.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev1)
	events, _ := st.ListEvents("")
	if len(events) != 1 || len(events[0].AIServices) != 2 || events[0].AIServices[0] != "n1|docker:ca" || events[0].AIServices[1] != "n1|docker:cb" {
		t.Fatalf("首轮触发事件异常: %+v", events)
	}

	// 跨版本 fixture：持久化事件改写为 Round-2 遗留显示名（ver 0）。
	st.mu.Lock()
	st.events[0].AIServices = []string{"a", "b"}
	st.events[0].AIServicesVer = 0
	err = st.persistEventsLocked()
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	// 第一次重启：全新 AlertStore / AIMonitor / history。
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ms2 := newMockStore()
	rec2 := &recorder{}
	ev2 := newAlertEvaluator(ms2, st2, rec2, rec2)
	mon2 := NewAIMonitor(nil, nil, nil)
	hist2 := newAIHistoryStore("")
	mon2.history = hist2
	aip2 := newAIAlertEvaluator(mon2, st2)
	ev2.aiProvider = aip2
	ev2.aiKeyResolver = aip2
	node2 := onlineNode("n1")
	node2.LastSeen = base.Add(5 * time.Minute)
	ms2.addNode(node2)

	// t0+30s：history 为空，两个显示名均未解析，事件保持 firing。
	ev2.nowFn = func() time.Time { return base.Add(30 * time.Second) }
	evalOnce(ev2)
	if rec2.count("alert_resolved") != 0 {
		t.Fatalf("history 为空时不得 resolve: resolved = %d", rec2.count("alert_resolved"))
	}

	// t0+315s：a 的序列建立基线；t0+330s：a 健康流量（50 请求 2 错误，4% < 5%）。
	// t0+340s 评估：a 解析为 n1|docker:ca 并给出新鲜健康证据；b 无序列仍未解析。
	// 增量恢复：pruned=[b] 落盘（混合集合 → AIServicesVer 必须保持 0）。
	seedAISnapshotCustom(t, mon2, "n1", base.Add(315*time.Second), []string{"a"}, map[string][2]float64{"a": {1200, 130}})
	seedAISnapshotCustom(t, mon2, "n1", base.Add(330*time.Second), []string{"a"}, map[string][2]float64{"a": {1250, 132}})
	ev2.nowFn = func() time.Time { return base.Add(340 * time.Second) }
	evalOnce(ev2)
	if rec2.count("alert_resolved") != 0 {
		t.Fatalf("b 未解析不得整体 resolve: resolved = %d", rec2.count("alert_resolved"))
	}
	events2, _ := st2.ListEvents("")
	if len(events2) != 1 || events2[0].Status != AlertStatusFiring || len(events2[0].AIServices) != 1 || events2[0].AIServices[0] != "b" || events2[0].AIServicesVer != 0 {
		t.Fatalf("部分迁移后事件应保留遗留显示名与版本 0: %+v", events2)
	}

	// 第二次重启（b 的序列尚未出现）：rehydrate 必须仍标记 affectedLegacy
	// （AIServicesVer=0 < 当前版本），b 待后续 tick 继续解析。
	st3, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ms3 := newMockStore()
	rec3 := &recorder{}
	ev3 := newAlertEvaluator(ms3, st3, rec3, rec3)
	mon3 := NewAIMonitor(nil, nil, nil)
	hist3 := newAIHistoryStore("")
	mon3.history = hist3
	aip3 := newAIAlertEvaluator(mon3, st3)
	ev3.aiProvider = aip3
	ev3.aiKeyResolver = aip3
	node3 := onlineNode("n1")
	node3.LastSeen = base.Add(7 * time.Minute)
	ms3.addNode(node3)

	// t0+400s：history 为空，b 未解析，事件保持 firing。
	ev3.nowFn = func() time.Time { return base.Add(400 * time.Second) }
	evalOnce(ev3)
	if rec3.count("alert_resolved") != 0 {
		t.Fatalf("第二次重启后 history 为空不得 resolve: resolved = %d", rec3.count("alert_resolved"))
	}

	// t0+415s：b 的序列建立基线；t0+430s：b 健康流量（100 请求 4 错误，4% < 5%）。
	// t0+440s 评估：b 解析为 n1|docker:cb 并给出新鲜健康证据（a 的 t0+315/330s
	// 观测在窗口内健康但已从最新快照消失，不构成证据）→ 空集终态恢复 resolve。
	seedAISnapshotCustom(t, mon3, "n1", base.Add(415*time.Second), []string{"b"}, map[string][2]float64{"b": {1300, 95}})
	seedAISnapshotCustom(t, mon3, "n1", base.Add(430*time.Second), []string{"b"}, map[string][2]float64{"b": {1400, 99}})
	ev3.nowFn = func() time.Time { return base.Add(440 * time.Second) }
	evalOnce(ev3)
	if rec3.count("alert_resolved") != 1 {
		t.Fatalf("第二次重启后 b 延迟解析应 resolve: resolved = %d", rec3.count("alert_resolved"))
	}
	events3, _ := st3.ListEvents("")
	if len(events3) != 1 || events3[0].Status != AlertStatusResolved {
		t.Fatalf("事件应 resolved: %+v", events3)
	}
}

// TestAIAlertLegacyAmbiguousNameMigration R3-P1-01：同显示名多序列时遗留身份
// 保守展开为全部匹配 key，恢复需全部健康；部分健康时受影响集合收敛到未恢复
// key，全部恢复后 resolve。
func TestAIAlertLegacyAmbiguousNameMigration(t *testing.T) {
	base := time.Unix(1700000000, 0)
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	aiDisableOthers(t, st, "ar_ai_error_rate_high")
	aiOnlyErrorRateRule(t, st, 5, 20)

	ms := newMockStore()
	rec := &recorder{}
	ev1 := newAlertEvaluator(ms, st, rec, rec)
	mon := NewAIMonitor(nil, nil, nil)
	hist := newAIHistoryStore("")
	mon.history = hist
	aip1 := newAIAlertEvaluator(mon, st)
	ev1.aiProvider = aip1
	ev1.aiKeyResolver = aip1
	node := onlineNode("n1")
	node.LastSeen = base
	ms.addNode(node)
	gwRec := func(id string, req, errs float64) protocol.AIServiceRecord {
		return protocol.AIServiceRecord{
			ID: id, NodeID: "n1", Name: "gw", ContainerID: "c" + id,
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid: true, GatewayCountersValid: true,
				RequestsTotal: req, RequestErrorsTotal: errs,
			},
		}
	}
	seedRawSnapshot(t, mon, "n1", base, []protocol.AIServiceRecord{gwRec("ca", 1000, 10), gwRec("cb", 1000, 10)})
	seedRawSnapshot(t, mon, "n1", base.Add(15*time.Second), []protocol.AIServiceRecord{gwRec("ca", 1200, 130), gwRec("cb", 1200, 15)})
	ev1.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	evalOnce(ev1)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}

	// 跨版本 fixture：遗留显示名 "gw"（同显示名双序列）。
	st.mu.Lock()
	st.events[0].AIServices = []string{"gw"}
	st.events[0].AIServicesVer = 0
	err = st.persistEventsLocked()
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ms2 := newMockStore()
	rec2 := &recorder{}
	ev2 := newAlertEvaluator(ms2, st2, rec2, rec2)
	aip2 := newAIAlertEvaluator(mon, st2)
	ev2.aiProvider = aip2
	ev2.aiKeyResolver = aip2
	node2 := onlineNode("n1")
	node2.LastSeen = base.Add(6 * time.Minute)
	ms2.addNode(node2)
	// t0+300s：ca 健康（50 请求 2 错误），cb 仍超阈（200 请求 185 错误）。
	// 迁移展开 [n1|docker:ca, n1|docker:cb]；cb 超阈、ca 健康 → 合并后受影响
	// 集合收敛到 cb，事件保持 firing。t0+317s 评估：t0+15s 触发流量已滑出 5m 窗口。
	seedRawSnapshot(t, mon, "n1", base.Add(300*time.Second), []protocol.AIServiceRecord{gwRec("ca", 1250, 132), gwRec("cb", 1400, 200)})
	ev2.nowFn = func() time.Time { return base.Add(317 * time.Second) }
	evalOnce(ev2)
	events2, _ := st2.ListEvents("")
	if len(events2) != 1 || events2[0].Status != AlertStatusFiring || len(events2[0].AIServices) != 1 || events2[0].AIServices[0] != "n1|docker:ccb" {
		t.Fatalf("歧义遗留身份迁移后应收敛到未恢复 key: %+v", events2)
	}
	// t0+400s / t0+600s：cb 持续健康（各 100 请求 4 错误 = 4% < 5%）；t0+617s
	// 评估：t0+300s 的 cb 超阈流量已滑出窗口 → 全部恢复，resolve。
	seedRawSnapshot(t, mon, "n1", base.Add(400*time.Second), []protocol.AIServiceRecord{gwRec("ca", 1300, 133), gwRec("cb", 1500, 204)})
	seedRawSnapshot(t, mon, "n1", base.Add(600*time.Second), []protocol.AIServiceRecord{gwRec("ca", 1350, 134), gwRec("cb", 1600, 208)})
	ev2.nowFn = func() time.Time { return base.Add(617 * time.Second) }
	evalOnce(ev2)
	if rec2.count("alert_resolved") != 1 {
		t.Fatalf("全部恢复后应 resolve: resolved = %d", rec2.count("alert_resolved"))
	}
}

// TestAIAlertRegressionMissingMetricNoFalseRecovery R19-P1-04：metric=ttft 的
// 回归告警活跃期间，ttft 指标整体消失（requests_running 仍正常，SampleValid=
// true，LastValidTS 持续前进）时事件必须保持 firing，不得误 resolved；有效
// ttft（~100ms）返回且基线窗口覆盖恢复样本后才恢复。
func TestAIAlertRegressionMissingMetricNoFalseRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "ttft"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))

	// 每分钟一采样。m=0..29 基线 TTFT 100ms；m=30..59 TTFT 200ms（100% 回归）；
	// m=60..90 ttft 指标完全消失（仅 requests_running=1）；m=91..160 恢复 100ms。
	svc := protocol.AIServiceRecord{ID: "svc-a", NodeID: "n1", Name: "svc-a", ContainerID: "csa"}
	record := func(minute int, ttft float64) {
		m := &protocol.AIMetricsSnapshot{SampleValid: true, RequestsRunning: 1}
		if ttft > 0 {
			m.AvgTTFTMs = ttft
		}
		svc.Metrics = m
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(minute)*time.Minute))
	}
	for m := 0; m < 60; m++ {
		ttft := 100.0
		if m >= 30 {
			ttft = 200.0
		}
		record(m, ttft)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("回归告警触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].AIServices[0] != "n1|docker:csa" {
		t.Fatalf("事件/受影响服务异常: %+v", events)
	}

	// W2：ttft 消失（m=60..90）。now2=base+91m：当前窗口 [61m,91m) 无任何
	// ttft 正观测（ttftCount=0，LastTTFTValidTS 停更），仅 requests_running
	// 健康 → 必须保持 firing。
	for m := 60; m <= 90; m++ {
		record(m, 0)
	}
	now2 := base.Add(91 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("ttft 指标消失不得误恢复: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring {
		t.Fatalf("ttft 指标消失后事件应保持 firing: %+v", events)
	}

	// 有效 ttft（~100ms）返回：m=91..160 持续采样，基线窗口 [101m,131m) 与当前
	// 窗口 [131m,161m) 均为 100ms（无回归发现）→ 恢复证据齐备，resolve。
	for m := 91; m <= 160; m++ {
		record(m, 100)
	}
	now3 := base.Add(161 * time.Minute)
	hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, now3.Add(-30*time.Second))
	setAISnapshotFresh(mon, "n1", now3)
	ev.nowFn = func() time.Time { return now3 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("有效 ttft 返回后应恢复: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("恢复后事件应 resolved: %+v", events)
	}
}

// TestAIAlertRegressionAllMetricsTriggerVanishNoRecovery R20-P1-04：metric=""
// 全部指标规则（内置 ar_ai_regression）触发后触发指标整体消失：基线出现过
// TTFT（baseTTFTCount>0），当前窗口 TTFT 全部缺失（存 0）而 TPOT 持续健康，
// 不得因 tpotOK 误判 healthy——事件必须保持 firing，直到 TTFT 回归健康证据。
func TestAIAlertRegressionAllMetricsTriggerVanishNoRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "" // 全部指标选择器
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))

	svc := protocol.AIServiceRecord{ID: "svc-a", NodeID: "n1", Name: "svc-a", ContainerID: "csa"}
	record := func(minute int, ttft, tpot float64) {
		m := &protocol.AIMetricsSnapshot{SampleValid: true, RequestsRunning: 1, AvgTPOTMs: tpot}
		if ttft > 0 {
			m.AvgTTFTMs = ttft
		}
		svc.Metrics = m
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(minute)*time.Minute))
	}
	// m=0..29 TTFT 100 / TPOT 20；m=30..59 TTFT 200（100% 回归触发）。
	for m := 0; m < 30; m++ {
		record(m, 100, 20)
	}
	for m := 30; m < 60; m++ {
		record(m, 200, 20)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("回归告警触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].AIServices[0] != "n1|docker:csa" {
		t.Fatalf("事件/受影响服务异常: %+v", events)
	}

	// W2：m=60..90 TTFT 完全消失（仅 TPOT=20 健康）。基线窗口 [31m,61m) 有
	// TTFT 正观测（m=31..59），当前窗口 ttftCount=0 → ttftOK=false；
	// baseTTFTCount>0 必须要求 ttftOK，不得凭 tpotOK 恢复。
	for m := 60; m <= 90; m++ {
		record(m, 0, 20)
	}
	now2 := base.Add(91 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("触发指标消失不得误恢复: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring {
		t.Fatalf("TTFT 消失、TPOT 健康时事件应保持 firing: %+v", events)
	}

	// m=91..150 TTFT 恢复 100ms：基线 [91m,121m) 与当前窗口 [121m,151m) 均
	// 有 TTFT/TPOT 健康证据 → resolve。
	for m := 91; m <= 150; m++ {
		record(m, 100, 20)
	}
	now3 := base.Add(151 * time.Minute)
	record(151, 100, 20)
	setAISnapshotFresh(mon, "n1", now3)
	ev.nowFn = func() time.Time { return now3 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("TTFT 恢复健康后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("恢复后事件应 resolved: %+v", events)
	}
}

// TestAIAlertRegressionTTFTMissingSampleNoDilution R20-P1-05：metric=ttft 显式
// 规则，当前窗口 59 条 TTFT=127ms + 1 条 TTFT 缺失（SampleValid=true、其他
// 指标有效）。TTFT 均值必须除以 ttftCount（59）得 127ms（+27% > 25% 触发），
// 不得被缺失样本稀释为 124.883ms（+24.88% < 25% 假恢复）。
func TestAIAlertRegressionTTFTMissingSampleNoDilution(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "ttft"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))

	svc := protocol.AIServiceRecord{ID: "svc-q", NodeID: "n1", Name: "svc-q", ContainerID: "csq"}
	record := func(sec int, ttft float64) {
		m := &protocol.AIMetricsSnapshot{SampleValid: true, RequestsRunning: 1}
		if ttft > 0 {
			m.AvgTTFTMs = ttft
		}
		svc.Metrics = m
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(sec)*time.Second))
	}
	// [0,30m)：60 条 TTFT=100ms；[30m,60m)：59 条 127ms + 最后一条 TTFT 缺失。
	for s := 0; s < 1800; s += 30 {
		record(s, 100)
	}
	for s := 1800; s < 3600; s += 30 {
		ttft := 127.0
		if s == 3570 {
			ttft = 0 // TTFT 缺失，其余指标有效
		}
		record(s, ttft)
	}
	now1 := base.Add(3600 * time.Second)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("缺失 TTFT 样本稀释后触发次数 = %d, 期望 1（127 vs 100 = +27%%）", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusFiring {
		t.Fatalf("事件应 firing: %+v", events)
	}

	// [60m,120m+) TTFT 回归 100ms：基线与当前窗口均有可比 TTFT 证据 → resolve。
	for s := 3600; s < 7200; s += 30 {
		record(s, 100)
	}
	now2 := base.Add(7230 * time.Second)
	record(7220, 100)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("TTFT 恢复健康后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("恢复后事件应 resolved: %+v", events)
	}
}

// TestAIAlertRegressionQueueOnlyRecovery R20-P1-06：metric=queue 的 Prometheus
// 服务（仅 RequestsWaiting 计数，无 TTFT/TPOT/吞吐）：排队 1→4 触发，回到 1
// 后必须能 resolve（旧实现要求无关的 TTFT/TPOT/吞吐正观测，queue-only 服务
// 永远无法恢复）。
func TestAIAlertRegressionQueueOnlyRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "queue"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))

	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	record := func(minute int, waiting int) {
		svc.Metrics = &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1, RequestsWaiting: waiting,
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(minute)*time.Minute))
	}
	// W0：waiting=1；W1：waiting=4（均值 ≥2 且较基线升 >50% 触发）。
	for m := 0; m < 30; m++ {
		record(m, 1)
	}
	for m := 30; m < 60; m++ {
		record(m, 4)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("queue 回归触发次数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].AIServices[0] != "n1|docker:csp" {
		t.Fatalf("事件/受影响服务异常: %+v", events)
	}

	// W2：waiting 回到 1（30 条健康观测，无 queue 发现）→ queue-only 服务凭
	// 通用有效观测恢复。
	for m := 60; m <= 90; m++ {
		record(m, 1)
	}
	now2 := base.Add(91 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("queue-only 服务健康窗口后应 resolve: resolved = %d", rec.count("alert_resolved"))
	}
	events, _ = st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("恢复后事件应 resolved: %+v", events)
	}
}

func TestAIAlertRegressionAllMetricsRolloverKeepsTriggerMetric(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = ""
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recSample := func(min int, ttft, tpot float64) {
		m := &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1,
			AvgTPOTMs: tpot,
		}
		if ttft > 0 {
			m.AvgTTFTMs = ttft
		}
		svc.Metrics = m
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(min)*time.Minute))
	}
	for m := 0; m < 30; m++ {
		recSample(m, 100, 20)
	}
	for m := 30; m < 60; m++ {
		recSample(m, 200, 20)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("expected initial TTFT fire, got %d", rec.count("alert_triggered"))
	}
	// W2 and W3: TTFT vanishes completely while TPOT=20 remains healthy.
	for m := 60; m <= 120; m++ {
		recSample(m, 0, 20)
	}
	now2 := base.Add(91 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	now3 := base.Add(121 * time.Minute)
	setAISnapshotFresh(mon, "n1", now3)
	ev.nowFn = func() time.Time { return now3 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R21-P1-01: active TTFT-triggered all-metric alert must NOT resolve after baseline rollover without TTFT recovery: resolved=%d", rec.count("alert_resolved"))
	}
}

func TestAIAlertRegressionMixedMinuteBucketsPreserveTTFTDenominator(t *testing.T) {
	base := time.Unix(1700000040, 0).Truncate(time.Minute)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "1h"
	rule.Metric = "ttft"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recAt := func(sec int, ttft float64) {
		m := &protocol.AIMetricsSnapshot{SampleValid: true, RequestsRunning: 1}
		if ttft > 0 {
			m.AvgTTFTMs = ttft
		}
		svc.Metrics = m
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(sec)*time.Second))
	}
	for i := 0; i < 120; i++ {
		recAt(i*30, 100)
	}
	for i := 0; i < 30; i++ {
		recAt(3600+i*30, 138)
	}
	for m := 0; m < 12; m++ {
		recAt(4500+m*60, 138)
		recAt(4500+m*60+30, 0)
	}
	for i := 0; i < 66; i++ {
		recAt(5220+i*30, 138)
	}
	now1 := base.Add(105 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("expected fire at 105m, got %d", rec.count("alert_triggered"))
	}
	now2 := base.Add(120 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R21-P1-02: mixed minute buckets must preserve exact TTFT observation count (138ms, +38%%): resolved=%d", rec.count("alert_resolved"))
	}
}

func TestAIAlertRegressionIdleHistogramZeroCountNoRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "ttft"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	one := 1
	zero := 0
	recSample := func(min int, ttft float64, cnt *int) {
		svc.Metrics = &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1,
			AvgTTFTMs: ttft, TTFTSampleCount: cnt,
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(min)*time.Minute))
	}
	for m := 0; m < 30; m++ {
		recSample(m, 100, &one)
	}
	for m := 30; m < 60; m++ {
		recSample(m, 200, &one)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("expected fire at W1, got %d", rec.count("alert_triggered"))
	}
	for m := 60; m <= 90; m++ {
		recSample(m, 150, &zero)
	}
	now2 := base.Add(91 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R21-P1-03: idle histogram (*TTFTSampleCount==0) lifetime fallback must NOT recover alert: resolved=%d", rec.count("alert_resolved"))
	}
}

func TestAIAlertRegressionMissingQueueGaugeNoRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "queue"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recSample := func(min, wait int, waitValid bool) {
		svc.Metrics = &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1,
			RequestsWaiting: wait, WaitingValid: waitValid,
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(min)*time.Minute))
	}
	for m := 0; m < 30; m++ {
		recSample(m, 1, true)
	}
	for m := 30; m < 60; m++ {
		recSample(m, 4, true)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("expected queue fire at W1, got %d", rec.count("alert_triggered"))
	}
	// W2: waiting gauge disappears (WaitingValid=false), running gauge stays 1.
	for m := 60; m <= 90; m++ {
		recSample(m, 0, false)
	}
	now2 := base.Add(91 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R21-P1-04: missing queue gauge (WaitingValid=false) must NOT recover queue alert: resolved=%d", rec.count("alert_resolved"))
	}
}

func TestAIAlertRegressionZeroRateThroughputDeclineFires(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "throughput"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recSample := func(min int, tps float64) {
		svc.Metrics = &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1, RequestsWaiting: 0,
			GenToksPerSec: tps, GenToksValid: true,
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(min)*time.Minute))
	}
	for m := 0; m < 30; m++ {
		recSample(m, 100)
	}
	for m := 30; m < 60; m++ {
		if m%2 == 0 {
			recSample(m, 0)
		} else {
			recSample(m, 100)
		}
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("R21-P1-05: 50%% measured throughput decline (15x100 + 15x0 = 50 tok/s) must trigger: triggered=%d", rec.count("alert_triggered"))
	}
}

// TestAIAlertRegressionPreUpgradeEventNoTriggersNoRecovery R22-P1-01：升级前
// （a5c923f）落盘的全指标事件没有 AIMetricTriggers，rehydrate 后触发身份为空。
// TTFT 消失、TPOT 健康时不得凭 base.tpotCount>0 静默恢复；分指标时间戳
// （LastTTFTValidTS，随 ai_history.json 持久化）>0 的指标必须持续有新鲜证据。
func TestAIAlertRegressionPreUpgradeEventNoTriggersNoRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = ""
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recSample := func(min int, ttft, tpot float64) {
		m := &protocol.AIMetricsSnapshot{SampleValid: true, RequestsRunning: 1, AvgTPOTMs: tpot}
		if ttft > 0 {
			m.AvgTTFTMs = ttft
		}
		svc.Metrics = m
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(min)*time.Minute))
	}
	for m := 0; m < 30; m++ {
		recSample(m, 100, 20)
	}
	for m := 30; m < 60; m++ {
		recSample(m, 200, 20)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("expected TTFT fire, got %d", rec.count("alert_triggered"))
	}
	// 模拟升级前持久化事件：无触发指标身份（store 事件与评估器内存态同时清空）。
	st.mu.Lock()
	st.events[0].AIMetricTriggers = nil
	st.mu.Unlock()
	ev.state["n1"]["ar_ai_regression"].affectedMetrics = nil
	// W2/W3：TTFT 完全消失，TPOT=20 持续健康。
	for m := 60; m <= 120; m++ {
		recSample(m, 0, 20)
	}
	now2 := base.Add(91 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	now3 := base.Add(121 * time.Minute)
	setAISnapshotFresh(mon, "n1", now3)
	ev.nowFn = func() time.Time { return now3 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R22-P1-01: pre-upgrade all-metric event (no triggers) must NOT resolve while TTFT is missing and LastTTFTValidTS>0: resolved=%d", rec.count("alert_resolved"))
	}
	// TTFT 恢复新鲜正观测后可 resolve。
	for m := 121; m <= 150; m++ {
		recSample(m, 100, 20)
	}
	now4 := base.Add(151 * time.Minute)
	setAISnapshotFresh(mon, "n1", now4)
	ev.nowFn = func() time.Time { return now4 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("R22-P1-01: TTFT recovery evidence should resolve: resolved=%d", rec.count("alert_resolved"))
	}
}

// TestAIAlertRegressionPartialBucketSplitConservesCounts R22-P1-02：1h 窗口在
// 120m30s 评估时，60m 起始的分钟桶（2 条采样：60m00s TTFT 缺失、60m30s 130ms，
// TTFTCount=1、SumTTFT=130）被 base=[30s,60m30s) 与 cur=[60m30s,120m30s) 在
// 60m30s 边界拆分。计数必须守恒（base 0 / cur 1，和 0/130），旧版两侧独立
// round 各得 1 条 + 65ms：base 99.7 / cur 123.5，+30% 回归被摊薄为 +23.9% 假恢复。
func TestAIAlertRegressionPartialBucketSplitConservesCounts(t *testing.T) {
	base := time.Unix(1700000040, 0).Truncate(time.Minute)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "1h"
	rule.Metric = "ttft"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recAt := func(sec int, ttft float64) {
		m := &protocol.AIMetricsSnapshot{SampleValid: true, RequestsRunning: 1}
		if ttft > 0 {
			m.AvgTTFTMs = ttft
		}
		svc.Metrics = m
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(sec)*time.Second))
	}
	for i := 0; i < 120; i++ {
		recAt(i*30, 100) // [0,60m)：120 × 100ms
	}
	recAt(3600, 0)   // 60m00s：TTFT 缺失
	recAt(3630, 130) // 60m30s：130ms（与 60m00s 同属 60m 分钟桶）
	for s := 3660; s < 6960; s += 30 {
		recAt(s, 0) // [61m,116m)：TTFT 缺失
	}
	for i := 0; i < 9; i++ {
		recAt(6960+i*30, 130) // [116m,120m30s)：9 × 130ms
	}
	now := base.Add(120*time.Minute + 30*time.Second)
	setAISnapshotFresh(mon, "n1", now)
	ev.nowFn = func() time.Time { return now }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("R22-P1-02: partial minute bucket split must conserve TTFT count/sum (base 100ms / cur 130ms, +30%% fires): triggered=%d", rec.count("alert_triggered"))
	}
}

// TestAIAlertRegressionIdleFallbackExcludedFromSums R22-P1-03：显式窗口计数 0
// 的 idle 采样（lifetime 均值回退）不得进入 TTFT/TPOT 求和：15×100 fresh +
// 15×100 idle fallback → 均值 200ms 伪回归（100% critical）。
func TestAIAlertRegressionIdleFallbackExcludedFromSums(t *testing.T) {
	base := time.Unix(1700000000, 0)
	hist := newAIHistoryStore("")
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	one, zero := 1, 0
	recSample := func(min int, ttft float64, cnt *int) {
		svc.Metrics = &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1,
			AvgTTFTMs: ttft, TTFTSampleCount: cnt,
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(min)*time.Minute))
	}
	for m := 0; m < 30; m++ {
		recSample(m, 100, &one)
	}
	for m := 30; m < 60; m++ {
		if m%2 == 0 {
			recSample(m, 100, &one) // fresh
		} else {
			recSample(m, 100, &zero) // idle lifetime fallback
		}
	}
	key := "n1|docker:csp"
	cur := hist.aggregateWindow(key, base.Add(30*time.Minute).Unix(), base.Add(60*time.Minute).Unix())
	baseAgg := hist.aggregateWindow(key, base.Unix(), base.Add(30*time.Minute).Unix())
	if cur.ttftCount != 15 {
		t.Fatalf("R22-P1-03: cur ttftCount = %d, want 15", cur.ttftCount)
	}
	if cur.ttftAvg() != 100 {
		t.Fatalf("R22-P1-03: cur ttftAvg = %v, want 100 (idle fallback excluded)", cur.ttftAvg())
	}
	res := evaluateAIRegressionTarget(aiRegressionTarget{key: key, name: "svc-p"}, cur, baseAgg)
	if !res.Sufficient {
		t.Fatal("R22-P1-03: expected sufficient windows")
	}
	for _, f := range res.Findings {
		if f.Metric == "ttft" {
			t.Fatalf("R22-P1-03: idle lifetime fallback must not create ttft regression: %+v", f)
		}
	}
	// ObsVer>0 的新桶（TTFTCount=0、SumTTFT>0）绝不回退 Valid 计数。
	agg := aiWindowAgg{}
	foldAIBucket(&agg, aiHistBucket{ObsVer: 1, Valid: 5, TTFTCount: 0, SumTTFT: 100})
	if agg.ttftCount != 0 {
		t.Fatalf("R22-P1-03: ObsVer>0 bucket must not fall back to Valid: ttftCount=%d", agg.ttftCount)
	}
	legacy := aiWindowAgg{}
	foldAIBucket(&legacy, aiHistBucket{Valid: 5, TTFTCount: 0, SumTTFT: 100})
	if legacy.ttftCount != 5 {
		t.Fatalf("R22-P1-03: legacy bucket fallback broken: ttftCount=%d", legacy.ttftCount)
	}
}

// TestAIAlertRegressionMissingQueueGaugeMidWindowNoRecovery R22-P1-04：queue
// gauge 在窗口中途消失（60m 起 WaitingValid=false）时，70m 的中间评估不得因
// 均值按 n 摊薄（20×4/30=2.667 < 3）而假恢复；queue 均值必须按 queueCount 除。
func TestAIAlertRegressionMissingQueueGaugeMidWindowNoRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "queue"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recSample := func(min, wait int, waitValid bool) {
		svc.Metrics = &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1,
			RequestsWaiting: wait, WaitingValid: waitValid,
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(min)*time.Minute))
	}
	for m := 0; m < 30; m++ {
		recSample(m, 1, true)
	}
	for m := 30; m < 60; m++ {
		recSample(m, 4, true)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("expected queue fire at W1, got %d", rec.count("alert_triggered"))
	}
	// 60m 起 queue gauge 消失（WaitingValid=false，存 0），running gauge 持续。
	for m := 60; m <= 70; m++ {
		recSample(m, 0, false)
	}
	now2 := base.Add(70 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R22-P1-04: mid-window queue gauge disappearance must NOT resolve at 70m: resolved=%d", rec.count("alert_resolved"))
	}
	for m := 71; m <= 90; m++ {
		recSample(m, 0, false)
	}
	now3 := base.Add(91 * time.Minute)
	setAISnapshotFresh(mon, "n1", now3)
	ev.nowFn = func() time.Time { return now3 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R22-P1-04: stale queue evidence must NOT resolve: resolved=%d", rec.count("alert_resolved"))
	}
	// queueAvg 分母 = queueCount（gauge 部分缺失时不按 n 摊薄）。
	agg := aiWindowAgg{waitSum: 80, queueCount: 20, n: 30}
	if agg.queueAvg() != 4 {
		t.Fatalf("R22-P1-04: queueAvg = %v, want 4", agg.queueAvg())
	}
	legacyAgg := aiWindowAgg{waitSum: 60, queueCount: 0, n: 30}
	if legacyAgg.queueAvg() != 2 {
		t.Fatalf("R22-P1-04: queueAvg fallback = %v, want 2", legacyAgg.queueAvg())
	}
}

// TestAIAlertPreemptionTelemetryDisappearsNoRecovery R22-P1-07：抢占计数器
// （num_preemptions_total）消失后不得凭无关的 running gauge 恢复抢占告警。
func TestAIAlertPreemptionTelemetryDisappearsNoRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "preemption"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recSample := func(min int, total float64, delta float64, valid bool) {
		svc.Metrics = &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1,
			PreemptionTotal: total, PreemptionsDelta: delta, PreemptValid: valid,
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(min)*time.Minute))
	}
	for m := 0; m < 30; m++ {
		recSample(m, 100, 0, true)
	}
	for m := 30; m < 60; m++ {
		recSample(m, 101+float64(m-30), 1, true)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("expected preemption fire at W1, got %d", rec.count("alert_triggered"))
	}
	// W2：抢占计数器消失（PreemptValid=false、累计存 0），running gauge 持续。
	for m := 60; m <= 90; m++ {
		recSample(m, 0, 0, false)
	}
	now2 := base.Add(91 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R22-P1-07: disappeared preemption counter must NOT resolve alert: resolved=%d", rec.count("alert_resolved"))
	}
	// W3：计数器回归且恒定（delta 0，无新发现）→ 新鲜抢占观测恢复。
	for m := 91; m <= 120; m++ {
		recSample(m, 130, 0, true)
	}
	now3 := base.Add(121 * time.Minute)
	setAISnapshotFresh(mon, "n1", now3)
	ev.nowFn = func() time.Time { return now3 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("R22-P1-07: fresh preemption observations should resolve: resolved=%d", rec.count("alert_resolved"))
	}
}

// TestAIRegressionMissingGenCounterNoFalseThroughputRegression R22-P1-06：
// 当前窗口 generation 计数器观测数为 0（计数器整体消失存 0）证据不足，
// 不得产生 100% 吞吐伪回归；真实下降（cur.genCount>0）仍须触发。
func TestAIRegressionMissingGenCounterNoFalseThroughputRegression(t *testing.T) {
	tgt := aiRegressionTarget{key: "n1|docker:c1", name: "svc"}
	missing := aiWindowAgg{n: 30, valid: 30, runSum: 30, genCount: 0, genSum: 0}
	full := aiWindowAgg{n: 30, valid: 30, runSum: 30, genCount: 30, genSum: 3000}
	res := evaluateAIRegressionTarget(tgt, missing, full)
	for _, f := range res.Findings {
		if f.Metric == "throughput" {
			t.Fatalf("R22-P1-06: missing gen counter must not produce throughput regression: %+v", f)
		}
	}
	dropped := aiWindowAgg{n: 30, valid: 30, runSum: 30, genCount: 30, genSum: 1500}
	res2 := evaluateAIRegressionTarget(tgt, dropped, full)
	found := false
	for _, f := range res2.Findings {
		if f.Metric == "throughput" {
			found = true
		}
	}
	if !found {
		t.Fatal("R22-P1-06: real 50% throughput decline must still fire")
	}
}

func TestAIAlertRegressionSubtractedBoundaryRemainderPreservesTTFT(t *testing.T) {
	base := time.Unix(1700000040, 0).Truncate(time.Minute)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = "ttft"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recAt := func(sec int, ttft float64) {
		m := &protocol.AIMetricsSnapshot{SampleValid: true, RequestsRunning: 1}
		if ttft > 0 {
			m.AvgTTFTMs = ttft
		}
		svc.Metrics = m
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(sec)*time.Second))
	}
	for sec := 0; sec < 3600; sec += 30 {
		recAt(sec, 0)
	}
	recAt(3600, 100)
	for sec := 3630; sec <= 5430; sec += 30 {
		recAt(sec, 200)
	}
	now := base.Add(5430 * time.Second)
	setAISnapshotFresh(mon, "n1", now)
	ev.nowFn = func() time.Time { return now }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("R23-P1-01: subtracted boundary remainder at 60m00s must preserve 100ms TTFT baseline and fire 200ms critical regression: triggered=%d", rec.count("alert_triggered"))
	}
}

func TestAIAlertRegressionPartialQueueBucketSplitScalesWaitSum(t *testing.T) {
	base := time.Unix(1700000040, 0).Truncate(time.Minute)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "1h"
	rule.Metric = "queue"
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recAt := func(sec, wait int, waitValid bool) {
		svc.Metrics = &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1,
			RequestsWaiting: wait, WaitingValid: waitValid,
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(sec)*time.Second))
	}
	for sec := 0; sec < 3600; sec += 30 {
		recAt(sec, 2, true)
	}
	recAt(3600, 0, false)
	recAt(3630, 4, true)
	for sec := 3660; sec < 7200; sec += 30 {
		recAt(sec, 0, false)
	}
	recAt(7200, 4, true)
	now1 := base.Add(7200 * time.Second)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("expected queue fire at 120m00s, got %d", rec.count("alert_triggered"))
	}
	now2 := base.Add(7230 * time.Second)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R23-P1-02: partial queue bucket split must keep curWait=4.0 (not 3.0) and remain firing: resolved=%d", rec.count("alert_resolved"))
	}
}

func TestAIAlertRegressionPreUpgradePreemptNoTriggersNoRecovery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, mon, hist := newAIAlertTestEnv(t, base)
	defer func() { _ = ev.Close() }()
	st := ev.alerts
	aiDisableOthers(t, st, "ar_ai_regression")
	rule := onlyRule(st, AlertTypeAIRegression)
	rule.Enabled = true
	rule.Window = "30m"
	rule.Metric = ""
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	ms.addNode(onlineNode("n1"))
	svc := protocol.AIServiceRecord{ID: "svc-p", NodeID: "n1", Name: "svc-p", ContainerID: "csp"}
	recSample := func(min int, tpot, preTotal, preDelta float64, preValid bool) {
		svc.Metrics = &protocol.AIMetricsSnapshot{
			SampleValid: true, RequestsRunning: 1,
			AvgTPOTMs: tpot, PreemptionTotal: preTotal, PreemptionsDelta: preDelta, PreemptValid: preValid,
		}
		hist.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(time.Duration(min)*time.Minute))
	}
	for m := 0; m < 30; m++ {
		recSample(m, 20, 100, 0, true)
	}
	for m := 30; m < 60; m++ {
		recSample(m, 20, float64(100+(m-29)), 1, true)
	}
	now1 := base.Add(60 * time.Minute)
	setAISnapshotFresh(mon, "n1", now1)
	ev.nowFn = func() time.Time { return now1 }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("expected fire at W1, got %d", rec.count("alert_triggered"))
	}
	// Simulate pre-upgrade event without AIMetricTriggers and pre-upgrade history without LastPreemptValidTS.
	events, _ := st.ListEvents("")
	events[0].AIMetricTriggers = nil
	st.mu.Lock()
	st.events = events
	st.mu.Unlock()
	ev.mu.Lock()
	ev.state["n1"][rule.ID].affectedMetrics = nil
	ev.mu.Unlock()
	hist.mu.Lock()
	if hist.path == "" {
		hist.path = t.TempDir() + "/ai-history.json"
	}
	for _, se := range hist.data {
		se.LastPreemptValidTS = 0
		se.LastQueueValidTS = 0
	}
	hist.dirty = true
	hist.mu.Unlock()
	hist.Flush()
	hist.mu.Lock()
	hist.data = make(map[string]*aiHistorySeries)
	hist.mu.Unlock()
	hist.load()

	for m := 60; m <= 120; m++ {
		recSample(m, 20, 0, 0, false)
	}
	now2 := base.Add(121 * time.Minute)
	setAISnapshotFresh(mon, "n1", now2)
	ev.nowFn = func() time.Time { return now2 }
	evalOnce(ev)
	if rec.count("alert_resolved") != 0 {
		t.Fatalf("R23-P1-05: pre-upgrade preemption event without AIMetricTriggers must NOT resolve when preemption disappears: resolved=%d", rec.count("alert_resolved"))
	}
}
