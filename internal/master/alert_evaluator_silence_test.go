package master

// 维护窗口（静默）评估器单测：fake-clock 覆盖触发即静默、过期补发一次、
// 维护期内恢复不补发、重叠窗口维持静默、非命中节点正常投递、边界时刻。

import (
	"fmt"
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
	// WS 广播一次且 payload 带 silenced 标记；DispatchAlert 照常调用（发件箱
	// 落 suppressed 记录），recorder 层面可见 1 次携带静默标记的投递。
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("广播数 = %d, 期望 1", rec.count("alert_triggered"))
	}
	if rec.dispatchedCount() != 1 {
		t.Fatalf("静默投递数 = %d, 期望 1（suppressed）", rec.dispatchedCount())
	}
	rec.mu.Lock()
	dispatched := rec.dispatched[0]
	payload := rec.published[0].event
	rec.mu.Unlock()
	if !dispatched.Silenced {
		t.Fatalf("静默期投递事件应携带 silenced 标记: %+v", dispatched)
	}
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

	evalOnce(ev) // t0：触发即静默（DispatchAlert 落 suppressed 投递，recorder 计 1）。
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("t0 状态异常: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// t0+30：窗口仍生效，维持静默，不补发。
	ev.nowFn = func() time.Time { return base.Add(30 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 25, CPUPct: 96}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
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
	if rec.dispatchedCount() != 2 {
		t.Fatalf("过期后应补发投递一次（累计 2）: dispatched=%d, 期望 2", rec.dispatchedCount())
	}
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 || events[0].Silenced {
		t.Fatalf("补发后静默标记应清除: %+v", events)
	}

	// 再跑一轮：不重复补发。
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 || rec.dispatchedCount() != 2 {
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

	evalOnce(ev) // t0：触发即静默（suppressed 投递计 1）。

	// 维护期内指标恢复 → 自动 resolve（照常广播/投递 resolved）。
	ev.nowFn = func() time.Time { return base.Add(20 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 15, CPUPct: 10}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 || rec.dispatchedCount() != 2 {
		t.Fatalf("维护期内恢复异常: resolved=%d dispatched=%d（期望 1 suppressed + 1 resolved）", rec.count("alert_resolved"), rec.dispatchedCount())
	}

	// 窗口过期后：已恢复的事件不再补发触发通知（UnsilenceEventIfFiring 复查状态非 firing）。
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("维护期内已恢复的事件不应补发: triggered=%d, 期望 1（仅初始静默广播）", rec.count("alert_triggered"))
	}
	if rec.dispatchedCount() != 2 {
		t.Fatalf("补发不应产生投递: dispatched=%d, 期望 2", rec.dispatchedCount())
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

	evalOnce(ev) // t0 触发即静默（suppressed 投递计 1）。

	// t0+70：A 过期但 B 仍生效 → 维持静默。
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 65, CPUPct: 95}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("重叠窗口未全部过期不应补发: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// t0+130：全部过期 → 补发一次。
	ev.nowFn = func() time.Time { return base.Add(130 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 || rec.dispatchedCount() != 2 {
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
	if rec.dispatchedCount() != 1 {
		t.Fatalf("starts_at_unix 边界含生效: dispatched=%d（期望 1 suppressed）", rec.dispatchedCount())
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
	if rec2.count("alert_triggered") != 1 || rec2.dispatchedCount() != 1 {
		t.Fatalf("t0 应触发即静默: triggered=%d dispatched=%d", rec2.count("alert_triggered"), rec2.dispatchedCount())
	}
	ev2.nowFn = func() time.Time { return base.Add(60 * time.Second) }
	ms2.mu.Lock()
	ms2.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 55, CPUPct: 96}}
	ms2.mu.Unlock()
	evalOnce(ev2)
	if rec2.count("alert_triggered") != 2 || rec2.dispatchedCount() != 2 {
		t.Fatalf("ends_at_unix 边界含过期应补发: triggered=%d dispatched=%d", rec2.count("alert_triggered"), rec2.dispatchedCount())
	}
	_ = st
	_ = sil
	_ = ms
	_ = rec
}

// TestEvaluatorSilenceExpiryAckedNoReNotify 验证并发 ACK + 过期：ListEvents 与
// 标记清除之间事件被 ack 后，UnsilenceEventIfFiring 复查状态非 firing，不补发。
func TestEvaluatorSilenceExpiryAckedNoReNotify(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st, sil := newSilenceEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	seedBreachNode(t, ms, st, base)

	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "维护", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 60,
	}); err != nil {
		t.Fatal(err)
	}
	evalOnce(ev) // t0：触发即静默。
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 {
		t.Fatalf("期望 1 条 firing 事件: %+v", events)
	}
	// 窗口过期前人工 ACK（模拟并发 ack 与过期竞态的 ack 先行分支）。
	if err := st.AckEvent(events[0].ID); err != nil {
		t.Fatal(err)
	}

	// 窗口过期：acked 事件不补发。
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("acked 事件不应补发: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}
}

// TestEvaluatorSilenceExpiryPersistFailureNoDispatch 验证过期转换持久化失败时
// 不广播/不投递（防止每 tick 重复通知），恢复后下一 tick 自动重试补发恰好一次。
func TestEvaluatorSilenceExpiryPersistFailureNoDispatch(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st, sil := newSilenceEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	seedBreachNode(t, ms, st, base)

	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "维护", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 60,
	}); err != nil {
		t.Fatal(err)
	}
	evalOnce(ev) // t0：触发即静默（suppressed 投递计 1）。

	// 注入持久化失败：过期转换（UnsilenceEventIfFiring）落盘失败。
	st.persistEventsFn = func([]AlertEvent) error { return fmt.Errorf("磁盘写失败") }
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 65, CPUPct: 97}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("持久化失败不应广播/投递: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 || !events[0].Silenced {
		t.Fatalf("持久化失败后事件应维持静默标记: %+v", events)
	}

	// 再跑一轮（仍失败）：不重复通知。
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("失败重试期间不应重复通知: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// 持久化恢复：下一 tick 补发恰好一次。
	st.persistEventsFn = nil
	ev.nowFn = func() time.Time { return base.Add(80 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 || rec.dispatchedCount() != 2 {
		t.Fatalf("恢复后应补发一次: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}
}

// TestEvaluatorSilenceRecurringWindowReNotify 验证每周重复窗口：occurrence 内
// 维持静默；occurrence 结束且下一次 occurrence 未到时补发一次。
func TestEvaluatorSilenceRecurringWindowReNotify(t *testing.T) {
	base := time.Date(2023, 11, 14, 0, 0, 0, 0, time.UTC) // 周二 00:00 UTC，对齐每周维护格点
	hour := 0
	ev, ms, rec, st, sil := newSilenceEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	seedBreachNode(t, ms, st, base)

	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "每周维护", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 3600,
		Recur: "weekly", RecurWeekday: "tue", RecurHour: &hour, RecurTimezone: "UTC",
	}); err != nil {
		t.Fatal(err)
	}
	evalOnce(ev) // t0 在首个 occurrence 内：触发即静默。
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("t0 状态异常: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// occurrence 间隙（首个 occurrence 结束后 1 天，下一次 occurrence 前）：补发一次。
	gap := base.Add(24 * time.Hour)
	ev.nowFn = func() time.Time { return gap }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: gap.Unix() - 5, CPUPct: 97}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 || rec.dispatchedCount() != 2 {
		t.Fatalf("occurrence 间隙应补发一次: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 || events[0].Silenced {
		t.Fatalf("补发后静默标记应清除: %+v", events)
	}

	// 下一个 occurrence（base+7d 起 1 小时）内：重新静默（新 firing 周期由状态机决定，
	// 此处事件已补发且仍在超阈，活跃期刷新携带窗口标记）。
	next := base.Add(7 * 24 * time.Hour)
	ev.nowFn = func() time.Time { return next.Add(30 * time.Minute) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: next.Unix() + 1700, CPUPct: 98}}
	ms.mu.Unlock()
	evalOnce(ev)
	events, _ = st.ListEvents(AlertStatusFiring)
	var cpu *AlertEvent
	for i := range events {
		if events[i].RuleType == AlertTypeCPUHigh {
			cpu = &events[i]
			break
		}
	}
	if cpu == nil || !cpu.Silenced || cpu.SilenceName != "每周维护" {
		t.Fatalf("下一 occurrence 内应重新静默: %+v", events)
	}
}

// TestEvaluatorSilenceCrashRecoveryRebuildsOutboxRecord 验证 P1-07 崩溃自愈：
// 事件已持久化但发件箱无投递记录（崩溃窗口）时，评估器走 store 去重路径
// （created=false）补建发件箱投递记录并驱动投递；已存在的 pending 记录经
// ClaimByID 按投递 ID 认领去重，不产生重复投递。
func TestEvaluatorSilenceCrashRecoveryRebuildsOutboxRecord(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ms := newMockStore()
	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	rec := &recorder{}
	st, _ := newAlertStore("")
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	// 崩溃窗口模拟：事件已落盘（firing），但发件箱无任何记录。
	if _, _, err := st.TriggerEvent(rule, "n1", "host-n1", rule.Name, "crashed", base.Unix()); err != nil {
		t.Fatal(err)
	}
	ev := newAlertEvaluator(ms, st, rec, rec)
	ev.nowFn = func() time.Time { return base }
	defer func() { _ = ev.Close() }()

	// 直接驱动去重路径（rehydrate 后 activeEvent=false 的场景：store 有 firing
	// 事件但评估内存态未重建，fireRuleLocked 走 TriggerEvent 去重分支）。
	st2 := &alertRuleState{}
	ev.mu.Lock()
	ev.fireRuleLocked(rule, ms.ListNodes()[0], "host-n1", alertCheckResult{dataOK: true, breach: true, detail: "crashed"}, st2, base.Unix())
	ev.mu.Unlock()

	// 去重路径补建投递：事件不重复广播（created=false），DispatchAlert 补建
	// 发件箱记录（recorder 计 1 次投递 = 一次补建驱动）。
	if rec.count("alert_triggered") != 0 {
		t.Fatalf("去重路径不应重复广播: triggered=%d", rec.count("alert_triggered"))
	}
	if rec.dispatchedCount() != 1 {
		t.Fatalf("去重路径应补建投递记录: dispatched=%d", rec.dispatchedCount())
	}
	if !st2.activeEvent {
		t.Fatal("去重命中时也应标记活跃，便于后续恢复")
	}
	if st2.needsOutboxReconcile {
		t.Fatal("去重路径已补投，不应残留补投递待办")
	}
	// 再驱动一次：发件箱已有 pending 记录（isNew=false，recorder 无发件箱语义
	// 时每次 DispatchAlert 都计 1），验证去重语义靠 Ensure 的 isNew=false：
	// 直接断言 outbox 层（recorder 只记录调用次数）。
	ev.mu.Lock()
	ev.fireRuleLocked(rule, ms.ListNodes()[0], "host-n1", alertCheckResult{dataOK: true, breach: true, detail: "crashed"}, st2, base.Unix())
	ev.mu.Unlock()
	if rec.dispatchedCount() != 2 {
		t.Fatalf("第二次驱动应再计 1 次 DispatchAlert（outbox 层去重）: dispatched=%d", rec.dispatchedCount())
	}
}

// TestEvaluatorRestartRunTickRecoversMissedOutboxNotification 是 P1-05 的
// 端到端崩溃恢复回归：模拟「事件已落盘、发件箱记录未建」的真实崩溃窗口后
// 全新构造 newAlertEvaluator（走真实 rehydrateFromStoreLocked）并直接 runTick
// ——不走 fireRuleLocked 捷径——证明持续超阈的活跃事件经活跃刷新路径
// （永不进 fireRuleLocked）也能在重启后的普通 tick 里补建投递记录并恰好
// 投递一次；再跑一轮不重复补投。
func TestEvaluatorRestartRunTickRecoversMissedOutboxNotification(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ms := newMockStore()
	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	rec := &recorder{}
	st, _ := newAlertStore("")
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	// 崩溃前：事件已持久化（firing），发件箱无任何记录（DispatchAlert 未执行）。
	if _, created, err := st.TriggerEvent(rule, "n1", "host-n1", rule.Name, "CPU 使用率 95.0% ≥ 阈值 90.0%", base.Unix()-30); err != nil || !created {
		t.Fatalf("前置创建失败: created=%v err=%v", created, err)
	}

	// 重启：全新评估器（真实 rehydrate 路径），指标仍超阈（走活跃刷新分支，
	// 永不再进 fireRuleLocked——旧实现崩溃恢复不可达的根因）。
	ev := newAlertEvaluator(ms, st, rec, rec)
	ev.nowFn = func() time.Time { return base }
	defer func() { _ = ev.Close() }()
	evalOnce(ev)

	if rec.count("alert_triggered") != 0 {
		t.Fatalf("重启补投不应重复广播（纯展示通道不补发）: triggered=%d", rec.count("alert_triggered"))
	}
	if rec.dispatchedCount() != 1 {
		t.Fatalf("重启后普通 runTick 应补投一次丢失的通知: dispatched=%d", rec.dispatchedCount())
	}
	rec.mu.Lock()
	dispatched := rec.dispatched[0]
	rec.mu.Unlock()
	if dispatched.ID == "" || dispatched.NodeID != "n1" || dispatched.Status != AlertStatusFiring {
		t.Fatalf("补投事件异常: %+v", dispatched)
	}
	if _, firing := st.ListEvents(AlertStatusFiring); firing != 1 {
		t.Fatalf("期望 1 条 firing 事件, got %d", firing)
	}

	// 再跑一轮：待办已消费且事件仍超阈（活跃刷新），不重复补投。
	evalOnce(ev)
	if rec.dispatchedCount() != 1 {
		t.Fatalf("补投递应恰好一次: dispatched=%d", rec.dispatchedCount())
	}
}
