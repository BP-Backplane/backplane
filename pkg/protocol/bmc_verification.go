package protocol

// BMC 电源操作 operation tracking：POST /api/v1/bmc/power 成功派发后返回的
// operation_id / dispatch_status / verification_status 契约。
// 与 Master 侧（internal/master/bmc_verification.go、internal/master/server_bmc.go）对齐。

// BmcPowerOperationTracking 是 POST /api/v1/bmc/power 成功响应中追加的操作追踪字段。
type BmcPowerOperationTracking struct {
	OperationID        string `json:"operation_id"`
	DispatchStatus     string `json:"dispatch_status"`
	VerificationStatus string `json:"verification_status"`
}

// 操作生命周期状态（requested -> dispatched -> verifying -> verified|waiting_agent|timed_out|indeterminate）。
const (
	BmcOperationStatusRequested     = "requested"
	BmcOperationStatusDispatched    = "dispatched"
	BmcOperationStatusVerifying     = "verifying"
	BmcOperationStatusVerified      = "verified"
	BmcOperationStatusWaitingAgent  = "waiting_agent"
	BmcOperationStatusTimedOut      = "timed_out"
	BmcOperationStatusIndeterminate = "indeterminate"
)

// 派发状态：pending（已受理尚未派发）/ dispatched（已成功经代理派发）/ failed（代理执行失败）。
const (
	BmcDispatchStatusPending    = "pending"
	BmcDispatchStatusDispatched = "dispatched"
	BmcDispatchStatusFailed     = "failed"
)

// BmcOperationInspect 是 GET /api/v1/bmc/operations/{id} 的返回契约。
type BmcOperationInspect struct {
	OperationID        string `json:"operation_id"`
	TargetIP           string `json:"target_ip"`
	Operation          string `json:"operation"`
	ResetType          string `json:"reset_type,omitempty"`
	DispatchStatus     string `json:"dispatch_status"`
	DispatchError      string `json:"dispatch_error,omitempty"`
	VerificationStatus string `json:"verification_status"`
	VerifiedAtUnix     int64  `json:"verified_at_unix,omitempty"`
	ElapsedMs          int64  `json:"elapsed_ms"`
	ViaNode            string `json:"via_node,omitempty"`
	// LastPowerState / LastObservedAtUnix 为最后一次新鲜 Redfish PowerState 观测。
	LastPowerState     string `json:"last_power_state,omitempty"`
	LastObservedAtUnix int64  `json:"last_observed_at_unix,omitempty"`
	// agent_recovery：BMC 所属受控主机的恢复验证状态。
	// waiting（等待启动证据）/ recovered（已确认恢复）/ unavailable（主机不可用）。
	AgentRecovery string `json:"agent_recovery,omitempty"`
}

// BmcPowerStateRequest 是 Agent 指令 bmc_power_state 的入参。
// SystemID 用于多 System Redfish（刀箱）场景钉住 bmc_power 派发时选中的 System 资源；
// 为空时 Agent 回退到第一个带 PowerState 的成员。
type BmcPowerStateRequest struct {
	TargetIP string `json:"target_ip"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	SystemID string `json:"system_id,omitempty"`
}

// BmcPowerStateResult 是 Agent 指令 bmc_power_state 的新鲜 PowerState 探测结果。
type BmcPowerStateResult struct {
	TargetIP       string `json:"target_ip"`
	PowerState     string `json:"power_state"` // "On", "Off", "Unknown"
	Health         string `json:"health,omitempty"`
	SystemID       string `json:"system_id,omitempty"`
	ObservedAtUnix int64  `json:"observed_at_unix"`
	Verified       bool   `json:"verified"`
}
