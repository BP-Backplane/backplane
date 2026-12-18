package master

// 维护窗口（静默）存储单测：校验/归一化、CRUD、重启持久化、关闭拒绝、
// 落盘失败回滚、生命周期边界与重叠窗口。纯内存 + t.TempDir，无磁盘外依赖。

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAlertSilenceNormalizeAndValidate(t *testing.T) {
	// 归一化：trim + 去空 + 去重（保持顺序）。
	w := normalizeAlertSilence(AlertSilenceWindow{
		Name:      "  窗口 A  ",
		Reason:    "  升级  ",
		NodeIDs:   []string{"n1", " n1 ", "", "n2"},
		Groups:    []string{"g1", "g1", "  "},
		RuleTypes: []string{"cpu_high", "cpu_high"},
	})
	if w.Name != "窗口 A" || w.Reason != "升级" {
		t.Fatalf("trim 失败: %+v", w)
	}
	if len(w.NodeIDs) != 2 || w.NodeIDs[0] != "n1" || w.NodeIDs[1] != "n2" {
		t.Fatalf("NodeIDs 去重失败: %+v", w.NodeIDs)
	}
	if len(w.Groups) != 1 || w.Groups[0] != "g1" {
		t.Fatalf("Groups 清洗失败: %+v", w.Groups)
	}
	if len(w.RuleTypes) != 1 || w.RuleTypes[0] != "cpu_high" {
		t.Fatalf("RuleTypes 去重失败: %+v", w.RuleTypes)
	}

	base := AlertSilenceWindow{
		Name:         "w",
		Reason:       "r",
		NodeIDs:      []string{"n1"},
		StartsAtUnix: 100,
		EndsAtUnix:   200,
	}
	if err := validateAlertSilence(base); err != nil {
		t.Fatalf("合法窗口校验失败: %v", err)
	}

	cases := []struct {
		name string
		mut  func(w *AlertSilenceWindow)
	}{
		{"名称为空", func(w *AlertSilenceWindow) { w.Name = "  " }},
		{"原因为空", func(w *AlertSilenceWindow) { w.Reason = "" }},
		{"无范围", func(w *AlertSilenceWindow) { w.NodeIDs, w.Groups, w.RuleTypes = nil, nil, nil }},
		{"开始时间非正", func(w *AlertSilenceWindow) { w.StartsAtUnix = 0 }},
		{"结束早于开始", func(w *AlertSilenceWindow) { w.EndsAtUnix = w.StartsAtUnix }},
		{"结束等于开始", func(w *AlertSilenceWindow) { w.StartsAtUnix, w.EndsAtUnix = 200, 200 }},
	}
	for _, c := range cases {
		w2 := base
		c.mut(&w2)
		if err := validateAlertSilence(w2); err == nil {
			t.Errorf("%s: 期望校验失败", c.name)
		}
	}
}

func TestAlertSilenceStateBoundaries(t *testing.T) {
	w := AlertSilenceWindow{StartsAtUnix: 100, EndsAtUnix: 200}
	if got := alertSilenceState(w, 99); got != AlertSilenceStateScheduled {
		t.Errorf("now=99 期望 scheduled, got %s", got)
	}
	if got := alertSilenceState(w, 100); got != AlertSilenceStateActive {
		t.Errorf("now=100（边界含开始）期望 active, got %s", got)
	}
	if got := alertSilenceState(w, 199); got != AlertSilenceStateActive {
		t.Errorf("now=199 期望 active, got %s", got)
	}
	if got := alertSilenceState(w, 200); got != AlertSilenceStateExpired {
		t.Errorf("now=200（边界含结束）期望 expired, got %s", got)
	}
}

func TestAlertSilenceMatchDimensions(t *testing.T) {
	// 节点维度：配置后仅命中列表内节点；未配置通配。
	nodeWin := AlertSilenceWindow{NodeIDs: []string{"n1"}}
	if !alertSilenceMatchesNode(nodeWin, "n1") || alertSilenceMatchesNode(nodeWin, "n2") {
		t.Fatal("节点维度匹配错误")
	}
	if !alertSilenceMatchesNode(AlertSilenceWindow{}, "n2") {
		t.Fatal("未配置节点维度应通配")
	}
	// 规则类型维度。
	typeWin := AlertSilenceWindow{RuleTypes: []string{AlertTypeCPUHigh}}
	if !alertSilenceMatchesRuleType(typeWin, AlertTypeCPUHigh) || alertSilenceMatchesRuleType(typeWin, AlertTypeMemHigh) {
		t.Fatal("规则类型维度匹配错误")
	}
	// 组合维度 AND：节点 + 规则类型同时命中才匹配。
	combWin := AlertSilenceWindow{NodeIDs: []string{"n1"}, RuleTypes: []string{AlertTypeCPUHigh}}
	if !alertSilenceMatches(combWin, "n1", "", AlertTypeCPUHigh) {
		t.Fatal("组合维度应匹配")
	}
	if alertSilenceMatches(combWin, "n2", "", AlertTypeCPUHigh) || alertSilenceMatches(combWin, "n1", "", AlertTypeMemHigh) {
		t.Fatal("组合维度应不匹配")
	}
}

func TestAlertSilenceStoreCRUDAndRestartPersistence(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertSilenceStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	w1, err := st.AddSilence(AlertSilenceWindow{
		Name: "窗口1", Reason: "维护", NodeIDs: []string{"n1"},
		StartsAtUnix: 100, EndsAtUnix: 200, CreatedBy: "admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	if w1.ID == "" || w1.CreatedAtUnix == 0 {
		t.Fatalf("ID/CreatedAtUnix 未自动生成: %+v", w1)
	}
	w2, err := st.AddSilence(AlertSilenceWindow{
		Name: "窗口2", Reason: "重启验证", RuleTypes: []string{AlertTypeCPUHigh},
		StartsAtUnix: 150, EndsAtUnix: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(st.ListSilences()); got != 2 {
		t.Fatalf("ListSilences = %d, 期望 2", got)
	}
	// ActiveFor：now=160 时两个窗口均生效（重叠区间）。
	active := st.ActiveFor("n1", "", AlertTypeCPUHigh, 160)
	if len(active) != 2 {
		t.Fatalf("ActiveFor(n1, cpu_high, 160) = %d, 期望 2（重叠窗口均生效）", len(active))
	}
	// now=250：窗口1 已过期，仅窗口2 生效。
	active = st.ActiveFor("n1", "", AlertTypeCPUHigh, 250)
	if len(active) != 1 || active[0].ID != w2.ID {
		t.Fatalf("ActiveFor(..., 250) 期望仅窗口2, got %+v", active)
	}
	// now=120：窗口2 未开始，仅窗口1 生效。
	active = st.ActiveFor("n1", "", AlertTypeCPUHigh, 120)
	if len(active) != 1 || active[0].ID != w1.ID {
		t.Fatalf("ActiveFor(..., 120) 期望仅窗口1, got %+v", active)
	}

	// 删除窗口1。
	if err := st.DeleteSilence(w1.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启：同 data-dir 重建，验证持久化（窗口2 保留，窗口1 已删）。
	st2, err := newAlertSilenceStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	list := st2.ListSilences()
	if len(list) != 1 || list[0].ID != w2.ID || list[0].Name != "窗口2" || list[0].Reason != "重启验证" {
		t.Fatalf("重启后持久化数据异常: %+v", list)
	}
	// 落盘文件确实存在。
	if _, err := os.Stat(filepath.Join(dir, "alerts_silences.json")); err != nil {
		t.Fatalf("持久化文件缺失: %v", err)
	}
	// 删除不存在的 ID 报明确错误。
	if err := st2.DeleteSilence("sil_missing"); err == nil {
		t.Fatal("删除不存在的静默窗口应报错")
	}
	// 重复 ID 报错。
	dup, err := st2.AddSilence(AlertSilenceWindow{
		ID: w2.ID, Name: "dup", Reason: "r", NodeIDs: []string{"n1"},
		StartsAtUnix: 1, EndsAtUnix: 2,
	})
	_ = dup
	if err == nil {
		t.Fatal("重复 ID 应报错")
	}
}

func TestAlertSilenceStoreClosedRejectsWrites(t *testing.T) {
	st, err := newAlertSilenceStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddSilence(AlertSilenceWindow{
		Name: "w", Reason: "r", NodeIDs: []string{"n1"}, StartsAtUnix: 1, EndsAtUnix: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddSilence(AlertSilenceWindow{
		Name: "w2", Reason: "r", NodeIDs: []string{"n1"}, StartsAtUnix: 1, EndsAtUnix: 2,
	}); !errors.Is(err, ErrAlertSilenceStoreClosed) {
		t.Fatalf("关闭后 AddSilence 应返回 ErrAlertSilenceStoreClosed, got %v", err)
	}
	if err := st.DeleteSilence("x"); !errors.Is(err, ErrAlertSilenceStoreClosed) {
		t.Fatalf("关闭后 DeleteSilence 应返回 ErrAlertSilenceStoreClosed, got %v", err)
	}
	// 关闭后落盘幂等。
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAlertSilencePersistHookRollback(t *testing.T) {
	st, err := newAlertSilenceStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	st.persistFn = func([]AlertSilenceWindow) error { return errors.New("disk full") }
	if _, err := st.AddSilence(AlertSilenceWindow{
		Name: "w", Reason: "r", NodeIDs: []string{"n1"}, StartsAtUnix: 1, EndsAtUnix: 2,
	}); err == nil {
		t.Fatal("期望落盘失败")
	}
	if got := len(st.ListSilences()); got != 0 {
		t.Fatalf("落盘失败未回滚: %d 条", got)
	}
	// 删除路径同样回滚。
	st.persistFn = nil
	w, err := st.AddSilence(AlertSilenceWindow{
		Name: "w", Reason: "r", NodeIDs: []string{"n1"}, StartsAtUnix: 1, EndsAtUnix: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	st.persistFn = func([]AlertSilenceWindow) error { return errors.New("io error") }
	if err := st.DeleteSilence(w.ID); err == nil {
		t.Fatal("期望删除落盘失败")
	}
	if got := len(st.ListSilences()); got != 1 {
		t.Fatalf("删除落盘失败未回滚: %d 条", got)
	}
}

// TestAlertSilenceEventMetadataRoundTrip 验证 AlertEvent 静默元数据 JSON 往返
// （omitempty：false/空串不出现在序列化结果中）。
func TestAlertSilenceEventMetadataRoundTrip(t *testing.T) {
	st, err := newAlertStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	rule := st.ListRules()[0]
	ev, _, err := st.TriggerEvent(rule, "n1", "host", "t", "d", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkEventSilenced(ev.ID, true, "sil_x", "窗口X"); err != nil {
		t.Fatal(err)
	}
	events, _ := st.ListEvents("")
	if len(events) != 1 || !events[0].Silenced || events[0].SilenceID != "sil_x" || events[0].SilenceName != "窗口X" {
		t.Fatalf("静默标记未生效: %+v", events)
	}
	// JSON 往返：omitempty 语义。
	raw, err := json.Marshal(events[0])
	if err != nil {
		t.Fatal(err)
	}
	var back AlertEvent
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !back.Silenced || back.SilenceID != "sil_x" {
		t.Fatalf("JSON 往返丢失静默元数据: %+v", back)
	}
	// 未静默事件：序列化不含 silenced/silence_id/silence_name 键。
	ev2, _, err := st.TriggerEvent(rule, "n2", "host2", "t2", "d2", 1001)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := json.Marshal(ev2)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw2, &m)
	for _, k := range []string{"silenced", "silence_id", "silence_name"} {
		if _, ok := m[k]; ok {
			t.Errorf("未静默事件序列化不应含 %q", k)
		}
	}
	// MarkEventSilenced 不存在的事件报错。
	if err := st.MarkEventSilenced("ae_missing", true, "s", "n"); err == nil {
		t.Fatal("MarkEventSilenced 不存在事件应报错")
	}
}

// ---------- WP-03：每周重复维护窗口 ----------

func TestAlertSilenceRecurValidate(t *testing.T) {
	hour := 2
	minute := 30
	base := AlertSilenceWindow{
		Name: "w", Reason: "r", NodeIDs: []string{"n1"},
		StartsAtUnix: 1000, EndsAtUnix: 2000,
		Recur: "weekly", RecurWeekday: "mon", RecurHour: &hour, RecurTimezone: "Asia/Shanghai",
	}
	if err := validateAlertSilence(base); err != nil {
		t.Fatalf("合法 weekly 窗口校验失败: %v", err)
	}
	if err := validateAlertSilence(withRecurMinute(base, &minute)); err != nil {
		t.Fatalf("合法 minute 校验失败: %v", err)
	}

	cases := []struct {
		name string
		mut  func(w *AlertSilenceWindow)
	}{
		{"非法重复类型", func(w *AlertSilenceWindow) { w.Recur = "daily" }},
		{"缺星期", func(w *AlertSilenceWindow) { w.RecurWeekday = "" }},
		{"非法星期", func(w *AlertSilenceWindow) { w.RecurWeekday = "monday" }},
		{"缺小时", func(w *AlertSilenceWindow) { w.RecurHour = nil }},
		{"小时越界", func(w *AlertSilenceWindow) { h := 24; w.RecurHour = &h }},
		{"分钟越界", func(w *AlertSilenceWindow) { m := 60; w.RecurMinute = &m }},
		{"非法时区", func(w *AlertSilenceWindow) { w.RecurTimezone = "Mars/Olympus" }},
		{"空时区", func(w *AlertSilenceWindow) { w.RecurTimezone = "" }},
	}
	for _, c := range cases {
		w2 := base
		c.mut(&w2)
		if err := validateAlertSilence(w2); err == nil {
			t.Fatalf("%s 应校验失败", c.name)
		}
	}

	// 一次性窗口（Recur 空）不受周期字段约束。
	once := base
	once.Recur = ""
	once.RecurWeekday, once.RecurHour, once.RecurTimezone = "", nil, ""
	if err := validateAlertSilence(once); err != nil {
		t.Fatalf("一次性窗口校验失败: %v", err)
	}
}

func withRecurMinute(w AlertSilenceWindow, minute *int) AlertSilenceWindow {
	w.RecurMinute = minute
	return w
}

func TestAlertSilenceRecurActiveAt(t *testing.T) {
	hour := 0
	w := AlertSilenceWindow{
		Name: "每周", Reason: "r", NodeIDs: []string{"n1"},
		StartsAtUnix: 1000, EndsAtUnix: 1000 + 3600,
		Recur: "weekly", RecurWeekday: "tue", RecurHour: &hour, RecurTimezone: "UTC",
	}
	const week = 7 * 24 * 3600

	if alertSilenceRecurActiveAt(w, 999) {
		t.Fatal("首次 occurrence 之前不应生效")
	}
	if !alertSilenceRecurActiveAt(w, 1000) || !alertSilenceRecurActiveAt(w, 1000+3599) {
		t.Fatal("首个 occurrence 边界应生效（含开始，不含结束）")
	}
	if alertSilenceRecurActiveAt(w, 1000+3600) {
		t.Fatal("occurrence 结束边界不应生效")
	}
	if alertSilenceRecurActiveAt(w, 1000+3600+1) {
		t.Fatal("occurrence 间隙不应生效")
	}
	// 首个 occurrence 结束（1/1 01:16:40 UTC 周四）与下一格点（1/6 00:00 UTC
	// 周二）之间不生效：格点周二 00:00 的 occurrence 尚未开始。
	if alertSilenceRecurActiveAt(w, 1000+week+100) {
		t.Fatal("首个 occurrence 结束后、下一格点前不应生效（不推进 StartsAtUnix）")
	}
	// 下一格点周二 00:00 UTC = 1/6 00:00 = 433000：occurrence [00:00, 01:00) 生效。
	const nextTue = 433000
	if !alertSilenceRecurActiveAt(w, nextTue) {
		t.Fatal("下一格点 occurrence 应生效")
	}
	if !alertSilenceRecurActiveAt(w, nextTue+2400) {
		t.Fatal("下一格点 occurrence 中段应生效")
	}
	if alertSilenceRecurActiveAt(w, nextTue+3600+1) {
		t.Fatal("下一格点 occurrence 结束后不应生效")
	}

	// 生命周期状态：间隙展示为未开始（scheduled），生效中为 active。
	if got := alertSilenceState(w, 1000+3600+1); got != AlertSilenceStateScheduled {
		t.Fatalf("间隙状态 = %q, 期望 scheduled", got)
	}
	if got := alertSilenceState(w, 1000+100); got != AlertSilenceStateActive {
		t.Fatalf("occurrence 内状态 = %q, 期望 active", got)
	}
}

func TestAlertSilenceStoreActiveForRecur(t *testing.T) {
	sil, err := newAlertSilenceStore("")
	if err != nil {
		t.Fatal(err)
	}
	hour := 0
	w, err := sil.AddSilence(AlertSilenceWindow{
		Name: "每周维护", Reason: "测试", NodeIDs: []string{"n1"},
		StartsAtUnix: 1000, EndsAtUnix: 1000 + 3600,
		Recur: "weekly", RecurWeekday: "tue", RecurHour: &hour, RecurTimezone: "UTC",
	})
	if err != nil {
		t.Fatal(err)
	}
	if w.Recur != "weekly" || w.RecurWeekday != "tue" {
		t.Fatalf("周期字段未持久归一: %+v", w)
	}

	// occurrence 内命中。
	active := sil.ActiveFor("n1", "", "", 1000+1800)
	if len(active) != 1 || active[0].ID != w.ID {
		t.Fatalf("occurrence 内 ActiveFor 异常: %+v", active)
	}
	// 间隙不命中。
	if got := sil.ActiveFor("n1", "", "", 1000+3600+60); len(got) != 0 {
		t.Fatalf("间隙 ActiveFor 应为空: %+v", got)
	}
	// 非命中节点不返回。
	if got := sil.ActiveFor("n2", "", "", 1000+1800); len(got) != 0 {
		t.Fatalf("非命中节点 ActiveFor 应为空: %+v", got)
	}
}
