// Shared alert-center contract types frozen for the alerting wave; types and constants only, no logic.
package master

import "errors"

// Alert rule type constants.
const (
	AlertTypeNodeOffline      = "node_offline"
	AlertTypeCPUHigh          = "cpu_high"
	AlertTypeMemHigh          = "mem_high"
	AlertTypeTempHigh         = "temp_high"
	AlertTypeRAIDDegraded     = "raid_degraded"
	AlertTypeKernelAlert      = "kernel_alert"
	AlertTypeDiskIOSaturation = "disk_io_saturation"
	AlertTypeSMARTBadSector   = "smart_bad_sector"
	AlertTypeDiskTempHigh     = "disk_temp_high"
	AlertTypeKernelMCE        = "kernel_mce"
	AlertTypeKernelPCIEAER    = "kernel_pcie_aer"
	// S1 AI 告警：网关错误率与推理性能回归。
	AlertTypeAIErrorRateHigh = "ai_error_rate_high"
	AlertTypeAIRegression    = "ai_regression"
)

// Alert severity constants.
const (
	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Alert event status constants.
const (
	AlertStatusFiring   = "firing"
	AlertStatusResolved = "resolved"
	AlertStatusAcked    = "acked"
)

// Webhook target kind constants.
const (
	WebhookKindGeneric  = "generic"
	WebhookKindFeishu   = "feishu"
	WebhookKindDingtalk = "dingtalk"
	WebhookKindSlack    = "slack"
	WebhookKindWeCom    = "wecom"
	WebhookKindEmail    = "email"
)

// ErrNodeOnlineDeleteForbidden rejects node deletion while the node is still online.
var ErrNodeOnlineDeleteForbidden = errors.New("cannot delete an online node")

// NodeMeta stores user-managed display metadata for a node.
type NodeMeta struct {
	Alias string   `json:"alias,omitempty"`
	Group string   `json:"group,omitempty"`
	Tags  []string `json:"tags,omitempty"`
	Notes string   `json:"notes,omitempty"`
}

// AlertRule defines one alerting rule with threshold and timing parameters.
type AlertRule struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Enabled     bool    `json:"enabled"`
	Type        string  `json:"type"`
	Severity    string  `json:"severity"`
	Threshold   float64 `json:"threshold,omitempty"`
	DurationSec int     `json:"duration_sec,omitempty"`
	CooldownSec int     `json:"cooldown_sec,omitempty"`
	// S1 AI 规则可选参数（仅 ai_error_rate_high / ai_regression 使用）：
	// Window 评估窗口（错误率 1m/5m/15m/30m/1h；回归 30m/1h/6h/24h/7d）；
	// MinRequests 网关错误率最低请求数门槛；Metric 回归关注指标（空 = 全部）；
	// ServiceID 节点内精确服务过滤（空 = 全部服务）。
	Window      string `json:"window,omitempty"`
	MinRequests int    `json:"min_requests,omitempty"`
	Metric      string `json:"metric,omitempty"`
	ServiceID   string `json:"service_id,omitempty"`
}

// AlertEvent records one alert lifecycle instance bound to a rule and node.
type AlertEvent struct {
	ID              string `json:"id"`
	RuleID          string `json:"rule_id"`
	RuleType        string `json:"rule_type"`
	NodeID          string `json:"node_id"`
	Hostname        string `json:"hostname"`
	Severity        string `json:"severity"`
	Title           string `json:"title"`
	Detail          string `json:"detail"`
	Status          string `json:"status"`
	TriggeredAtUnix int64  `json:"triggered_at_unix"`
	ResolvedAtUnix  *int64 `json:"resolved_at_unix,omitempty"`
	AckedAtUnix     *int64 `json:"acked_at_unix,omitempty"`
	// Silenced 标记该事件的通知在维护窗口内被静默：事件照常持久化与计数，
	// 仅跳过 Webhook/邮件投递；WS 广播 payload 同样携带该标记，前端据此
	// 抑制打断式 toast。SilenceID/SilenceName 记录命中时生效的静默窗口。
	Silenced    bool   `json:"silenced,omitempty"`
	SilenceID   string `json:"silence_id,omitempty"`
	SilenceName string `json:"silence_name,omitempty"`
	// AIServices 记录触发该事件的受影响 AI 服务名（S1 AI 告警）：多服务恢复
	// 判定与重启 rehydrate 依赖该身份列表；仅 AI 规则填充，omitempty。
	AIServices []string `json:"ai_services,omitempty"`
	// AIMetricTriggers（R21-P1-01）记录 ai_regression 全指标规则（Metric==""）
	// 下每个受影响服务的触发指标（服务 history key → 指标列表）。恢复证据按
	// 触发指标核对：基线滚动后触发指标从基线消失仍要求当前窗口新鲜有效证据。
	// 仅全指标回归规则填充，omitempty。
	AIMetricTriggers map[string][]string `json:"ai_metric_triggers,omitempty"`
	// AIServicesVer 为 AIServices 身份格式版本（R3-P1-01）：0 = Round-2 遗留
	// 显示名，2 = 稳定 history key（aiAIServicesIdentityVer）。rehydrate 对
	// 低版本身份经评估器 aiKeyResolver 迁移后再做恢复证据核对。
	AIServicesVer int `json:"ai_services_ver,omitempty"`
	// DeliveryState 为该事件通知投递的聚合状态（由通知发件箱 alert_notification_outbox
	// 派生并写回，仅内存态、不随事件历史持久化）：pending（待发送）/ suppressed（已静默）/
	// delivered（已投递）/ failed（投递失败）；空串表示该事件暂无投递记录。
	DeliveryState string `json:"delivery_state,omitempty"`
}

// WebhookTarget stores the internal persisted webhook configuration including secrets.
// TS counterpart: WebhookTarget in web/src/types/backplane.ts.
type WebhookTarget struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Kind          string   `json:"kind"`
	URL           string   `json:"url"`
	Email         string   `json:"email,omitempty"`
	Enabled       bool     `json:"enabled"`
	Events        []string `json:"events"`
	Secret        string   `json:"secret,omitempty"`
	SigningSecret string   `json:"signing_secret,omitempty"`
}

// WebhookTargetView is the sanitized webhook view serialized by the HTTP layer without secrets.
type WebhookTargetView struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Kind             string   `json:"kind"`
	URL              string   `json:"url"`
	Email            string   `json:"email,omitempty"`
	Enabled          bool     `json:"enabled"`
	Events           []string `json:"events"`
	HasSecret        bool     `json:"has_secret"`
	HasSigningSecret bool     `json:"has_signing_secret"`
}
