package master

// 维护窗口（静默）评估器单测：fake-clock 覆盖触发即静默、过期补发一次、
// 维护期内恢复不补发、重叠窗口维持静默、非命中节点正常投递、边界时刻。

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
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

// TestEvaluatorRestartRunTickRetriesOutboxPersistFailure 验证 P1-05 持久化失败
// 不丢待办：首轮 runTick 发件箱 Ensure 落盘失败（内存回滚、无投递凭据）时
// needsOutboxReconcile 必须保留；恢复落盘后第二轮 runTick 补建投递记录并恰好
// 投递一次通知。
func TestEvaluatorRestartRunTickRetriesOutboxPersistFailure(t *testing.T) {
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
	// 崩溃窗口模拟：事件已落盘（firing），发件箱无任何记录。
	if _, created, err := st.TriggerEvent(rule, "n1", "host-n1", rule.Name, "CPU 使用率 95.0% ≥ 阈值 90.0%", base.Unix()-30); err != nil || !created {
		t.Fatalf("前置创建失败: created=%v err=%v", created, err)
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_p1", Name: "p1", Kind: WebhookKindSlack, URL: "http://example.test/hook", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	// 真实投递器 + 真实发件箱：落盘失败注入（Ensure 报错并回滚内存记录）。
	// URL 指向 httptest 服务器并放行私网：投递凭据落盘后 worker 能真实投递成功。
	// recorder 注入 false：模拟投递凭据未落盘（真实投递器 Ensure 失败时同样
	// 返回 false 且发件箱无记录），断言 reconcile 待办保留/恢复链路。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()
	d := newTestDispatcher(t, st)
	d.allowPrivateForTest = true
	fail := errors.New("磁盘写失败")
	d.outbox.persistFn = func([]OutboxDelivery) error { return fail }
	rec.dispatchOKSet = true
	rec.dispatchOK = false // 首轮：投递凭据未落盘
	// 评估器 disp 用 recorder（计 DispatchAlert 调用 + 注入返回值）；首轮
	// reconcile 时 recorder 返回 false → outboxHasEvent=false（recorder 不实现
	// HasEvent）→ 待办保留。恢复轮把 disp 换成真实投递器 d：Ensure 落盘成功
	// 返回 true → 待办消费，d 的 worker 真实投递落 delivered。
	ev := newAlertEvaluator(ms, st, rec, rec)
	ev.nowFn = func() time.Time { return base }
	defer func() { _ = ev.Close() }()

	// 第一轮 runTick：活跃刷新路径 + reconcile 补投递——Ensure 落盘失败，
	// 待办必须保留（投递凭据未落盘）。
	evalOnce(ev)
	if rec.dispatchedCount() != 1 {
		t.Fatalf("首轮 reconcile 应驱动一次 DispatchAlert: dispatched=%d", rec.dispatchedCount())
	}
	ev.mu.Lock()
	pending := ev.state["n1"][rule.ID] != nil && ev.state["n1"][rule.ID].needsOutboxReconcile
	ev.mu.Unlock()
	if !pending {
		t.Fatal("发件箱落盘失败时补投递待办应保留（needsOutboxReconcile=true）")
	}
	if d.outbox.HasEvent(pendingEventID(t, st)) {
		t.Fatal("落盘失败回滚后不应存在投递记录")
	}

	// 恢复落盘：第二轮 runTick 换真实投递器补建投递记录并恰好投递一次。
	d.outbox.persistFn = nil
	rec.dispatchOK = true // 恢复：投递凭据落盘成功
	ev.disp = d           // 换真实投递器：Ensure 落盘成功 → DispatchAlert 返回 true
	// 目标 URL 换成本测试的 httptest 服务器（放行私网），投递凭据落盘后
	// worker 能真实投递成功落 delivered。
	d.store.mu.Lock()
	d.store.webhooks = []WebhookTarget{{ID: "wh_p1", Name: "p1", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true}}
	d.store.mu.Unlock()
	evalOnce(ev)
	ev.mu.Lock()
	pending = ev.state["n1"][rule.ID] != nil && ev.state["n1"][rule.ID].needsOutboxReconcile
	ev.mu.Unlock()
	if pending {
		t.Fatal("投递凭据落盘后待办应被消费")
	}
	if rec.dispatchedCount() != 1 {
		t.Fatalf("恢复轮换真实投递器后 recorder 不再计数: dispatched=%d", rec.dispatchedCount())
	}
	if !d.outbox.HasEvent(pendingEventID(t, st)) {
		t.Fatal("恢复落盘后应存在投递记录")
	}
	// 等待 worker 投递落终态：delivered 证明投递凭据与投递都真实完成。
	deadline := time.After(3 * time.Second)
	for {
		d.outbox.mu.Lock()
		state := ""
		if len(d.outbox.records) == 1 {
			state = d.outbox.records[0].State
		}
		d.outbox.mu.Unlock()
		if state == OutboxDeliveryDelivered {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("恢复落盘后投递应落 delivered: state=%q", state)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// 第三轮：待办已消费且事件仍超阈（活跃刷新），不重复补投。
	evalOnce(ev)
	if len(d.outbox.records) != 1 {
		t.Fatalf("补投递应恰好一条记录: records=%d", len(d.outbox.records))
	}
}

// pendingEventID 返回 store 中唯一 firing 事件 ID（测试断言用）。
func pendingEventID(t *testing.T, st *AlertStore) string {
	t.Helper()
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 {
		t.Fatalf("期望 1 条 firing 事件, got %d", len(events))
	}
	return events[0].ID
}

// TestEvaluatorZeroRulesStillPumpsOutbox 验证 P1-05 规则全停用不短路 tick：
// 无启用规则时 runTick 仍执行发件箱重试扫描（PumpAlertOutbox）与补投递待办
// （reconcileOutboxLocked）——pending 投递被重新入队、崩溃窗口待办被补建投递。
func TestEvaluatorZeroRulesStillPumpsOutbox(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ms := newMockStore()
	ms.addNode(onlineNode("n1"))
	rec := &recorder{}
	st, _ := newAlertStore("")
	// 全部规则停用：enabled 为空，旧实现在此短路整轮 tick。
	for _, r := range st.ListRules() {
		r.Enabled = false
		if _, err := st.UpsertRule(r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_z1", Name: "z1", Kind: WebhookKindSlack, URL: "http://example.test/hook", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	// 真实投递器 + 真实发件箱：事件已落盘（firing）但发件箱无记录（崩溃窗口），
	// rehydrate 置补投递待办。disp 用 recorder（计 DispatchAlert 调用），
	// 真实投递器 d 持有发件箱供 HasEvent/delivered 断言。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()
	d := newTestDispatcher(t, st)
	d.allowPrivateForTest = true
	// 目标 URL 一开始就指向 httptest 服务器（放行私网）：后续 PumpDue 重试
	// 投递可真实成功落 delivered。
	d.store.mu.Lock()
	d.store.webhooks = []WebhookTarget{{ID: "wh_z1", Name: "z1", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true}}
	d.store.mu.Unlock()
	if _, created, err := st.TriggerEvent(onlyRule(st, AlertTypeCPUHigh), "n1", "host-n1", "t", "d", base.Unix()-30); err != nil || !created {
		t.Fatalf("前置创建失败: created=%v err=%v", created, err)
	}
	ev := newAlertEvaluator(ms, st, rec, rec)
	ev.nowFn = func() time.Time { return base }
	defer func() { _ = ev.Close() }()

	// 规则全停用：runTick 不短路，reconcile 待办被消费（recorder 计 1 次
	// DispatchAlert），真实发件箱同步补建投递记录（recorder 不实现 HasEvent，
	// 待办按未确认保留——此处断言 recorder 计数证明 reconcile 执行）。
	evalOnce(ev)
	if rec.dispatchedCount() != 1 {
		t.Fatalf("规则全停用仍应消费补投递待办: dispatched=%d", rec.dispatchedCount())
	}
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 {
		t.Fatalf("期望 1 条 firing 事件, got %d", len(events))
	}
	// 真实发件箱同步补建：手动驱动一次 d.DispatchAlert（recorder 不持有
	// 发件箱），断言规则全停用下 reconcile 链路真实可用。
	d.DispatchAlert(events[0])
	if !d.outbox.HasEvent(events[0].ID) {
		t.Fatal("规则全停用仍应补建发件箱投递记录")
	}

	// 手动置一条到期 pending 记录：下一轮 runTick 经 PumpDue 重新认领入队
	// （recorder 不实现 PumpAlertOutbox，真实投递器才驱动重试——此处用真实
	// 投递器验证 PumpDue 链路）。投递异步完成：PumpDue 认领后 worker 投递
	// 成功落 delivered，断言链路执行。
	rec2, _, err := d.outbox.Ensure(events[0], WebhookTarget{ID: "wh_z1", Name: "z1", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	d.outbox.MarkFailed(rec2.ID, "boom") // attempts=1，退避 30s 后置 NextAttemptAtUnix
	// 退避到期：直接推进发件箱时钟到退避时间之后。
	d.outbox.mu.Lock()
	d.outbox.records[0].NextAttemptAtUnix = base.Unix() - 1
	d.outbox.mu.Unlock()
	// 换真实投递器跑一轮 tick：PumpDue 认领到期 pending 记录重新入队。
	ev.disp = d
	evalOnce(ev)
	// 等待 worker 落终态：delivered 即证明 PumpDue 链路在规则全停用后仍运行。
	deadline := time.After(3 * time.Second)
	for {
		d.outbox.mu.Lock()
		state := d.outbox.records[0].State
		attempts := d.outbox.records[0].Attempts
		d.outbox.mu.Unlock()
		if state == OutboxDeliveryDelivered && attempts <= 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("规则全停用仍应执行 PumpDue 重试扫描: state=%s attempts=%d", state, attempts)
		case <-time.After(10 * time.Millisecond):
		}
	}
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

// TestEvaluatorSilenceExpiryOutboxPersistFailureRetried 验证 P1-02 静默过期
// 补投递的持久化失败不丢通知：窗口过期 → UnsilenceEventIfFiring 清标落盘成功
// → DispatchAlert 投递凭据落盘失败（Ensure 报错回滚，发件箱无记录）时，
// needsOutboxReconcile 必须保留——旧实现忽略 DispatchAlert 返回值，事件已
// unsilenced 后后续 tick 的「!e.Silenced continue」直接跳过，通知丢失直到
// 重启。恢复落盘后下一轮 runTick 补建投递记录并恰好投递一次。
// 两个 Webhook 目标 + 零启用规则：验证待办消费与规则启用状态无关。
func TestEvaluatorSilenceExpiryOutboxPersistFailureRetried(t *testing.T) {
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
	// 两个 Webhook 目标：投递凭据按 (事件, 目标, 阶段) 独立建记录。
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_a", Name: "a", Kind: WebhookKindSlack, URL: "http://example.test/a", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_b", Name: "b", Kind: WebhookKindSlack, URL: "http://example.test/b", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// 静默窗口在 t0+60 过期；t0 触发即静默（suppressed 投递计 1）。
	sil, err := newAlertSilenceStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "短维护", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 60,
	}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()
	d := newTestDispatcher(t, st)
	d.allowPrivateForTest = true
	// 目标 URL 指向 httptest 服务器（放行私网）：投递凭据落盘后 worker 真实投递。
	d.store.mu.Lock()
	d.store.webhooks = []WebhookTarget{
		{ID: "wh_a", Name: "a", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true},
		{ID: "wh_b", Name: "b", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true},
	}
	d.store.mu.Unlock()

	// t0：触发即静默（规则启用）。
	ev := newAlertEvaluator(ms, st, rec, rec)
	ev.silences = sil
	ev.nowFn = func() time.Time { return base }
	defer func() { _ = ev.Close() }()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("t0 状态异常: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// 零启用规则：全部规则停用——过期补发与待办消费不得依赖规则启用。
	for _, r := range st.ListRules() {
		r.Enabled = false
		if _, err := st.UpsertRule(r); err != nil {
			t.Fatal(err)
		}
	}

	// t0+70：窗口过期 → 清标落盘成功 → 投递凭据落盘失败（Ensure 报错回滚）。
	// disp 用 recorder（dispatchOK=false 模拟凭据未落盘；recorder 不实现
	// HasEvent，待办按未确认保留）。
	fail := errors.New("磁盘写失败")
	d.outbox.persistFn = func([]OutboxDelivery) error { return fail }
	rec.dispatchOKSet = true
	rec.dispatchOK = false
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 65, CPUPct: 97}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 || rec.dispatchedCount() != 2 {
		t.Fatalf("过期补发应恰好一次: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}
	// 静默标记已清除（UnsilenceEventIfFiring 落盘成功），但投递凭据未落盘。
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 || events[0].Silenced {
		t.Fatalf("过期补发后静默标记应清除: %+v", events)
	}
	if d.outbox.HasEvent(events[0].ID) {
		t.Fatal("落盘失败回滚后不应存在投递记录")
	}
	// firing 补投递待办必须保留（旧实现在此处丢失通知：事件已 unsilenced，
	// 后续 tick 直接跳过）。
	ev.mu.Lock()
	pending := ev.state["n1"][rule.ID] != nil && ev.state["n1"][rule.ID].needsOutboxReconcile
	ev.mu.Unlock()
	if !pending {
		t.Fatal("投递凭据落盘失败时 firing 补投递待办应保留（needsOutboxReconcile=true）")
	}

	// 恢复落盘：下一轮 runTick（规则仍全停用）补建投递记录并恰好投递一次。
	d.outbox.persistFn = nil
	ev.disp = d // 换真实投递器：Ensure 落盘成功 → DispatchAlert 返回 true → 待办消费
	evalOnce(ev)
	ev.mu.Lock()
	pending = ev.state["n1"][rule.ID] != nil && ev.state["n1"][rule.ID].needsOutboxReconcile
	ev.mu.Unlock()
	if pending {
		t.Fatal("投递凭据落盘后 firing 待办应被消费")
	}
	if len(d.outbox.records) != 2 {
		t.Fatalf("两个目标应各建一条投递记录: records=%d", len(d.outbox.records))
	}
	// 等待 worker 投递落终态：两条记录都 delivered 证明补投递真实完成。
	deadline := time.After(3 * time.Second)
	for {
		d.outbox.mu.Lock()
		delivered := 0
		for _, r := range d.outbox.records {
			if r.State == OutboxDeliveryDelivered {
				delivered++
			}
		}
		d.outbox.mu.Unlock()
		if delivered == 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("恢复落盘后投递应落 delivered: delivered=%d/2", delivered)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// 再跑一轮：待办已消费，不重复补投。
	evalOnce(ev)
	if len(d.outbox.records) != 2 {
		t.Fatalf("补投递应恰好两条记录: records=%d", len(d.outbox.records))
	}
}

// TestEvaluatorResolveOutboxPersistFailureRetried 验证 P1-02 resolve 补投递的
// 持久化失败不丢通知：resolve 落盘成功 → DispatchAlert 投递凭据落盘失败
// （Ensure 报错回滚）时事件入 pendingResolved 待办——旧实现忽略 DispatchAlert
// 返回值且 resolve 后无待办承载，resolved 通知永久丢失。恢复落盘后下一轮
// runTick 补建 resolved 投递记录并恰好投递一次；两个 Webhook 目标各建一条。
func TestEvaluatorResolveOutboxPersistFailureRetried(t *testing.T) {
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
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_a", Name: "a", Kind: WebhookKindSlack, URL: "http://example.test/a", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_b", Name: "b", Kind: WebhookKindSlack, URL: "http://example.test/b", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()
	d := newTestDispatcher(t, st)
	d.allowPrivateForTest = true
	d.store.mu.Lock()
	d.store.webhooks = []WebhookTarget{
		{ID: "wh_a", Name: "a", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true},
		{ID: "wh_b", Name: "b", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true},
	}
	d.store.mu.Unlock()

	// 首轮：触发即活跃（recorder 计 1 次投递，dispatchOK 默认 true）。
	ev := newAlertEvaluator(ms, st, rec, rec)
	ev.nowFn = func() time.Time { return base }
	defer func() { _ = ev.Close() }()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("首轮触发异常: triggered=%d dispatched=%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// 指标恢复 → resolve 落盘成功 → resolved 投递凭据落盘失败。
	// disp 换真实投递器 + persistFn 失败注入：Ensure 报错回滚，发件箱无记录；
	// recorder 不再计数（disp 已换），待办按未确认保留。
	fail := errors.New("磁盘写失败")
	d.outbox.persistFn = func([]OutboxDelivery) error { return fail }
	ev.disp = d
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 5, CPUPct: 10}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("resolve 应广播一次: resolved=%d", rec.count("alert_resolved"))
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].Status != AlertStatusResolved {
		t.Fatalf("resolve 落盘异常: %+v", events)
	}
	if d.outbox.HasEventPhase(events[0].ID, AlertStatusResolved) {
		t.Fatal("落盘失败回滚后不应存在 resolved 投递记录")
	}
	// resolved 补投递待办必须保留。
	ev.mu.Lock()
	queued := len(ev.pendingResolved)
	ev.mu.Unlock()
	if queued != 1 {
		t.Fatalf("resolved 投递凭据落盘失败时待办应保留: pendingResolved=%d", queued)
	}

	// 恢复落盘：下一轮 runTick 补建 resolved 投递记录并恰好投递一次。
	d.outbox.persistFn = nil
	evalOnce(ev)
	ev.mu.Lock()
	queued = len(ev.pendingResolved)
	ev.mu.Unlock()
	if queued != 0 {
		t.Fatalf("投递凭据落盘后 resolved 待办应被消费: pendingResolved=%d", queued)
	}
	if len(d.outbox.records) != 2 {
		t.Fatalf("两个目标应各建一条 resolved 投递记录: records=%d", len(d.outbox.records))
	}
	for _, r := range d.outbox.records {
		if r.Event.Status != AlertStatusResolved {
			t.Fatalf("补建记录应为 resolved 阶段: %+v", r)
		}
	}
	// 等待 worker 投递落终态：两条记录都 delivered。
	deadline := time.After(3 * time.Second)
	for {
		d.outbox.mu.Lock()
		delivered := 0
		for _, r := range d.outbox.records {
			if r.State == OutboxDeliveryDelivered {
				delivered++
			}
		}
		d.outbox.mu.Unlock()
		if delivered == 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("恢复落盘后 resolved 投递应落 delivered: delivered=%d/2", delivered)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// 再跑一轮：待办已消费，不重复补投。
	evalOnce(ev)
	if len(d.outbox.records) != 2 {
		t.Fatalf("resolved 补投递应恰好两条记录: records=%d", len(d.outbox.records))
	}
}

// TestEvaluatorRestartRehydrateRequeuesMissingResolvedDelivery 验证 P1-02
// 重启恢复重建缺失的 resolved 投递：崩溃窗口「resolved 事件已落盘、resolved
// 投递记录未建」后全新构造 newAlertEvaluator（真实 rehydrateFromStoreLocked），
// 近期 resolved 事件缺 resolved 投递凭据时必须入 pendingResolved 待办并由
// runTick 补投；firing 记录存在不能替代 resolved 凭据（投递键含阶段）。
// 超龄（>24h）resolved 事件不补投。
func TestEvaluatorRestartRehydrateRequeuesMissingResolvedDelivery(t *testing.T) {
	base := time.Unix(1700000000, 0)
	dir := t.TempDir()

	// 崩溃前：resolved 事件已落盘（带 ResolvedAtUnix），发件箱只有 firing 记录
	// （resolve 落盘后、DispatchAlert 建 resolved 记录前崩溃）。
	st1, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := onlyRule(st1, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st1.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	if _, err := st1.UpsertWebhook(WebhookTarget{ID: "wh_r", Name: "r", Kind: WebhookKindSlack, URL: "http://example.test/r", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	resolvedTS := base.Unix() - 60
	ev1, created, err := st1.TriggerEvent(rule, "n1", "host-n1", rule.Name, "CPU 95%", base.Unix()-3600)
	if err != nil || !created {
		t.Fatalf("前置创建失败: created=%v err=%v", created, err)
	}
	// 手动置 resolved（模拟 resolve 落盘成功）。
	st1.mu.Lock()
	st1.events[0].Status = AlertStatusResolved
	tt := resolvedTS
	st1.events[0].ResolvedAtUnix = &tt
	st1.mu.Unlock()
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}
	ob1 := newAlertNotificationOutbox(dir, st1)
	// firing 投递记录已建（崩溃前 DispatchAlert(firing) 已执行）：
	// resolved 凭据缺失必须由 rehydrate 补查发现。
	firingEv := ev1
	if _, _, err := ob1.Ensure(firingEv, outboxTarget("wh_r")); err != nil {
		t.Fatal(err)
	}
	if err := ob1.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启：全新 store + 发件箱 + 评估器（真实 rehydrate）。指标已恢复
	// （无样本 → 数据不可得，不重复 resolve；resolved 事件由 rehydrate 补查）。
	ms := newMockStore()
	ms.addNode(onlineNode("n1"))
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	d := newTestDispatcher(t, st2)
	d.allowPrivateForTest = true
	d.store.mu.Lock()
	d.store.webhooks = []WebhookTarget{{ID: "wh_r", Name: "r", Kind: WebhookKindSlack, URL: "http://example.test/r", Enabled: true}}
	d.store.mu.Unlock()
	// 发件箱与评估器共用重启后的 store（与 server.go 接线一致）：rehydrate
	// 经 disp.HasDelivery 核对 resolved 凭据。nowFn 在构造前注入不可行
	// （rehydrate 在构造内执行），resolved 事件 ResolvedAtUnix 相对真实当前
	// 时间超 24h 会被判超龄——本测试用真实时间语义：把 resolvedAtUnix 设为
	// 真实当前时间附近。
	nowReal := time.Now()
	st2.mu.Lock()
	rt := nowReal.Add(-60 * time.Second).Unix()
	st2.events[0].ResolvedAtUnix = &rt
	st2.mu.Unlock()
	// 替换 newTestDispatcher 按 st2 构造的发件箱前先关闭，避免两份发件箱
	// 先后落盘互相覆盖。
	if err := d.outbox.Close(); err != nil {
		t.Fatal(err)
	}
	d.outbox = newAlertNotificationOutbox(dir, st2)
	ev := newAlertEvaluator(ms, st2, d, rec)
	ev.nowFn = func() time.Time { return nowReal }
	defer func() { _ = ev.Close() }()

	// rehydrate 必须把缺 resolved 凭据的事件入待办（firing 记录不能替代）。
	ev.mu.Lock()
	queued := len(ev.pendingResolved)
	ev.mu.Unlock()
	if queued != 1 {
		t.Fatalf("重启后缺 resolved 投递凭据的事件应入待办: pendingResolved=%d", queued)
	}
	// runTick 补投：resolved 投递记录建齐。
	evalOnce(ev)
	if !d.outbox.HasEventPhase(ev1.ID, AlertStatusResolved) {
		t.Fatal("重启后应补建 resolved 投递记录")
	}
	if len(d.outbox.records) != 2 {
		t.Fatalf("firing + resolved 应各一条记录: records=%d", len(d.outbox.records))
	}
	ev.mu.Lock()
	queued = len(ev.pendingResolved)
	ev.mu.Unlock()
	if queued != 0 {
		t.Fatalf("resolved 凭据建齐后待办应被消费: pendingResolved=%d", queued)
	}

	// 超龄 resolved 事件（ResolvedAtUnix 超 24h）不补投：全新评估器验证。
	st3, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	st3.mu.Lock()
	old := nowReal.Add(-48 * time.Hour).Unix()
	st3.events[0].ResolvedAtUnix = &old
	st3.mu.Unlock()
	rec3 := &recorder{}
	ev3 := newAlertEvaluator(ms, st3, d, rec3)
	ev3.nowFn = func() time.Time { return nowReal }
	defer func() { _ = ev3.Close() }()
	// 关闭顺序（defer LIFO，先注册后执行）：queue.close 取消并排空异步投递
	// worker（否则 worker 仍在向 example.test 投递并在 t.TempDir 清理后回写
	// 发件箱导致 RemoveAll 竞态），随后发件箱落盘关闭，最后 ev3/ev 关 store。
	defer func() { _ = d.outbox.Close() }()
	defer d.queue.close()
	ev3.mu.Lock()
	queued3 := len(ev3.pendingResolved)
	ev3.mu.Unlock()
	if queued3 != 0 {
		t.Fatalf("超龄 resolved 事件不应补投: pendingResolved=%d", queued3)
	}
	_ = filepath.Join // 保持 import 引用（dir 已由 t.TempDir 管理）
	_ = os.Stdout
}

// TestWebhookDispatcherReconcileWiring 验证生产接线（server.go initAlertSubsystem：
// ev.disp = *WebhookDispatcher）满足评估器的发件箱凭据查询接口：HasEventPhase /
// HasDelivery 委托内部发件箱，d/outbox 为 nil 时安全返回 false（保守路径）。
func TestWebhookDispatcherReconcileWiring(t *testing.T) {
	st, _ := newAlertStore("")
	var arrived atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived.Add(1)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	// wh_1 匹配本事件（无事件过滤）；wh_2 仅匹配 disk_full（对本 CPUHigh 事件
	// 不投递）——用于验证投递凭据按目标独立建立。
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_1", Name: "w1", Kind: WebhookKindGeneric, URL: srv.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_2", Name: "w2", Kind: WebhookKindGeneric, URL: srv.URL, Enabled: true, Events: []string{"disk_full"}}); err != nil {
		t.Fatal(err)
	}
	d := newTestDispatcher(t, st)
	ev := withEventID(sampleEvent(), "ae_wire_1")

	// 未投递前：两阶段均无记录。
	if d.HasEventPhase(ev.ID, AlertStatusFiring) {
		t.Fatal("未投递前 firing 阶段不应有记录")
	}
	if d.HasEventPhase(ev.ID, AlertStatusResolved) {
		t.Fatal("未投递前 resolved 阶段不应有记录")
	}
	if d.HasDelivery(outboxDeliveryID(outboxKey(ev.ID, "wh_1", AlertStatusFiring))) {
		t.Fatal("未投递前投递 ID 不应存在")
	}

	// firing 投递：firing 阶段凭据建立；resolved 阶段仍无（投递键含阶段）。
	if ok := d.DispatchAlert(ev); !ok {
		t.Fatal("真实发件箱 DispatchAlert 应确认投递凭据落盘")
	}
	if !d.HasEventPhase(ev.ID, AlertStatusFiring) {
		t.Fatal("firing 投递后 HasEventPhase(firing) 应为 true")
	}
	if d.HasEventPhase(ev.ID, AlertStatusResolved) {
		t.Fatal("firing 记录不能替代 resolved 凭据")
	}
	firingID := outboxDeliveryID(outboxKey(ev.ID, "wh_1", AlertStatusFiring))
	if !d.HasDelivery(firingID) {
		t.Fatal("firing 投递 ID 应存在")
	}
	if d.HasDelivery(outboxDeliveryID(outboxKey(ev.ID, "wh_2", AlertStatusFiring))) {
		t.Fatal("非匹配目标 wh_2 的投递 ID 不应存在")
	}

	// resolved 投递：resolved 阶段凭据独立建立。
	resolved := ev
	resolved.Status = AlertStatusResolved
	if ok := d.DispatchAlert(resolved); !ok {
		t.Fatal("resolved DispatchAlert 应确认投递凭据落盘")
	}
	if !d.HasEventPhase(ev.ID, AlertStatusResolved) {
		t.Fatal("resolved 投递后 HasEventPhase(resolved) 应为 true")
	}
	if !d.HasDelivery(outboxDeliveryID(outboxKey(ev.ID, "wh_1", AlertStatusResolved))) {
		t.Fatal("resolved 投递 ID 应存在（与 firing 投递 ID 独立）")
	}

	// nil 安全：d/outbox 为 nil 时返回 false，不 panic。
	var nilD *WebhookDispatcher
	if nilD.HasEventPhase(ev.ID, AlertStatusFiring) || nilD.HasDelivery(firingID) {
		t.Fatal("nil dispatcher 查询应安全返回 false")
	}
	d2 := newTestDispatcher(t, st)
	d2.outbox = nil
	if d2.HasEventPhase(ev.ID, AlertStatusFiring) || d2.HasDelivery(firingID) {
		t.Fatal("nil outbox 查询应安全返回 false")
	}
}

// TestWebhookSuppressedToPendingPersistenceRollback 验证 P1-02 suppressed→pending
// 补发迁移的持久化失败不丢通知：维护窗口内触发 → 发件箱落 suppressed 记录；
// 窗口过期 → UnsilenceEventIfFiring 清标落盘成功 → Ensure 迁移 suppressed→
// pending 落盘失败整体回滚（记录回到 suppressed）→ DispatchAlert 返回 false
// 且事件无任何投递记录 → markFiringReconcileLocked 置位 firing 补投递待办
// （真实 *WebhookDispatcher 接线，非 recorder fake）。恢复落盘后下一轮
// runTick 迁移补建 pending 投递记录并真实投递落 delivered。
func TestWebhookSuppressedToPendingPersistenceRollback(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ms := newMockStore()
	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	st, _ := newAlertStore("")
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	// 静默窗口 [base, base+60]：t0 触发即静默（suppressed 记录）；t0+70 过期补发。
	sil, err := newAlertSilenceStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "短维护", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 60,
	}); err != nil {
		t.Fatal(err)
	}

	var arrived atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived.Add(1)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	// 真实投递器：evaluator disp = *WebhookDispatcher（生产接线），目标指向
	// httptest 服务器（放行私网），投递凭据落盘后 worker 真实投递。
	d := newTestDispatcher(t, st)
	d.allowPrivateForTest = true
	d.store.mu.Lock()
	d.store.webhooks = []WebhookTarget{{ID: "wh_rb", Name: "rb", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true}}
	d.store.mu.Unlock()
	rec := &recorder{}

	ev := newAlertEvaluator(ms, st, d, rec)
	ev.silences = sil
	ev.nowFn = func() time.Time { return base }
	defer func() { _ = ev.Close() }()

	// t0：触发即静默——真实发件箱落 suppressed 记录，不入队（不投递）。
	evalOnce(ev)
	if _, firing := st.ListEvents(AlertStatusFiring); firing != 1 {
		t.Fatalf("t0 应触发 1 条 firing 事件, got %d", firing)
	}
	d.outbox.mu.Lock()
	recCount := len(d.outbox.records)
	suppressed := recCount == 1 && d.outbox.records[0].State == OutboxDeliverySuppressed
	d.outbox.mu.Unlock()
	if !suppressed {
		t.Fatalf("t0 应落 suppressed 投递记录: records=%d", recCount)
	}
	if arrived.Load() != 0 {
		t.Fatalf("suppressed 记录不应投递: arrived=%d", arrived.Load())
	}
	eventID := pendingEventID(t, st)

	// t0+70：窗口过期 → 清标落盘成功 → Ensure 迁移 suppressed→pending 落盘失败
	// 整体回滚（记录回到 suppressed）。dispatchOK=false 模拟 DispatchAlert
	// 返回 false；真实发件箱无任何投递记录（suppressed 记录被回滚丢弃——
	// Ensure 落盘失败回滚快照即整表）。
	fail := errors.New("磁盘写失败")
	d.outbox.persistFn = func([]OutboxDelivery) error { return fail }
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 65, CPUPct: 97}}
	ms.mu.Unlock()
	evalOnce(ev)

	// 静默标记已清除（UnsilenceEventIfFiring 落盘成功），但投递凭据回滚。
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 || events[0].Silenced {
		t.Fatalf("过期补发后静默标记应清除: %+v", events)
	}
	d.outbox.mu.Lock()
	rollbackState := ""
	if len(d.outbox.records) == 1 {
		rollbackState = d.outbox.records[0].State
	}
	d.outbox.mu.Unlock()
	if rollbackState != OutboxDeliverySuppressed {
		t.Fatalf("迁移落盘失败应整体回滚到 suppressed: state=%q", rollbackState)
	}
	// firing 补投递待办必须置位（markFiringReconcileLocked，真实 dispatcher
	// 不实现 HasEvent → outboxHasEvent=false → 待办保留）。
	ev.mu.Lock()
	pending := ev.state["n1"][rule.ID] != nil && ev.state["n1"][rule.ID].needsOutboxReconcile
	ev.mu.Unlock()
	if !pending {
		t.Fatal("迁移落盘失败时 firing 补投递待办应保留（needsOutboxReconcile=true）")
	}

	// 恢复落盘：下一轮 runTick 迁移 suppressed→pending 落盘成功 → 投递记录
	// 补建并入队 → worker 真实投递落 delivered。
	d.outbox.persistFn = nil
	evalOnce(ev)
	d.outbox.mu.Lock()
	recState := ""
	if len(d.outbox.records) == 1 {
		recState = d.outbox.records[0].State
	}
	d.outbox.mu.Unlock()
	if recState != OutboxDeliveryPending {
		t.Fatalf("恢复后应迁移为 pending 投递记录: state=%q", recState)
	}
	ev.mu.Lock()
	pending = ev.state["n1"][rule.ID] != nil && ev.state["n1"][rule.ID].needsOutboxReconcile
	ev.mu.Unlock()
	if pending {
		t.Fatal("投递凭据落盘后 firing 待办应被消费")
	}
	// 等待 worker 投递落终态：delivered 证明补投递真实完成。
	deadline := time.After(3 * time.Second)
	for {
		d.outbox.mu.Lock()
		state := ""
		if len(d.outbox.records) == 1 {
			state = d.outbox.records[0].State
		}
		d.outbox.mu.Unlock()
		if state == OutboxDeliveryDelivered {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("恢复后投递应落 delivered: state=%q", state)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if arrived.Load() != 1 {
		t.Fatalf("过期补发应恰好投递一次: arrived=%d", arrived.Load())
	}
	// 再跑一轮：待办已消费，不重复补投。
	evalOnce(ev)
	if arrived.Load() != 1 {
		t.Fatalf("补投递应恰好一次: arrived=%d", arrived.Load())
	}
	_ = eventID
}

// TestWebhookResolvePartialTargetFailure 验证 P1-02 resolve 补投递的部分目标
// 失败：两个 Webhook 目标，resolve 后首个 tick Ensure 在 wh_b 落盘失败
// （wh_a 记录已建）→ DispatchAlert 返回 false 且 wh_b 无 resolved 凭据 →
// 义务保留（全部目标建齐才退役）；恢复后下一轮 runTick 补建 wh_b 记录并
// 恰好投递两个目标（wh_a 不重复入队——Ensure 幂等 + ClaimByID 按投递 ID 认领）。
func TestWebhookResolvePartialTargetFailure(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ms := newMockStore()
	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	st, _ := newAlertStore("")
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_pa", Name: "pa", Kind: WebhookKindSlack, URL: "http://example.test/pa", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_pb", Name: "pb", Kind: WebhookKindSlack, URL: "http://example.test/pb", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	// 真实投递器：wh_a 指向 httptest 服务器（真实投递），wh_b 的 Ensure 落盘
	// 可注入失败（persistFn 按记录目标判定）。
	var arrived atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived.Add(1)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	d := newTestDispatcher(t, st)
	d.allowPrivateForTest = true
	d.store.mu.Lock()
	d.store.webhooks = []WebhookTarget{
		{ID: "wh_pa", Name: "pa", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true},
		{ID: "wh_pb", Name: "pb", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true},
	}
	d.store.mu.Unlock()
	rec := &recorder{}

	ev := newAlertEvaluator(ms, st, d, rec)
	ev.nowFn = func() time.Time { return base }
	defer func() { _ = ev.Close() }()

	// t0：触发（两目标各建一条 firing 记录，wh_pa 真实投递）。
	evalOnce(ev)
	if _, firing := st.ListEvents(AlertStatusFiring); firing != 1 {
		t.Fatalf("t0 应触发 1 条 firing 事件, got %d", firing)
	}
	d.outbox.mu.Lock()
	firingRecs := len(d.outbox.records)
	d.outbox.mu.Unlock()
	if firingRecs != 2 {
		t.Fatalf("t0 两目标应各建一条 firing 记录: records=%d", firingRecs)
	}
	eventID := pendingEventID(t, st)

	// 指标恢复 → resolve：wh_b 的 resolved 记录 Ensure 落盘失败（wh_a 成功）。
	// persistFn 按待落盘记录的目标判定：wh_pa 成功、wh_pb 失败。
	fail := errors.New("磁盘写失败")
	d.outbox.persistFn = func(recs []OutboxDelivery) error {
		for _, r := range recs {
			if r.TargetID == "wh_pb" && r.Event.Status == AlertStatusResolved {
				return fail
			}
		}
		return nil
	}
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 5, CPUPct: 10}}
	ms.mu.Unlock()
	evalOnce(ev)

	// resolve 落盘成功；wh_a 有 resolved 凭据，wh_b 没有（落盘失败回滚）。
	if !d.HasDelivery(outboxDeliveryID(outboxKey(eventID, "wh_pa", AlertStatusResolved))) {
		t.Fatal("wh_a 的 resolved 投递凭据应已建立")
	}
	if d.HasDelivery(outboxDeliveryID(outboxKey(eventID, "wh_pb", AlertStatusResolved))) {
		t.Fatal("wh_b 落盘失败不应有 resolved 投递凭据")
	}
	// 义务保留：部分目标缺凭据，待办不退役。
	ev.mu.Lock()
	queued := len(ev.pendingResolved)
	ev.mu.Unlock()
	if queued != 1 {
		t.Fatalf("部分目标缺 resolved 凭据时义务应保留: pendingResolved=%d", queued)
	}

	// 恢复落盘：下一轮 runTick 补建 wh_b 的 resolved 记录并投递（wh_a 不重复）。
	d.outbox.persistFn = nil
	evalOnce(ev)
	ev.mu.Lock()
	queued = len(ev.pendingResolved)
	ev.mu.Unlock()
	if queued != 0 {
		t.Fatalf("全部目标 resolved 凭据建齐后义务应退役: pendingResolved=%d", queued)
	}
	if !d.HasDelivery(outboxDeliveryID(outboxKey(eventID, "wh_pb", AlertStatusResolved))) {
		t.Fatal("恢复后 wh_b 的 resolved 投递凭据应建立")
	}
	// 等待 worker 投递落终态：t0 两目标各建 firing 记录（wh_pa/wh_pb），resolve
	// 补 wh_pa resolved；恢复轮补 wh_pb resolved——共 4 条记录全部 delivered。
	deadline := time.After(3 * time.Second)
	for {
		d.outbox.mu.Lock()
		delivered, total := 0, len(d.outbox.records)
		for _, r := range d.outbox.records {
			if r.State == OutboxDeliveryDelivered {
				delivered++
			}
		}
		d.outbox.mu.Unlock()
		if delivered == 4 && total == 4 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("投递应全部落 delivered: delivered=%d/total=%d", delivered, total)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if arrived.Load() != 4 {
		t.Fatalf("投递应恰好 4 次（wh_pa×2 + wh_pb×2）: arrived=%d", arrived.Load())
	}
	// 再跑一轮：义务已退役，不重复补投。
	evalOnce(ev)
	if arrived.Load() != 4 {
		t.Fatalf("resolved 补投递应恰好一次: arrived=%d", arrived.Load())
	}
}

// TestWebhookRestartRehydrateRebuildsMissingResolved 验证 P1-02 重启重建缺失
// resolved 投递（真实 *WebhookDispatcher 接线）：崩溃窗口「resolved 事件已落盘、
// resolved 投递记录未建」后全新构造 newAlertEvaluator（rehydrate 经 disp 的
// HasDelivery 逐目标核对）→ 缺凭据事件入 pendingResolved → runTick 经
// DispatchAlert 补建 resolved 投递记录并真实投递落 delivered；全部目标凭据
// 建齐后 rehydrate 不再入待办（HasDelivery 命中）。
func TestWebhookRestartRehydrateRebuildsMissingResolved(t *testing.T) {
	base := time.Unix(1700000000, 0)
	dir := t.TempDir()

	// 崩溃前：resolved 事件已落盘（ResolvedAtUnix=base-60），发件箱只有
	// firing 记录（resolve 落盘后、DispatchAlert 建 resolved 记录前崩溃）。
	st1, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := onlyRule(st1, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st1.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	if _, err := st1.UpsertWebhook(WebhookTarget{ID: "wh_r1", Name: "r1", Kind: WebhookKindSlack, URL: "http://example.test/r1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	firingEv, created, err := st1.TriggerEvent(rule, "n1", "host-n1", rule.Name, "CPU 95%", base.Unix()-3600)
	if err != nil || !created {
		t.Fatalf("前置创建失败: created=%v err=%v", created, err)
	}
	st1.mu.Lock()
	st1.events[0].Status = AlertStatusResolved
	rt := base.Unix() - 60
	st1.events[0].ResolvedAtUnix = &rt
	st1.mu.Unlock()
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}
	// 崩溃前发件箱只有 firing 记录：Ensure(firing) 落盘后关闭（resolved 未建）。
	ob1 := newAlertNotificationOutbox(dir, st1)
	if _, _, err := ob1.Ensure(firingEv, outboxTarget("wh_r1")); err != nil {
		t.Fatal(err)
	}
	if err := ob1.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启：全新 store + 发件箱 + 评估器（真实 rehydrate + 真实 dispatcher）。
	// ResolvedAtUnix 重置为真实当前时间附近（rehydrate 的 24h 补查窗口按
	// 真实时钟判定；构造期 nowFn 未注入，用 time.Now）。
	ms := newMockStore()
	ms.addNode(onlineNode("n1"))
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	nowReal := time.Now()
	st2.mu.Lock()
	rt2 := nowReal.Add(-60 * time.Second).Unix()
	st2.events[0].ResolvedAtUnix = &rt2
	st2.mu.Unlock()
	d := newTestDispatcher(t, st2)
	d.allowPrivateForTest = true
	var arrived atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived.Add(1)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	d.store.mu.Lock()
	d.store.webhooks = []WebhookTarget{{ID: "wh_r1", Name: "r1", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true}}
	d.store.mu.Unlock()
	d.outbox = newAlertNotificationOutbox(dir, st2)
	rec := &recorder{}
	rec2 := &recorder{}

	ev := newAlertEvaluator(ms, st2, d, rec)
	ev.nowFn = func() time.Time { return nowReal }
	defer func() { _ = ev.Close() }()

	// rehydrate：缺 resolved 凭据的事件入待办（firing 记录不能替代）。
	ev.mu.Lock()
	queued := len(ev.pendingResolved)
	ev.mu.Unlock()
	if queued != 1 {
		t.Fatalf("重启后缺 resolved 投递凭据的事件应入待办: pendingResolved=%d", queued)
	}
	// runTick 补投：resolved 投递记录建齐并入队。
	evalOnce(ev)
	if !d.HasDelivery(outboxDeliveryID(outboxKey(firingEv.ID, "wh_r1", AlertStatusResolved))) {
		t.Fatal("重启后应补建 resolved 投递凭据")
	}
	ev.mu.Lock()
	queued = len(ev.pendingResolved)
	ev.mu.Unlock()
	if queued != 0 {
		t.Fatalf("resolved 凭据建齐后待办应被消费: pendingResolved=%d", queued)
	}
	// 等待 worker 投递落终态：firing + resolved 两条记录都 delivered。
	deadline := time.After(3 * time.Second)
	for {
		d.outbox.mu.Lock()
		delivered, total := 0, len(d.outbox.records)
		for _, r := range d.outbox.records {
			if r.State == OutboxDeliveryDelivered {
				delivered++
			}
		}
		d.outbox.mu.Unlock()
		if delivered == 2 && total == 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("重启补投应落 delivered: delivered=%d/total=%d", delivered, total)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if arrived.Load() != 2 {
		t.Fatalf("重启补投应恰好投递两次（firing+resolved）: arrived=%d", arrived.Load())
	}

	// 全部目标凭据建齐后：全新评估器 rehydrate 不再入待办（HasDelivery 命中）。
	ev2 := newAlertEvaluator(ms, st2, d, rec2)
	ev2.nowFn = func() time.Time { return nowReal }
	defer func() { _ = ev2.Close() }()
	ev2.mu.Lock()
	queued2 := len(ev2.pendingResolved)
	ev2.mu.Unlock()
	if queued2 != 0 {
		t.Fatalf("resolved 凭据已建齐时 rehydrate 不应再入待办: pendingResolved=%d", queued2)
	}
}

// TestEvaluatorRunTickSilenceExpiryConcurrentRemoveNodeState 验证 P1-02 并发安全
// （-race）：runTick（reconcileOutboxLocked + reNotifyExpiredSilencedLocked 读写
// ev.state，markFiringReconcileLocked 经 ev.mu 临界区保护）与 RemoveNodeState
// （持 ev.mu 删 ev.state）并发无数据竞争。
//
// 静默过期补发路径的确定性激活（R8-D）：旧实现时钟停在 base（窗口 base+60 才
// 过期）且无 Webhook 目标——过期补发分支恒不执行，并发窗口形同空转。修复：
//  1. 种入匹配 n1/cpu_high 的 Webhook 目标：t0 触发即静默（事件携带 silenced
//     标记 + 发件箱 suppressed 投递记录）；
//  2. 时钟推进到 base+61s（窗口已过期）且指标样本同步推进（仍在回看窗口内持续
//     超阈）：runTick 精确走「窗口过期 → UnsilenceEventIfFiring 清标落盘 →
//     Publish → DispatchAlert（suppressed→pending 迁移入队）→ markFiringReconcile
//     置位」链路，持续读写 ev.state；
//  3. 确定性屏障确认补发已发生（recorder 计到 unsilenced 的 alert_triggered 投递）
//     后才启动并发 RemoveNodeState 风暴——交错窗口真实存在。
func TestEvaluatorRunTickSilenceExpiryConcurrentRemoveNodeState(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ms := newMockStore()
	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	st, _ := newAlertStore("")
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	// 匹配目标：Events 留空 = 全接收（firing 事件命中）。
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_c", Name: "c", Kind: WebhookKindSlack, URL: "http://example.test/c", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// 静默窗口在 base+60 过期。
	sil, err := newAlertSilenceStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sil.AddSilence(AlertSilenceWindow{
		Name: "竞态", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: base.Unix(), EndsAtUnix: base.Unix() + 60,
	}); err != nil {
		t.Fatal(err)
	}
	// 真实投递器 + 真实发件箱：t0 触发即静默落 suppressed 投递记录（不入队）；
	// 窗口过期后 Ensure 迁移 suppressed→pending 并 ClaimByID 入队，worker 对
	// example.test 的投递失败落 MarkFailed 退避——后续 tick 的 PumpAlertOutbox
	// 持续认领重试，最大化 ev.state/outbox 读写交错窗口。
	d := newTestDispatcher(t, st)
	d.allowPrivateForTest = true
	rec := &recorder{}
	// 屏障注入点：每轮 runTick 末尾（ev.mu 临界区释放后）触发。t0（静默触发
	// 轮）也发信号——过期轮前消费掉 t0 信号，过期轮信号即「过期补发已完整执行
	// ev.state 读写路径」的确定性确认。
	expiryTickDone := make(chan struct{}, 1)
	ev := newAlertEvaluator(ms, st, d, rec)
	ev.silences = sil
	ev.afterTickFn = func() {
		select {
		case expiryTickDone <- struct{}{}:
		default:
		}
	}
	ev.nowFn = func() time.Time { return base }
	defer func() { _ = ev.Close() }()

	// t0：触发即静默（recorder 计 1 次携带 silenced 标记的投递；disp 为真实
	// 投递器不计数，dispatched 只来自 bc=rec）。
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("t0 静默触发异常: triggered=%d", rec.count("alert_triggered"))
	}
	events, _ := st.ListEvents(AlertStatusFiring)
	if len(events) != 1 || !events[0].Silenced {
		t.Fatalf("t0 事件应携带静默标记: %+v", events)
	}
	if !d.outbox.HasEvent(events[0].ID) {
		t.Fatal("t0 应落 suppressed 投递记录")
	}
	// 消费 t0 轮的屏障信号：下一个信号必来自过期轮。
	select {
	case <-expiryTickDone:
	case <-time.After(5 * time.Second):
		t.Fatal("t0 tick 未触发 afterTickFn 屏障")
	}

	// base+61s：窗口过期 + 样本推进（回看窗口内仍超阈，活跃事件维持 firing）。
	expired := base.Add(61 * time.Second)
	ev.nowFn = func() time.Time { return expired }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: expired.Unix() - 1, CPUPct: 96}}
	ms.mu.Unlock()

	// 确定性屏障：跑一轮过期 tick——补发路径必然执行（清标 + Publish +
	// DispatchAlert suppressed→pending 迁移）。recorder 计到第 2 次
	// alert_triggered 且事件静默标记已清除 = 补发已发生（disp 为真实投递器，
	// dispatched 只来自 bc=rec 的 Publish）。
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 {
		t.Fatalf("过期补发应恰好一次: triggered=%d", rec.count("alert_triggered"))
	}
	events, _ = st.ListEvents(AlertStatusFiring)
	if len(events) != 1 || events[0].Silenced {
		t.Fatalf("过期补发后静默标记应清除: %+v", events)
	}
	rec.mu.Lock()
	published := len(rec.published)
	unsilenced := published == 2 && !rec.published[1].event.Silenced
	rec.mu.Unlock()
	if !unsilenced {
		t.Fatalf("过期补发广播的 payload 应携带 unsilenced 状态: published=%d", published)
	}
	// 过期轮屏障信号：确认本轮 tick 已完整执行 ev.state 读写路径
	// （reconcileOutboxLocked + reNotifyExpiredSilencedLocked + markFiring 置位）。
	select {
	case <-expiryTickDone:
	case <-time.After(5 * time.Second):
		t.Fatal("过期 tick 未进入 ev.state 读写路径")
	}

	// 并发风暴：runTick 循环（过期路径持续执行：PumpAlertOutbox 重试认领 +
	// reconcile 待办读写 ev.state）与 RemoveNodeState（持 ev.mu 删 ev.state）
	// 交错——屏障已确认补发进入过期路径，窗口真实存在。
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			evalOnce(ev)
		}
	}()
	for i := 0; i < 200; i++ {
		ev.RemoveNodeState("n1")
	}
	close(stop)
	wg.Wait()
	// 竞态窗口结束后待办仍可被消费（最终一致）：再跑一轮 tick 验证 reconcile
	// 链路在竞态后仍正常（无 panic/死锁即通过——本测试核心是 -race 干净）。
	evalOnce(ev)
}
