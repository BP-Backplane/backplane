import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Network,
  RefreshCw,
  Router as RouterIcon,
  Server,
  Sparkles,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type { GraphEdge, GraphNode } from "../types/backplane";
import { isAbortError } from "../utils/api";
import { pcbMiterPath } from "../utils/layout";
import { useDragScroll } from "../utils/useDragScroll";
import { usePolling } from "../utils/usePolling";
import { EnrollAgentPanel } from "./EnrollAgentPanel";
import { SkeletonBlock } from "./Skeleton";

interface ClusterTopologyResponse {
  nodes: GraphNode[];
  edges: GraphEdge[];
}

interface ClusterTopologyViewProps {
  onSelectNode: (nodeId: string) => void;
}

const SUBNET_PALETTE = [
  { hex: "#38bdf8", badge: "border-sky-500/40 bg-sky-500/15 text-sky-300" },
  { hex: "#10b981", badge: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300" },
  { hex: "#a855f7", badge: "border-purple-500/40 bg-purple-500/15 text-purple-300" },
  { hex: "#f59e0b", badge: "border-amber-500/40 bg-amber-500/15 text-amber-300" },
  { hex: "#fb7185", badge: "border-rose-500/40 bg-rose-500/15 text-rose-300" },
  { hex: "#22d3ee", badge: "border-cyan-500/40 bg-cyan-500/15 text-cyan-300" },
];

type VisualCategory =
  | "ROUTER"
  | "SWITCH"
  | "BMC"
  | "HOST"
  | "LINUX_CANDIDATE"
  | "VM"
  | "HUB"
  | "APPLIANCE";

function visualCategoryOf(node: GraphNode): VisualCategory {
  if (node.kind === "VIRTUAL_HUB") return "HUB";
  if (node.kind === "VM" || node.kind === "LXC") return "VM";
  const role = String(node.metadata?.role ?? "");
  const mgmt = String(node.metadata?.manageability ?? "");
  if (node.kind === "ROUTER" || role === "ROUTER") return "ROUTER";
  if (node.kind === "SWITCH" || role === "SWITCH") return "SWITCH";
  if (role === "BMC") return "BMC";
  if (role === "VM_GUEST" || mgmt === "guest") return "VM";
  if (!node.metadata?.unmanaged && (node.kind === "HOST" || node.kind === "HYPERVISOR")) return "HOST";
  if (role === "PVE_HOST" || role === "LINUX_HOST" || mgmt === "agent_eligible") return "LINUX_CANDIDATE";
  return "APPLIANCE";
}

function DeviceCategoryIcon({ cat, size = "md" }: { cat: VisualCategory; size?: "sm" | "md" }) {
  const boxCls = size === "sm" ? "h-5 w-5 rounded" : "h-7 w-7 rounded-md";
  const svgCls = size === "sm" ? "h-3 w-3" : "h-4 w-4";

  switch (cat) {
    case "ROUTER":
      return (
        <span className={clsx("inline-flex shrink-0 items-center justify-center border border-purple-500/45 bg-purple-500/20 text-purple-300", boxCls)}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" className={svgCls}>
            <circle cx="12" cy="12" r="9" />
            <path d="M12 3v5m0 8v5M3 12h5m8 0h5" strokeLinecap="round" />
            <path d="M9.5 6.5 12 9l2.5-2.5M9.5 17.5 12 15l2.5 2.5" strokeLinecap="round" strokeLinejoin="round" />
          </svg>
        </span>
      );
    case "SWITCH":
      return (
        <span className={clsx("inline-flex shrink-0 items-center justify-center border border-cyan-500/45 bg-cyan-500/20 text-cyan-300", boxCls)}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" className={svgCls}>
            <rect x="2.5" y="6" width="19" height="12" rx="2.5" />
            <path d="M7 10h9m-2-2 2 2-2 2M17 14H8m2-2-2 2 2 2" strokeLinecap="round" strokeLinejoin="round" />
          </svg>
        </span>
      );
    case "BMC":
      return (
        <span className={clsx("inline-flex shrink-0 items-center justify-center border border-rose-500/45 bg-rose-500/20 text-rose-300", boxCls)}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" className={svgCls}>
            <path d="M12 3 5 6v5c0 4.5 3 8.2 7 9.5 4-1.3 7-5 7-9.5V6l-7-3Z" strokeLinejoin="round" />
            <circle cx="12" cy="11.5" r="2.2" />
          </svg>
        </span>
      );
    case "HOST":
      return (
        <span className={clsx("inline-flex shrink-0 items-center justify-center border border-emerald-500/45 bg-emerald-500/20 text-emerald-300", boxCls)}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" className={svgCls}>
            <rect x="3" y="4" width="18" height="6.5" rx="1.5" />
            <rect x="3" y="13.5" width="18" height="6.5" rx="1.5" />
            <circle cx="7" cy="7.25" r="1" fill="currentColor" />
            <circle cx="7" cy="16.75" r="1" fill="currentColor" />
          </svg>
        </span>
      );
    case "LINUX_CANDIDATE":
      return (
        <span className={clsx("inline-flex shrink-0 items-center justify-center border border-amber-500/45 bg-amber-500/15 text-amber-300", boxCls)}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" className={svgCls}>
            <rect x="3" y="5" width="14" height="14" rx="2" />
            <path d="M19 9v6m-3-3h6" strokeLinecap="round" />
          </svg>
        </span>
      );
    case "VM":
      return (
        <span className={clsx("inline-flex shrink-0 items-center justify-center border border-blue-500/45 bg-blue-500/20 text-blue-300", boxCls)}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" className={svgCls}>
            <path d="M12 3 4 7.5v9L12 21l8-4.5v-9L12 3Z" strokeLinejoin="round" />
            <path d="M12 12 4 7.5M12 12l8-4.5M12 12v9" strokeLinejoin="round" />
          </svg>
        </span>
      );
    default:
      return (
        <span className={clsx("inline-flex shrink-0 items-center justify-center border border-zinc-700 bg-zinc-800 text-zinc-300", boxCls)}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" className={svgCls}>
            <rect x="4" y="4" width="16" height="16" rx="3" />
            <circle cx="12" cy="12" r="2.5" />
          </svg>
        </span>
      );
  }
}

function roleDisplay(node: GraphNode): { label: string; tone: string } {
  const role = String(node.metadata?.role ?? "");
  const mgmt = String(node.metadata?.manageability ?? "");
  if (node.kind === "ROUTER" || role === "ROUTER") {
    return { label: "路由器 / 网关", tone: "border-purple-500/40 bg-purple-500/15 text-purple-300" };
  }
  if (node.kind === "SWITCH" || role === "SWITCH") {
    return { label: "物理交换机", tone: "border-cyan-500/40 bg-cyan-500/15 text-cyan-300" };
  }
  if (role === "BMC") {
    return { label: "BMC 带外口", tone: "border-rose-500/40 bg-rose-500/15 text-rose-300" };
  }
  if (node.kind === "VM" || node.kind === "LXC" || role === "VM_GUEST" || mgmt === "guest") {
    return { label: node.kind === "LXC" ? "LXC 容器" : "虚拟机 / 虚机 MAC", tone: "border-blue-500/40 bg-blue-500/15 text-blue-300" };
  }
  if (role === "PVE_HOST" || role === "LINUX_HOST" || mgmt === "agent_eligible") {
    return { label: "可纳管 Linux", tone: "border-amber-500/40 bg-amber-500/15 text-amber-300" };
  }
  if (role === "WINDOWS_HOST") {
    return { label: "Windows 主机", tone: "border-blue-500/40 bg-blue-500/15 text-blue-300" };
  }
  if (mgmt === "appliance" || role === "APPLIANCE") {
    return { label: "闭源设备", tone: "border-amber-500/40 bg-amber-500/15 text-amber-300" };
  }
  return { label: "已纳管服务器", tone: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300" };
}

function ipMatchesCIDR(ip: string, cidr: string): boolean {
  const cleanIP = ip.trim();
  const slash = cidr.indexOf("/");
  if (slash <= 0) return false;
  const netStr = cidr.slice(0, slash).trim();
  const prefixLen = Number(cidr.slice(slash + 1));
  if (!Number.isInteger(prefixLen) || prefixLen < 0) return false;

  const parseV4 = (s: string): number | null => {
    const parts = s.split(".");
    if (parts.length !== 4) return null;
    let out = 0;
    for (const p of parts) {
      const n = Number(p);
      if (!Number.isInteger(n) || n < 0 || n > 255) return null;
      out = (out << 8) | n;
    }
    return out >>> 0;
  };

  const ipV4 = parseV4(cleanIP);
  const netV4 = parseV4(netStr);
  if (ipV4 !== null && netV4 !== null && prefixLen <= 32) {
    const mask = prefixLen === 0 ? 0 : (0xffffffff << (32 - prefixLen)) >>> 0;
    return (ipV4 & mask) === (netV4 & mask);
  }
  // Basic IPv6 prefix fallback comparison
  if (cleanIP.includes(":") && netStr.includes(":")) {
    const bareNet = netStr.replace(/::.*$/, "");
    return bareNet !== "" && cleanIP.toLowerCase().startsWith(bareNet.toLowerCase());
  }
  return false;
}

function ipInBranch(node: GraphNode, branchCidr: string): string {
  const ips = Array.isArray(node.metadata?.ips) ? (node.metadata?.ips as string[]) : [];
  const match = ips.find((ip) => ipMatchesCIDR(ip, branchCidr));
  if (match) return match;
  if (typeof node.metadata?.ip === "string" && ipMatchesCIDR(node.metadata.ip, branchCidr)) {
    return node.metadata.ip;
  }
  if (typeof node.metadata?.ip === "string") return node.metadata.ip;
  return ips[0] ?? node.name;
}

interface TreeCardPos {
  instanceKey: string;
  x: number;
  y: number;
  w: number;
  h: number;
  node: GraphNode;
  accentHex: string;
  branchCidr: string;
  branchIP: string;
  subnets: string[];
  guestCount: number;
  isChildGuest?: boolean;
}

interface TreeWire {
  id: string;
  fromId: string;
  toId: string;
  path: string;
  color: string;
  dashed?: boolean;
}

export function ClusterTopologyView({ onSelectNode }: ClusterTopologyViewProps) {
  const [data, setData] = useState<ClusterTopologyResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [showVMGuests, setShowVMGuests] = useState(true);
  const [actionNode, setActionNode] = useState<GraphNode | null>(null);
  const [rfUser, setRfUser] = useState("admin");
  const [rfPass, setRfPass] = useState("");
  const [snmpComm, setSnmpComm] = useState("public");
  const [probing, setProbing] = useState(false);

  // 设备遥测采集请求跟踪：seq 单调递增 + 目标设备 ID + AbortController。
  // 弹窗关闭 / 切换设备 / 组件卸载时中止 in-flight 请求，并防止迟到响应
  // 把设备 A 的遥测写进设备 B 的弹窗（串台）。
  const probeSeqRef = useRef(0);
  const probeReqRef = useRef<{ seq: number; nodeId: string; controller: AbortController } | null>(null);

  const abortApplianceProbe = useCallback(() => {
    probeReqRef.current?.controller.abort();
    probeReqRef.current = null;
  }, []);

  // 卸载时中止 in-flight 采集请求
  useEffect(() => abortApplianceProbe, [abortApplianceProbe]);

  const openActionNode = useCallback(
    (node: GraphNode) => {
      abortApplianceProbe();
      setActionNode(node);
    },
    [abortApplianceProbe]
  );

  const closeActionNode = useCallback(() => {
    abortApplianceProbe();
    setActionNode(null);
  }, [abortApplianceProbe]);

  const probeAppliance = async (targetNode: GraphNode, targetIP: string, protocol: "redfish" | "snmp") => {
    // 中止上一次 in-flight 采集，并登记本次请求（seq + 目标设备 + controller）
    probeReqRef.current?.controller.abort();
    const seq = ++probeSeqRef.current;
    const controller = new AbortController();
    probeReqRef.current = { seq, nodeId: targetNode.id, controller };
    setProbing(true);
    try {
      const resp = await fetch("/api/v1/appliances/probe", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          target_ip: targetIP,
          protocol,
          username: rfUser,
          password: rfPass,
          community: snmpComm,
        }),
        signal: controller.signal,
      });
      const res = await resp.json();
      if (!resp.ok || !res.ok) {
        toast.error(res.error || `采集失败 (HTTP ${resp.status})`);
        return;
      }
      toast.success(res.output || "只读采集成功");
      // Update modal & refresh full topology.
      // 仅当弹窗仍停留在请求的目标设备、且仍是最新一次请求时才写回，
      // 防止迟到响应串台进其它设备的弹窗。
      setActionNode((prev) => {
        const current = probeReqRef.current;
        if (!prev || prev.id !== targetNode.id) return prev;
        if (!current || current.seq !== seq || current.nodeId !== targetNode.id) return prev;
        return {
          ...prev,
          metadata: {
            ...prev.metadata,
            appliance_telemetry: res.data,
          },
        };
      });
      await fetchTopo();
    } catch (err) {
      // 主动中止（弹窗关闭 / 切换设备 / 卸载）不视为异常
      if (!isAbortError(err)) toast.error(`采集异常: ${String(err)}`);
    } finally {
      setProbing(false);
    }
  };

  const fetchTopo = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    try {
      const res = await fetch("/api/v1/topology", { signal });
      if (!res.ok) return;
      const json: ClusterTopologyResponse = await res.json();
      setData(json);
    } catch {
      // ignore transient error（含组件卸载 / 依赖变化时的 AbortError）
    } finally {
      setLoading(false);
    }
  }, []);

  const { containerRef, isDragging, dragHandlers } = useDragScroll<HTMLDivElement>(true);

  // 周期轮询：usePolling 管理 hidden 暂停 / 卸载与依赖变化时取消 in-flight 请求
  usePolling(fetchTopo, { intervalMs: 15_000 });

  const tree = useMemo(() => {
    const nodes = data?.nodes ?? [];
    const edges = data?.edges ?? [];
    const nodeMap = Object.fromEntries(nodes.map((n) => [n.id, n]));

    const routersAndSwitches = nodes
      .filter((n) => n.kind === "ROUTER" || n.kind === "SWITCH")
      .sort((a, b) => a.kind.localeCompare(b.kind) || a.name.localeCompare(b.name));

    const subnets = nodes
      .filter((n) => n.kind === "VIRTUAL_HUB")
      .sort((a, b) => {
        const ac = Number(a.metadata?.host_count ?? 0);
        const bc = Number(b.metadata?.host_count ?? 0);
        if (ac !== bc) return bc - ac;
        return a.name.localeCompare(b.name);
      });

    const subnetColorIdx: Record<string, number> = {};
    subnets.forEach((s, i) => {
      subnetColorIdx[s.id] = i % SUBNET_PALETTE.length;
    });

    const guestsByHost: Record<string, GraphNode[]> = {};
    for (const e of edges) {
      const child = nodeMap[e.to];
      if (e.relation === "CONTAINS" && child && (child.kind === "VM" || child.kind === "LXC")) {
        guestsByHost[e.from] = guestsByHost[e.from] || [];
        guestsByHost[e.from].push(child);
      }
    }
    for (const hid of Object.keys(guestsByHost)) {
      guestsByHost[hid].sort((a, b) =>
        String(a.metadata?.vmid ?? a.name).localeCompare(String(b.metadata?.vmid ?? b.name), undefined, { numeric: true })
      );
    }

    const nodeSubnets: Record<string, string[]> = {};
    for (const e of edges) {
      const targetHub =
        nodeMap[e.to]?.kind === "VIRTUAL_HUB"
          ? e.to
          : nodeMap[e.from]?.kind === "VIRTUAL_HUB"
            ? e.from
            : null;
      const leaf = targetHub === e.to ? e.from : targetHub === e.from ? e.to : null;
      if (targetHub && leaf && nodeMap[leaf]?.kind !== "ROUTER" && nodeMap[leaf]?.kind !== "SWITCH") {
        nodeSubnets[leaf] = nodeSubnets[leaf] || [];
        if (!nodeSubnets[leaf].includes(targetHub)) nodeSubnets[leaf].push(targetHub);
      }
    }

    const branchLeaves: Record<string, GraphNode[]> = {};
    subnets.forEach((s) => {
      branchLeaves[s.id] = [];
    });

    const leafNodes = nodes.filter((n) => {
      if (
        n.kind === "ROUTER" ||
        n.kind === "SWITCH" ||
        n.kind === "VIRTUAL_HUB" ||
        n.kind === "VM" ||
        n.kind === "LXC"
      ) {
        return false;
      }
      if (!showVMGuests && n.metadata?.role === "VM_GUEST") return false;
      return true;
    });

    const UNGROUPED_HUB_ID = "__ungrouped__";
    const isolatedLeaves: GraphNode[] = [];

    for (const leaf of leafNodes) {
      const hubs = nodeSubnets[leaf.id] ?? [];
      if (hubs.length === 0) {
        isolatedLeaves.push(leaf);
        continue;
      }
      for (const hubId of hubs) {
        if (branchLeaves[hubId]) {
          branchLeaves[hubId].push(leaf);
        }
      }
    }
    if (isolatedLeaves.length > 0) {
      const isolatedHub: GraphNode = {
        id: UNGROUPED_HUB_ID,
        kind: "VIRTUAL_HUB",
        name: "独立网段 / 未归属",
        status: "unknown",
        metadata: { cidr: "" },
      };
      subnets.push(isolatedHub);
      subnetColorIdx[UNGROUPED_HUB_ID] = subnets.length % SUBNET_PALETTE.length;
      branchLeaves[UNGROUPED_HUB_ID] = isolatedLeaves;
    }

    for (const hubId of Object.keys(branchLeaves)) {
      branchLeaves[hubId].sort((a, b) => {
        const ua = a.metadata?.unmanaged ? 1 : 0;
        const ub = b.metadata?.unmanaged ? 1 : 0;
        if (ua !== ub) return ua - ub;
        return a.name.localeCompare(b.name, undefined, { numeric: true });
      });
    }

    const padX = 36;
    const topY = 30;
    const hubCardW = 224;
    const hubCardH = 54;
    const leafW = 222;
    const leafH = 68;
    const guestW = 196;
    const guestH = 38;
    const guestIndent = 26;
    const spineOffset = 22;
    const leafColGap = 16;
    const leafRowGap = 14;
    const branchGap = 32;

    const cards: TreeCardPos[] = [];
    const cardById: Record<string, TreeCardPos> = {};
    const wires: TreeWire[] = [];

    const activeBranches = subnets.filter(
      (s) => (branchLeaves[s.id]?.length ?? 0) > 0 || routersAndSwitches.length === 0
    );
    const branchCols = activeBranches.map((hub) => {
      const leaves = branchLeaves[hub.id] ?? [];
      const subCols = leaves.length >= 5 ? 2 : 1;
      const colW = Math.max(hubCardW, spineOffset + subCols * leafW + (subCols - 1) * leafColGap);
      return { hub, leaves, subCols, colW };
    });

    const totalBranchesW =
      branchCols.reduce((sum, b) => sum + b.colW, 0) + Math.max(0, branchCols.length - 1) * branchGap;
    const infraCardW = 216;
    const infraCardH = 58;
    const infraGap = 24;
    const totalInfraW =
      routersAndSwitches.length * infraCardW + Math.max(0, routersAndSwitches.length - 1) * infraGap;

    const totalW = Math.max(780, totalBranchesW, totalInfraW) + padX * 2;
    const infraY = topY;
    const hasInfra = routersAndSwitches.length > 0;
    const branchY = hasInfra ? infraY + infraCardH + 64 : topY;
    const leafStartY = branchY + hubCardH + 34;

    if (hasInfra) {
      const x0 = Math.round((totalW - totalInfraW) / 2);
      routersAndSwitches.forEach((n, idx) => {
        const c: TreeCardPos = {
          instanceKey: `infra:${n.id}`,
          x: x0 + idx * (infraCardW + infraGap),
          y: infraY,
          w: infraCardW,
          h: infraCardH,
          node: n,
          accentHex: n.kind === "ROUTER" ? "#a855f7" : "#22d3ee",
          branchCidr: "",
          branchIP: n.name,
          subnets: [],
          guestCount: 0,
        };
        cards.push(c);
        cardById[n.id] = c;
      });
    }

    let curX = Math.round((totalW - totalBranchesW) / 2);
    let maxY = branchY + hubCardH + 40;

    for (const b of branchCols) {
      const color = SUBNET_PALETTE[subnetColorIdx[b.hub.id] ?? 0].hex;
      const hubX = curX + Math.round((b.colW - hubCardW) / 2);
      const hubCard: TreeCardPos = {
        instanceKey: `hub:${b.hub.id}`,
        x: hubX,
        y: branchY,
        w: hubCardW,
        h: hubCardH,
        node: b.hub,
        accentHex: color,
        branchCidr: b.hub.name,
        branchIP: b.hub.name,
        subnets: [b.hub.name],
        guestCount: 0,
      };
      cards.push(hubCard);
      cardById[b.hub.id] = hubCard;

      const spineX = curX + 8;
      const colBottomY = new Array<number>(b.subCols).fill(leafStartY);

      b.leaves.forEach((leaf, idx) => {
        const c = idx % b.subCols;
        const guests = guestsByHost[leaf.id] ?? [];
        const lx = curX + spineOffset + c * (leafW + leafColGap);
        const ly = colBottomY[c];
        const leafSubnets = (nodeSubnets[leaf.id] ?? []).map((sid) => nodeMap[sid]?.name).filter(Boolean);

        const card: TreeCardPos = {
          instanceKey: `${b.hub.id}:${leaf.id}`,
          x: lx,
          y: ly,
          w: leafW,
          h: leafH,
          node: leaf,
          accentHex: color,
          branchCidr: b.hub.name,
          branchIP: ipInBranch(leaf, b.hub.name),
          subnets: leafSubnets,
          guestCount: guests.length,
        };
        cards.push(card);
        if (!cardById[leaf.id]) {
          cardById[leaf.id] = card;
        }

        const leafCenterY = ly + leafH / 2;
        const spurPts: Array<[number, number]> =
          c === 0
            ? [
                [hubX + 24, branchY + hubCardH],
                [hubX + 24, branchY + hubCardH + 16],
                [spineX, branchY + hubCardH + 16],
                [spineX, leafCenterY],
                [lx, leafCenterY],
              ]
            : [
                [hubX + hubCardW - 24, branchY + hubCardH],
                [hubX + hubCardW - 24, branchY + hubCardH + 16],
                [lx - 8, branchY + hubCardH + 16],
                [lx - 8, leafCenterY],
                [lx, leafCenterY],
              ];

        wires.push({
          id: `tree:${b.hub.id}->${leaf.id}`,
          fromId: b.hub.id,
          toId: leaf.id,
          color,
          dashed: Boolean(leaf.metadata?.unmanaged),
          path: pcbMiterPath(spurPts, 6),
        });

        let nextY = ly + leafH;
        // Render child VM / LXC cards as indented tree leaves wired under their parent Hypervisor!
        if (showVMGuests && guests.length > 0) {
          const childSpineX = lx + 12;
          const childX = lx + guestIndent;
          guests.forEach((guest, gIdx) => {
            const gy = nextY + 8 + gIdx * (guestH + 6);
            const gCard: TreeCardPos = {
              instanceKey: `${b.hub.id}:${leaf.id}:guest:${guest.id}`,
              x: childX,
              y: gy,
              w: guestW,
              h: guestH,
              node: guest,
              accentHex: "#60a5fa",
              branchCidr: b.hub.name,
              branchIP: "",
              subnets: [],
              guestCount: 0,
              isChildGuest: true,
            };
            cards.push(gCard);
            const gMidY = gy + guestH / 2;
            wires.push({
              id: `guest-tree:${b.hub.id}:${leaf.id}->${guest.id}`,
              fromId: leaf.id,
              toId: guest.id,
              color: "#60a5fa",
              dashed: true,
              path: pcbMiterPath(
                [
                  [childSpineX, ly + leafH],
                  [childSpineX, gMidY],
                  [childX, gMidY],
                ],
                4
              ),
            });
            if (gy + guestH > nextY) nextY = gy + guestH;
          });
        }

        colBottomY[c] = nextY + leafRowGap;
        if (nextY > maxY) maxY = nextY;
      });

      curX += b.colW + branchGap;
    }

    if (hasInfra) {
      let wireIdx = 0;
      for (const e of edges) {
        const fromCard = cardById[e.from];
        const toCard = cardById[e.to];
        if (!fromCard || !toCard) continue;
        const isInfraFrom = fromCard.node.kind === "ROUTER" || fromCard.node.kind === "SWITCH";
        const isInfraTo = toCard.node.kind === "ROUTER" || toCard.node.kind === "SWITCH";
        if (!isInfraFrom && !isInfraTo) continue;

        const top = isInfraFrom ? fromCard : toCard;
        const bot = isInfraFrom ? toCard : fromCard;
        const laneY = infraY + infraCardH + 18 + (wireIdx % 5) * 9;
        wireIdx++;
        wires.push({
          id: `infra:${e.id}`,
          fromId: top.node.id,
          toId: bot.node.id,
          color: top.accentHex,
          path: pcbMiterPath(
            [
              [top.x + top.w / 2, top.y + top.h],
              [top.x + top.w / 2, laneY],
              [bot.x + bot.w / 2, laneY],
              [bot.x + bot.w / 2, bot.y],
            ],
            7
          ),
        });
      }
    }

    const managedCount = leafNodes.filter((n) => !n.metadata?.unmanaged).length;
    const unmanagedCount = leafNodes.filter((n) => Boolean(n.metadata?.unmanaged)).length;
    const guestTotal = Object.values(guestsByHost).reduce((s, list) => s + list.length, 0);

    return {
      width: totalW,
      height: maxY + 32,
      cards,
      wires,
      subnets,
      subnetColorIdx,
      routersAndSwitches,
      managedCount,
      unmanagedCount,
      guestTotal,
    };
  }, [data, showVMGuests]);

  return (
    <div className="space-y-4">
      {/* Summary & Controls Strip */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-4 py-2.5">
        <div className="flex flex-wrap items-center gap-4 text-xs text-zinc-300">
          <span className="inline-flex items-center gap-1.5">
            <RouterIcon className="h-3.5 w-3.5 text-purple-400" />
            路由/交换核心：{tree.routersAndSwitches.length}
          </span>
          <span className="inline-flex items-center gap-1.5">
            <Network className="h-3.5 w-3.5 text-sky-400" />
            网段分支：{tree.subnets.length}
          </span>
          <span className="inline-flex items-center gap-1.5">
            <Server className="h-3.5 w-3.5 text-emerald-400" />
            已纳管主机：{tree.managedCount}
          </span>
          <span className="inline-flex items-center gap-1.5">
            <Sparkles className="h-3.5 w-3.5 text-amber-400" />
            探测设备：{tree.unmanagedCount}
          </span>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => setShowVMGuests((v) => !v)}
            className={clsx(
              "bp-btn rounded-lg border px-2.5 py-1.5 text-xs",
              showVMGuests
                ? "border-blue-500/40 bg-blue-500/10 text-blue-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-400"
            )}
          >
            {showVMGuests ? `已展开虚机/LXC (${tree.guestTotal})` : `显示虚机/LXC (${tree.guestTotal})`}
          </button>
          <button
            type="button"
            onClick={() => void fetchTopo()}
            disabled={loading}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            刷新探测
          </button>
        </div>
      </div>

      {/* Device Icon Legend + Subnet Color Legend */}
      <div className="flex flex-wrap items-center justify-between gap-3 px-1 text-[13px] text-zinc-400">
        <div className="flex flex-wrap items-center gap-3">
          <span className="text-zinc-500">设备图标：</span>
          <span className="inline-flex items-center gap-1.5"><DeviceCategoryIcon cat="ROUTER" size="sm" />路由器</span>
          <span className="inline-flex items-center gap-1.5"><DeviceCategoryIcon cat="SWITCH" size="sm" />交换机</span>
          <span className="inline-flex items-center gap-1.5"><DeviceCategoryIcon cat="BMC" size="sm" />BMC 带外</span>
          <span className="inline-flex items-center gap-1.5"><DeviceCategoryIcon cat="HOST" size="sm" />已纳管主机</span>
          <span className="inline-flex items-center gap-1.5"><DeviceCategoryIcon cat="LINUX_CANDIDATE" size="sm" />可纳管 Linux</span>
          <span className="inline-flex items-center gap-1.5"><DeviceCategoryIcon cat="VM" size="sm" />虚拟机 / LXC</span>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <span className="text-zinc-500">网段色标：</span>
          {tree.subnets.map((s) => {
            const palette = SUBNET_PALETTE[tree.subnetColorIdx[s.id] ?? 0];
            return (
              <span
                key={s.id}
                className={clsx("inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 font-mono", palette.badge)}
              >
                <span className="h-2 w-2 rounded-full" style={{ backgroundColor: palette.hex }} />
                {s.name}
              </span>
            );
          })}
          <span className="ml-1 text-zinc-500">· 按住左键拖拽画布可平移</span>
        </div>
      </div>

      {/* Orthogonal Network Tree Canvas */}
      {loading && !data ? (
        <div
          className="max-h-[calc(100vh-225px)] overflow-hidden rounded-xl border border-zinc-800/90 bg-zinc-950"
          style={{
            backgroundImage: "radial-gradient(rgba(161, 161, 170, 0.14) 1px, transparent 1px)",
            backgroundSize: "20px 20px",
            minHeight: "540px",
          }}
          aria-hidden
        >
          <div className="space-y-4 p-6">
            <div className="flex justify-center gap-3">
              <SkeletonBlock className="h-12 w-44 rounded-lg" />
            </div>
            <div className="flex justify-center gap-3">
              {Array.from({ length: 4 }, (_, i) => (
                <SkeletonBlock key={i} className="h-12 w-40 rounded-lg" />
              ))}
            </div>
            <div className="grid grid-cols-2 gap-3 md:grid-cols-4 xl:grid-cols-6">
              {Array.from({ length: 12 }, (_, i) => (
                <SkeletonBlock key={i} className="h-14 rounded-lg" />
              ))}
            </div>
            <div className="flex justify-center gap-10 pt-4">
              <SkeletonBlock className="h-3 w-64 rounded-full" />
            </div>
          </div>
        </div>
      ) : (
      <div
        ref={containerRef}
        {...dragHandlers}
        onClick={() => setSelectedId(null)}
        className={clsx(
          "max-h-[calc(100vh-225px)] overflow-auto rounded-xl border border-zinc-800/90 bg-zinc-950",
          isDragging ? "cursor-grabbing select-none" : "cursor-grab"
        )}
        style={{
          backgroundImage: "radial-gradient(rgba(161, 161, 170, 0.14) 1px, transparent 1px)",
          backgroundSize: "20px 20px",
          minHeight: "540px",
        }}
      >
        <div className="relative mx-auto" style={{ width: tree.width, height: tree.height }}>
          <svg className="pointer-events-none absolute inset-0" width={tree.width} height={tree.height}>
            {tree.wires.map((w) => {
              const active = selectedId === null || w.fromId === selectedId || w.toId === selectedId;
              return (
                <path
                  key={w.id}
                  d={w.path}
                  fill="none"
                  stroke={w.color}
                  strokeWidth={selectedId && active ? 2.2 : 1.5}
                  strokeDasharray={w.dashed ? "4 3" : undefined}
                  opacity={active ? 0.8 : 0.14}
                  strokeLinecap="round"
                  strokeLinejoin="round"
                />
              );
            })}
          </svg>

          {tree.cards.map(({ instanceKey, x, y, w, h, node, accentHex, branchIP, subnets, guestCount, isChildGuest }) => {
            const cat = visualCategoryOf(node);
            const isInfra = node.kind === "ROUTER" || node.kind === "SWITCH";
            const isHub = node.kind === "VIRTUAL_HUB";
            const isUnmanaged = Boolean(node.metadata?.unmanaged);
            const mgmt = String(node.metadata?.manageability ?? "");
            const roleInfo = roleDisplay(node);
            const selected = selectedId === node.id;
            const canEnroll = isUnmanaged && mgmt === "agent_eligible";
            const isAppliance = isInfra || (isUnmanaged && mgmt === "appliance");
            const isMultiIP = subnets.length > 1;

            if (isChildGuest) {
              const guestIP = typeof node.metadata?.ip === "string" ? node.metadata.ip : "";
              return (
                <div
                  key={instanceKey}
                  title={guestIP ? `${node.name} · ${guestIP}` : node.name}
                  onClick={(e) => {
                    e.stopPropagation();
                    setSelectedId((prev) => (prev === node.id ? null : node.id));
                  }}
                  style={{ left: x, top: y, width: w, height: h }}
                  className={clsx(
                    "bp-btn absolute flex cursor-pointer items-center justify-between gap-2 rounded-md border border-blue-500/30 bg-blue-950/20 px-2 text-xs text-zinc-200 select-none hover:border-blue-400/60",
                    selected && "ring-1 ring-blue-400"
                  )}
                >
                  <div className="flex min-w-0 items-center gap-1.5">
                    <DeviceCategoryIcon cat="VM" size="sm" />
                    <div className="min-w-0">
                      <div className="truncate font-mono text-[13px] font-medium leading-tight text-blue-100">
                        {node.name}
                      </div>
                      {guestIP && (
                        <div className="truncate font-mono text-xs leading-tight text-zinc-400">
                          {guestIP}
                        </div>
                      )}
                    </div>
                  </div>
                  <span className="shrink-0 rounded bg-blue-500/15 px-1 py-0.5 font-mono text-xs text-blue-300">
                    {node.kind} {String(node.metadata?.vmid ?? "")}
                  </span>
                </div>
              );
            }

            return (
              <div
                key={instanceKey}
                onClick={(e) => {
                  e.stopPropagation();
                  if (!isInfra && !isHub && !isUnmanaged) {
                    onSelectNode(node.id);
                    return;
                  }
                  setSelectedId((prev) => (prev === node.id ? null : node.id));
                  if (isUnmanaged || isInfra) {
                    openActionNode(node);
                  }
                }}
                style={{
                  left: x,
                  top: y,
                  width: w,
                  height: h,
                  borderColor: selected ? "#60a5fa" : isHub || isInfra ? `${accentHex}88` : undefined,
                  borderLeftWidth: !isHub && !isInfra ? "3px" : undefined,
                  borderLeftColor: !isHub && !isInfra ? accentHex : undefined,
                }}
                className={clsx(
                  "bp-btn absolute flex cursor-pointer flex-col justify-between rounded-lg border px-2.5 py-1.5 select-none",
                  isHub
                    ? "bg-zinc-900/95 text-zinc-100"
                    : isInfra
                      ? "bg-zinc-900 text-zinc-100"
                      : isUnmanaged
                        ? "border-zinc-800/90 bg-zinc-950/90 text-zinc-200 hover:border-zinc-600"
                        : "border-zinc-800 bg-zinc-900/90 text-zinc-100 hover:border-zinc-600",
                  selected && "ring-2 ring-blue-400/80"
                )}
              >
                <div className="flex items-center justify-between gap-2">
                  <div className="flex min-w-0 items-center gap-2">
                    {isHub ? (
                      <span className="h-3 w-3 shrink-0 rounded-full" style={{ backgroundColor: accentHex }} />
                    ) : (
                      <DeviceCategoryIcon cat={cat} size="sm" />
                    )}
                    <span className="truncate text-xs font-semibold">{node.name}</span>
                  </div>

                  {isUnmanaged || isInfra ? (
                    <span className={clsx("shrink-0 rounded border px-1 py-0.5 text-xs", roleInfo.tone)}>
                      {roleInfo.label}
                    </span>
                  ) : isHub ? (
                    <span className="shrink-0 font-mono text-xs text-zinc-400">VLAN/子网</span>
                  ) : isMultiIP ? (
                    <span
                      title={`多网卡镜像 (${subnets.join(", ")})`}
                      className="shrink-0 rounded border border-indigo-500/40 bg-indigo-500/15 px-1 py-0.5 text-xs font-medium text-indigo-300"
                    >
                      多IP×{subnets.length}
                    </span>
                  ) : (
                    <span className="shrink-0 font-mono text-xs text-zinc-400">
                      {String(node.metadata?.arch ?? "")}
                    </span>
                  )}
                </div>

                {!isHub && !isInfra && !isUnmanaged && (
                  <div className="flex items-center justify-between gap-1 text-xs text-zinc-400 tabular-nums">
                    <span className="truncate font-mono text-zinc-300">{branchIP}</span>
                    <div className="flex shrink-0 items-center gap-1">
                      {guestCount > 0 && (
                        <span className="rounded bg-blue-500/15 px-1 text-xs text-blue-300">
                          {guestCount} 虚机/LXC
                        </span>
                      )}
                      {isMultiIP && (
                        <div className="flex items-center gap-0.5">
                          {subnets.map((sn) => {
                            const hubMatch = tree.subnets.find((s) => s.name === sn);
                            const pal = SUBNET_PALETTE[hubMatch ? (tree.subnetColorIdx[hubMatch.id] ?? 0) : 0];
                            return (
                              <span
                                key={sn}
                                title={sn}
                                className="h-2 w-2 rounded-full"
                                style={{ backgroundColor: pal.hex }}
                              />
                            );
                          })}
                        </div>
                      )}
                    </div>
                  </div>
                )}

                {isHub && (
                  <div className="text-xs text-zinc-400 tabular-nums">
                    {node.metadata?.discovered ? "ARP 探测网段" : `${String(node.metadata?.host_count ?? 0)} 台直连主机`}
                  </div>
                )}

                {(isUnmanaged || isInfra) && (
                  <div className="flex items-center justify-between gap-1.5 text-xs text-zinc-400 tabular-nums">
                    {(() => {
                      const ap = node.metadata?.appliance_telemetry as Record<string, any> | undefined;
                      const rf = ap?.redfish as Record<string, any> | undefined;
                      const snmp = ap?.snmp as Record<string, any> | undefined;
                      const summary = rf
                        ? `${String(rf.model || rf.manufacturer || "BMC")} · ${rf.power_watts ? `${rf.power_watts}W` : String(rf.power_state || "OK")}`
                        : snmp
                          ? `${String(snmp.sys_name || "Switch")} · ${String(snmp.ports_up ?? 0)}/${String(snmp.ports_total ?? 0)} Up`
                          : String(node.metadata?.vendor || node.metadata?.mac || node.metadata?.mgmt_ip || "未知厂商");
                      return (
                        <span className={clsx("truncate font-mono", (rf || snmp) && "text-cyan-300")}>
                          {summary}
                        </span>
                      );
                    })()}
                    {canEnroll ? (
                      <button
                        type="button"
                        onClick={(e) => {
                          e.stopPropagation();
                          openActionNode(node);
                        }}
                        className="shrink-0 rounded bg-emerald-500/20 px-1.5 py-0.5 text-xs font-medium text-emerald-300 hover:bg-emerald-500/30"
                      >
                        纳管
                      </button>
                    ) : (
                      <button
                        type="button"
                        onClick={(e) => {
                          e.stopPropagation();
                          openActionNode(node);
                        }}
                        className="shrink-0 rounded bg-zinc-800 px-1.5 py-0.5 text-xs text-zinc-300 hover:bg-zinc-700"
                      >
                        {isAppliance ? "闭源/只读" : "详情"}
                      </button>
                    )}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </div>
      )}

      {/* Device Inspection & Enroll / Closed-Source Appliance Modal */}
      {actionNode && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4"
          onClick={closeActionNode}
        >
          <div
            className="bp-modal w-full max-w-lg rounded-xl border border-zinc-800 bg-zinc-900 p-5 shadow-2xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="flex items-start justify-between gap-3 border-b border-zinc-800 pb-3">
              <div className="flex items-center gap-3">
                <DeviceCategoryIcon cat={visualCategoryOf(actionNode)} />
                <div>
                  <span className={clsx("rounded border px-1.5 py-0.5 text-xs", roleDisplay(actionNode).tone)}>
                    {roleDisplay(actionNode).label}
                  </span>
                  <h3 className="mt-1 font-mono text-base font-semibold text-zinc-100">
                    {actionNode.name}
                  </h3>
                </div>
              </div>
              <button
                type="button"
                onClick={closeActionNode}
                className="bp-btn rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-100"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="mt-3 space-y-2 text-xs text-zinc-300">
              <div className="grid grid-cols-2 gap-2 rounded-lg border border-zinc-800 bg-zinc-950 p-3">
                <div>
                  <span className="text-zinc-500">MAC 地址：</span>
                  <span className="font-mono">{String(actionNode.metadata?.mac ?? "-")}</span>
                </div>
                <div>
                  <span className="text-zinc-500">硬件/OUI 厂商：</span>
                  <span>{String(actionNode.metadata?.vendor || "未识别")}</span>
                </div>
                <div>
                  <span className="text-zinc-500">开放探测端口：</span>
                  <span className="font-mono">
                    {Array.isArray(actionNode.metadata?.open_ports) && actionNode.metadata.open_ports.length > 0
                      ? actionNode.metadata.open_ports.join(", ")
                      : "无/被防火墙拦截"}
                  </span>
                </div>
                <div>
                  <span className="text-zinc-500">发现来源：</span>
                  <span>
                    {Array.isArray(actionNode.metadata?.seen_by)
                      ? actionNode.metadata.seen_by.join(", ")
                      : String(actionNode.metadata?.source ?? "ARP")}
                  </span>
                </div>
              </div>

              {actionNode.metadata?.manageability === "agent_eligible" ? (
                <div className="pt-1">
                  <EnrollAgentPanel targetLabel={actionNode.name} />
                </div>
              ) : (
                <div className="space-y-3">
                  {/* Live Appliance Telemetry if collected */}
                  {(() => {
                    const ap = actionNode.metadata?.appliance_telemetry as Record<string, any> | undefined;
                    const rf = ap?.redfish as Record<string, any> | undefined;
                    const snmp = ap?.snmp as Record<string, any> | undefined;
                    if (rf) {
                      return (
                        <div className="space-y-1.5 rounded-lg border border-rose-500/30 bg-rose-950/15 p-3 text-[13px]">
                          <div className="font-medium text-rose-300">Redfish 实机遥测</div>
                          <div className="grid grid-cols-2 gap-1.5 text-zinc-300">
                            <div>型号：<span className="font-mono">{String(rf.manufacturer || "")} {String(rf.model || "-")}</span></div>
                            <div>电源：<span className="font-mono">{String(rf.power_state || "-")} · {rf.power_watts ? `${rf.power_watts}W` : "-"}</span></div>
                            <div>序列号：<span className="font-mono">{String(rf.serial_number || "-")}</span></div>
                            <div>BIOS：<span className="font-mono">{String(rf.bios_version || "-")}</span></div>
                          </div>
                          {Array.isArray(rf.temperatures) && rf.temperatures.length > 0 && (
                            <div className="truncate text-xs text-zinc-400">
                              温度：{(rf.temperatures as Array<{ name: string; value: number }>).slice(0, 4).map((t) => `${t.name}=${t.value}°C`).join(" · ")}
                            </div>
                          )}
                        </div>
                      );
                    }
                    if (snmp) {
                      const ifaces = (snmp.interfaces as Array<{ name: string; oper_up: boolean; speed_mbps: number }>) || [];
                      return (
                        <div className="space-y-1.5 rounded-lg border border-cyan-500/30 bg-cyan-950/15 p-3 text-[13px]">
                          <div className="flex items-center justify-between">
                            <span className="font-medium text-cyan-300">SNMPv2c 交换机实测 ({String(snmp.sys_name || actionNode.name)})</span>
                            <span className="font-mono text-zinc-300">{String(snmp.ports_up)}/{String(snmp.ports_total)} Up</span>
                          </div>
                          <div className="truncate text-xs text-zinc-400">{String(snmp.sys_descr || "")}</div>
                          {ifaces.length > 0 && (
                            <div className="max-h-28 overflow-y-auto space-y-0.5 border-t border-zinc-800/80 pt-1.5 font-mono text-xs">
                              {ifaces.slice(0, 20).map((ifc) => (
                                <div key={ifc.name} className="flex justify-between">
                                  <span className="text-zinc-300">{ifc.name}</span>
                                  <span className={ifc.oper_up ? "text-emerald-400" : "text-zinc-500"}>
                                    {ifc.oper_up ? `UP (${ifc.speed_mbps} Mbps)` : "DOWN"}
                                  </span>
                                </div>
                              ))}
                            </div>
                          )}
                        </div>
                      );
                    }
                    return null;
                  })()}

                  {/* Trigger Redfish / SNMP Read-only Probe */}
                  {(actionNode.metadata?.role === "BMC" || actionNode.kind === "SWITCH" || actionNode.kind === "ROUTER") ? (
                    <div className="space-y-2 rounded-lg border border-zinc-800 bg-zinc-950/70 p-3">
                      {(() => {
                        const probeIP = String(actionNode.metadata?.mgmt_ip || actionNode.metadata?.ip || "").trim();
                        const isIB =
                          String(actionNode.metadata?.link_layer ?? "").toLowerCase() === "infiniband" ||
                          actionNode.id.startsWith("switch:ib");

                        if (actionNode.metadata?.role === "BMC") {
                          return (
                            <>
                              <div className="text-xs font-medium text-zinc-200">
                                Redfish 只读采集（经在线节点代理访问 https://{probeIP || actionNode.name}）
                              </div>
                              <div className="grid grid-cols-2 gap-2">
                                <input
                                  type="text"
                                  placeholder="BMC 只读用户名"
                                  value={rfUser}
                                  onChange={(e) => setRfUser(e.target.value)}
                                  className="rounded border border-zinc-700 bg-zinc-900 px-2 py-1 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                                />
                                <input
                                  type="password"
                                  placeholder="BMC 密码"
                                  value={rfPass}
                                  onChange={(e) => setRfPass(e.target.value)}
                                  className="rounded border border-zinc-700 bg-zinc-900 px-2 py-1 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                                />
                              </div>
                              <div className="flex justify-end">
                                <button
                                  type="button"
                                  disabled={probing || !probeIP}
                                  onClick={() => probeAppliance(actionNode, probeIP, "redfish")}
                                  className="bp-btn rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-50"
                                >
                                  {probing ? "采集中..." : "立即采集 Redfish"}
                                </button>
                              </div>
                            </>
                          );
                        }

                        if (isIB) {
                          return (
                            <div className="text-xs text-zinc-400">
                              InfiniBand Subnet Manager 设备通过主机 HCA Sysfs 自动识别，不支持 Ethernet SNMPv2c 采集。
                            </div>
                          );
                        }

                        if (!probeIP) {
                          return (
                            <div className="text-xs text-zinc-400">
                              该交换机未通过 LLDP 通告管理 IP（<code className="font-mono">mgmt_ip</code>），无法发起 SNMP 采集。
                            </div>
                          );
                        }

                        return (
                          <>
                            <div className="text-xs font-medium text-zinc-200">
                              SNMPv2c 只读采集（目标：{probeIP}）
                            </div>
                            <div className="flex items-center gap-2">
                              <input
                                type="text"
                                placeholder="Community (默认 public)"
                                value={snmpComm}
                                onChange={(e) => setSnmpComm(e.target.value)}
                                className="flex-1 rounded border border-zinc-700 bg-zinc-900 px-2 py-1 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                              />
                              <button
                                type="button"
                                disabled={probing}
                                onClick={() => probeAppliance(actionNode, probeIP, "snmp")}
                                className="bp-btn rounded-lg bg-cyan-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-cyan-500 disabled:opacity-50"
                              >
                                {probing ? "采集中..." : "立即采集 SNMP"}
                              </button>
                            </div>
                          </>
                        );
                      })()}
                    </div>
                  ) : (
                    <div className="space-y-2 rounded-lg border border-zinc-800 bg-zinc-950/70 p-3 text-zinc-400">
                      <p className="font-medium text-zinc-200">
                        {actionNode.metadata?.role === "VM_GUEST"
                          ? "该地址属于虚拟化宿主机上的虚机/容器实例，由宿主机 Agent 统一采集。"
                          : "闭源 / 带外网络设备（无法安装自定义 Agent）"}
                      </p>
                      <p>
                        此类设备无需安装 <code className="font-mono">bp-agent</code>，系统已自动将其标记为只读基础设施节点。
                      </p>
                    </div>
                  )}
                </div>
              )}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
