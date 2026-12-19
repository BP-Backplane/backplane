export type NodeKind =
  | "SITE"
  | "RACK"
  | "ROUTER"
  | "SWITCH"
  | "VIRTUAL_HUB"
  | "HOST"
  | "HYPERVISOR"
  | "VM"
  | "LXC"
  | "CPU_SOCKET"
  | "PCIE_SWITCH"
  | "NVSWITCH"
  | "PCIE_SLOT"
  | "GPU"
  | "NIC"
  | "STORAGE_CONTROLLER"
  | "DRIVE"
  | "DIMM_SLOT";

export type EdgeRelation = "CONTAINS" | "MOUNTED_ON" | "CONNECTS_TO" | "PEER_LINK";

export type NodeStatus = "online" | "offline" | "unreachable" | "unknown";

export interface GraphNode {
  id: string;
  kind: NodeKind;
  name: string;
  status: NodeStatus;
  metadata?: Record<string, unknown>;
}

export interface GraphEdge {
  id: string;
  from: string;
  to: string;
  relation: EdgeRelation;
  metadata?: Record<string, unknown>;
}

export interface TopologyGraph {
  nodes: GraphNode[];
  edges: GraphEdge[];
}

export interface DMIInfo {
  sys_vendor?: string;
  product_name?: string;
  board_name?: string;
}

export interface VirtPlatformInfo {
  platform?: string;
  version?: string;
}

export interface BMCInfo {
  ip?: string;
  mac?: string;
  channel?: number;
  source?: string;
}

export interface StoragePartition {
  device: string;
  mount_point: string;
  fs_type?: string;
  total_bytes: number;
  used_bytes: number;
}

export interface HostSummary {
  hostname: string;
  os: string;
  os_pretty?: string;
  kernel: string;
  arch: string;
  cpu_cores: number;
  cpu_model?: string;
  mem_total_bytes: number;
  mem_used_bytes: number;
  storage_total_bytes?: number;
  storage_used_bytes?: number;
  storage_partitions?: StoragePartition[];
  uptime_sec: number;
  dmi?: DMIInfo;
  virtualization?: VirtPlatformInfo;
  bmc?: BMCInfo;
  primary_ips?: string[];
  tunnel_ips?: string[];
}

export interface InterfaceThroughput {
  name: string;
  master?: string;
  ips?: string[];
  rx_bps: number;
  tx_bps: number;
}

export interface HeartbeatPayload {
  node_id: string;
  timestamp_unix: number;
  uptime_sec: number;
  mem_used_bytes: number;
  cpu_usage_pct?: number;
  storage_total_bytes?: number;
  storage_used_bytes?: number;
  storage_partitions?: StoragePartition[];
  net_rx_bps?: number;
  net_tx_bps?: number;
  disk_read_bps?: number;
  disk_write_bps?: number;
  disk_iops?: number;
  net_interfaces?: InterfaceThroughput[];
  latency_ms?: number;
  load1: number;
  load5: number;
  load15: number;
}

export interface ModelInventoryItem {
  model: string;
  vendor?: string;
  count: number;
  nodes: number;
  cores?: number;
}

export interface ClusterSummary {
  nodes_total: number;
  nodes_online: number;
  cpu_cores_total: number;
  cpu_usage_pct: number;
  mem_total_bytes: number;
  mem_used_bytes: number;
  storage_total_bytes: number;
  storage_used_bytes: number;
  net_rx_bps: number;
  net_tx_bps: number;
  cpu_models: ModelInventoryItem[];
  gpu_models: ModelInventoryItem[];
}

export interface StatusBucket {
  m: number;
  up: boolean;
}

export interface NodeMeta {
  alias?: string;
  group?: string;
  tags?: string[];
  notes?: string;
}

export interface NodeRecord {
  id: string;
  status: NodeStatus;
  agent_version: string;
  host: HostSummary;
  last_heartbeat?: HeartbeatPayload;
  status_history?: StatusBucket[];
  last_seen: string;
  created_at: string;
  meta?: NodeMeta;
}

export interface SensorReading {
  name: string;
  kind: string;
  value: number;
  unit: string;
  source?: string;
}

export interface PortBinding {
  proto: string;
  address: string;
  port: number;
  pid?: number;
  process?: string;
}

export interface HCCSLinkMetric {
  port_index: number;
  lane_mode?: number;
  link_lane_mask?: string;
  active_lanes: number;
  speed_gbps: number;
  tx_packets?: number;
  tx_bytes?: number;
  rx_packets?: number;
  rx_bytes?: number;
  retry_count?: number;
  error_count?: number;
}

export interface HCCSCardStatus {
  health_status: string;
  active_links: number;
  total_links: number;
  lane_mode?: number;
  speed_per_link_gbps?: number;
  total_speed_gbps: number;
  total_tx_bytes?: number;
  total_rx_bytes?: number;
  total_retries?: number;
  total_errors?: number;
  first_error_lane?: string;
  links?: HCCSLinkMetric[];
}

export interface GPUInterconnectStatus {
  protocol: string;
  health_status: string;
  active_links: number;
  total_links: number;
  link_detail?: string;
  speed_gbps?: number;
  bandwidth_uni_gbs?: number;
  bandwidth_bidi_gbs?: number;
  live_tx_mbs?: number;
  live_rx_mbs?: number;
  total_tx_bytes?: number;
  total_rx_bytes?: number;
  total_retries?: number;
  total_errors?: number;
}

export interface GPUDynamicMetric {
  vendor?: string;
  index: number;
  bdf: string;
  name: string;
  vbios?: string;
  util_gpu_pct: number;
  util_mem_pct: number;
  mem_used_mb: number;
  mem_total_mb: number;
  temp_c: number;
  power_w: number;
  power_limit_w: number;
  ecc_corrected: number;
  ecc_uncorrected: number;
  hccs?: HCCSCardStatus;
  interconnect?: GPUInterconnectStatus;
}

export interface NodeLayoutOverride {
  x: number;
  y: number;
  label?: string;
}

export interface SensorPoint {
  name: string;
  value: number;
}

export interface SensorSnapshot {
  ts: number;
  temps: SensorPoint[];
}

export interface DmesgEntry {
  facility?: string;
  level: string;
  time?: string;
  message: string;
  /** 日志来源（如 dmesg / journal / kmsg），旧版 Agent 可能缺省 */
  source?: string;
}

export interface RAIDMember {
  slot?: string;
  device: string;
  role?: string;
  state: string;
  model?: string;
  serial?: string;
  size_text?: string;
  protocol?: string;
  temp_c?: number;
  power_on_hours?: number;
  inferred?: boolean;
}

export interface RAIDArray {
  device: string;
  name?: string;
  kind: string;
  level: string;
  state: string;
  size_text?: string;
  used_text?: string;
  chunk_size?: string;
  layout?: string;
  uuid?: string;
  total_disks: number;
  active_disks: number;
  working_disks?: number;
  failed_disks?: number;
  spare_disks?: number;
  sync_action?: string;
  sync_progress?: number;
  members?: RAIDMember[];
  state_source?: string;
  controller_disks?: number;
}

export interface DiskPartitionDetail {
  device: string;
  mount_point: string;
  fs_type: string;
  total_bytes: number;
  used_bytes: number;
  used_pct: number;
  backing_disks?: string[];
  backing_summary?: string;
  media_type?: string;
  temp_c?: number;
  temp_range?: string;
}

export interface SMARTAttribute {
  id: string;
  name: string;
  label: string;
  current_display: string;
  raw_value: number;
  norm_value?: number;
  worst_value?: number;
  thresh_value?: number;
  healthy_range: string;
  unhealthy_rule: string;
  status: "healthy" | "warn" | "critical" | "info" | string;
}

export interface PhysicalDiskDetail {
  id: string;
  device: string;
  slot?: string;
  model?: string;
  serial?: string;
  firmware?: string;
  size_text?: string;
  protocol?: string;
  rpm?: number;
  temp_c?: number;
  power_on_hours?: number;
  health_status: string;
  source?: string;
  controller?: string;
  raid_array?: string;
  smart_supported: boolean;
  attributes?: SMARTAttribute[];
  note?: string;
}

export interface DiskManagementReport {
  collected_at_unix: number;
  has_smartctl: boolean;
  partitions: DiskPartitionDetail[];
  physical_disks: PhysicalDiskDetail[];
}

export interface ServiceUnit {
  name: string;
  description?: string;
  load_state: string;
  active_state: string;
  sub_state: string;
  unit_file_state?: string;
  main_pid?: number;
  memory_bytes?: number;
  cpu_usage_nsec?: number;
  restarts?: number;
  active_since?: string;
  disk_read_bps?: number;
  disk_write_bps?: number;
  net_rx_bps?: number;
  net_tx_bps?: number;
  tcp_conns?: number;
  /** 兼容字段：单元启动方式（如 enabled/disabled/static） */
  start_mode?: string;
  /** 兼容字段：人类可读的单元显示名 */
  display_name?: string;
}

export interface ProcessMetric {
  pid: number;
  ppid: number;
  command: string;
  cpu_pct: number;
  mem_pct: number;
  rss_bytes: number;
  stat: string;
  unit?: string;
  disk_read_bps?: number;
  disk_write_bps?: number;
  net_rx_bps?: number;
  net_tx_bps?: number;
}

export interface NetInterfaceStat {
  name: string;
  rx_bytes: number;
  rx_packets: number;
  rx_errs: number;
  rx_drop: number;
  tx_bytes: number;
  tx_packets: number;
  tx_errs: number;
  tx_drop: number;
  rx_bps?: number;
  tx_bps?: number;
}

export interface DiskIOStat {
  name: string;
  kind?: string;
  model?: string;
  size_bytes?: number;
  read_bps: number;
  write_bps: number;
  read_iops: number;
  write_iops: number;
  in_flight: number;
  util_pct: number;
  await_ms?: number;
}

export interface HostMetricSample {
  ts: number;
  cpu_pct: number;
  mem_used_pct: number;
  mem_used_bytes: number;
  mem_total_bytes: number;
  net_rx_bps: number;
  net_tx_bps: number;
  disk_read_bps: number;
  disk_write_bps: number;
  disk_iops: number;
}

export interface ServiceLogEntry {
  time?: string;
  level: string;
  pid?: string;
  identifier?: string;
  message: string;
}

export interface ServicesSnapshot {
  services: ServiceUnit[];
  processes: ProcessMetric[];
  ports: PortBinding[];
  interfaces: NetInterfaceStat[];
  disks: DiskIOStat[];
  /** 服务管理器类型（如 systemd / openrc / launchd / sc） */
  service_manager?: string;
  /** 当前平台是否支持服务采集 */
  platform_supported?: boolean;
  /** 平台能力开关表（如 redfish、smartctl 是否可用） */
  capabilities?: Record<string, boolean>;
}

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

/** POST /api/v1/bmc/power 成功响应中追加的操作追踪字段。 */
export interface BmcPowerOperationTracking {
  operation_id: string;
  dispatch_status: string;
  verification_status: BmcOperationVerificationStatus;
}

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

export interface NodeTopologyResponse {
  node_id: string;
  collected_at_unix: number;
  topology_hash: string;
  graph: TopologyGraph;
  sensors?: SensorReading[];
  sensor_history?: SensorSnapshot[];
  listening_ports?: PortBinding[];
  systemd_service_count?: number;
  gpu_metrics?: GPUDynamicMetric[];
  kernel_alerts?: string[];
  raid_arrays?: RAIDArray[];
  layout?: Record<string, NodeLayoutOverride>;
  has_ai_services?: boolean;
  ai_service_count?: number;
  ai_snapshot_ready?: boolean;
}

export interface AptOSInfo {
  id: string;
  id_like?: string;
  version_id?: string;
  codename?: string;
  pretty_name?: string;
  arch: string;
  is_pve?: boolean;
  has_ubuntu_ports?: boolean;
}

export interface AptSourceEntry {
  line: number;
  format: "list" | "sources" | string;
  enabled: boolean;
  types: string[];
  options?: string;
  uris: string[];
  suites: string[];
  components?: string[];
  signed_by?: string;
  raw?: string;
}

export interface AptSourceFile {
  path: string;
  name: string;
  format: "list" | "sources";
  is_main: boolean;
  exists: boolean;
  content: string;
  entries: AptSourceEntry[];
}

export interface AptMirrorPreset {
  id: string;
  name: string;
  host: string;
  description: string;
  supports_tls: boolean;
  supports_proxmox?: boolean;
}

export interface AptDiagnostic {
  line?: number;
  severity: "error" | "warning";
  message: string;
}

export interface AptSourcesSnapshot {
  supported: boolean;
  unsupported_msg?: string;
  os: AptOSInfo;
  files: AptSourceFile[];
  active_mirrors: string[];
  presets: AptMirrorPreset[];
}

export interface AptPlannedFileChange {
  path: string;
  action: "update" | "create" | "unchanged" | string;
  before_content: string;
  after_content: string;
  changed: boolean;
  summary?: string;
}

export interface AptMirrorPlan {
  changes: AptPlannedFileChange[];
  warnings?: string[];
}

export interface PkgOSInfo {
  id: string;
  id_like?: string;
  version_id?: string;
  codename?: string;
  pretty_name?: string;
  arch: string;
  is_pve?: boolean;
  has_ubuntu_ports?: boolean;
}

export interface PkgSourceEntry {
  line: number;
  format: string;
  enabled: boolean;
  section?: string;
  name?: string;
  types: string[];
  options?: string;
  uris: string[];
  suites: string[];
  components?: string[];
  signed_by?: string;
  raw?: string;
}

export interface PkgSourceFile {
  path: string;
  name: string;
  format: string;
  is_main: boolean;
  exists: boolean;
  can_delete: boolean;
  content: string;
  entries: PkgSourceEntry[];
}

export interface PkgMirrorPreset {
  id: string;
  name: string;
  host: string;
  description: string;
  supports_tls: boolean;
  supports_proxmox?: boolean;
}

export interface PkgDiagnostic {
  line?: number;
  severity: "error" | "warning" | string;
  message: string;
}

export interface PkgCapabilities {
  can_create_file: boolean;
  can_delete_file: boolean;
  new_file_formats?: string[];
  supports_security_opt: boolean;
  supports_deb_src: boolean;
  supports_enterprise: boolean;
  supports_template: boolean;
  supports_protocol: boolean;
}

export interface PkgSourcesSnapshot {
  manager: string;
  manager_label: string;
  update_cmd: string;
  available_managers: string[];
  supported: boolean;
  unsupported_msg?: string;
  os: PkgOSInfo;
  files: PkgSourceFile[];
  active_mirrors: string[];
  presets: PkgMirrorPreset[];
  capabilities: PkgCapabilities;
}

export interface PkgPlannedFileChange {
  path: string;
  action: "update" | "create" | "unchanged" | string;
  before_content: string;
  after_content: string;
  changed: boolean;
  summary?: string;
}

export interface PkgMirrorPlan {
  changes: PkgPlannedFileChange[];
  warnings?: string[];
}

export interface MasterEvent {
  type:
    | "node_online"
    | "node_offline"
    | "heartbeat"
    | "host_updated"
    | "topology_updated"
    | "alert_triggered"
    | "alert_resolved";
  node_id?: string;
  timestamp: number;
  payload?: unknown;
}

export interface AIGPUProcess {
  vendor?: string;
  gpu_index: number;
  pid: number;
  process_name?: string;
  vram_used_mb: number;
}

export interface AIModelInfo {
  id: string;
  name?: string;
  root_path?: string;
  owned_by?: string;
  max_model_len?: number;
  quantization?: string;
  size_bytes?: number;
  vram_bytes?: number;
  loaded?: boolean;
  expires_at?: string;
}

export interface AIMetricsSnapshot {
  requests_running: number;
  requests_waiting: number;
  kv_cache_usage_pct: number;
  prompt_tokens_total?: number;
  generation_tokens_total?: number;
  prompt_toks_per_sec: number;
  gen_toks_per_sec: number;
  avg_ttft_ms?: number;
  avg_e2e_ms?: number;
  spec_accept_rate_pct?: number;
  queue_pending?: number;
  queue_running?: number;
  has_prometheus_metrics?: boolean;
  avg_tpot_ms?: number;
  tpot_approx?: boolean;
  prefix_cache_hit_rate_pct?: number;
  avg_queue_time_ms?: number;
  /** 平均输入 prefill 延迟（IPL，vllm:request_prefill_time_seconds 均值；引擎未暴露时缺省）。 */
  avg_prefill_ms?: number;
  kv_offload_tokens_total?: number;
  preemption_total?: number;
  /** F-05：本快照是否携带可用引擎遥测（旧 Agent 缺省时视为可用）。 */
  sample_valid?: boolean;
  /** F-05：计入本窗口平均延迟的请求数（用于跨服务/跨桶加权平均）。 */
  ttft_sample_count?: number;
  tpot_sample_count?: number;
  /** F-05：两次抓取间检测到累计计数器重置（引擎重启），delta 已按新值计算。 */
  counter_reset_detected?: boolean;
  /** 网关累计请求数与错误率（如 vllm-pjh pd_proxy_requests_total）。 */
  requests_total?: number;
  request_errors_total?: number;
  error_rate_pct?: number;
  /** S1：本次抓取成功解析网关累计计数器（含零值）；Master 据此建立/复位差值基线。 */
  gateway_counters_valid?: boolean;
}

export interface AIGatewayRequestSample {
  request_id: string;
  api?: string;
  status: number;
  error_code?: string;
  client_ip?: string;
  elapsed_ms?: number;
  ttft_ms?: number;
  prefill_ms?: number;
  decode_ms?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
  cached_tokens?: number;
  cache_hit_ratio?: number;
  stream?: boolean;
  finished_at_unix?: number;
}

export interface AIGatewayClientIPStat {
  ip: string;
  requests: number;
  errors?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
  last_seen_unix: number;
}

export interface AIGatewayIPObservation {
  request_id?: string;
  client_ip?: string;
  finished_at_unix?: number;
  status?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
}

export interface AIGatewayMonitor {
  mode?: string;
  active_count?: number;
  active_by_api?: Record<string, number>;
  backends_ready?: Record<string, boolean>;
  recent_requests?: AIGatewayRequestSample[];
  client_ips?: AIGatewayClientIPStat[];
  /** S2：网关逐请求客户端归因记录（Master 去重后持久化为 per-IP 网关计数）。 */
  ip_observations?: AIGatewayIPObservation[];
}

export type AIIPStatSource = "proxy" | "gateway";
export type AIIPStatsWindow = "30m" | "1h" | "24h" | "7d" | "all";
export type AIIPStatsGroupBy = "ip" | "ip_source";

export interface AIIPStat {
  ip: string;
  requests: number;
  last_seen_unix: number;
  /** 计数来源：反向代理观察 / 网关上报；合并行（group_by=ip 且双来源）缺省。 */
  source?: AIIPStatSource;
  errors?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
  /** 估算计数（旧 Agent 网关高水位快照 / 无窗口历史的导入序列）。 */
  approximate?: boolean;
}

export interface AIIPStatsResponse {
  service_id?: string;
  node_id?: string;
  proxy_base?: string;
  /** 镜像系统设置 ai.proxy_enabled；旧版 Master 不下发该字段时视为开启。 */
  proxy_enabled?: boolean;
  generated_unix: number;
  total_ips: number;
  total_requests: number;
  truncated?: boolean;
  stats: AIIPStat[];
  /** 回显查询窗口（缺省/all = lifetime 累计）。旧版 Master 不下发。 */
  window?: AIIPStatsWindow;
  /** 回显来源过滤（空 = 双来源合并）。 */
  source?: AIIPStatSource;
  from_unix?: number;
  to_unix?: number;
  total_rows?: number;
  /** 窗口历史不完整（旧文件导入无桶覆盖 / 历史被裁剪）。 */
  partial?: boolean;
}

export interface AIServiceCapabilities {
  can_stop: boolean;
  can_restart: boolean;
  can_logs: boolean;
  can_benchmark: boolean;
  can_manage_models: boolean;
}

export interface AIServiceRecord {
  id: string;
  node_id?: string;
  hostname?: string;
  name: string;
  engine: string;
  role: string;
  source: string;
  status: string;
  pid?: number;
  container_name?: string;
  container_id?: string;
  image?: string;
  systemd_unit?: string;
  listen_addr?: string;
  port?: number;
  endpoint?: string;
  api_type?: string;
  tensor_parallel?: number;
  max_model_len?: number;
  models?: AIModelInfo[];
  gpu_vendor?: string;
  gpu_indices?: number[];
  vram_used_mb?: number;
  gpu_processes?: AIGPUProcess[];
  metrics?: AIMetricsSnapshot;
  cpu_pct?: number;
  rss_bytes?: number;
  uptime_sec?: number;
  cmdline?: string;
  capabilities: AIServiceCapabilities;
  gateway?: AIGatewayMonitor;
  error?: string;
  manual_id?: string;
}

export interface ManualAIEndpoint {
  id: string;
  node_id: string;
  name: string;
  engine: string;
  url: string;
  api_key?: string;
  has_key?: boolean;
  created_at?: string;
}

export interface AIBenchmarkResult {
  ok: boolean;
  endpoint: string;
  model: string;
  api_type: string;
  http_status: number;
  ttft_ms: number;
  total_ms: number;
  completion_tokens: number;
  toks_per_sec: number;
  output_preview?: string;
  error?: string;
}

export interface AITrendPoint {
  timestamp_unix: number;
  gpu_util_avg_pct: number;
  vram_used_mb: number;
  vram_total_mb: number;
  vram_util_pct: number;
  gen_toks_per_sec: number;
  prompt_toks_per_sec: number;
  requests_running: number;
  requests_waiting: number;
  kv_cache_avg_pct: number;
  active_services: number;
  training_jobs: number;
  avg_ttft_ms?: number;
  avg_tpot_ms?: number;
  avg_prefill_ms?: number;
  avg_e2e_ms?: number;
  prefix_cache_hit_rate_pct?: number;
  avg_queue_time_ms?: number;
  kv_offload_tokens_total?: number;
  preemption_total?: number;
}

export interface AIOverviewSummary {
  total_services: number;
  inference_services: number;
  training_jobs: number;
  healthy_services: number;
  degraded_services: number;
  loaded_models: number;
  total_gpus: number;
  gpu_util_avg_pct: number;
  vram_used_mb: number;
  vram_total_mb: number;
  vram_util_pct: number;
  gen_toks_per_sec: number;
  prompt_toks_per_sec: number;
  requests_running: number;
  requests_waiting: number;
  kv_cache_avg_pct: number;
  nodes_with_ai: number;
  online_nodes: number;
}

export interface AINodeSummary {
  node_id: string;
  hostname: string;
  status: string;
  collected_at_unix: number;
  error?: string;
  gpu_count: number;
  gpu_util_avg_pct: number;
  vram_used_mb: number;
  vram_total_mb: number;
  service_count: number;
  training_count: number;
  gpus?: GPUDynamicMetric[];
  gpu_processes?: AIGPUProcess[];
}

export interface AIOverviewResponse {
  collected_at_unix: number;
  summary: AIOverviewSummary;
  services: AIServiceRecord[];
  nodes: AINodeSummary[];
  trends: AITrendPoint[];
  manual_endpoints: ManualAIEndpoint[];
}

export interface AINodeDetailResponse {
  node_id: string;
  hostname: string;
  status: string;
  collected_at_unix: number;
  error?: string;
  summary: AIOverviewSummary;
  services: AIServiceRecord[];
  gpus?: GPUDynamicMetric[];
  gpu_processes?: AIGPUProcess[];
  trends: AITrendPoint[];
  manual_endpoints: ManualAIEndpoint[];
}

/** F-05 每服务持久化历史：GET /api/v1/ai/history 的单个聚合点。 */
export interface AIHistoryPoint {
  timestamp_unix: number;
  sample_count: number;
  valid_samples: number;
  coverage_pct: number;
  /** 该桶无任何采样（服务缺失/轮询失败），missing != zero。 */
  gap?: boolean;
  avg_ttft_ms?: number;
  max_ttft_ms?: number;
  avg_tpot_ms?: number;
  avg_e2e_ms?: number;
  avg_prefill_ms?: number;
  avg_queue_time_ms?: number;
  gen_toks_per_sec?: number;
  prompt_toks_per_sec?: number;
  requests_running?: number;
  requests_waiting?: number;
  kv_cache_usage_pct?: number;
  prefix_cache_hit_rate_pct?: number;
  preemption_total?: number;
  /** S1 网关窗口增量：该桶网关有效采样数（计数器可用且区间一致）。 */
  gateway_valid_samples?: number;
  /** S1 网关窗口请求增量合计。 */
  requests_delta?: number;
  /** S1 网关窗口错误增量合计。 */
  request_errors_delta?: number;
  /** S1 网关窗口加权错误率（%）；分母（请求增量）为 0 时缺省。 */
  error_rate_pct?: number;
}

export interface AIHistoryResponse {
  node_id?: string;
  service_id?: string;
  range: string;
  step_sec: number;
  generated_unix: number;
  points: AIHistoryPoint[];
}

/** F-05 回归检测单条结论。 */
export interface AIRegressionFinding {
  service_id: string;
  service_name?: string;
  node_id?: string;
  metric: "ttft" | "tpot" | "throughput" | "queue" | "preemption" | "cache_hit" | "telemetry" | string;
  severity: "info" | "warn" | "critical";
  current: number;
  baseline: number;
  change_pct: number;
  message: string;
  current_coverage_pct: number;
  baseline_coverage_pct: number;
}

export interface AIRegressionsResponse {
  window: string;
  baseline: string;
  generated_unix: number;
  insufficient_data?: boolean;
  message?: string;
  findings: AIRegressionFinding[];
}

export type ExecTargetType = "host" | "lxc" | "docker";

export interface ExecTarget {
  type: ExecTargetType;
  id: string;
  name: string;
  engine: string;
  status: string;
  pid?: number;
  os?: string;
  ip?: string;
  image?: string;
  default?: boolean;
}

export interface FileEntry {
  name: string;
  path: string;
  size: number;
  mode: string;
  mode_octal: string;
  win_attrs?: string;
  mod_time_unix: number;
  is_dir: boolean;
  is_symlink?: boolean;
  link_target?: string;
  owner?: string;
  group?: string;
}

export interface FileListResult {
  target_type: ExecTargetType;
  target_id?: string;
  path: string;
  parent?: string;
  separator: string;
  perm_model?: "unix" | "windows";
  roots?: string[];
  entries: FileEntry[];
}

export interface WindowsFileAttributes {
  readonly: boolean;
  hidden: boolean;
  system: boolean;
  archive: boolean;
}

export type WindowsACEType = "allow" | "deny";
export type WindowsACERights = "full" | "modify" | "read_exec" | "read" | "write" | "custom";
export type WindowsACEInheritance = "this_only" | "subfolders_files" | "subfolders" | "files";

export interface WindowsACE {
  principal: string;
  sid?: string;
  type: WindowsACEType;
  rights: WindowsACERights;
  mask?: number;
  inherited: boolean;
  inheritance?: WindowsACEInheritance;
}

export interface WindowsFileSecurity {
  path: string;
  is_dir: boolean;
  filesystem?: string;
  supports_acl?: boolean;
  read_only_volume?: boolean;
  owner: string;
  group?: string;
  inherit_acl: boolean;
  attributes: WindowsFileAttributes;
  entries: WindowsACE[];
}

export interface FileReadResult {
  path: string;
  size: number;
  mode_octal?: string;
  content: string;
  is_binary: boolean;
  truncated?: boolean;
}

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

// ============================================================================
// Controller 冻结的跨轨道公共契约（Wave 1 任务 T1.1：告警中心底座）
// 与 internal/master/alerts_types.go 1:1 对齐，snake_case 字段名与 Go json tag
// 完全一致；下游轨道只引用不修改。
// ============================================================================

export type AlertType = "node_offline" | "cpu_high" | "mem_high" | "temp_high" | "raid_degraded" | "kernel_alert" | "disk_io_saturation"
  | "smart_bad_sector" | "disk_temp_high" | "kernel_mce" | "kernel_pcie_aer"
  | "ai_error_rate_high" | "ai_regression";
export type AlertSeverity = "info" | "warning" | "critical";
export type AlertStatus = "firing" | "resolved" | "acked";

export interface AlertRule {
  id: string;
  name: string;
  enabled: boolean;
  type: AlertType;
  severity: AlertSeverity;
  threshold?: number;
  duration_sec?: number;
  cooldown_sec?: number;
  /** S1 AI 规则：评估窗口（错误率 1m/5m/15m/30m/1h；回归 30m/1h/6h/24h/7d）。 */
  window?: string;
  /** S1 AI 错误率规则：窗口最低请求数门槛。 */
  min_requests?: number;
  /** S1 AI 回归规则：关注指标（空 = 全部）。 */
  metric?: string;
  /** S1 AI 规则：节点内精确服务过滤（空 = 全部服务）。 */
  service_id?: string;
}

export interface AlertEvent {
  id: string;
  rule_id: string;
  rule_type: AlertType;
  node_id: string;
  hostname: string;
  severity: AlertSeverity;
  title: string;
  detail: string;
  status: AlertStatus;
  triggered_at_unix: number;
  resolved_at_unix?: number;
  acked_at_unix?: number;
  /** S1 AI 告警：受影响服务名列表（多服务恢复判定与重启 rehydrate 依赖）。 */
  ai_services?: string[];
  /** 维护窗口静默标记：事件照常持久化/计数，仅通知被抑制（WS toast 与 Webhook/邮件投递）。 */
  silenced?: boolean;
  silence_id?: string;
  silence_name?: string;
  /** 通知投递聚合状态（发件箱派生）：pending 待发送 / suppressed 已静默 / delivered 已投递 / failed 投递失败；缺省 = 无投递记录。 */
  delivery_state?: AlertDeliveryState;
}

export type AlertDeliveryState = "pending" | "suppressed" | "delivered" | "failed";

// 维护窗口（静默）：与 internal/master/alert_silence.go 1:1 对齐。
export interface AlertSilenceWindow {
  id: string;
  name: string;
  reason: string;
  node_ids?: string[];
  groups?: string[];
  rule_types?: AlertType[];
  starts_at_unix: number;
  ends_at_unix: number;
  created_by?: string;
  created_at_unix?: number;
  /** 周期排程（可选）："weekly" = 每周重复；starts_at_unix 为首次 occurrence。 */
  recur?: string;
  recur_weekday?: string;
  recur_hour?: number;
  recur_minute?: number;
  recur_timezone?: string;
}

// 列表视图：附带 now 时刻的生命周期状态。
export type AlertSilenceState = "scheduled" | "active" | "expired";

export interface AlertSilenceView extends AlertSilenceWindow {
  state: AlertSilenceState;
}

// 静默预览：命中节点条目。
export interface AlertSilencePreviewNode {
  node_id: string;
  hostname: string;
  group: string;
}

export type WebhookKind = "generic" | "feishu" | "dingtalk" | "slack" | "wecom" | "email";

// 内部持久化形态（含 secret）：仅 Store/内部逻辑使用，HTTP 层严禁直接序列化
export interface WebhookTarget {
  id: string;
  name: string;
  kind: WebhookKind;
  url: string;
  email?: string;
  enabled: boolean;
  events?: string[];
  secret?: string;
  signing_secret?: string;
}

// API 返回给前端的脱敏视图：无 secret 字段，仅 has_secret / has_signing_secret 标记
export interface WebhookTargetView {
  id: string;
  name: string;
  kind: WebhookKind;
  url: string;
  email?: string;
  enabled: boolean;
  events?: string[];
  has_secret: boolean;
  has_signing_secret: boolean;
}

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

// ---- S3 任务中心（Job Center）----

export type JobType = "service_control" | "hardware_snapshot" | "ai_snapshot" | "package_check";

export type JobStatus =
  | "queued"
  | "running"
  | "succeeded"
  | "partial"
  | "failed"
  | "cancelling"
  | "cancelled"
  | "interrupted";

export type JobNodeStatus =
  | "pending"
  | "running"
  | "succeeded"
  | "failed"
  | "timed_out"
  | "offline"
  | "unsupported"
  | "cancelled"
  | "interrupted";

export interface JobProgress {
  total: number;
  pending: number;
  running: number;
  succeeded: number;
  failed: number;
  completed: number;
}

export interface JobParams {
  unit?: string;
  operation?: string;
  manager?: string;
}

export interface JobNodeResult {
  node_id: string;
  hostname?: string;
  status: JobNodeStatus;
  started_at_unix?: number;
  finished_at_unix?: number;
  duration_ms?: number;
  output?: string;
  error_code?: string;
  error?: string;
  truncated?: boolean;
  data?: {
    service?: { unit: string; operation: string; confirmed?: boolean; state?: string };
    hardware?: {
      topology_collected_at_unix?: number;
      health?: { category: string; state: string; detail?: string }[];
      findings?: { check: string; severity: string; summary: string; detail?: string }[];
    };
    ai?: {
      collected_at_unix: number;
      services?: {
        name?: string;
        engine?: string;
        health?: string;
        ready?: boolean;
        model_count?: number;
        requests_running?: number;
        requests_waiting?: number;
        ttft_ms?: number;
        tpot_ms?: number;
        throughput_tps?: number;
        kv_cache_pct?: number;
        gateway_active?: number;
      }[];
      gpus?: { name?: string; util_pct?: number; mem_used_mb?: number; mem_total_mb?: number; ecc_errors?: number; temp_c?: number }[];
    };
    package?: {
      manager: string;
      supported: boolean;
      checked_at_unix: number;
      available_count: number;
      packages?: { name: string; installed_version?: string; new_version?: string; arch?: string }[];
      cache_age_sec?: number;
      truncated?: boolean;
      list_truncated?: boolean;
      unavailable_reason?: string;
    };
  };
}

export interface BatchJob {
  id: string;
  type: JobType;
  group: string;
  status: JobStatus;
  created_by: string;
  created_at_unix: number;
  started_at_unix?: number;
  finished_at_unix?: number;
  concurrency: number;
  timeout_sec: number;
  params: JobParams;
  progress: JobProgress;
  results?: JobNodeResult[];
}
