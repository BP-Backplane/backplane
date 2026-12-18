package master

// alert_silence.go — 维护窗口（维护静默）公共类型、校验与匹配助手。
//
// 静默助手语义：窗口静默助手与事件助手按维度 AND 匹配，未配置的维度视为通配：
//   - 事件节点位于 NodeIDs（NodeIDs 非空时）；
//   - 事件节点的分组位于 Groups（Groups 非空时）；
//   - 事件的规则类型位于 RuleTypes（RuleTypes 非空时）。
// 三个维度至少配置一个，否则窗口静默无效（公共规则无效，见 validateAlertSilence）。

import (
	"fmt"
	"strings"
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
}

// 维护窗口列表展示用的生命周期状态常量。
const (
	AlertSilenceStateScheduled = "scheduled" // 未开始：now < starts_at_unix
	AlertSilenceStateActive    = "active"    // 生效中：starts_at_unix <= now < ends_at_unix
	AlertSilenceStateExpired   = "expired"   // 已结束：now >= ends_at_unix
)

// normalizeAlertSilence 归一化静默助手：字符串 trim、切片去空去重（保持顺序）。
func normalizeAlertSilence(w AlertSilenceWindow) AlertSilenceWindow {
	w.Name = strings.TrimSpace(w.Name)
	w.Reason = strings.TrimSpace(w.Reason)
	w.NodeIDs = dedupeNonEmptyStrings(w.NodeIDs)
	w.Groups = dedupeNonEmptyStrings(w.Groups)
	w.RuleTypes = dedupeNonEmptyStrings(w.RuleTypes)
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
//   - starts_at_unix > 0 且 starts_at_unix < ends_at_unix。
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
	return nil
}

// alertSilenceState 返回静默窗口在 now 时刻的生命周期状态。
func alertSilenceState(w AlertSilenceWindow, now int64) string {
	switch {
	case now < w.StartsAtUnix:
		return AlertSilenceStateScheduled
	case now < w.EndsAtUnix:
		return AlertSilenceStateActive
	default:
		return AlertSilenceStateExpired
	}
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
