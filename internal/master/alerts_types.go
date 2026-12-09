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
