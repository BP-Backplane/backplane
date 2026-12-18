package master

// 通知发件箱（alert_notification_outbox.go）单测：稳定投递 ID 与去重、
// suppressed→pending 补发迁移、有界重试与指数退避、重试扫描（含目标已删除）、
// 重启恢复（落盘/加载/聚合重建）、事件级聚合状态写回 AlertStore。
// fake-clock 全确定性，无后台 goroutine 依赖。

import (
	"errors"
	"testing"
	"time"
)

func newTestOutbox(t *testing.T, st *AlertStore, now time.Time) *AlertNotificationOutbox {
	t.Helper()
	ob := newAlertNotificationOutbox("", st)
	ob.nowFn = func() int64 { return now.Unix() }
	return ob
}

func outboxTarget(id string) WebhookTarget {
	return WebhookTarget{ID: id, Name: "t-" + id, Kind: WebhookKindSlack, URL: "http://example.test/hook", Enabled: true}
}

func outboxEvent(id string) AlertEvent {
	return AlertEvent{
		ID: id, RuleID: "ar_cpu_high", RuleType: AlertTypeCPUHigh, NodeID: "n1",
		Hostname: "h1", Severity: SeverityWarning, Title: "t", Detail: "d",
		Status: AlertStatusFiring, TriggeredAtUnix: 1700000000,
	}
}

func TestOutboxEnsureStableIDDedup(t *testing.T) {
	st, _ := newAlertStore("")
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)

	ev := outboxEvent("ae_1")
	rec1, isNew1, err := ob.Ensure(ev, outboxTarget("wh_1"))
	if err != nil || !isNew1 {
		t.Fatalf("首次 Ensure 应新建: isNew=%v err=%v", isNew1, err)
	}
	if rec1.State != OutboxDeliveryPending || rec1.Attempts != 0 || rec1.NextAttemptAtUnix != now.Unix() {
		t.Fatalf("新建 pending 记录异常: %+v", rec1)
	}
	if rec1.ID == "" || rec1.ID[:4] != "out_" {
		t.Fatalf("投递 ID 格式异常: %q", rec1.ID)
	}

	// 同 (事件, 目标, 阶段) 重复 Ensure：同 ID、不新建。
	rec2, isNew2, err := ob.Ensure(ev, outboxTarget("wh_1"))
	if err != nil || isNew2 || rec2.ID != rec1.ID {
		t.Fatalf("重复 Ensure 应去重: isNew=%v id=%q err=%v", isNew2, rec2.ID, err)
	}

	// 不同目标：独立记录、独立 ID。
	rec3, isNew3, _ := ob.Ensure(ev, outboxTarget("wh_2"))
	if !isNew3 || rec3.ID == rec1.ID {
		t.Fatalf("不同目标应新建独立记录: %+v", rec3)
	}

	// 不同阶段（resolved）：独立记录。
	evResolved := ev
	evResolved.Status = AlertStatusResolved
	rec4, isNew4, _ := ob.Ensure(evResolved, outboxTarget("wh_1"))
	if !isNew4 || rec4.ID == rec1.ID {
		t.Fatalf("不同阶段应新建独立记录: %+v", rec4)
	}
}

func TestOutboxSuppressedThenRenotifyPending(t *testing.T) {
	st, _ := newAlertStore("")
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)

	ev := outboxEvent("ae_s")
	ev.Silenced = true
	rec, isNew, err := ob.Ensure(ev, outboxTarget("wh_1"))
	if err != nil || !isNew || rec.State != OutboxDeliverySuppressed {
		t.Fatalf("静默事件应落 suppressed 记录: %+v isNew=%v err=%v", rec, isNew, err)
	}

	// 窗口过期补发：同 key 事件已解除静默 → 迁移 pending 且立即到期。
	now2 := now.Add(3600 * time.Second)
	ob.nowFn = func() int64 { return now2.Unix() }
	ev2 := ev
	ev2.Silenced = false
	rec2, isNew2, err := ob.Ensure(ev2, outboxTarget("wh_1"))
	if err != nil || !isNew2 {
		t.Fatalf("suppressed→pending 迁移应视为状态变更: %+v err=%v", rec2, err)
	}
	if rec2.State != OutboxDeliveryPending || rec2.NextAttemptAtUnix != now2.Unix() || rec2.ID != rec.ID {
		t.Fatalf("迁移后记录异常: %+v", rec2)
	}

	// 再 Ensure：不再变更。
	_, isNew3, _ := ob.Ensure(ev2, outboxTarget("wh_1"))
	if isNew3 {
		t.Fatal("稳定后不应再变更")
	}
}

func TestOutboxRetryBackoffAndFailTerminal(t *testing.T) {
	st, _ := newAlertStore("")
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)
	ev := outboxEvent("ae_r")
	rec, _, _ := ob.Ensure(ev, outboxTarget("wh_1"))

	// 前 4 次失败：保持 pending，退避 30s/60s/120s/240s。
	expectDelays := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 240 * time.Second}
	for i, delay := range expectDelays {
		now = now.Add(time.Minute)
		ob.nowFn = func() int64 { return now.Unix() }
		ob.MarkFailed(rec.ID, "boom")
		got, _ := ob.findByIDLocked(rec.ID)
		if got.State != OutboxDeliveryPending {
			t.Fatalf("第 %d 次失败后应为 pending: %+v", i+1, got)
		}
		if got.Attempts != i+1 {
			t.Fatalf("attempts = %d, 期望 %d", got.Attempts, i+1)
		}
		if want := now.Unix() + int64(delay.Seconds()); got.NextAttemptAtUnix != want {
			t.Fatalf("第 %d 次失败退避异常: next=%d want=%d", i+1, got.NextAttemptAtUnix, want)
		}
		if got.LastError != "boom" {
			t.Fatalf("LastError 异常: %q", got.LastError)
		}
	}

	// 第 5 次失败：failed 终态。
	now = now.Add(time.Minute)
	ob.nowFn = func() int64 { return now.Unix() }
	ob.MarkFailed(rec.ID, "boom5")
	got, _ := ob.findByIDLocked(rec.ID)
	if got.State != OutboxDeliveryFailed || got.Attempts != outboxMaxAttempts {
		t.Fatalf("重试耗尽应为 failed: %+v", got)
	}

	// delivered 终态重置 attempts。
	ob.MarkDelivered(rec.ID)
	got, _ = ob.findByIDLocked(rec.ID)
	if got.State != OutboxDeliveryDelivered || got.Attempts != 0 || got.LastError != "" {
		t.Fatalf("delivered 终态异常: %+v", got)
	}
}

func TestOutboxPumpDueAndMissingTarget(t *testing.T) {
	st, _ := newAlertStore("")
	if _, err := st.UpsertWebhook(outboxTarget("wh_p")); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)
	ev := outboxEvent("ae_p")
	rec, _, _ := ob.Ensure(ev, outboxTarget("wh_p"))

	type pumped struct {
		id     string
		target string
	}
	var got []pumped
	pump := func(nowT time.Time) {
		ob.PumpDue(nowT, func(r OutboxDelivery, target WebhookTarget) {
			got = append(got, pumped{r.ID, target.ID})
		})
	}

	// 未到期（新建记录 next = now，提前 1s 扫描不应命中）：不扫描。
	pump(now.Add(-time.Second))
	if len(got) != 0 {
		t.Fatalf("未到期不应扫描: %+v", got)
	}
	// 到期：扫描并入队（携带稳定 ID 与当前目标配置）。
	pump(now)
	if len(got) != 1 || got[0].id != rec.ID || got[0].target != "wh_p" {
		t.Fatalf("到期扫描异常: %+v", got)
	}

	// 目标已删除：每轮扫描 attempts+1（有界重试语义），耗尽后置 failed。
	if err := st.DeleteWebhook("wh_p"); err != nil {
		t.Fatal(err)
	}
	got = nil
	for i := 0; i < outboxMaxAttempts; i++ {
		now = now.Add(time.Minute)
		pump(now)
	}
	if len(got) != 0 {
		t.Fatalf("目标已删除不应入队: %+v", got)
	}
	failedRec, _ := ob.findByIDLocked(rec.ID)
	if failedRec.State != OutboxDeliveryFailed {
		t.Fatalf("目标已删除重试耗尽应置 failed: %+v", failedRec)
	}
}

func TestOutboxPersistFailureRollback(t *testing.T) {
	st, _ := newAlertStore("")
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)
	fail := errors.New("磁盘写失败")
	ob.persistFn = func([]OutboxDelivery) error { return fail }
	if _, _, err := ob.Ensure(outboxEvent("ae_f"), outboxTarget("wh_1")); !errors.Is(err, fail) {
		t.Fatalf("Ensure 应透传持久化错误: %v", err)
	}
	if len(ob.records) != 0 {
		t.Fatalf("持久化失败应回滚内存记录: %+v", ob.records)
	}
}

func TestOutboxRestartRecovery(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)

	st1, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ob1 := newAlertNotificationOutbox(dir, st1)
	ob1.nowFn = func() int64 { return now.Unix() }
	ev := outboxEvent("ae_rec")
	rec, _, err := ob1.Ensure(ev, outboxTarget("wh_1"))
	if err != nil {
		t.Fatal(err)
	}
	ob1.MarkFailed(rec.ID, "boom")
	if err := ob1.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启：新 store + 新发件箱加载同一数据目录。
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ob2 := newAlertNotificationOutbox(dir, st2)
	if len(ob2.records) != 1 {
		t.Fatalf("重启后记录数异常: %+v", ob2.records)
	}
	got := ob2.records[0]
	if got.ID != rec.ID || got.State != OutboxDeliveryPending || got.Attempts != 1 || got.LastError != "boom" {
		t.Fatalf("重启恢复记录异常: %+v", got)
	}
	// 聚合状态重建：pending 事件写回新 store。
	if st2.deliveryStates["ae_rec"] != OutboxDeliveryPending {
		t.Fatalf("重启后聚合状态未重建: %+v", st2.deliveryStates)
	}
}

func TestOutboxAggregateIntoAlertStore(t *testing.T) {
	st, _ := newAlertStore("")
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)
	rule, _ := st.GetRule("ar_cpu_high")
	ev, _, err := st.TriggerEvent(rule, "n1", "h1", "t", "d", now.Unix())
	if err != nil {
		t.Fatal(err)
	}

	// 目标 1 delivered，目标 2 failed → 聚合 failed。
	r1, _, _ := ob.Ensure(ev, outboxTarget("wh_a"))
	r2, _, _ := ob.Ensure(ev, outboxTarget("wh_b"))
	ob.MarkDelivered(r1.ID)
	if st.deliveryStates[ev.ID] != OutboxDeliveryPending {
		t.Fatalf("单条 pending 聚合异常: %q", st.deliveryStates[ev.ID])
	}
	// r2 失败至 failed 终态（单次失败仍在重试窗口内，聚合仍 pending）。
	for i := 0; i < outboxMaxAttempts; i++ {
		ob.MarkFailed(r2.ID, "boom")
	}
	if st.deliveryStates[ev.ID] != OutboxDeliveryFailed {
		t.Fatalf("failed 应优先于 pending 聚合: %q", st.deliveryStates[ev.ID])
	}

	// ListEvents 序列化携带 delivery_state。
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].DeliveryState != OutboxDeliveryFailed {
		t.Fatalf("ListEvents delivery_state 异常: %+v", events)
	}

	// 全部终态 delivered → 聚合 delivered。
	ob.MarkDelivered(r2.ID)
	if st.deliveryStates[ev.ID] != OutboxDeliveryDelivered {
		t.Fatalf("全 delivered 聚合异常: %q", st.deliveryStates[ev.ID])
	}

	// suppressed + delivered 混合 → delivered 优先（suppressed rank 最低）。
	st2, _ := newAlertStore("")
	ob2 := newTestOutbox(t, st2, now)
	rule2, _ := st2.GetRule("ar_cpu_high")
	ev2, _, err := st2.TriggerEvent(rule2, "n1", "h1", "t", "d", now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	evSil := ev2
	evSil.Silenced = true
	if _, _, err := ob2.Ensure(evSil, outboxTarget("wh_c")); err != nil {
		t.Fatal(err)
	}
	rD, _, err := ob2.Ensure(ev2, outboxTarget("wh_d"))
	if err != nil {
		t.Fatal(err)
	}
	ob2.MarkDelivered(rD.ID)
	if st2.deliveryStates[ev2.ID] != OutboxDeliveryDelivered {
		t.Fatalf("suppressed+delivered 混合聚合异常: %q", st2.deliveryStates[ev2.ID])
	}
}
