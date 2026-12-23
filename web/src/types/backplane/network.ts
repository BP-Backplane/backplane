import type { PortBinding } from "./host";

// ============================================================
// 第2轮 Wave 1 契约：网络诊断与审计日志（与 Go 侧逐字段对齐）
// Go 对应：pkg/protocol/netprobe.go（Net* / Firewall*）
//         internal/master/audit_types.go（Audit*）
// 红线：字段名与可选性与 Go json tag 一字不差；新增字段须同步两侧。
// ============================================================

// 网络探测模式（Go: NetProbeMode）
export type NetProbeMode = "dns" | "tcp" | "http" | "https";

// 探测失败分类（Go: NetErrorKind）
export type NetErrorKind = "dns" | "timeout" | "refused" | "tls" | "http" | "invalid" | "other";

// 一次网络探测请求（Go: NetProbeRequest）
export interface NetProbeRequest {
  host: string;
  port?: number;
  mode: NetProbeMode;
  timeout_ms?: number;
  path?: string;
  method?: string;
}

// 一次网络探测的结构化结果（Go: NetProbeResult；已完成阶段字段照常回填）
export interface NetProbeResult {
  host: string;
  mode: NetProbeMode;
  resolved_ips?: string[];
  dns_ms?: number;
  tcp_connected?: boolean;
  tcp_ms?: number;
  http_status?: number;
  tls_expiry_unix?: number;
  tls_subject?: string;
  error?: string;
  error_kind?: NetErrorKind;
}

// 单个防火墙引擎采集结果（Go: FirewallEngine；enabled 为 undefined 表示无法判断，区别于已禁用）
export interface FirewallEngine {
  name: string;
  available: boolean;
  enabled?: boolean;
  state_text?: string;
  rules_text?: string;
  note?: string;
}

// 防火墙与监听端口采集快照（Go: NetFirewallStatus；PortBinding 复用上方既有定义）
export interface NetFirewallStatus {
  os: string;
  engines: FirewallEngine[];
  listen_ports: PortBinding[];
  default_route?: string;
  collected_at_unix: number;
}

// 审计事件分类（Go: AuditCategory，冻结 10 值（含第 3 轮 Wave 1 新增 runtime）；net_firewall_status 只读不记审计）
export type AuditCategory =
  | "service"
  | "sources"
  | "ai_endpoints"
  | "webservices"
  | "alerts"
  | "bmc_power"
  | "node_meta"
  | "tokens"
  | "net_probe"
  | "runtime"
  | "operations";

// 审计事件结果状态（Go: AuditStatus）
export type AuditStatus = "success" | "failed";

// 一条审计记录（Go: AuditEvent；detail 已脱敏，无明文凭据）
export interface AuditEvent {
  id: string;
  timestamp_unix: number;
  category: AuditCategory;
  action: string;
  node_id?: string;
  hostname?: string;
  target?: string;
  status: AuditStatus;
  summary: string;
  detail?: Record<string, string>;
  client_ip?: string;
  actor?: string;
  /** 凭据类型：cookie（会话）/ pat（个人访问令牌）；旧事件可能缺省 */
  auth_method?: string;
  /** PAT 的非秘密 id（cookie 会话为空）；绝不存原始令牌/哈希 */
  credential_id?: string;
}

// 审计查询响应（Go: AuditListResponse）
export interface AuditListResponse {
  events: AuditEvent[];
  total: number;
}
