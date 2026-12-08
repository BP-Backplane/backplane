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
