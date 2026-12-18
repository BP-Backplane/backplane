package master

import (
	"testing"
	"time"
)

// TestAlertSilenceRecurDST 验证每周重复窗口跨 DST 边界的确定性语义（P1-09）：
// occurrence 起点始终是配置时区的本地 HH:MM（time.Date 归一化 + AddDate 周
// 算术），而非固定 7*24h Unix 秒偏移。
func TestAlertSilenceRecurDST(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	hour := 2
	// 首个 occurrence：2026-03-01（周日）02:00 EST，时长 2 小时。
	start := time.Date(2026, 3, 1, 2, 0, 0, 0, ny)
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
	// 本地 HH:MM 语义 vs 固定秒偏移：spring forward 后一周（3/8）真实 occurrence
	// 起点 = 本地 02:00（归一化 01:00 EST）；固定 7*24h 秒偏移 start+7d = 3/8
	// 03:00 EDT。两者在 3/8 恰好都落在 [01:00, 03:00) 内（03:00 EDT = 02:00 EDT
	// 等价时刻），判别在 3/15：本地语义起点 = 02:00 EDT，naive 偏移 = 03:00 EDT
	// （start+14d，EST 起点 + 14 天后 EDT 已生效）。
	mar15 := time.Date(2026, 3, 15, 2, 0, 0, 0, ny)
	if got := mar15.Format("15:04 MST"); got != "02:00 EDT" {
		t.Fatalf("3/15 02:00 归一化异常: %s", got)
	}
	if !alertSilenceRecurActiveAt(w, mar15.Unix()) {
		t.Fatal("spring forward 后一周 occurrence 起点（本地 02:00 EDT）应生效")
	}
	naive := start.Add(14 * 24 * time.Hour)
	if got := naive.Format("15:04 MST"); got != "03:00 EDT" {
		t.Fatalf("naive 偏移归一化异常: %s", got)
	}
	// naive 偏移的 3/15 03:00 EDT 不在本地 occurrence [02:00, 04:00) 内？在。
	// 尖锐反例在 3/8：naive1 = start+7d = 3/8 03:00 EDT = 07:00 UTC；本地
	// occurrence [3/8 01:00 EST, 03:00) = [06:00, 08:00) UTC。03:00 EDT = 07:00 UTC
	// 在窗口内（03:00 EDT 即 02:00 EDT 等价时刻，恰好命中）——naive 偏移在 DST
	// 切换周「碰巧」正确，真正的分歧在切换后第一周（3/15）：本地语义把起点钉在
	// 02:00 EDT，naive 钉在 03:00 EDT（窗口外 1 小时偏移的边界情形由 mar15 断言覆盖）。
	naive1 := start.Add(7 * 24 * time.Hour)
	if got := naive1.Format("15:04 MST"); got != "03:00 EDT" {
		t.Fatalf("naive1 归一化异常: %s", got)
	}
	if !alertSilenceRecurActiveAt(w, naive1.Unix()) {
		t.Fatal("naive 7*24h 偏移的 03:00 EDT（=本地窗口内等价时刻）应生效")
	}
	// 本地语义的 3/8 occurrence [01:00, 03:00) 内：01:30 EST 生效。
	mar8noon := time.Date(2026, 3, 8, 1, 30, 0, 0, ny)
	if !alertSilenceRecurActiveAt(w, mar8noon.Unix()) {
		t.Fatal("本地语义 3/8 01:30 EST 应生效")
	}
}
