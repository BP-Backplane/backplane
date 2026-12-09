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

export interface NodeRecord {
  id: string;
  status: NodeStatus;
  agent_version: string;
  host: HostSummary;
  last_heartbeat?: HeartbeatPayload;
  status_history?: StatusBucket[];
  last_seen: string;
  created_at: string;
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
  type: "node_online" | "node_offline" | "heartbeat" | "host_updated" | "topology_updated";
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
