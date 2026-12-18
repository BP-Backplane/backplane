package master

// alert_silence.go — 维护窗口（维护静默）公共类型、校验与匹配助手。
//
// 静默助手语义：窗口静默助手与事件助手按维度 AND 匹配，未配置的维度视为通配：
//   - 事件节点位于 NodeIDs（NodeIDs 非空时）；
//   - 事件节点的分组位于 Groups（Groups 非空时）；
//   - 事件的规则类型位于 RuleTypes（RuleTypes 非空时）。
// 三个维度至少配置一个，否则窗口静默无效（公共规则无效，见 validateAlertSilence）。
//
// 周期维护（recur="weekly"）：StartsAtUnix/EndsAtUnix 表示首个occurrence，
// 时长 = EndsAtUnix - StartsAtUnix，此后按 RecurTimezone 时区的每周
// RecurWeekday RecurHour:RecurMinute 时刻重复展开（时区日历算术，DST 安全：
// occurrence 起点始终是配置时区的本地 HH:MM，而非固定 7*24h Unix 秒偏移）；
// 匹配/生命周期判定均按「任一 occurrence 覆盖 now」计算（alertSilenceRecurActiveAt）。

import (
	"fmt"
	"strings"
	"time"
)

// AlertSilenceWindow 是一条维护窗口/静默记录。
type AlertSilenceWindow struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Reason        string   `json:"reason"`
	NodeIDs       []string `json:"node_ids,omitempty"`
	Groups        []string `json:"groups,omitempty"`
	RuleTypes     []string `json:"rule_types,omitempty"`
	StartsAtUnix  int64    `json:"starts_at_unix"`
	EndsAtUnix    int64    `json:"ends_at_unix"`
	CreatedBy     string   `json:"created_by,omitempty"`
	CreatedAtUnix int64    `json:"created_at_unix,omitempty"`
	// 周期排程（可选）：Recur 为空 = 一次性窗口；"weekly" = 每周重复。
	// weekly 时 StartsAtUnix 为首次 occurrence 开始时刻，窗口时长按
	// EndsAtUnix-StartsAtUnix 计算，在 RecurTimezone 时区的每周
	// RecurWeekday 的 RecurHour:RecurMinute 重复。
	Recur         string `json:"recur,omitempty"`          // "" | "weekly"
	RecurWeekday  string `json:"recur_weekday,omitempty"`  // mon/tue/wed/thu/fri/sat/sun
	RecurHour     *int   `json:"recur_hour,omitempty"`     // 0-23（RecurTimezone 时区本地小时）
	RecurMinute   *int   `json:"recur_minute,omitempty"`   // 0-59
	RecurTimezone string `json:"recur_timezone,omitempty"` // IANA 时区（如 Asia/Shanghai）
}

// 维护窗口列表展示用的生命周期状态常量。
const (
	AlertSilenceStateScheduled = "scheduled" // 未开始：now < starts_at_unix（周期窗口两次 occurrence 之间同样展示为未开始）
	AlertSilenceStateActive    = "active"    // 生效中：starts_at_unix <= now < ends_at_unix（周期窗口为任一 occurrence 覆盖 now）
	AlertSilenceStateExpired   = "expired"   // 已结束：now >= ends_at_unix（仅一次性窗口）
)

// alertSilenceWeekSec 每周重复周期（秒）。
const alertSilenceWeekSec = 7 * 24 * 3600

// alertSilenceMaxLookbackDays weekly occurrence 判定回溯上限（天）。
// 窗口时长恒小于一周，候选起点只可能落在 [now-1周-dur, now] 内；
// 回溯上限远大于任何合法 dur（StartsAtUnix>0 约束下 dur < 2^63 秒的
// 病态窗口也按上限截断），防止候选循环退化为线性扫描。
const alertSilenceMaxLookbackDays = 14

// alertSilenceWeekdays 合法 recur_weekday 集合。
var alertSilenceWeekdays = map[string]bool{
	"mon": true, "tue": true, "wed": true, "thu": true,
	"fri": true, "sat": true, "sun": true,
}

// normalizeAlertSilence 归一化静默助手：字符串 trim、切片去空去重（保持顺序）、
// 周期字段 trim + 小写归一。
func normalizeAlertSilence(w AlertSilenceWindow) AlertSilenceWindow {
	w.Name = strings.TrimSpace(w.Name)
	w.Reason = strings.TrimSpace(w.Reason)
	w.NodeIDs = dedupeNonEmptyStrings(w.NodeIDs)
	w.Groups = dedupeNonEmptyStrings(w.Groups)
	w.RuleTypes = dedupeNonEmptyStrings(w.RuleTypes)
	w.Recur = strings.ToLower(strings.TrimSpace(w.Recur))
	w.RecurWeekday = strings.ToLower(strings.TrimSpace(w.RecurWeekday))
	w.RecurTimezone = strings.TrimSpace(w.RecurTimezone)
	return w
}

// dedupeNonEmptyStrings 切片清洗：trim 每项、丢弃空串、按出现顺序去重。
func dedupeNonEmptyStrings(items []string) []string {
	if items == nil {
		return nil
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, raw := range items {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// validateAlertSilence 校验静默助手的必填项与时间边界：
//   - Name / Reason trim 后非空；
//   - NodeIDs / Groups / RuleTypes 至少配置一个（清洗后）；
//   - starts_at_unix > 0 且 starts_at_unix < ends_at_unix；
//   - recur 仅允许 ""（一次性）或 "weekly"（每周重复）；weekly 时
//     recur_weekday 必须为 mon..sun、recur_hour 0-23、recur_minute 0-59、
//     recur_timezone 必须为合法 IANA 时区。
//
// 调用方应在 normalizeAlertSilence 之后调用本函数（Name/Reason 内部也做 trim 防御）。
func validateAlertSilence(w AlertSilenceWindow) error {
	if strings.TrimSpace(w.Name) == "" {
		return fmt.Errorf("静默窗口名称不能为空")
	}
	if strings.TrimSpace(w.Reason) == "" {
		return fmt.Errorf("静默窗口原因不能为空")
	}
	if len(w.NodeIDs) == 0 && len(w.Groups) == 0 && len(w.RuleTypes) == 0 {
		return fmt.Errorf("静默窗口必须至少指定一个范围（节点 / 分组 / 规则类型）")
	}
	if w.StartsAtUnix <= 0 {
		return fmt.Errorf("静默窗口开始时间必须为有效的 unix 时间戳")
	}
	if w.EndsAtUnix <= w.StartsAtUnix {
		return fmt.Errorf("静默窗口结束时间必须晚于开始时间")
	}
	switch w.Recur {
	case "":
	case "weekly":
		if !alertSilenceWeekdays[w.RecurWeekday] {
			return fmt.Errorf("每周重复的静默窗口必须指定有效星期（mon..sun）")
		}
		if w.RecurHour == nil || *w.RecurHour < 0 || *w.RecurHour > 23 {
			return fmt.Errorf("每周重复的静默窗口必须指定 0-23 的小时")
		}
		if w.RecurMinute != nil && (*w.RecurMinute < 0 || *w.RecurMinute > 59) {
			return fmt.Errorf("每周重复的静默窗口分钟必须为 0-59")
		}
		if strings.TrimSpace(w.RecurTimezone) == "" {
			return fmt.Errorf("每周重复的静默窗口必须指定 IANA 时区（如 Asia/Shanghai）")
		}
		if _, err := time.LoadLocation(w.RecurTimezone); err != nil {
			return fmt.Errorf("每周重复的静默窗口时区 %q 无效: %w", w.RecurTimezone, err)
		}
	default:
		return fmt.Errorf("不支持的重复类型 %q（合法值: 留空 / weekly）", w.Recur)
	}
	return nil
}

// alertSilenceState 返回静默窗口在 now 时刻的生命周期状态。
// 周期窗口只有 active（任一 occurrence 覆盖 now）与 scheduled（未开始或处于
// 两次 occurrence 之间）两种状态，不存在 expired。
func alertSilenceState(w AlertSilenceWindow, now int64) string {
	if w.Recur == "weekly" {
		if alertSilenceRecurActiveAt(w, now) {
			return AlertSilenceStateActive
		}
		return AlertSilenceStateScheduled
	}
	switch {
	case now < w.StartsAtUnix:
		return AlertSilenceStateScheduled
	case now < w.EndsAtUnix:
		return AlertSilenceStateActive
	default:
		return AlertSilenceStateExpired
	}
}

// alertSilenceActiveAt 判断窗口在 now 时刻是否生效（一次性窗口按区间判定，
// 周期窗口按 occurrence 展开判定），供 ActiveFor 与生命周期状态共用。
func alertSilenceActiveAt(w AlertSilenceWindow, now int64) bool {
	if w.Recur == "weekly" {
		return alertSilenceRecurActiveAt(w, now)
	}
	return alertSilenceState(w, now) == AlertSilenceStateActive
}

// alertSilenceRecurActiveAt 判断每周重复窗口在 now 时刻是否落在某个
// occurrence 内。occurrence 起点按 RecurTimezone 时区的日历算术展开（DST
// 安全，P1-09）：首个 occurrence 起点 = StartsAtUnix（首次 occurrence 语义，
// StartsAtUnix 之前的 occurrence 不存在）；之后为每周重复格点 = StartsAtUnix
// 本地日历对齐到 RecurWeekday 的 RecurHour:RecurMinute 后按周展开
// （time.Date + AddDate(0,0,7k) 日历算术，切换周的实际挂钟跨度不同是「每周
// 本地 HH:MM 重复」的自然语义）。窗口时长 = EndsAtUnix - StartsAtUnix，区间
// 为 [起点, 起点+时长)。只检查覆盖 now 的至多两个候选起点（当前 occurrence
// 与上一个），避免线性扫描。
func alertSilenceRecurActiveAt(w AlertSilenceWindow, now int64) bool {
	if w.Recur != "weekly" || w.StartsAtUnix <= 0 || w.EndsAtUnix <= w.StartsAtUnix {
		return false
	}
	if now < w.StartsAtUnix {
		return false
	}
	loc, err := time.LoadLocation(w.RecurTimezone)
	if err != nil {
		return false // 时区在创建时已校验；运行期失效按不生效处理（宁可静默不可误投递）
	}
	dur := w.EndsAtUnix - w.StartsAtUnix
	weekday, ok := alertSilenceWeekdayFromName(w.RecurWeekday)
	if !ok {
		return false
	}
	// 首个 occurrence 格点：以 StartsAtUnix 本地日历为锚，对齐到 ≤ StartsAtUnix
	// 的最近 RecurWeekday 本地 HH:MM；早于 StartsAtUnix 的格点不算首个
	// occurrence（生效起点取 StartsAtUnix，首次 occurrence 语义）。
	first := alertSilenceRecurAnchor(time.Unix(w.StartsAtUnix, 0).In(loc), weekday, w)
	effectiveFirst := first.Unix()
	if effectiveFirst < w.StartsAtUnix {
		effectiveFirst = w.StartsAtUnix
	}
	// now 之前的最近每周格点（含 now 恰为格点）。
	base := alertSilenceRecurAnchor(time.Unix(now, 0).In(loc), weekday, w)
	// 候选起点序列：格点序列（base、base-7d、…）与首次 occurrence 起点
	// StartsAtUnix（当 StartsAtUnix 不对齐格点时）。检查覆盖 now 的至多两个
	// 候选：当前 occurrence 与上一个。StartsAtUnix 候选按周推进到覆盖 now 的
	// 最近一周（首次 occurrence 语义：起点序列 = StartsAtUnix + k*week 的
	// DST 安全展开，用 AddDate 周算术）。
	candidates := []int64{base.Unix(), base.AddDate(0, 0, -7).Unix()}
	if effectiveFirst != first.Unix() {
		// StartsAtUnix 不对齐格点：首次 occurrence 起点 StartsAtUnix 单独成候选。
		// now 超过首个 occurrence 一周以上时，按周推进 StartsAtUnix 锚（DST 安全）。
		start := time.Unix(w.StartsAtUnix, 0).In(loc)
		for now-start.Unix() >= alertSilenceWeekSec {
			start = start.AddDate(0, 0, 7)
		}
		candidates = append(candidates, start.Unix())
	}
	for _, startTS := range candidates {
		if startTS < effectiveFirst && startTS != w.StartsAtUnix {
			continue
		}
		if now >= startTS && now < startTS+dur {
			return true
		}
	}
	// now 早于本周格点（now 位于周初、格点 HH:MM 尚未到来）：首个 occurrence
	// 按 [StartsAtUnix, StartsAtUnix+dur) 生效（首次 occurrence 语义）。
	if base.Unix() < effectiveFirst && now < w.StartsAtUnix+dur {
		return true
	}
	// 极端病态窗口（dur > 一周）：按周回溯到上限，覆盖 now 的任一 occurrence 即生效。
	maxLookback := int64(alertSilenceMaxLookbackDays * 24 * 3600)
	for startTS := base.Unix() - alertSilenceWeekSec; startTS >= now-maxLookback && startTS >= effectiveFirst; startTS -= alertSilenceWeekSec {
		if now >= startTS && now < startTS+dur {
			return true
		}
	}
	return false
}

// alertSilenceRecurAnchor 返回 local（配置时区本地时间）当日或之前最近的
// weekday 的本地 RecurHour:RecurMinute 格点。
func alertSilenceRecurAnchor(local time.Time, weekday time.Weekday, w AlertSilenceWindow) time.Time {
	shift := int(local.Weekday()) - int(weekday)
	if shift < 0 {
		shift += 7
	}
	return time.Date(local.Year(), local.Month(), local.Day(),
		w.RecurHourValue(), w.RecurMinuteValue(), 0, 0, local.Location()).AddDate(0, 0, -shift)
}

// alertSilenceWeekdayFromName 把 mon..sun 映射为 time.Weekday。
func alertSilenceWeekdayFromName(name string) (time.Weekday, bool) {
	switch name {
	case "mon":
		return time.Monday, true
	case "tue":
		return time.Tuesday, true
	case "wed":
		return time.Wednesday, true
	case "thu":
		return time.Thursday, true
	case "fri":
		return time.Friday, true
	case "sat":
		return time.Saturday, true
	case "sun":
		return time.Sunday, true
	default:
		return 0, false
	}
}

// RecurHourValue / RecurMinuteValue 取周期时刻的本地小时/分钟（nil 归零）。
func (w AlertSilenceWindow) RecurHourValue() int {
	if w.RecurHour == nil {
		return 0
	}
	return *w.RecurHour
}

func (w AlertSilenceWindow) RecurMinuteValue() int {
	if w.RecurMinute == nil {
		return 0
	}
	return *w.RecurMinute
}

// alertSilenceMatchesNode 判断事件节点是否命中窗口的 NodeIDs 维度（未配置视为通配）。
func alertSilenceMatchesNode(w AlertSilenceWindow, nodeID string) bool {
	if len(w.NodeIDs) == 0 {
		return true
	}
	for _, id := range w.NodeIDs {
		if id == nodeID {
			return true
		}
	}
	return false
}

// alertSilenceMatchesGroup 判断事件节点的分组是否命中窗口的 Groups 维度（未配置视为通配）。
func alertSilenceMatchesGroup(w AlertSilenceWindow, group string) bool {
	if len(w.Groups) == 0 {
		return true
	}
	for _, g := range w.Groups {
		if g == group {
			return true
		}
	}
	return false
}

// alertSilenceMatchesRuleType 判断事件规则类型是否命中窗口的 RuleTypes 维度（未配置视为通配）。
func alertSilenceMatchesRuleType(w AlertSilenceWindow, ruleType string) bool {
	if len(w.RuleTypes) == 0 {
		return true
	}
	for _, t := range w.RuleTypes {
		if t == ruleType {
			return true
		}
	}
	return false
}

// alertSilenceMatches 判断静默窗口是否命中一条事件助手（助手/分组/规则类型三个维度 AND，未配置维度通配）。
func alertSilenceMatches(w AlertSilenceWindow, nodeID, group, ruleType string) bool {
	return alertSilenceMatchesNode(w, nodeID) &&
		alertSilenceMatchesGroup(w, group) &&
		alertSilenceMatchesRuleType(w, ruleType)
}
