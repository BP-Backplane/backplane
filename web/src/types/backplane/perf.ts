// ============================================================================
// Controller 冻结的跨轨道公共契约（P2 任务 1）
// 与 pkg/protocol/perf.go、pkg/protocol/webservices.go 1:1 对齐，
// snake_case 字段名与 Go json tag 完全一致；下游轨道只引用不修改。
// ============================================================================

export type WebSvcKind = "nginx" | "apache" | "php-fpm" | "mysql" | "tomcat";
export type DiagCategory = "cpu" | "io" | "memory" | "network" | "web_service" | "ai";
export type DiagSeverity = "critical" | "warning" | "info";
export type DiskSaturationLevel = "none" | "high" | "critical";
export type WebSvcStatus = "healthy" | "degraded" | "down" | "partial";

// anomalies 取值: "high_iowait" | "high_softirq" | "high_steal" | "single_core_saturated" | "high_user_or_sys"
export interface CoreCPUStat {
  core_id: string; // "cpu" 或 "cpu0".."cpuN"
  user_pct: number;
  nice_pct: number;
  system_pct: number;
  idle_pct: number;
  iowait_pct: number;
  irq_pct: number;
  softirq_pct: number;
  steal_pct: number;
  busy_pct: number;
  anomalies?: string[];
}

export interface SoftirqCoreStat {
  core_id: string;
  net_rx_per_sec: number;
  net_tx_per_sec: number;
  block_per_sec: number;
  timer_per_sec: number;
  tasklet_per_sec: number;
  rcu_per_sec: number;
  sched_per_sec: number;
  total_per_sec: number;
}

export interface SoftirqDelta {
  per_core: SoftirqCoreStat[];
  collected_at_unix: number;
}

// 单位: avg10/avg60/avg300 为 %（stall 时间占比），total_us 为微秒
export interface PSIMetric {
  avg10: number;
  avg60: number;
  avg300: number;
  total_us: number;
}

// PSI 不可用时 available=false 且各指标为 null（严禁捏造）
export interface PSIStats {
  cpu_some: PSIMetric | null;
  cpu_full: PSIMetric | null;
  io_some: PSIMetric | null;
  io_full: PSIMetric | null;
  mem_some: PSIMetric | null;
  mem_full: PSIMetric | null;
  available: boolean;
}

export interface ProcStatusCounters {
  ctxt_per_sec: number;
  intr_per_sec: number;
  procs_running: number;
  procs_blocked: number;
}

export interface MemPressureStats {
  mem_total_bytes: number;
  mem_available_bytes: number;
  mem_used_pct: number;
  swap_total_bytes: number;
  swap_free_bytes: number;
  pswpin_per_sec: number;
  pswpout_per_sec: number;
}

export interface NetworkPerfCounters {
  retrans_segs_per_sec: number;
  out_segs_per_sec: number;
  retrans_pct: number;
  tcp_established: number;
  tcp_time_wait: number;
  tcp_close_wait: number;
  rx_drop_per_sec: number;
  tx_drop_per_sec: number;
  rx_err_per_sec: number;
  tx_err_per_sec: number;
}

export interface DiskPerfStat {
  name: string; // 如 "sda"、"nvme0n1"、"vda1"
  kind: string; // "disk" 或 "partition"
  model?: string;
  size_bytes: number;
  read_bps: number;
  write_bps: number;
  read_iops: number;
  write_iops: number;
  in_flight: number;
  util_pct: number;
  await_ms: number;
  saturation_level: DiskSaturationLevel;
}

export interface ProcessPerfItem {
  pid: number;
  ppid: number;
  command: string;
  state: string; // 如 "D"、"R"、"S"
  unit?: string;
  cpu_pct: number;
  rss_bytes: number;
  read_bps: number;
  write_bps: number;
  wchan?: string;
}

export interface PerfSnapshot {
  platform_supported: boolean;
  unavailable_reason?: string;
  collected_at_unix: number;
  aggregate_cpu: CoreCPUStat | null;
  per_core_cpu: CoreCPUStat[];
  softirqs: SoftirqDelta | null;
  psi: PSIStats;
  proc_counters: ProcStatusCounters | null;
  memory_pressure: MemPressureStats | null;
  network_perf: NetworkPerfCounters | null;
  disks: DiskPerfStat[];
  d_state_processes: ProcessPerfItem[];
  top_cpu_processes: ProcessPerfItem[];
  top_io_processes: ProcessPerfItem[];
  warnings?: string[];
}

export interface WebSvcDiscovery {
  id: string;
  kind: WebSvcKind;
  name: string;
  unit_name?: string;
  pids: number[];
  listen_ports: number[];
  endpoints: string[]; // 候选状态端点 URL
  config_path?: string;
  status?: string;
  has_credentials: boolean;
}

export interface WebSvcTargetConfig {
  id: string;
  node_id: string;
  kind: WebSvcKind;
  name: string;
  status_url?: string;
  socket_path?: string;
  host?: string;
  port?: number;
  username?: string;
  password?: string; // 仅写不回显
  enabled: boolean;
  api_key?: string; // MySQL 可选，对齐 ai endpoint 模式
}

// API 返回给前端的脱敏视图：无 password 字段，仅 has_password 标记
export interface WebSvcTargetView {
  id: string;
  node_id: string;
  kind: WebSvcKind;
  name: string;
  status_url?: string;
  socket_path?: string;
  host?: string;
  port?: number;
  username?: string;
  has_password: boolean;
  enabled: boolean;
  api_key?: string;
}

export interface WebSvcMetric {
  id: string;
  kind: WebSvcKind;
  name: string;
  status: WebSvcStatus;
  // status_source 如 "stub_status"、"mod_status"、"mysqladmin"、"process_probe"、"unavailable"
  status_source: string;
  unavailable_reason?: string;
  collected_at_unix: number;
  worker_count: number;
  rss_bytes: number;
  threads: number;
  open_fds: number;
  active_conns: number;
  listen_queue: number;
  max_children_reached: boolean;
  requests_total: number;
  requests_per_sec: number;
  slow_queries: number;
  threads_running: number;
  max_connections: number;
  connection_usage_pct: number;
  buffer_pool_hit_pct: number;
  busy_workers: number;
  idle_workers: number;
  reading: number;
  writing: number;
  waiting: number;
  raw_details?: Record<string, string>;
}

export interface DiagFinding {
  id: string;
  category: DiagCategory;
  severity: DiagSeverity;
  title: string;
  summary: string;
  evidence: string[];
  culprits: string[];
  suggestions: string[];
}

export interface PerfAnalysisReport {
  node_id: string;
  analyzed_at_unix: number;
  platform_supported: boolean;
  snapshot: PerfSnapshot | null;
  web_services: WebSvcMetric[];
  findings: DiagFinding[];
  // 取 findings 最高级（critical > warning > info）；无 finding 时为 "none"
  overall_severity: DiagSeverity | "none";
  warnings?: string[];
}
