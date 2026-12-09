// Web 服务总览（Web Overview）聚合契约类型：第3轮 Wave 1 冻结，本文件类型只引用不修改（红线）。
//
// 安全红线：
//   - services 聚合源只有 protocol.WebSvcMetric（本身无凭据字段）；
//   - 节点级 error 串必须经 Server.redactErr 脱敏后方可写入 WebOverviewNode.Error；
//   - 严禁携带 WebSvcTargetConfig 的任何凭据字段（password/api_key/username 原文）；
//   - WebSvcMetric.RawDetails 有意不携带（可能含探测原始输出，不进总览）。
//
// TS 对应类型见 web/src/types/backplane.ts 的 WebOverview* 分节（1:1 对齐）。
package master

// WebOverviewSummary 全局汇总统计（WebOverviewResponse.summary）。
type WebOverviewSummary struct {
	TotalNodes        int     `json:"total_nodes"`
	OnlineNodes       int     `json:"online_nodes"`
	ConfiguredTargets int     `json:"configured_targets"` // 已配置的 Web 服务目标数（不含凭据）
	TotalServices     int     `json:"total_services"`
	HealthyServices   int     `json:"healthy_services"`
	UnhealthyServices int     `json:"unhealthy_services"`
	TotalQPS          float64 `json:"total_qps"` // 全部健康服务的 requests_per_sec 之和
	TotalActiveConns  int     `json:"total_active_conns"`
}

// WebOverviewNode 节点级 Web 服务概览（Error 已脱敏，红线见文件头）。
type WebOverviewNode struct {
	NodeID   string `json:"node_id"`
	Hostname string `json:"hostname,omitempty"`
	Status   string `json:"status"` // "online" | "offline" | "degraded"
	// Error 节点采集失败原因（必须经 redactErr 脱敏）；正常时为空串。
	Error           string `json:"error,omitempty"`
	CollectedAtUnix int64  `json:"collected_at_unix"`
	ServiceCount    int    `json:"service_count"`
	HealthyCount    int    `json:"healthy_count"`
}

// WebOverviewService 单个 Web 服务的总览行。
// 字段脱敏自 protocol.WebSvcMetric；raw_details 有意不携带（见文件头红线）。
// Kind 为 string（Controller 裁决 C3：不收紧枚举，前端保留"其他"兜底）。
type WebOverviewService struct {
	NodeID          string  `json:"node_id"`
	Hostname        string  `json:"hostname,omitempty"`
	NodeStatus      string  `json:"node_status"` // 所属节点状态
	ID              string  `json:"id"`
	Kind            string  `json:"kind"` // 不收紧枚举：WebSvcKind* 之外的值合法（前端显示"其他"）
	Name            string  `json:"name"`
	Status          string  `json:"status"` // "healthy" | "degraded" | "down" | "partial"
	StatusSource    string  `json:"status_source"`
	CollectedAtUnix int64   `json:"collected_at_unix"`
	RequestsPerSec  float64 `json:"requests_per_sec"`
	ActiveConns     int     `json:"active_conns"`
	RSSBytes        uint64  `json:"rss_bytes"`
	Threads         int     `json:"threads"`
	OpenFds         int     `json:"open_fds"`
}

// WebOverviewResponse Web 总览 API 响应（HTTP wire 类型）。
type WebOverviewResponse struct {
	CollectedAtUnix int64                `json:"collected_at_unix"`
	Summary         WebOverviewSummary   `json:"summary"`
	Nodes           []WebOverviewNode    `json:"nodes"`
	Services        []WebOverviewService `json:"services"`
}
