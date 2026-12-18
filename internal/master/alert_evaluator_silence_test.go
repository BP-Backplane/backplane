package master

// 维护窗口（静默）评估器单测：fake-clock 覆盖触发即静默、过期补发一次、
// 维护期内恢复不补发、重叠窗口维持静默、非命中节点正常投递、边界时刻。

import (
	"testing"
	"time"
)

// newSilenceEvaluator 构造带静默存储的测试评估器。
func newSilenceEvaluator(t *testing.T, now time.Time) (*AlertEvaluator, *mockStore, *recorder, *AlertStore, *AlertSilenceStore) {
	t.Helper()
	ev, ms, rec, st := newTestEvaluator(t, now)
	sil, err := newAlertSilenceStore("")
	if err != nil {
		t.Fatal(err)
	}
	ev.silences = sil
	return ev, ms, rec, st, sil
}

// seedBreachNode 给 n1 注入持续超阈的 cpu_high 样本并把规则 duration 置 0。
func seedBreachNode(t *testing.T, ms *mockStore, st *AlertStore, now time.Time) AlertRule {
	t.Helper()
	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: now.Unix() - 5, CPUPct: 95}}
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	return rule
}

func TestEvaluatorSilenceSuppressesDispatch(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st, sil := newSilenceEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	_ = seedBreachNode(t, ms, st, base)

	// 窗口覆盖 n1 + cpu_high，生效中。
	_, err := sil.AddSilence(AlertSilenceWindow{
		Name: "维护", Reason: "测试", NodeIDs: []string{"n1"}, RuleTypes: []string{AlertTypeCPUHigh},
		StartsAtUnix: base.Unix() - 60, EndsAtUnix: base.Unix() + 3600,
	})
	if err != nil {
		t.Fatal(err)
	}

	evalOnce(ev)

	// 事件照常持久化并携带静默元数据；firing 计数不丢。
	events, firing := st.ListEvents(AlertStatusFiring)
	if firing != 1 || len(events) != 1 {
		t.Fatalf("firing=%d events=%d, 期望各 1", firing, len(events))
	}
	e := events[0]
	if !e.Silenced || e.SilenceID == "" || e.SilenceName != "维护" {
		t.Fatalf("事件静默元数据异常: %+v", e)
	}
	// WS 广播一次且 payload 带 silenced 标记；Webhook/邮件投递跳过。
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("广播数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	if rec.dispatchedCount() != 0 {
		t.Fatalf("静默期内不应投递 Webhook/邮件: dispatched=%d", rec.dispatchedCount())
	}
	rec.mu.Lock()
	payload := rec.published[0].event
	rec.mu.Unlock()
	if !payload.Silenced || payload.SilenceName != "维护" {
		t.Fatalf("WS 广播 payload 未携带静默标记: %+v", payload)
	}
}

func TestEvaluatorSilenceExpirationReNotifyOnce(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st, sil := newSilenceEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	rule := seedBreachNode(t, ms, st, base)

	// 窗口 60s 后过期。
	_, err := sil.AddSilence(AlertSilenceWindow{
		Name: "短维护", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 60,
	})
	if err != nil {
		t.Fatal(err)
	}

	evalOnce(ev) // t0：触发即静默。
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 0 {
		t.Fatalf("t0 状态异常: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// t0+30：窗口仍生效，维持静默，不补发。
	ev.nowFn = func() time.Time { return base.Add(30 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 25, CPUPct: 96}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 0 {
		t.Fatalf("窗口生效期内不应补发: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// t0+70：窗口已过期，事件仍 firing → 恰好补发一次。
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 65, CPUPct: 97}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 {
		t.Fatalf("过期后应补发一次通知: triggered=%d, 期望 2", rec.count("alert_triggered"))
	}
	if rec.dispatchedCount() != 1 {
		t.Fatalf("过期后应投递一次: dispatched=%d, 期望 1", rec.dispatchedCount())
	}
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 || events[0].Silenced {
		t.Fatalf("补发后静默标记应清除: %+v", events)
	}

	// 再跑一轮：不重复补发。
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 || rec.dispatchedCount() != 1 {
		t.Fatalf("补发后重复评估不应再补发: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}
	_ = rule
}

func TestEvaluatorSilenceResolvedDuringWindowNoReNotify(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st, sil := newSilenceEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	seedBreachNode(t, ms, st, base)

	_, err := sil.AddSilence(AlertSilenceWindow{
		Name: "维护", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 60,
	})
	if err != nil {
		t.Fatal(err)
	}

	evalOnce(ev) // t0：触发即静默。

	// 维护期内指标恢复 → 自动 resolve（照常广播/投递 resolved）。
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 15, CPUPct: 10}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("维护期内恢复异常: resolved=%d dispatched=%d", rec.count("alert_resolved"), rec.dispatchedCount())
	}

	// 窗口过期后：已恢复的事件不再补发触发通知。
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("维护期内已恢复的事件不应补发: triggered=%d, 期望 1（仅初始静默广播）", rec.count("alert_triggered"))
	}
	if rec.dispatchedCount() != 1 {
		t.Fatalf("补发不应产生投递: dispatched=%d, 期望 1", rec.dispatchedCount())
	}
}

func TestEvaluatorSilenceOverlappingWindows(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st, sil := newSilenceEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	seedBreachNode(t, ms, st, base)

	// 两个重叠窗口：A 60s 后过期，B 120s 后过期。
	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "A", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 60,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "B", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 120,
	}); err != nil {
		t.Fatal(err)
	}

	evalOnce(ev) // t0 触发即静默。

	// t0+70：A 过期但 B 仍生效 → 维持静默。
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 65, CPUPct: 95}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 0 {
		t.Fatalf("重叠窗口未全部过期不应补发: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// t0+130：全部过期 → 补发一次。
	ev.nowFn = func() time.Time { return base.Add(130 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 || rec.dispatchedCount() != 1 {
		t.Fatalf("重叠窗口全部过期后应补发一次: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}
}

func TestEvaluatorSilenceNonMatchingNodeNormalDispatch(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st, sil := newSilenceEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	seedBreachNode(t, ms, st, base)

	// 窗口只覆盖 n2：n1 的告警正常投递。
	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "维护", Reason: "测试", NodeIDs: []string{"n2"},
		StartsAtUnix: base.Unix() - 60, EndsAtUnix: base.Unix() + 3600,
	}); err != nil {
		t.Fatal(err)
	}
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("非命中节点应正常广播/投递: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 || events[0].Silenced {
		t.Fatalf("非命中节点事件不应带静默标记: %+v", events)
	}
}

// TestEvaluatorSilenceBoundaryTimestamps 验证边界：窗口 starts_at_unix 恰为触发时刻
// 视为生效；ends_at_unix 恰为当前时刻视为已过期（补发）。
func TestEvaluatorSilenceBoundaryTimestamps(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st, sil := newSilenceEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	seedBreachNode(t, ms, st, base)

	// 窗口开始于 t0（触发时刻）：含边界，生效。
	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "边界", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 3600,
	}); err != nil {
		t.Fatal(err)
	}
	evalOnce(ev)
	if rec.dispatchedCount() != 0 {
		t.Fatalf("starts_at_unix 边界含生效: dispatched=%d", rec.dispatchedCount())
	}

	// 同窗口 ends_at_unix 恰为当前时刻：过期，补发。
	ev2, ms2, rec2, st2, sil2 := newSilenceEvaluator(t, base)
	defer func() { _ = ev2.Close() }()
	seedBreachNode(t, ms2, st2, base)
	// 窗口 [base-3600, base+60]：t0 触发时生效（静默），t0+60 边界含过期 → 补发。
	if _, err := sil2.AddSilence(AlertSilenceWindow{
		Name: "边界2", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix() - 3600, EndsAtUnix: base.Unix() + 60,
	}); err != nil {
		t.Fatal(err)
	}
	evalOnce(ev2)
	if rec2.count("alert_triggered") != 1 || rec2.dispatchedCount() != 0 {
		t.Fatalf("t0 应触发即静默: triggered=%d dispatched=%d", rec2.count("alert_triggered"), rec2.dispatchedCount())
	}
	ev2.nowFn = func() time.Time { return base.Add(60 * time.Second) }
	ms2.mu.Lock()
	ms2.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 55, CPUPct: 96}}
	ms2.mu.Unlock()
	evalOnce(ev2)
	if rec2.count("alert_triggered") != 2 || rec2.dispatchedCount() != 1 {
		t.Fatalf("ends_at_unix 边界含过期应补发: triggered=%d dispatched=%d", rec2.count("alert_triggered"), rec2.dispatchedCount())
	}
	_ = st
	_ = sil
	_ = ms
	_ = rec
}
