package master

import (
	"testing"
	"time"
)

// TestAlertSilenceRecurDST 验证每周重复窗口跨 DST 边界的确定性语义（P1-09）：
// occurrence 起点始终是配置时区的本地 HH:MM（time.Date 归一化 + AddDate 周
// 算术），而非固定 7*24h Unix 秒偏移。
//
// 场景 A（spring forward，America/New_York，2026-03-08 02:00 EST → 03:00 EDT）：
// 初始 occurrence 2026-03-01（周日）02:00 EST 起、时长 2h，格点 = 周日 02:00
// （对齐）。3/8 02:00 EST 不存在，time.Date 归一化为 01:00 EST：
//   - 日历语义：3/8 occurrence = [01:00 EST, 03:00)；
//   - 固定 7*24h 秒偏移：起点 = start+7d = 03:00 EDT，回溯一周 = 02:00 EST
//     （3/1 起点 + 固定秒差）。
//
// 场景 B（fall back，2026-11-01 02:00 EDT → 01:00 EST）：初始 occurrence
// 2026-10-25（周日）02:00 EDT 起、时长 2h，格点 = 周日 02:00（对齐）。
// 11/1 02:00 唯一（EST）；01:30 EDT（重复小时前一刻）在日历语义窗口外、
// 在固定秒偏移窗口 [01:00 EST, 03:00) 内——fall back 判别点。
func TestAlertSilenceRecurDST(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	hour := 2

	// ---------- 场景 A：spring forward ----------
	start := time.Date(2026, 3, 1, 2, 0, 0, 0, ny) // 首个 occurrence：3/1 02:00 EST
	w := AlertSilenceWindow{
		Name: "DST", Reason: "r", NodeIDs: []string{"n1"},
		StartsAtUnix: start.Unix(), EndsAtUnix: start.Add(2 * time.Hour).Unix(),
		Recur: "weekly", RecurWeekday: "sun", RecurHour: &hour, RecurTimezone: "America/New_York",
	}
	// 首个 occurrence：3/1 02:00-04:00 EST。
	if !alertSilenceRecurActiveAt(w, start.Unix()) {
		t.Fatal("首个 occurrence 起点应生效")
	}
	if !alertSilenceRecurActiveAt(w, start.Add(90*time.Minute).Unix()) {
		t.Fatal("首个 occurrence 中段应生效")
	}
	if alertSilenceRecurActiveAt(w, start.Add(2*time.Hour).Unix()) {
		t.Fatal("首个 occurrence 结束边界不应生效")
	}
	// spring forward 周：3/8 02:00 EST 不存在（时钟从 02:00 EST 直接跳到 03:00 EDT）。
	// time.Date 归一化：3/8 02:00 → 01:00 EST（Go 的归一化方向：不存在的本地时刻
	// 取切换前一刻）。occurrence 起点 = 3/8 01:00 EST = 3/8 02:00 的最近可表示时刻。
	mar8 := time.Date(2026, 3, 8, 2, 0, 0, 0, ny)
	if got := mar8.Format("15:04 MST"); got != "01:00 EST" {
		t.Fatalf("3/8 02:00 归一化异常: %s", got)
	}
	if !alertSilenceRecurActiveAt(w, mar8.Unix()) {
		t.Fatal("spring forward 周 occurrence 起点（归一化 01:00 EST）应生效")
	}
	if !alertSilenceRecurActiveAt(w, mar8.Add(90*time.Minute).Unix()) {
		t.Fatal("spring forward 周 occurrence 中段应生效")
	}
	if alertSilenceRecurActiveAt(w, mar8.Add(2*time.Hour+1).Unix()) {
		t.Fatal("spring forward 周 occurrence 结束后不应生效")
	}
	// 固定秒偏移回溯判别点（3/8 01:30 EST = 挂钟 01:30）：
	//   日历语义 base-7d = 3/8 01:00 EST（3/8 02:00 归一化）→ [01:00, 03:00)，覆盖；
	//   naive base-7d = start-7d = 3/2 02:00 EST → [3/2 02:00, 04:00)，不覆盖（3/2 已过）；
	//   naive base = 3/9 02:00 EDT → [3/9 02:00 EDT, 04:00)，不覆盖（3/8 未达起点）。
	// 即日历回溯把 3/8 的 occurrence 钉在归一化后的 01:00 EST 起点，naive 秒偏移
	// 回溯只能落在 3/2（前一周），3/8 01:30 EST 是两者的判别点。
	mar8late := time.Date(2026, 3, 8, 2, 30, 0, 0, ny)
	if got := mar8late.Format("15:04 MST"); got != "01:30 EST" {
		t.Fatalf("3/8 02:30 归一化异常: %s", got)
	}
	if !alertSilenceRecurActiveAt(w, mar8late.Unix()) {
		t.Fatal("3/8 01:30 EST（日历 base-7d 窗口内、naive 窗口外）应生效")
	}

	// fall back 周：2026-11-01 02:00 EDT → 01:00 EST（01:00 出现两次，取第一次=EDT）。
	// time.Date(2026,11,1,2,0,...) = 02:00 EST（唯一）。
	nov1 := time.Date(2026, 11, 1, 2, 0, 0, 0, ny)
	if got := nov1.Format("15:04 MST"); got != "02:00 EST" {
		t.Fatalf("11/1 02:00 归一化异常: %s", got)
	}
	w2 := AlertSilenceWindow{
		Name: "DST2", Reason: "r", NodeIDs: []string{"n1"},
		StartsAtUnix: nov1.Unix(), EndsAtUnix: nov1.Add(2 * time.Hour).Unix(),
		Recur: "weekly", RecurWeekday: "sun", RecurHour: &hour, RecurTimezone: "America/New_York",
	}
	if !alertSilenceRecurActiveAt(w2, nov1.Unix()) {
		t.Fatal("fall back 周 occurrence 起点应生效")
	}
	if !alertSilenceRecurActiveAt(w2, nov1.Add(90*time.Minute).Unix()) {
		t.Fatal("fall back 周 occurrence 中段应生效")
	}
	if alertSilenceRecurActiveAt(w2, nov1.Add(2*time.Hour+1).Unix()) {
		t.Fatal("fall back 周 occurrence 结束后不应生效")
	}

	// ---------- 场景 B：fall back 判别点（初始 occurrence 与格点对齐周二） ----------
	// 初始周二 2026-10-27 02:00 EDT 起、时长 2h，格点 = 周二 02:00。
	// 11/3（周二）02:00 EST 唯一；固定秒偏移回溯 start-7d = 10/27 01:00 EDT
	// → [01:00 EDT, 03:00) 覆盖 11/3 01:30 EDT（重复小时前一刻），日历语义
	// base-7d = 10/27 02:00 EDT → [02:00 EDT, 04:00) 不覆盖。
	oct27 := time.Date(2026, 10, 27, 2, 0, 0, 0, ny)
	wFall := AlertSilenceWindow{
		Name: "DSTFall", Reason: "r", NodeIDs: []string{"n1"},
		StartsAtUnix: oct27.Unix(), EndsAtUnix: oct27.Add(2 * time.Hour).Unix(),
		Recur: "weekly", RecurWeekday: "tue", RecurHour: &hour, RecurTimezone: "America/New_York",
	}
	nov3 := time.Date(2026, 11, 3, 2, 0, 0, 0, ny)
	if got := nov3.Format("15:04 MST"); got != "02:00 EST" {
		t.Fatalf("11/3 02:00 归一化异常: %s", got)
	}
	if !alertSilenceRecurActiveAt(wFall, nov3.Unix()) {
		t.Fatal("fall back 周 occurrence 起点应生效")
	}
	if !alertSilenceRecurActiveAt(wFall, nov3.Add(90*time.Minute).Unix()) {
		t.Fatal("fall back 周 occurrence 中段应生效")
	}
	if alertSilenceRecurActiveAt(wFall, nov3.Add(2*time.Hour+1).Unix()) {
		t.Fatal("fall back 周 occurrence 结束后不应生效")
	}
	// 11/3 01:30 EST（fall back 后 EST 的凌晨时刻）：日历语义窗口 [02:00 EST, 04:00)
	// 外（01:30 < 02:00），固定秒偏移窗口 [01:00 EDT, 03:00) 内（01:30 EST = 01:30 挂钟，
	// naive 窗口以 10/27 01:00 EDT 起点 + 固定秒差推进，11/3 01:30 挂钟落在其内）。
	nov3early := time.Date(2026, 11, 3, 1, 30, 0, 0, ny)
	if got := nov3early.Format("15:04 MST"); got != "01:30 EST" {
		t.Fatalf("11/3 01:30 归一化异常: %s", got)
	}
	if alertSilenceRecurActiveAt(wFall, nov3early.Unix()) {
		t.Fatal("11/3 01:30 EDT 在日历语义窗口外，不应生效")
	}

	// ---------- 场景 C：spring forward + 初始/格点错位（naive 秒偏移判别） ----------
	// 初始周二 2026-03-03 01:30 EST 起、时长 2h，格点 = 周一 02:00（不对齐）。
	// 日历语义：后续 occurrence 只从格点展开——3/9（周一）02:00 EDT → [02:00, 04:00)。
	// naive（StartsAtUnix 推进格点）：格点序列 = 3/3 01:30 EST + 7k 天 → 3/9 01:30 EDT
	// → [01:30, 03:30)。判别点 3/9 01:45 EDT（= 挂钟 01:45）：日历窗口 [02:00, 04:00)
	// 外（01:45 < 02:00）、naive 窗口 [01:30, 03:30) 内——naive 秒偏移把格点钉在
	// StartsAtUnix 的挂钟上（01:30），日历把格点钉在配置 HH:MM（02:00）。
	mar3 := time.Date(2026, 3, 3, 1, 30, 0, 0, ny)
	wSpring := AlertSilenceWindow{
		Name: "DSTSpring", Reason: "r", NodeIDs: []string{"n1"},
		StartsAtUnix: mar3.Unix(), EndsAtUnix: mar3.Add(2 * time.Hour).Unix(),
		Recur: "weekly", RecurWeekday: "mon", RecurHour: &hour, RecurTimezone: "America/New_York",
	}
	if got := mar3.Format("15:04 MST"); got != "01:30 EST" {
		t.Fatalf("3/3 01:30 归一化异常: %s", got)
	}
	// 初始 occurrence [3/3 01:30 EST, 03:30) 一次性生效。
	if !alertSilenceRecurActiveAt(wSpring, mar3.Unix()) {
		t.Fatal("初始 occurrence 起点应生效")
	}
	if alertSilenceRecurActiveAt(wSpring, mar3.Add(2*time.Hour).Unix()) {
		t.Fatal("初始 occurrence 结束边界不应生效")
	}
	// 初始周二后续（3/10）不生效（初始 occurrence 仅一次，不产生第二条周二排程）。
	mar10 := time.Date(2026, 3, 10, 1, 30, 0, 0, ny)
	if alertSilenceRecurActiveAt(wSpring, mar10.Unix()) {
		t.Fatal("subsequent 周二不应生效（初始 occurrence 仅一次）")
	}
	// 3/9 01:45 EDT：日历格点 [02:00 EDT, 04:00) 外、naive 格点 [01:30 EDT, 03:30) 内。
	mar9early := time.Date(2026, 3, 9, 1, 45, 0, 0, ny)
	if got := mar9early.Format("15:04 MST"); got != "01:45 EDT" {
		t.Fatalf("3/9 01:45 归一化异常: %s", got)
	}
	if alertSilenceRecurActiveAt(wSpring, mar9early.Unix()) {
		t.Fatal("3/9 01:45 EDT 在日历格点窗口 [02:00, 04:00) 外，不应生效（naive 会误生效）")
	}
	// 3/9 02:00 EDT 日历格点起点生效。
	mar9 := time.Date(2026, 3, 9, 2, 0, 0, 0, ny)
	if got := mar9.Format("15:04 MST"); got != "02:00 EDT" {
		t.Fatalf("3/9 02:00 归一化异常: %s", got)
	}
	if !alertSilenceRecurActiveAt(wSpring, mar9.Unix()) {
		t.Fatal("3/9 02:00 EDT 格点 occurrence 起点应生效")
	}
	if !alertSilenceRecurActiveAt(wSpring, mar9.Add(90*time.Minute).Unix()) {
		t.Fatal("3/9 格点 occurrence 中段应生效")
	}
	if alertSilenceRecurActiveAt(wSpring, mar9.Add(2*time.Hour+1).Unix()) {
		t.Fatal("3/9 格点 occurrence 结束后不应生效")
	}
}

// TestAlertSilenceRecurUnalignedInitial 验证初始 occurrence 与格点不对齐时的
// 单次语义（P1-07）：[StartsAtUnix, EndsAtUnix) 仅一次性生效，后续 occurrence
// 只从配置格点生成——不推进 StartsAtUnix 制造第二条周排程。
// 场景：初始周一 02:00 起、时长 2h，格点 = 周三 02:00（America/New_York）。
func TestAlertSilenceRecurUnalignedInitial(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	hour := 2
	// 首个 occurrence：2026-01-05（周一）02:00 EST 起，时长 2h。
	mon := time.Date(2026, 1, 5, 2, 0, 0, 0, ny)
	w := AlertSilenceWindow{
		Name: "未对齐", Reason: "r", NodeIDs: []string{"n1"},
		StartsAtUnix: mon.Unix(), EndsAtUnix: mon.Add(2 * time.Hour).Unix(),
		Recur: "weekly", RecurWeekday: "wed", RecurHour: &hour, RecurTimezone: "America/New_York",
	}
	// 初始周一：一次性生效。
	if !alertSilenceRecurActiveAt(w, mon.Unix()) {
		t.Fatal("初始 occurrence 起点（周一）应生效")
	}
	if !alertSilenceRecurActiveAt(w, mon.Add(90*time.Minute).Unix()) {
		t.Fatal("初始 occurrence 中段（周一）应生效")
	}
	if alertSilenceRecurActiveAt(w, mon.Add(2*time.Hour).Unix()) {
		t.Fatal("初始 occurrence 结束边界不应生效")
	}
	// 初始周后续周一（1/12）：不应再生效（不产生第二条周一排程）。
	mon2 := time.Date(2026, 1, 12, 2, 0, 0, 0, ny)
	if alertSilenceRecurActiveAt(w, mon2.Unix()) {
		t.Fatal("subsequent 周一不应生效（初始 occurrence 仅一次）")
	}
	// 周三格点：正常生效。
	wed := time.Date(2026, 1, 7, 2, 0, 0, 0, ny)
	if got := wed.Format("15:04 MST"); got != "02:00 EST" {
		t.Fatalf("1/7 02:00 归一化异常: %s", got)
	}
	if !alertSilenceRecurActiveAt(w, wed.Unix()) {
		t.Fatal("配置周三格点 occurrence 起点应生效")
	}
	if !alertSilenceRecurActiveAt(w, wed.Add(90*time.Minute).Unix()) {
		t.Fatal("周三格点 occurrence 中段应生效")
	}
	if alertSilenceRecurActiveAt(w, wed.Add(2*time.Hour+1).Unix()) {
		t.Fatal("周三格点 occurrence 结束后不应生效")
	}
	// 周三格点间隙（1/7 04:01 - 1/14 02:00）不生效。
	if alertSilenceRecurActiveAt(w, wed.Add(2*time.Hour+60).Unix()) {
		t.Fatal("格点间隙不应生效")
	}
	// 下一周三格点（1/14）正常生效。
	wed2 := time.Date(2026, 1, 14, 2, 0, 0, 0, ny)
	if !alertSilenceRecurActiveAt(w, wed2.Unix()) {
		t.Fatal("下一周三格点 occurrence 起点应生效")
	}
	// 生命周期状态：初始周一 active；subsequent 周一 scheduled；周三 active。
	if got := alertSilenceState(w, mon.Unix()); got != AlertSilenceStateActive {
		t.Fatalf("初始周一状态 = %q, 期望 active", got)
	}
	if got := alertSilenceState(w, mon2.Unix()); got != AlertSilenceStateScheduled {
		t.Fatalf("后续周一状态 = %q, 期望 scheduled", got)
	}
	if got := alertSilenceState(w, wed.Unix()); got != AlertSilenceStateActive {
		t.Fatalf("周三状态 = %q, 期望 active", got)
	}
}
