/** 远程 BMC 电源操作请求（on/off/cycle）。Controller 冻结的跨轨道公共契约，为下游轨道（任务 9/10/3 等）预留 */
export interface BmcPowerRequest {
  target_ip: string;
  username?: string;
  password?: string;
  operation: "on" | "off" | "cycle" | string;
  confirm?: boolean;
}

/** BMC 批量探测失败归一化分类 */
export type BmcErrorKind = "timeout" | "auth" | "unreachable" | "tls" | "other";

/** 单个 BMC IP 的批量探测结果。Controller 冻结的跨轨道公共契约，为下游轨道（任务 9/10/3 等）预留 */
export interface BmcBatchProbeItem {
  ip: string;
  ok: boolean;
  error?: string;
  error_kind?: BmcErrorKind;
  elapsed_ms: number;
}

/** POST /api/v1/bmc/probe-batch 响应（results 与请求 IP 顺序一致）。Controller 冻结的跨轨道公共契约，为下游轨道预留 */
export interface BmcBatchProbeResponse {
  results: BmcBatchProbeItem[];
}

/** BMC 电源操作（与 pkg/protocol/protocol.go BmcPowerRequest.Operation 冻结契约一致）。 */
export type BmcPowerOperation = "on" | "off" | "cycle";

/** BMC 电源操作验证生命周期状态（与 pkg/protocol/bmc_verification.go 对齐）。 */
export type BmcOperationVerificationStatus =
  | "requested"
  | "dispatched"
  | "verifying"
  | "verified"
  | "waiting_agent"
  | "timed_out"
  | "indeterminate";

/** GET /api/v1/bmc/operations/{id} 响应契约。 */
export interface BmcOperationInspect {
  operation_id: string;
  target_ip: string;
  operation: BmcPowerOperation;
  reset_type?: string;
  dispatch_status: string;
  dispatch_error?: string;
  verification_status: BmcOperationVerificationStatus;
  verified_at_unix?: number;
  elapsed_ms: number;
  via_node?: string;
  last_power_state?: string;
  last_observed_at_unix?: number;
  agent_recovery?: "recovered" | "waiting" | "unavailable";
}
