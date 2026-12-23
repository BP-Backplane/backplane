import type {
  GPUDynamicMetric,
  NodeLayoutOverride,
  PortBinding,
  RAIDArray,
  SensorReading,
  SensorSnapshot,
} from "./host";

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
