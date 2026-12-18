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
// RecurWeekday RecurHour:RecurMinute 时刻重复展开；匹配/生命周期判定均按
// 「任一 occurrence 覆盖 now」计算（alertSilenceRecurActiveAt）。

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
// occurrence 内：occurrence k 的区间为 [StartsAtUnix + k*一周, 该起点 + 窗口时长)。
// now 早于首次 occurrence 或处于 occurrence 间隙时返回 false。
// 只检查 k-1 与 k 两个候选（窗口时长恒小于一周，前一周的 occurrence 可能仍覆盖 now）。
func alertSilenceRecurActiveAt(w AlertSilenceWindow, now int64) bool {
	if w.Recur != "weekly" || w.StartsAtUnix <= 0 || w.EndsAtUnix <= w.StartsAtUnix {
		return false
	}
	if now < w.StartsAtUnix {
		return false
	}
	dur := w.EndsAtUnix - w.StartsAtUnix
	k := (now - w.StartsAtUnix) / alertSilenceWeekSec
	for _, cand := range [2]int64{k - 1, k} {
		if cand < 0 {
			continue
		}
		s := w.StartsAtUnix + cand*alertSilenceWeekSec
		if now >= s && now < s+dur {
			return true
		}
	}
	return false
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
