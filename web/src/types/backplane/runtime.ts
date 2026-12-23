// ---------------------------------------------------------------------------
// 第 3 轮 Wave 1 冻结契约（Controller 冻结）
//
// 与后端 Go 类型 1:1 对齐：
//   - Runtime* 接口 ←→ pkg/protocol/runtime.go（snake_case json tag 逐字段一致）；
//   - WebOverview* 接口 ←→ internal/master/weboverview_types.go（同上一一对齐）。
// CommandResponse.Data 外层键名约定：runtime_list->{"runtime_list": RuntimeListResult}、
// runtime_logs->{"runtime_logs": RuntimeLogsResult}、runtime_control->{"runtime_control": RuntimeControlResult}。
// 安全红线：WebOverviewService 字段脱敏自 WebSvcMetric，无凭据字段；node error 已后端脱敏。
// ---------------------------------------------------------------------------

// 运行时引擎（Go: RuntimeEngine* 常量，5 枚举白名单）
export type RuntimeEngine = "docker" | "podman" | "virsh" | "qm" | "pct";

// 运行时控制动作（Go: RuntimeOp* 常量，仅 3 枚举；rm/destroy/exec 等一律拒绝）
export type RuntimeOp = "start" | "stop" | "restart";

// 一个运行时引擎的可用性与版本信息（Go: RuntimeEngineInfo）
export interface RuntimeEngineInfo {
  engine: RuntimeEngine;
  available: boolean;
  version: string;
}

// 运行中的容器/VM 实例（Go: RuntimeInstance）
export interface RuntimeInstance {
  id: string;
  name: string;
  engine: RuntimeEngine;
  status: string;
  image?: string;
  cpu_pct: number;
  mem_used_mb: number;
  mem_limit_mb: number;
}

// runtime_list 结果负载（Go: RuntimeListResult；外层键 "runtime_list"）
export interface RuntimeListResult {
  engines: RuntimeEngineInfo[];
  instances: RuntimeInstance[];
  collected_at_unix: number;
}

// runtime_logs 结果负载（Go: RuntimeLogsResult；外层键 "runtime_logs"）
export interface RuntimeLogsResult {
  engine: RuntimeEngine;
  container: string;
  tail: number;
  logs: string;
  truncated: boolean;
}

// runtime_control 结果负载（Go: RuntimeControlResult；外层键 "runtime_control"）
export interface RuntimeControlResult {
  engine: RuntimeEngine;
  op: RuntimeOp;
  instance: string;
  ok: boolean;
  message?: string;
}

// Web 总览全局汇总（Go: WebOverviewSummary）
export interface WebOverviewSummary {
  total_nodes: number;
  online_nodes: number;
  configured_targets: number;
  total_services: number;
  healthy_services: number;
  unhealthy_services: number;
  total_qps: number;
  total_active_conns: number;
}

// Web 总览节点行（Go: WebOverviewNode；error 已后端脱敏）
export interface WebOverviewNode {
  node_id: string;
  hostname?: string;
  status: string;
  error?: string;
  collected_at_unix: number;
  service_count: number;
  healthy_count: number;
}

// Web 总览服务行（Go: WebOverviewService；kind 不收紧枚举，前端保留"其他"兜底）
export interface WebOverviewService {
  node_id: string;
  hostname?: string;
  node_status: string;
  id: string;
  kind: string;
  name: string;
  status: string;
  status_source: string;
  collected_at_unix: number;
  requests_per_sec: number;
  active_conns: number;
  rss_bytes: number;
  threads: number;
  open_fds: number;
}

// Web 总览响应（Go: WebOverviewResponse）
export interface WebOverviewResponse {
  collected_at_unix: number;
  summary: WebOverviewSummary;
  nodes: WebOverviewNode[];
  services: WebOverviewService[];
}


export interface ProbeIntervalsConfig {
  heartbeat_interval_sec: number;
  heartbeat_timeout_sec: number;
  topology_interval_sec: number;
  ai_poll_interval_sec: number;
  alert_eval_interval_sec: number;
  web_overview_cache_ttl_sec: number;
  perf_cache_ttl_sec: number;
}

export interface UpdateSettingsView {
  channel: "latest" | "stable";
  repo_base_url: string;
  repo_owner: string;
  repo_name: string;
  has_release_token: boolean;
}

export interface DatabaseSettingsView {
  driver: "local" | "postgres" | "mysql";
  host: string;
  port: number;
  database: string;
  username: string;
  has_password: boolean;
  ssl_mode: string;
  table_prefix: string;
  max_open_conns: number;
  max_idle_conns: number;
  conn_max_lifetime_sec: number;
}

export interface RetentionConfig {
  metrics_hours: number;
  sensor_hours: number;
  kernel_lines: number;
  audit_max_rows: number;
  alert_max_rows: number;
}

export interface AISettingsConfig {
  /** 启用 Master AI 反向代理（/api/v1/ai/proxy/{service_id}）用于 per-IP 请求归因；关闭后代理返回 403。 */
  proxy_enabled: boolean;
}

export interface SystemSettingsView {
  intervals: ProbeIntervalsConfig;
  updates: UpdateSettingsView;
  database: DatabaseSettingsView;
  retention: RetentionConfig;
  ai: AISettingsConfig;
  active_db_driver: "local" | "postgres" | "mysql";
  restart_required: boolean;
}

export interface BroadcastNodeOutcome {
  node_id: string;
  hostname?: string;
  ok: boolean;
  message?: string;
  error?: string;
}

export interface ReleaseAssetView {
  name: string;
  size: number;
  download_url: string;
  sha256?: string;
}

export interface AgentVersionSummary {
  node_id: string;
  hostname: string;
  os: string;
  arch: string;
  status: string;
  current_version: string;
  needs_update: boolean;
  hosted_ready: boolean;
}

export interface UpdateCheckResult {
  channel: "latest" | "stable";
  current_version: string;
  current_commit?: string;
  current_build_time?: string;
  master_os: string;
  master_arch: string;
  latest_version: string;
  release_name: string;
  release_notes?: string;
  published_at?: string;
  prerelease: boolean;
  has_update: boolean;
  html_url?: string;
  assets: ReleaseAssetView[];
  agents: AgentVersionSummary[];
}

export interface HostedAgentBinaryInfo {
  filename: string;
  os: string;
  arch: string;
  size: number;
  sha256: string;
}

export interface SystemInfo {
  version: string;
  commit?: string;
  build_time?: string;
  os: string;
  arch: string;
  go_version: string;
  uptime_sec: number;
  executable: string;
  data_dir: string;
  agent_bin_dir: string;
  active_db_driver: "local" | "postgres" | "mysql";
  restart_supported: boolean;
  total_nodes: number;
  online_nodes: number;
  hosted_agents?: HostedAgentBinaryInfo[];
}

export interface SQLConnectionTestResult {
  ok: boolean;
  driver: string;
  latency_ms: number;
  server_version?: string;
  schema_initialized: boolean;
  existing_nodes: number;
  message?: string;
}

export interface SQLMigrationSummary {
  driver: string;
  nodes: number;
  tokens: number;
  ai_endpoints: number;
  metrics_samples: number;
  sensor_samples: number;
  kernel_logs: number;
  alert_rules: number;
  alert_events: number;
  alert_webhooks: number;
  audit_events: number;
  webservices_targets: number;
}
