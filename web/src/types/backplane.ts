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
}

export interface RAIDMember {
  slot?: string;
  device: string;
  role?: string;
  state: string;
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
}

export interface NodeTopologyResponse {
  node_id: string;
  collected_at_unix: number;
  topology_hash: string;
  graph: TopologyGraph;
  sensors?: SensorReading[];
  sensor_history?: SensorSnapshot[];
  listening_ports?: PortBinding[];
  gpu_metrics?: GPUDynamicMetric[];
  kernel_alerts?: string[];
  raid_arrays?: RAIDArray[];
  layout?: Record<string, NodeLayoutOverride>;
}

export interface MasterEvent {
  type: "node_online" | "node_offline" | "heartbeat" | "host_updated" | "topology_updated";
  node_id?: string;
  timestamp: number;
  payload?: unknown;
}
