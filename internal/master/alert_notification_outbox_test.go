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
	// 注意：首轮 pump(now) 已写入在途租约（outboxLeaseTTL 内不重复认领），
	// 后续扫描需推进到租约过期（10 分钟）后才能重新认领。
	if err := st.DeleteWebhook("wh_p"); err != nil {
		t.Fatal(err)
	}
	got = nil
	for i := 0; i < outboxMaxAttempts; i++ {
		now = now.Add(outboxLeaseTTL + time.Second)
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

// TestOutboxHasEvent 验证补投递待办消费凭据：事件存在任意状态投递记录时返回
// true，无记录（含持久化失败回滚后）返回 false。
func TestOutboxHasEvent(t *testing.T) {
	st, _ := newAlertStore("")
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)

	if ob.HasEvent("ae_missing") {
		t.Fatal("无记录事件不应存在投递凭据")
	}
	// 持久化失败回滚：Ensure 失败后无记录。
	fail := errors.New("磁盘写失败")
	ob.persistFn = func([]OutboxDelivery) error { return fail }
	if _, _, err := ob.Ensure(outboxEvent("ae_h"), outboxTarget("wh_1")); err == nil {
		t.Fatal("Ensure 应透传持久化错误")
	}
	if ob.HasEvent("ae_h") {
		t.Fatal("Ensure 落盘失败回滚后不应存在投递记录")
	}
	// 恢复落盘：Ensure 成功后存在记录（pending）。
	ob.persistFn = nil
	if _, _, err := ob.Ensure(outboxEvent("ae_h"), outboxTarget("wh_1")); err != nil {
		t.Fatal(err)
	}
	if !ob.HasEvent("ae_h") {
		t.Fatal("Ensure 落盘成功后应存在投递记录")
	}
	// suppressed 记录同样算投递凭据。
	ev2 := outboxEvent("ae_s2")
	ev2.Silenced = true
	if _, _, err := ob.Ensure(ev2, outboxTarget("wh_1")); err != nil {
		t.Fatal(err)
	}
	if !ob.HasEvent("ae_s2") {
		t.Fatal("suppressed 记录也应视为投递凭据")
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

	// P2：suppressed 与「无记录」（rank 0/空串）必须区分——仅 suppressed 记录
	// 时聚合为 suppressed（而非空串），且 ListEvents 携带该状态。
	st3, _ := newAlertStore("")
	ob3 := newTestOutbox(t, st3, now)
	rule3, _ := st3.GetRule("ar_cpu_high")
	ev3, _, err := st3.TriggerEvent(rule3, "n1", "h1", "t", "d", now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	ev3Sil := ev3
	ev3Sil.Silenced = true
	if _, _, err := ob3.Ensure(ev3Sil, outboxTarget("wh_e")); err != nil {
		t.Fatal(err)
	}
	if st3.deliveryStates[ev3.ID] != OutboxDeliverySuppressed {
		t.Fatalf("仅 suppressed 记录聚合异常: %q（期望 suppressed，不得与无记录混淆）", st3.deliveryStates[ev3.ID])
	}
	events3, _ := st3.ListEvents("")
	if len(events3) != 1 || events3[0].DeliveryState != OutboxDeliverySuppressed {
		t.Fatalf("ListEvents suppressed delivery_state 异常: %+v", events3)
	}
	// 无记录事件：聚合为空串（清除）。
	if got := st3.deliveryStates["ae_nonexistent"]; got != "" {
		t.Fatalf("无记录事件聚合应为空串: %q", got)
	}
}

// TestOutboxClaimDueLeaseExclusive 验证 P1-08 在途租约：ClaimDue 认领后同一
// 记录在租约有效期内不被重复认领（并发 DispatchAlert/PumpDue 至多一个在途
// 投递尝试）；MarkDelivered/MarkFailed 释放租约后可立即重新认领；租约过期
// （进程崩溃兜底）后可重新认领。
func TestOutboxClaimDueLeaseExclusive(t *testing.T) {
	st, _ := newAlertStore("")
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)
	ev := outboxEvent("ae_lease")
	rec, _, err := ob.Ensure(ev, outboxTarget("wh_1"))
	if err != nil {
		t.Fatal(err)
	}

	// 首次认领：命中并写入租约。
	claimed := ob.ClaimDue(now)
	if len(claimed) != 1 || claimed[0].ID != rec.ID {
		t.Fatalf("首次认领异常: %+v", claimed)
	}
	// 租约有效期内重复认领：不再命中（并发路径竞态败者）。
	if got := ob.ClaimDue(now.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("租约有效期内不应重复认领: %+v", got)
	}
	// MarkFailed 释放租约：退避到期后可立即重新认领。
	ob.MarkFailed(rec.ID, "boom")
	got, _ := ob.findByIDLocked(rec.ID)
	retryAt := time.Unix(got.NextAttemptAtUnix, 0)
	if len(ob.ClaimDue(retryAt)) != 1 {
		t.Fatal("MarkFailed 释放租约后应可立即重新认领")
	}
	// MarkDelivered 释放租约（终态记录不再被认领，仅验证无 panic/残留）。
	ob.MarkDelivered(rec.ID)
	if len(ob.ClaimDue(now.Add(time.Hour))) != 0 {
		t.Fatal("delivered 终态不应再被认领")
	}

	// 租约过期（崩溃兜底）：新 pending 记录认领后，推进到租约过期可重新认领。
	st2, _ := newAlertStore("")
	ob2 := newTestOutbox(t, st2, now)
	rec2, _, _ := ob2.Ensure(outboxEvent("ae_lease2"), outboxTarget("wh_2"))
	if len(ob2.ClaimDue(now)) != 1 {
		t.Fatal("首次认领应命中")
	}
	expire := now.Add(outboxLeaseTTL + time.Second)
	if len(ob2.ClaimDue(expire)) != 1 {
		t.Fatal("租约过期后应可重新认领（进程崩溃兜底）")
	}
	_ = rec2
}

// TestOutboxClaimByIDAtomic 验证 P1-06 按投递 ID 原子认领：ClaimByID 只认领
// 指定投递 ID 的单条 pending 记录，不连带租走其他到期记录；同一记录在租约
// 有效期内不可重复认领（并发竞态败者），MarkFailed 释放退避到期后可重新认领。
func TestOutboxClaimByIDAtomic(t *testing.T) {
	st, _ := newAlertStore("")
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)

	recA, _, err := ob.Ensure(outboxEvent("ae_a"), outboxTarget("wh_a"))
	if err != nil {
		t.Fatal(err)
	}
	recB, _, err := ob.Ensure(outboxEvent("ae_b"), outboxTarget("wh_b"))
	if err != nil {
		t.Fatal(err)
	}

	// 注册 pump 所需目标（PumpDue 校验目标当前存在，缺失记录置 failed 终态）。
	if _, err := st.UpsertWebhook(outboxTarget("wh_a")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWebhook(outboxTarget("wh_b")); err != nil {
		t.Fatal(err)
	}

	// ClaimByID(recA) 只认领 A，B 保持未租约（可被 PumpDue 正常认领）。
	claimedA, ok := ob.ClaimByID(recA.ID, now)
	if !ok || claimedA.ID != recA.ID {
		t.Fatalf("ClaimByID(A) 应命中: ok=%v rec=%+v", ok, claimedA)
	}
	// B 未被连带租走：PumpDue 仍能认领 B。
	var pumpedB []OutboxDelivery
	ob.PumpDue(now, func(r OutboxDelivery, _ WebhookTarget) { pumpedB = append(pumpedB, r) })
	if len(pumpedB) != 1 || pumpedB[0].ID != recB.ID {
		t.Fatalf("B 不应被 A 的认领连带租走: %+v", pumpedB)
	}

	// 同一记录租约有效期内不可重复认领（并发竞态败者）。
	if _, ok := ob.ClaimByID(recA.ID, now.Add(time.Minute)); ok {
		t.Fatal("租约有效期内不应重复认领同一记录")
	}

	// MarkFailed 释放租约并退避：退避到期后可重新认领。
	ob.MarkFailed(recA.ID, "boom")
	gotA, _ := ob.findByIDLocked(recA.ID)
	if gotA.State != OutboxDeliveryPending || gotA.Attempts != 1 {
		t.Fatalf("MarkFailed 后记录异常: %+v", gotA)
	}
	retryAt := time.Unix(gotA.NextAttemptAtUnix, 0)
	if _, ok := ob.ClaimByID(recA.ID, retryAt); !ok {
		t.Fatal("MarkFailed 释放租约且退避到期后应可重新认领")
	}

	// 不存在的记录 / suppressed 记录 / 未到期记录均认领失败。
	if _, ok := ob.ClaimByID("out_missing", now); ok {
		t.Fatal("不存在的记录应认领失败")
	}
	st2, _ := newAlertStore("")
	ob2 := newTestOutbox(t, st2, now)
	evSil := outboxEvent("ae_sil")
	evSil.Silenced = true
	recSil, _, _ := ob2.Ensure(evSil, outboxTarget("wh_sil"))
	if _, ok := ob2.ClaimByID(recSil.ID, now); ok {
		t.Fatal("suppressed 记录应认领失败")
	}
	recFuture, _, _ := ob2.Ensure(outboxEvent("ae_future"), outboxTarget("wh_future"))
	// 把记录置为未到期（模拟退避中）。
	ob2.mu.Lock()
	fut, _ := ob2.findByIDLocked(recFuture.ID)
	fut.NextAttemptAtUnix = now.Unix() + 3600
	ob2.mu.Unlock()
	if _, ok := ob2.ClaimByID(recFuture.ID, now); ok {
		t.Fatal("未到期记录应认领失败")
	}
}

// TestOutboxPumpDueTargetDisabledOrUnsubscribed 验证 P1-08 重试目标状态复查：
// 目标停用（Enabled=false）或订阅不再匹配事件时，重试扫描直接置 failed 终态
// 不再投递（不消耗重试次数）；目标恢复启用/重新订阅后新记录正常投递。
func TestOutboxPumpDueTargetDisabledOrUnsubscribed(t *testing.T) {
	st, _ := newAlertStore("")
	if _, err := st.UpsertWebhook(outboxTarget("wh_d")); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	ob := newTestOutbox(t, st, now)
	ev := outboxEvent("ae_dd")

	// 场景 1：目标停用。
	disabled := outboxTarget("wh_d")
	disabled.Enabled = false
	if _, err := st.UpsertWebhook(disabled); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := ob.Ensure(ev, disabled)
	var got []OutboxDelivery
	pump := func(nowT time.Time) {
		ob.PumpDue(nowT, func(r OutboxDelivery, target WebhookTarget) {
			got = append(got, r)
		})
	}
	pump(now)
	if len(got) != 0 {
		t.Fatalf("停用目标不应入队: %+v", got)
	}
	recD, _ := ob.findByIDLocked(rec.ID)
	if recD.State != OutboxDeliveryFailed || recD.LastError == "" {
		t.Fatalf("停用目标应置 failed 终态: %+v", recD)
	}

	// 场景 2：订阅不再匹配（Events 只订阅 resolved，事件是 firing）。
	off := outboxTarget("wh_d")
	off.Events = []string{"resolved"}
	if _, err := st.UpsertWebhook(off); err != nil {
		t.Fatal(err)
	}
	rec2, _, _ := ob.Ensure(ev, off)
	got = nil
	pump(now.Add(outboxLeaseTTL + time.Second))
	if len(got) != 0 {
		t.Fatalf("退订目标不应入队: %+v", got)
	}
	rec2D, _ := ob.findByIDLocked(rec2.ID)
	if rec2D.State != OutboxDeliveryFailed {
		t.Fatalf("退订目标应置 failed 终态: %+v", rec2D)
	}

	// 场景 3：重新启用 + 全量订阅，新事件正常投递。
	on := outboxTarget("wh_d")
	on.Enabled = true
	if _, err := st.UpsertWebhook(on); err != nil {
		t.Fatal(err)
	}
	ev3 := outboxEvent("ae_dd3")
	rec3, _, _ := ob.Ensure(ev3, on)
	got = nil
	pump(now.Add(2 * outboxLeaseTTL))
	if len(got) != 1 || got[0].ID != rec3.ID {
		t.Fatalf("重新启用后应正常投递: %+v", got)
	}
}
