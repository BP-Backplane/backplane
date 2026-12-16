import type { GPUDynamicMetric, GraphNode, HCCSCardStatus, PortBinding } from "../../types/backplane";
import type { RoutedLink, SemanticLinkKind } from "../../utils/layout";

/** 监听端口按协议+端口+进程聚合后的展示条目 */
export interface GroupedPort {
  proto: string;
  port: number;
  process: string;
  pid?: number;
  addresses: string[];
}

/** 互联矩阵中的单条卡间链路（双向已展开） */
export interface FabricLink {
  type: string;
  speed: number;
}

export function linkColorForKind(kind: SemanticLinkKind): string {
  switch (kind) {
    case "pcie":
      return "#38bdf8";
    case "upi":
      return "#64748b";
    case "nvlink":
      return "#10b981";
    case "p2p":
      return "#a855f7";
    case "storage":
      return "#f59e0b";
    case "virt":
      return "#14b8a6";
  }
}

/**
 * 将 listening_ports 按 proto|port|process 聚合为展示条目；
 * 地址去尾 %zone 后缀并去重，process 为空时回退到 pid。
 */
export function groupListeningPorts(ports: PortBinding[] | undefined): GroupedPort[] {
  const map = new Map<string, GroupedPort>();
  for (const p of ports ?? []) {
    const proc = p.process || (p.pid ? `pid ${p.pid}` : "-");
    const key = `${p.proto}|${p.port}|${proc}`;
    const cleanAddr = (p.address || "*").replace(/%[a-zA-Z0-9_.-]+$/, "");
    const existing = map.get(key);
    if (existing) {
      if (!existing.addresses.includes(cleanAddr)) {
        existing.addresses.push(cleanAddr);
      }
    } else {
      map.set(key, {
        proto: p.proto,
        port: p.port,
        process: proc,
        pid: p.pid,
        addresses: [cleanAddr],
      });
    }
  }
  return Array.from(map.values());
}

/** 判断 DIMM 是否为持久内存（PMem/NVDIMM）插槽 */
export function isPersistentMemory(node: GraphNode): boolean {
  return (
    Boolean(node.metadata?.is_pmem) ||
    /non-volatile|persistent|nvdimm/i.test(
      `${String(node.metadata?.type ?? "")} ${String(node.metadata?.memory_technology ?? "")}`
    )
  );
}

/** DIMM 容量紧凑化："32768 MB"→"32G"、"16 GB"→"16G" */
export function compactDimmSize(rawSize: string): string {
  const mbMatch = rawSize.match(/^(\d+)\s*MB$/i);
  return mbMatch && Number(mbMatch[1]) >= 1024
    ? `${Math.round(Number(mbMatch[1]) / 1024)}G`
    : rawSize.replace(/\s*GB/i, "G").replace(/\s*MB/i, "M");
}

/** DIMM 丝印标签紧凑化：去掉 DIMM_/CPUx_/Px_ 前缀 */
export function compactDimmLabel(displayLabel: string): string {
  return displayLabel
    .replace(/^DIMM[_-]?/i, "")
    .replace(/^CPU\d+[_-]?/i, "")
    .replace(/^P\d+[_-]?/i, "");
}

/** DIMM 卡片的悬浮提示文案 */
export function dimmTooltip(args: {
  displayLabel: string;
  populated: boolean;
  isPMem: boolean;
  rawSize: string;
  typeStr: string;
  speed: unknown;
}): string {
  const { displayLabel, populated, isPMem, rawSize, typeStr, speed } = args;
  return populated
    ? `${displayLabel}${isPMem ? " [持久内存 PMem]" : ""} · ${rawSize || "Populated"} ${typeStr} ${String(speed ?? "")}`.trim()
    : `${displayLabel} · 空插槽`;
}

/** 持久内存徽标文案：Optane 品牌识别优先，否则通用 NVDIMM/PMem；非持久内存返回 null */
export function persistentMemoryBadgeLabel(node: GraphNode): string | null {
  if (!isPersistentMemory(node)) return null;
  const brandText =
    String(node.metadata?.manufacturer ?? "") +
    " " +
    String(node.metadata?.part_number ?? "") +
    " " +
    node.name;
  return /optane/i.test(brandText) ? "持久内存 (Optane PMem)" : "持久内存 (NVDIMM / PMem)";
}

/** HCCS 直连对端标签：优先 NPU#索引，否则对端展示名 */
export function hccsPeerLabels(links: RoutedLink[], selectedId: string): string[] {
  return links
    .filter(
      (l) =>
        String(l.edge.metadata?.link_type ?? "").toUpperCase().startsWith("HCCS") &&
        (l.from.node.id === selectedId || l.to.node.id === selectedId)
    )
    .map((l) => {
      const peer = l.from.node.id === selectedId ? l.to : l.from;
      const idx = peer.gpuMetric?.index ?? peer.node.metadata?.gpu_index;
      return idx !== undefined ? `NPU#${String(idx)}` : peer.displayLabel;
    });
}

/** HCCS 卡片/链路健康判定：状态 OK 且无错误且活跃链路等于总链路 */
export function isHccsHealthy(hccs: HCCSCardStatus): boolean {
  return (
    (!hccs.health_status || hccs.health_status.toUpperCase() === "OK") &&
    (hccs.total_errors ?? 0) === 0 &&
    hccs.active_links >= hccs.total_links
  );
}

/** 卡片右上角 HCCS 徽标文案：`HCCS 4×25G`（优先单链路速率，否则均摊） */
export function hccsBadgeText(hccs: HCCSCardStatus): string {
  return `HCCS ${hccs.active_links}×${
    hccs.speed_per_link_gbps ||
    Math.round(hccs.total_speed_gbps / Math.max(1, hccs.active_links))
  }G`;
}

/** 卡片右上角 HCCS 徽标悬浮提示 */
export function hccsBadgeTitle(hccs: HCCSCardStatus): string {
  return `HCCS ${hccs.active_links}/${hccs.total_links} Active · ${hccs.total_speed_gbps} Gbps (${
    hccs.health_status || "OK"
  })`;
}

/** 按 gpu_index 排序 GPU/NPU 节点（无索引回退 999） */
export function sortGpuNodes<T extends { node: GraphNode; gpuMetric?: GPUDynamicMetric }>(
  items: T[]
): T[] {
  return [...items]
    .filter((it) => it.node.kind === "GPU")
    .sort(
      (a, b) =>
        Number(a.gpuMetric?.index ?? a.node.metadata?.gpu_index ?? 999) -
        Number(b.gpuMetric?.index ?? b.node.metadata?.gpu_index ?? 999)
    );
}

/** PEER_LINK 边按 from|to 双向展开的链路映射 */
export function buildFabricLinkMap(
  edges: Array<{ id: string; from: string; to: string; relation: string; metadata?: Record<string, unknown> }>
): Map<string, FabricLink> {
  const map = new Map<string, FabricLink>();
  for (const e of edges) {
    if (e.relation !== "PEER_LINK") continue;
    const lt = String(e.metadata?.link_type ?? "").toUpperCase();
    const speed = Number(e.metadata?.speed_gbps ?? 0);
    map.set(`${e.from}|${e.to}`, { type: lt, speed });
    map.set(`${e.to}|${e.from}`, { type: lt, speed });
  }
  return map;
}

/** PEER_LINK 边按 id 去重（同一边可能被多次上报） */
export function uniquePeerEdges(
  edges: Array<{ id: string }>
): Array<{ id: string }> {
  return Array.from(new Map(edges.map((e) => [e.id, e])).values());
}

/** 互联矩阵标题：按检测到的 fabric 类型选择文案 */
export function fabricPanelTitle(args: {
  hasHCCS: boolean;
  hasNVLink: boolean;
  hasMetaXLink: boolean;
  isMetaX: boolean;
  hasXGMI: boolean;
  isNvidia: boolean;
}): string {
  const { hasHCCS, hasNVLink, hasMetaXLink, isMetaX, hasXGMI, isNvidia } = args;
  return hasHCCS
    ? "HCCS 卡间互联矩阵与链路健康"
    : hasNVLink
      ? "NVLink 卡间互联矩阵与链路健康"
      : hasMetaXLink
        ? "MetaXLink 卡间互联矩阵与链路健康"
        : isMetaX
          ? "MetaX PCIe / 卡间互联矩阵与链路健康"
          : hasXGMI
            ? "xGMI 卡间互联矩阵与链路健康"
            : isNvidia
              ? "NVIDIA 卡间互联矩阵与链路健康"
              : "加速卡互联矩阵与链路健康";
}

/** 矩阵行/表头单位名：华为为 NPU，其余为 GPU */
export function interconnectUnitLabel(isHuawei: boolean): string {
  return isHuawei ? "NPU" : "GPU";
}

/** 链路协议短名（用于计数徽标与兜底协议列） */
export function linkUnitNameFor(args: {
  hasHCCS: boolean;
  hasNVLink: boolean;
  hasMetaXLink: boolean;
  hasXGMI: boolean;
}): string {
  const { hasHCCS, hasNVLink, hasMetaXLink, hasXGMI } = args;
  return hasHCCS ? "HCCS" : hasNVLink ? "NVLink" : hasMetaXLink ? "MetaXLink" : hasXGMI ? "xGMI" : "P2P/PIX";
}

/** 是否展示累计 TX/RX 流量（HCCS 卡） */
export function showCumulativeTraffic(
  nodes: Array<{ gpuMetric?: Partial<GPUDynamicMetric> }>
): boolean {
  return nodes.some((n) => Boolean(n.gpuMetric?.hccs));
}

/** 是否展示实时 TX/RX 流量（MetaX 且链路提供 live 速率） */
export function showLiveTraffic(
  nodes: Array<{ gpuMetric?: Partial<GPUDynamicMetric> }>,
  isMetaX: boolean
): boolean {
  return (
    !showCumulativeTraffic(nodes) &&
    nodes.some(
      (n) =>
        n.gpuMetric?.interconnect &&
        (n.gpuMetric.interconnect.live_tx_mbs !== undefined ||
          n.gpuMetric.interconnect.live_rx_mbs !== undefined) &&
        isMetaX
    )
  );
}

/** 检测拓扑中的 fabric 类型（HCCS / NVLink / MetaXLink / xGMI），基于 PEER_LINK 边与 GPU 遥测 */
export function detectFabricTypes(
  edges: Array<{ relation: string; metadata?: Record<string, unknown> }>,
  metrics: GPUDynamicMetric[]
): {
  hasHCCS: boolean;
  hasNVLink: boolean;
  hasMetaXLink: boolean;
  hasXGMI: boolean;
} {
  const linkTypes = new Set(
    edges
      .filter((e) => e.relation === "PEER_LINK")
      .map((e) => String(e.metadata?.link_type ?? "").toUpperCase())
  );
  const hasHCCS =
    Array.from(linkTypes).some((t) => t.startsWith("HCCS")) || metrics.some((n) => Boolean(n.hccs));
  const hasNVLink =
    Array.from(linkTypes).some((t) => t.startsWith("NV")) ||
    metrics.some((n) => n.interconnect?.protocol === "NVLink");
  const hasMetaXLink =
    Array.from(linkTypes).some((t) => t.startsWith("MX")) ||
    metrics.some((n) => n.interconnect?.protocol === "MetaXLink");
  const hasXGMI = Array.from(linkTypes).some((t) => t.startsWith("XGMI"));
  return { hasHCCS, hasNVLink, hasMetaXLink, hasXGMI };
}

/** 每卡健康行汇总：健康状态、链路数、重试/错误、带宽 */
export function cardLinkHealth(args: {
  h?: HCCSCardStatus;
  ic?: {
    health_status?: string;
    active_links: number;
    total_links: number;
    speed_gbps?: number;
    bandwidth_uni_gbs?: number;
    bandwidth_bidi_gbs?: number;
    total_retries?: number;
    total_errors?: number;
  };
  eccCorrected?: number;
  eccUncorrected?: number;
}) {
  const { h, ic, eccCorrected, eccUncorrected } = args;
  const health = h?.health_status || ic?.health_status || "OK";
  const activeLinks = h ? h.active_links : ic ? ic.active_links : 0;
  const totalLinks = h ? h.total_links : ic ? ic.total_links : 0;
  const retries = h ? h.total_retries ?? 0 : ic?.total_retries ?? eccCorrected ?? 0;
  const errs = h ? h.total_errors ?? 0 : ic?.total_errors ?? eccUncorrected ?? 0;
  const ok = health.toUpperCase() === "OK" && errs === 0 && (totalLinks === 0 || activeLinks >= totalLinks);

  const speedGbps = h ? h.total_speed_gbps : (ic?.speed_gbps ?? 0);
  const uniGBs = h ? h.total_speed_gbps / 8 : (ic?.bandwidth_uni_gbs ?? 0);
  const bidiGBs = h ? (h.total_speed_gbps / 8) * 2 : (ic?.bandwidth_bidi_gbs ?? uniGBs * 2);

  return { health, activeLinks, totalLinks, retries, errs, ok, speedGbps, uniGBs, bidiGBs };
}