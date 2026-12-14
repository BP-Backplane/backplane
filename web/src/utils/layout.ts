import type {
  GPUDynamicMetric,
  GraphEdge,
  GraphNode,
  NodeLayoutOverride,
  NodeTopologyResponse,
} from "../types/backplane";

export interface PositionedNode {
  node: GraphNode;
  x: number;
  y: number;
  w: number;
  h: number;
  columnIndex: number;
  displayLabel: string;
  heatRatio: number; // 0..1
  gpuMetric?: GPUDynamicMetric;
  attachedChildren: GraphNode[];
}

export type SemanticLinkKind = "pcie" | "nvlink" | "p2p" | "storage" | "virt" | "upi";

export interface RoutedLink {
  id: string;
  edge: GraphEdge;
  kind: SemanticLinkKind;
  label?: string;
  from: PositionedNode;
  to: PositionedNode;
  path: string;
  startDot?: { x: number; y: number };
  endDot?: { x: number; y: number };
}

export interface PCBZone {
  id: string;
  label: string;
  x: number;
  y: number;
  w: number;
  h: number;
  tone: "board" | "baseboard" | "io" | "virt";
}

export interface HCCSFabricBus {
  y: number;
  x1: number;
  x2: number;
  label: string;
  linkCount: number;
  speedGbps: number;
  healthy: boolean;
  drops: Array<{ nodeId: string; x: number; yFrom: number; yTo: number; healthy: boolean }>;
}

export interface TwinLayoutResult {
  architectureMode?: "server" | "apple_soc";
  width: number;
  height: number;
  zones: PCBZone[];
  items: PositionedNode[];
  byId: Record<string, PositionedNode>;
  links: RoutedLink[];
  hccsFabricBus?: HCCSFabricBus;
}

const GPU_W = 196;
const GPU_H = 74;
const GPU_GAP_X = 38;
const GPU_GAP_Y = 90;

/**
 * Converts a polyline into a 45-degree mitered PCB copper trace path.
 */
export function pcbMiterPath(pts: Array<[number, number]>, chamfer = 8): string {
  if (pts.length === 0) return "";
  if (pts.length === 1) return `M ${pts[0][0]} ${pts[0][1]}`;
  if (pts.length === 2) return `M ${pts[0][0]} ${pts[0][1]} L ${pts[1][0]} ${pts[1][1]}`;

  const parts: string[] = [`M ${pts[0][0]} ${pts[0][1]}`];
  for (let i = 1; i < pts.length - 1; i++) {
    const [x0, y0] = pts[i - 1];
    const [x1, y1] = pts[i];
    const [x2, y2] = pts[i + 1];

    const dx1 = x1 - x0;
    const dy1 = y1 - y0;
    const len1 = Math.hypot(dx1, dy1);
    const dx2 = x2 - x1;
    const dy2 = y2 - y1;
    const len2 = Math.hypot(dx2, dy2);

    if (len1 < 1 || len2 < 1) {
      parts.push(`L ${x1} ${y1}`);
      continue;
    }
    const c = Math.min(chamfer, len1 * 0.4, len2 * 0.4);
    const ax = x1 - (dx1 / len1) * c;
    const ay = y1 - (dy1 / len1) * c;
    const bx = x1 + (dx2 / len2) * c;
    const by = y1 + (dy2 / len2) * c;
    parts.push(`L ${ax.toFixed(1)} ${ay.toFixed(1)} L ${bx.toFixed(1)} ${by.toFixed(1)}`);
  }
  const last = pts[pts.length - 1];
  parts.push(`L ${last[0]} ${last[1]}`);
  return parts.join(" ");
}

/**
 * Computes a server-motherboard PCB schematic layout:
 *   Zone 1 (Top):    CPU Sockets (with UPI links) + DIMM Memory Banks
 *   Zone 2 (Middle): GPU/NPU Baseboard (2x4 or 1xN horizontal matrix with 45° NVLink/P2P traces)
 *   Zone 3 (Bottom): I/O Riser & Storage Backplane (NICs, Storage Controllers, Drives, Empty Slots)
 *   Zone 4 (Right):  Hypervisor Guests (VM / LXC)
 */
export function isAppleSocTopology(topo: NodeTopologyResponse): boolean {
  const nodes = topo.graph.nodes ?? [];
  return nodes.some(
    (n) =>
      ((n.kind === "HOST" || n.kind === "HYPERVISOR") &&
        n.metadata?.architecture_mode === "apple_soc") ||
      (n.kind === "CPU_SOCKET" && Boolean(n.metadata?.is_soc))
  );
}

export function computeHardwareTwinLayout(topo: NodeTopologyResponse): TwinLayoutResult {
  if (isAppleSocTopology(topo)) {
    return computeAppleSocLayout(topo);
  }
  const nodes = topo.graph.nodes ?? [];
  const edges = topo.graph.edges ?? [];
  const overrides = topo.layout ?? {};

  const metricByBDF: Record<string, GPUDynamicMetric> = {};
  for (const gm of topo.gpu_metrics ?? []) {
    metricByBDF[gm.bdf.toLowerCase()] = gm;
  }

  const nodeMap: Record<string, GraphNode> = {};
  for (const n of nodes) nodeMap[n.id] = n;

  // Group drives under their storage controller
  const drivesByCtrl: Record<string, GraphNode[]> = {};
  const attachedDriveIDs = new Set<string>();
  for (const e of edges) {
    if (
      e.relation === "CONTAINS" &&
      nodeMap[e.from]?.kind === "STORAGE_CONTROLLER" &&
      nodeMap[e.to]?.kind === "DRIVE"
    ) {
      drivesByCtrl[e.from] = drivesByCtrl[e.from] ?? [];
      drivesByCtrl[e.from].push(nodeMap[e.to]);
      attachedDriveIDs.add(e.to);
    }
  }

  // Map mounted cards -> slot ID & slot -> parent CPU socket ID
  const cardBySlot: Record<string, GraphNode> = {};
  const slotByCard: Record<string, GraphNode> = {};
  for (const e of edges) {
    if (e.relation === "MOUNTED_ON" && nodeMap[e.to]?.kind === "PCIE_SLOT" && nodeMap[e.from]) {
      cardBySlot[e.to] = nodeMap[e.from];
      slotByCard[e.from] = nodeMap[e.to];
    }
  }

  const cpuSockets = nodes.filter((n) => n.kind === "CPU_SOCKET");
  const cpuParentByNode: Record<string, string> = {};
  const switchParentByNode: Record<string, string> = {};
  for (const e of edges) {
    if (e.relation === "CONTAINS" && nodeMap[e.from]?.kind === "CPU_SOCKET") {
      cpuParentByNode[e.to] = e.from;
    }
    if (e.relation === "CONTAINS" && nodeMap[e.from]?.kind === "PCIE_SWITCH") {
      switchParentByNode[e.to] = e.from;
    }
  }

  const cpuForNode = (n: GraphNode): string | undefined => {
    if (cpuParentByNode[n.id]) return cpuParentByNode[n.id];
    const swId = switchParentByNode[n.id];
    if (swId && cpuParentByNode[swId]) return cpuParentByNode[swId];
    const slot = slotByCard[n.id];
    if (slot && cpuParentByNode[slot.id]) return cpuParentByNode[slot.id];
    return cpuSockets.length === 1 ? cpuSockets[0]?.id : undefined;
  };

  const pcieSwitches = nodes.filter((n) => n.kind === "PCIE_SWITCH");
  const nvSwitches = nodes.filter((n) => n.kind === "NVSWITCH");
  const gpus = nodes.filter((n) => n.kind === "GPU");
  const nics = nodes.filter((n) => n.kind === "NIC");
  const ctrls = nodes.filter((n) => n.kind === "STORAGE_CONTROLLER");
  const emptySlots = nodes.filter((n) => n.kind === "PCIE_SLOT" && !cardBySlot[n.id]);
  const dimms = nodes.filter((n) => n.kind === "DIMM_SLOT");
  const guests = nodes.filter((n) => n.kind === "VM" || n.kind === "LXC");
  const standaloneDrives = nodes.filter((n) => n.kind === "DRIVE" && !attachedDriveIDs.has(n.id));

  const items: PositionedNode[] = [];
  const byId: Record<string, PositionedNode> = {};
  const zones: PCBZone[] = [];

  const placeItem = (
    node: GraphNode,
    defaultX: number,
    defaultY: number,
    w: number,
    h: number,
    colIdx: number,
    attachedChildren: GraphNode[] = []
  ) => {
    const ov: NodeLayoutOverride | undefined = overrides[node.id];
    const bdf = String(node.metadata?.bdf ?? node.metadata?.pci_bdf ?? "").toLowerCase();
    const gpuMetric = metricByBDF[bdf];

    let heat = 0;
    if (gpuMetric) {
      heat = Math.max(
        (gpuMetric.util_gpu_pct ?? 0) / 100,
        gpuMetric.mem_total_mb > 0 ? (gpuMetric.mem_used_mb / gpuMetric.mem_total_mb) * 0.65 : 0,
        gpuMetric.temp_c > 30 ? Math.min(1, (gpuMetric.temp_c - 30) / 55) : 0
      );
    }

    const p: PositionedNode = {
      node,
      x: ov ? ov.x : defaultX,
      y: ov ? ov.y : defaultY,
      w,
      h,
      columnIndex: colIdx,
      displayLabel: ov?.label || node.name,
      heatRatio: heat,
      gpuMetric,
      attachedChildren,
    };
    items.push(p);
    byId[node.id] = p;
    return p;
  };

  // --- ZONE 1: CPU Sockets + Flanking Vertical DIMM Memory Banks (Motherboard Blueprint) ---
  const boardX = 28;
  const cpuY = 58;
  const cpuW = 116;
  const cpuH = 104;
  const dimmW = 18;
  const dimmH = 104;
  const dimmGap = 5;
  const dimmStep = dimmW + dimmGap;
  const bankCpuGap = 12;
  const assemblyGap = 36;

  // Partition DIMMs across CPU sockets using CONTAINS edges, Locator hints, or even split
  const sortedDimms = [...dimms].sort((a, b) =>
    a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" })
  );
  const dimmBuckets: GraphNode[][] = cpuSockets.map(() => []);

  const matchCpuIndex = (name: string, count: number): number | null => {
    const trimmed = name.trim();
    // HPE / Lenovo: "PROC 1 DIMM 1A" (1-based) vs "CPU0_DIMM1" (0-based)
    const procMatch = trimmed.match(/\bPROC[\s_-]?(\d+)/i);
    if (procMatch) {
      const n = Number(procMatch[1]) - 1;
      if (n >= 0 && n < count) return n;
    }
    const cpuMatch = trimmed.match(/(?:CPU|SOCKET)[\s_-]?(\d+)/i);
    if (cpuMatch) {
      const n = Number(cpuMatch[1]);
      if (n >= 0 && n < count) return n;
    }
    const pMatch = trimmed.match(/^P(\d+)(?:[_-]|DIMM)/i);
    if (pMatch) {
      const n = Number(pMatch[1]) - 1;
      if (n >= 0 && n < count) return n;
    }
    // Huawei: DIMM000 / DIMM100 (first digit = socket 0/1/...)
    const hwMatch = trimmed.match(/^DIMM(\d)\d{2}$/i);
    if (hwMatch) {
      const n = Number(hwMatch[1]);
      if (n >= 0 && n < count) return n;
    }
    // Dell PowerEdge / Supermicro: A1..A12 -> CPU0, B1..B12 -> CPU1
    const bankMatch = trimmed.match(/^([A-D])\d+$/i);
    if (bankMatch && count >= 2) {
      const code = bankMatch[1].toUpperCase().charCodeAt(0) - 65;
      if (code >= 0 && code < count) return code;
    }
    return null;
  };

  if (cpuSockets.length > 0 && sortedDimms.length > 0) {
    const unmatched: GraphNode[] = [];
    for (const d of sortedDimms) {
      const parentId = cpuParentByNode[d.id];
      if (parentId) {
        const idx = cpuSockets.findIndex((c) => c.id === parentId);
        if (idx >= 0) {
          dimmBuckets[idx].push(d);
          continue;
        }
      }
      const hint = matchCpuIndex(d.name, cpuSockets.length);
      if (hint !== null) {
        dimmBuckets[hint].push(d);
      } else {
        unmatched.push(d);
      }
    }
    unmatched.forEach((d, i) => {
      const idx = Math.floor((i * cpuSockets.length) / unmatched.length);
      dimmBuckets[idx].push(d);
    });
  }

  const cpuItems: PositionedNode[] = [];
  const cpusPerRow = 2;
  const cpuRowGap = 28;
  let assemblyX = boardX + 24;
  let assemblyY = cpuY;
  let maxAssemblyRight = boardX + 24;
  let dimmBottomY = cpuY + cpuH;

  if (cpuSockets.length > 0) {
    cpuSockets.forEach((sock, idx) => {
      const col = idx % cpusPerRow;
      if (col === 0 && idx > 0) {
        assemblyX = boardX + 24;
        assemblyY += cpuH + cpuRowGap;
      }

      const bucket = dimmBuckets[idx] ?? [];
      const leftCount = Math.ceil(bucket.length / 2);
      const rightCount = bucket.length - leftCount;
      const leftBankW = leftCount > 0 ? leftCount * dimmStep - dimmGap : 0;
      const rightBankW = rightCount > 0 ? rightCount * dimmStep - dimmGap : 0;

      // Left vertical DIMM bank
      for (let i = 0; i < leftCount; i++) {
        const dx = assemblyX + i * dimmStep;
        placeItem(bucket[i], dx, assemblyY, dimmW, dimmH, -1);
      }

      // Centered CPU socket
      const cx = assemblyX + leftBankW + (leftCount > 0 ? bankCpuGap : 0);
      cpuItems.push(placeItem(sock, cx, assemblyY, cpuW, cpuH, col));

      // Right vertical DIMM bank
      const rightStartX = cx + cpuW + bankCpuGap;
      for (let i = 0; i < rightCount; i++) {
        const dx = rightStartX + i * dimmStep;
        placeItem(bucket[leftCount + i], dx, assemblyY, dimmW, dimmH, -1);
      }

      const assemblyW =
        leftBankW +
        (leftCount > 0 ? bankCpuGap : 0) +
        cpuW +
        (rightCount > 0 ? bankCpuGap + rightBankW : 0);
      if (assemblyX + assemblyW > maxAssemblyRight) {
        maxAssemblyRight = assemblyX + assemblyW;
      }
      if (assemblyY + cpuH > dimmBottomY) {
        dimmBottomY = assemblyY + cpuH;
      }
      assemblyX += assemblyW + assemblyGap;
    });
  } else if (sortedDimms.length > 0) {
    sortedDimms.forEach((dimm, i) => {
      placeItem(dimm, assemblyX + i * dimmStep, cpuY, dimmW, dimmH, -1);
    });
    maxAssemblyRight = assemblyX + sortedDimms.length * dimmStep;
  }

  const cpuZoneBottom = Math.max(cpuY + cpuH, dimmBottomY) + 22;
  const boardContentRight = Math.max(maxAssemblyRight + 24, boardX + 680);

  zones.push({
    id: "zone-motherboard",
    label: "系统主板",
    x: boardX,
    y: 22,
    w: boardContentRight - boardX,
    h: cpuZoneBottom - 22,
    tone: "board",
  });

  // --- ZONE 1.5: PCIe Switch Fabric Chips (between CPU & Baseboard/Riser) ---
  let curY = cpuZoneBottom + 56;
  const switchItems: PositionedNode[] = [];
  if (pcieSwitches.length > 0) {
    const swW = 186;
    const swH = 44;
    const swGap = 36;
    // Sort switches by owning CPU index, then BDF
    const sortedSwitches = [...pcieSwitches].sort((a, b) => {
      const ca = cpuSockets.findIndex((c) => c.id === cpuParentByNode[a.id]);
      const cb = cpuSockets.findIndex((c) => c.id === cpuParentByNode[b.id]);
      if (ca !== cb) return ca - cb;
      return String(a.metadata?.bdf ?? "").localeCompare(String(b.metadata?.bdf ?? ""));
    });
    const swStartX = boardX + 24;
    sortedSwitches.forEach((sw, idx) => {
      switchItems.push(placeItem(sw, swStartX + idx * (swW + swGap), curY, swW, swH, idx));
    });
    curY += swH + 58;
  }

  // --- ZONE 2: GPU / Accelerator Baseboard (2x4 SXM2 / PCIe Matrix) ---
  const gpuGridPos: Record<string, { row: number; col: number }> = {};

  if (gpus.length > 0) {
    // Group GPUs into 2 balanced rows (4 cols up to 8 GPUs; up to 8 cols for 10-16 GPU servers).
    const perRow =
      gpus.length <= 4 ? gpus.length : gpus.length <= 8 ? 4 : Math.min(8, Math.ceil(gpus.length / 2));
    const numRows = Math.ceil(gpus.length / perRow);

    // Sort GPUs by gpu_index if present, else by BDF
    const sortedGPUs = [...gpus].sort((a, b) => {
      const ia = Number(a.metadata?.gpu_index ?? 999);
      const ib = Number(b.metadata?.gpu_index ?? 999);
      if (ia !== ib) return ia - ib;
      return String(a.metadata?.bdf ?? "").localeCompare(String(b.metadata?.bdf ?? ""));
    });

    const bbX = boardX;
    const bbPadX = 52;
    const bbTopPad = 72; // generous room for top NVLink/PIX skip-trace channels
    const bbBottomPad = 64; // generous room for bottom skip-trace channels
    const gpuStartX = bbX + bbPadX;
    const gpuStartY = curY + bbTopPad;

    sortedGPUs.forEach((gpu, idx) => {
      const row = Math.floor(idx / perRow);
      const col = idx % perRow;
      const gx = gpuStartX + col * (GPU_W + GPU_GAP_X);
      const gy = gpuStartY + row * (GPU_H + GPU_GAP_Y);
      placeItem(gpu, gx, gy, GPU_W, GPU_H, col);
      gpuGridPos[gpu.id] = { row, col };
      if (slotByCard[gpu.id]) byId[slotByCard[gpu.id].id] = byId[gpu.id];
    });

    const bbW = perRow * GPU_W + Math.max(0, perRow - 1) * GPU_GAP_X + bbPadX * 2;
    const bbH = bbTopPad + numRows * GPU_H + Math.max(0, numRows - 1) * GPU_GAP_Y + bbBottomPad;

    zones.push({
      id: "zone-gpu-baseboard",
      label: "加速卡基板",
      x: bbX,
      y: curY,
      w: bbW,
      h: bbH,
      tone: "baseboard",
    });

    // Place NVSwitch chips if present (centered in inter-row channel or below row 0)
    if (nvSwitches.length > 0) {
      const nvW = 148;
      const nvH = 30;
      const nvGap = 16;
      const totalNvW = nvSwitches.length * nvW + (nvSwitches.length - 1) * nvGap;
      const nvX0 = bbX + Math.max(bbPadX, (bbW - totalNvW) / 2);
      const nvY = numRows > 1 ? gpuStartY + GPU_H + Math.max(8, (GPU_GAP_Y - nvH) / 2) : gpuStartY + GPU_H + 10;
      nvSwitches.forEach((nvs, idx) => {
        placeItem(nvs, nvX0 + idx * (nvW + nvGap), nvY, nvW, nvH, idx);
      });
    }

    curY += bbH + 48;
  }

  // --- ZONE 3: I/O Riser & Storage Backplane ---
  const ioCards = [...nics, ...ctrls, ...emptySlots];
  let ioBottomY = curY;
  if (ioCards.length > 0 || standaloneDrives.length > 0) {
    const ioX = boardX;
    const ioCols = 4;
    const ioW = 204;
    const ioGapX = 18;
    const ioStartX = ioX + 22;
    let iy = curY + 38;
    let rowMaxH = 0;

    ioCards.forEach((card, idx) => {
      const col = idx % ioCols;
      if (col === 0 && idx > 0) {
        iy += rowMaxH + 14;
        rowMaxH = 0;
      }
      const drives = drivesByCtrl[card.id] ?? [];
      const h = card.kind === "PCIE_SLOT" ? 42 : drives.length > 0 ? 78 : 58;
      if (h > rowMaxH) rowMaxH = h;
      const p = placeItem(card, ioStartX + col * (ioW + ioGapX), iy, ioW, h, col, drives);
      if (slotByCard[card.id]) byId[slotByCard[card.id].id] = p;
      if (iy + h > ioBottomY) ioBottomY = iy + h;
    });

    if (standaloneDrives.length > 0) {
      let dy = ioBottomY + 14;
      standaloneDrives.forEach((d, idx) => {
        const col = idx % ioCols;
        if (col === 0 && idx > 0) dy += 56;
        placeItem(d, ioStartX + col * (ioW + ioGapX), dy, ioW, 46, col);
        if (dy + 46 > ioBottomY) ioBottomY = dy + 46;
      });
    }

    const ioZoneW = Math.min(ioCols, Math.max(1, ioCards.length)) * ioW + Math.max(0, Math.min(ioCols, ioCards.length) - 1) * ioGapX + 44;
    zones.push({
      id: "zone-io-riser",
      label: "I/O 与存储扩展",
      x: ioX,
      y: curY,
      w: Math.max(460, ioZoneW),
      h: ioBottomY - curY + 18,
      tone: "io",
    });
  }

  // --- Center stacked horizontal motherboard zones relative to the widest board zone ---
  const boardZones = zones.filter((z) => z.id !== "zone-virt");
  const swSpan =
    switchItems.length > 0
      ? switchItems[switchItems.length - 1].x + switchItems[switchItems.length - 1].w - switchItems[0].x
      : 0;
  const widestBoardW = Math.max(
    ...boardZones.map((z) => z.w),
    swSpan > 0 ? swSpan + 48 : 0
  );

  for (const z of boardZones) {
    const dx = Math.round((widestBoardW - z.w) / 2);
    if (dx <= 0) continue;
    const oldLeft = z.x;
    const oldRight = z.x + z.w;
    const oldTop = z.y;
    const oldBottom = z.y + z.h;
    z.x += dx;
    for (const it of items) {
      if (overrides[it.node.id]) continue;
      if (it.x >= oldLeft && it.x + it.w <= oldRight && it.y >= oldTop && it.y + it.h <= oldBottom) {
        it.x += dx;
      }
    }
  }

  if (switchItems.length > 0) {
    const swDx = Math.round((widestBoardW - swSpan) / 2) - 24;
    if (swDx > 0) {
      for (const sw of switchItems) {
        if (!overrides[sw.node.id]) sw.x += swDx;
      }
    }
  }

  // --- ZONE 4: Hypervisor Guests (Right Rail) ---
  const maxBoardRight = zones.reduce((m, z) => Math.max(m, z.x + z.w), 700);
  if (guests.length > 0) {
    const gx = maxBoardRight + 32;
    let gy = 56;
    guests.forEach((g) => {
      placeItem(g, gx + 16, gy, 210, 52, -1);
      gy += 64;
    });
    zones.push({
      id: "zone-virt",
      label: "虚拟实例",
      x: gx,
      y: 22,
      w: 242,
      h: Math.max(120, gy - 22 + 8),
      tone: "virt",
    });
  }

  // --- ROUTING: Real PCB 45° Mitered Traces ---
  const links: RoutedLink[] = [];

  // 1. CPU-to-CPU Interconnect: render only when the backend reported actual CPU PEER_LINK edges.
  const peerEdges = edges.filter((e) => e.relation === "PEER_LINK");
  for (const edge of peerEdges) {
    const a = byId[edge.from];
    const b = byId[edge.to];
    if (!a || !b || a.node.kind !== "CPU_SOCKET" || b.node.kind !== "CPU_SOCKET") continue;
    const sameRow = Math.abs(a.y - b.y) < 12;
    const linkLabel = String(edge.metadata?.link_type ?? "Interconnect");
    if (sameRow) {
      const left = a.x <= b.x ? a : b;
      const right = a.x <= b.x ? b : a;
      const laneY = left.y - 11;
      const ax = left.x + left.w * 0.72;
      const bx = right.x + right.w * 0.28;
      links.push({
        id: `cpu-peer:${edge.id}`,
        edge,
        kind: "upi",
        label: linkLabel,
        from: left,
        to: right,
        path: pcbMiterPath([
          [ax, left.y],
          [ax, laneY],
          [bx, laneY],
          [bx, right.y],
        ]),
      });
    } else {
      const top = a.y <= b.y ? a : b;
      const bot = a.y <= b.y ? b : a;
      const vx = top.x + top.w * 0.5;
      links.push({
        id: `cpu-peer:${edge.id}`,
        edge,
        kind: "upi",
        label: linkLabel,
        from: top,
        to: bot,
        path: `M ${vx} ${top.y + top.h} V ${bot.y}`,
      });
    }
  }

  // 2. Peer Links (NVLink / HCCS / MetaX PIX / xGMI) routed inside GPU Baseboard PCB channels!
  let topChanIdx = 0;
  let botChanIdx = 0;
  let midChanIdx = 0;
  const hccsEdges: GraphEdge[] = [];

  for (const edge of peerEdges) {
    const from = byId[edge.from];
    const to = byId[edge.to];
    if (!from || !to) continue;

    const posA = gpuGridPos[edge.from];
    const posB = gpuGridPos[edge.to];
    const linkType = String(edge.metadata?.link_type ?? "P2P").toUpperCase();
    const isHCCS = linkType.startsWith("HCCS");
    if (isHCCS && posA && posB) {
      hccsEdges.push(edge);
    }
    const isHighSpeed =
      linkType.startsWith("NV") ||
      linkType.startsWith("MX") ||
      linkType.startsWith("XGMI") ||
      isHCCS;
    const kind: SemanticLinkKind = isHighSpeed ? "nvlink" : "p2p";

    if (!posA || !posB) continue;

    let pts: Array<[number, number]>;
    if (posA.row === posB.row) {
      const colDist = Math.abs(posA.col - posB.col);
      if (colDist === 1) {
        // Adjacent GPUs in same row: direct horizontal PCB bus!
        const left = posA.col < posB.col ? from : to;
        const right = posA.col < posB.col ? to : from;
        const y = left.y + left.h / 2;
        pts = [
          [left.x + left.w, y],
          [right.x, y],
        ];
      } else {
        // Skip-column peer in same row: route cleanly in top channel (row 0) or bottom channel (row 1)
        const ax = from.x + from.w / 2 + (posA.col < posB.col ? 14 : -14);
        const bx = to.x + to.w / 2 + (posA.col < posB.col ? -14 : 14);
        if (posA.row === 0) {
          const laneY = from.y - 16 - (topChanIdx % 4) * 12;
          topChanIdx++;
          pts = [
            [ax, from.y],
            [ax, laneY],
            [bx, laneY],
            [bx, to.y],
          ];
        } else {
          const laneY = from.y + from.h + 16 + (botChanIdx % 4) * 12;
          botChanIdx++;
          pts = [
            [ax, from.y + from.h],
            [ax, laneY],
            [bx, laneY],
            [bx, to.y + to.h],
          ];
        }
      }
    } else if (posA.col === posB.col) {
      // Direct vertical cross-bank link (GPU0 <-> GPU4, etc.)
      const top = posA.row < posB.row ? from : to;
      const bot = posA.row < posB.row ? to : from;
      const x = top.x + top.w / 2;
      pts = [
        [x, top.y + top.h],
        [x, bot.y],
      ];
    } else {
      // Diagonal cross-bank link routed through the central inter-row PCB channel with spread pins
      const top = posA.row < posB.row ? from : to;
      const bot = posA.row < posB.row ? to : from;
      const topPos = posA.row < posB.row ? posA : posB;
      const botPos = posA.row < posB.row ? posB : posA;
      const colDelta = botPos.col - topPos.col;
      const pinShift = colDelta * 10;
      const topX = top.x + top.w / 2 + pinShift;
      const botX = bot.x + bot.w / 2 - pinShift;
      const laneY = top.y + top.h + 15 + (midChanIdx % 6) * 10;
      midChanIdx++;
      pts = [
        [topX, top.y + top.h],
        [topX, laneY],
        [botX, laneY],
        [botX, bot.y],
      ];
    }

    links.push({
      id: edge.id,
      edge,
      kind,
      label: linkType,
      from,
      to,
      path: pcbMiterPath(pts, 7),
      startDot: { x: pts[0][0], y: pts[0][1] },
      endDot: { x: pts[pts.length - 1][0], y: pts[pts.length - 1][1] },
    });
  }

  // Synthesize a clean center HCCS Full-Mesh Bus Spine when >= 12 HCCS links span a 2-row baseboard.
  let hccsFabricBus: HCCSFabricBus | undefined;
  if (hccsEdges.length >= 12) {
    const hccsNodeIds = new Set<string>();
    let speedGbps = 0;
    for (const e of hccsEdges) {
      hccsNodeIds.add(e.from);
      hccsNodeIds.add(e.to);
      if (speedGbps === 0 && Number(e.metadata?.speed_gbps ?? 0) > 0) {
        speedGbps = Number(e.metadata?.speed_gbps);
      }
    }
    const hccsItems = Array.from(hccsNodeIds)
      .map((id) => byId[id])
      .filter((it): it is PositionedNode => Boolean(it));
    const row0 = hccsItems.filter((it) => gpuGridPos[it.node.id]?.row === 0);
    const row1 = hccsItems.filter((it) => gpuGridPos[it.node.id]?.row === 1);
    if (row0.length > 0 && row1.length > 0) {
      const topBottom = Math.max(...row0.map((it) => it.y + it.h));
      const botTop = Math.min(...row1.map((it) => it.y));
      const busY = Math.round((topBottom + botTop) / 2);
      const centers = hccsItems.map((it) => it.x + it.w / 2);
      const x1 = Math.min(...centers);
      const x2 = Math.max(...centers);
      let allHealthy = true;
      const drops = hccsItems.map((it) => {
        const st = it.gpuMetric?.hccs;
        const ok =
          !st ||
          ((!st.health_status || st.health_status.toUpperCase() === "OK") &&
            (st.total_errors ?? 0) === 0 &&
            st.active_links >= st.total_links);
        if (!ok) allHealthy = false;
        if (speedGbps === 0 && st?.speed_per_link_gbps) {
          speedGbps = st.speed_per_link_gbps;
        }
        const isTop = gpuGridPos[it.node.id]?.row === 0;
        return {
          nodeId: it.node.id,
          x: it.x + it.w / 2,
          yFrom: isTop ? it.y + it.h : it.y,
          yTo: busY,
          healthy: ok,
        };
      });
      const speedText = speedGbps > 0 ? ` · ${speedGbps} Gbps/link` : "";
      hccsFabricBus = {
        y: busY,
        x1,
        x2,
        label: `HCCS Full-Mesh · ${hccsEdges.length} 链路${speedText}`,
        linkCount: hccsEdges.length,
        speedGbps,
        healthy: allHealthy,
        drops,
      };
    }
  }

  // 3. CPU -> (PCIe Switch ->) GPU PCIe Root Complex bus-bar + spur routing
  const gpuZone = zones.find((z) => z.id === "zone-gpu-baseboard");
  const ioZone = zones.find((z) => z.id === "zone-io-riser");

  // 3a. CPU -> PCIe Switch uplinks
  switchItems.forEach((swItem, idx) => {
    const parentCpuId = cpuParentByNode[swItem.node.id] ?? cpuItems[0]?.node.id;
    const cpuItem = parentCpuId ? byId[parentCpuId] : undefined;
    if (!cpuItem) return;
    const startX = cpuItem.x + cpuItem.w / 2;
    const startY = cpuItem.y + cpuItem.h;
    const targetX = swItem.x + swItem.w / 2;
    const targetY = swItem.y;
    const busY = cpuZoneBottom + 16 + (idx % 4) * 11;
    links.push({
      id: `pcie-sw-up:${cpuItem.node.id}->${swItem.node.id}`,
      edge: {
        id: `sw-up-${swItem.node.id}`,
        from: cpuItem.node.id,
        to: swItem.node.id,
        relation: "CONTAINS",
      },
      kind: "pcie",
      from: cpuItem,
      to: swItem,
      path: pcbMiterPath(
        [
          [startX, startY],
          [startX, busY],
          [targetX, busY],
          [targetX, targetY],
        ],
        7
      ),
      startDot: { x: startX, y: startY },
      endDot: { x: targetX, y: targetY },
    });
  });

  // 3b. Switch/CPU -> GPU downlinks
  const routeDownlinksForSource = (
    sourceItem: PositionedNode,
    sourceIdx: number,
    ownedGPUs: PositionedNode[],
    busYBase: number
  ) => {
    if (!gpuZone || ownedGPUs.length === 0) return;
    const startX = sourceItem.x + sourceItem.w / 2;
    const startY = sourceItem.y + sourceItem.h;
    const busY = busYBase + (sourceIdx % 4) * 12;
    const gutterX =
      sourceIdx === 0
        ? gpuZone.x - 10
        : gpuZone.x + gpuZone.w + 10 + (sourceIdx - 1) * 12;

    for (const gpuItem of ownedGPUs) {
      const pos = gpuGridPos[gpuItem.node.id];
      // Land on the right-center of each card's top edge so GPU 0 never intersects the top-left zone badge.
      const targetX = gpuItem.x + gpuItem.w * 0.68;
      const targetY = gpuItem.y;
      let pts: Array<[number, number]>;

      if (!pos || pos.row === 0) {
        pts = [
          [startX, startY],
          [startX, busY],
          [targetX, busY],
          [targetX, targetY],
        ];
      } else {
        const rowBusY = targetY - 16 - (sourceIdx % 4) * 12;
        pts = [
          [startX, startY],
          [startX, busY],
          [gutterX, busY],
          [gutterX, rowBusY],
          [targetX, rowBusY],
          [targetX, targetY],
        ];
      }

      links.push({
        id: `pcie:${sourceItem.node.id}->${gpuItem.node.id}`,
        edge: {
          id: `pcie-${sourceItem.node.id}-${gpuItem.node.id}`,
          from: sourceItem.node.id,
          to: gpuItem.node.id,
          relation: "CONTAINS",
        },
        kind: "pcie",
        from: sourceItem,
        to: gpuItem,
        path: pcbMiterPath(pts, 7),
        startDot: { x: startX, y: startY },
        endDot: { x: targetX, y: targetY },
      });
    }
  };

  switchItems.forEach((swItem, idx) => {
    const swGPUs = gpus
      .filter((g) => switchParentByNode[g.id] === swItem.node.id)
      .map((g) => byId[g.id])
      .filter((g): g is PositionedNode => Boolean(g));
    routeDownlinksForSource(swItem, idx, swGPUs, swItem.y + swItem.h + 10);
  });

  cpuItems.forEach((cpuItem, idx) => {
    const directGPUs = gpus
      .filter((g) => !switchParentByNode[g.id] && cpuForNode(g) === cpuItem.node.id)
      .map((g) => byId[g.id])
      .filter((g): g is PositionedNode => Boolean(g));

    if (gpuZone && directGPUs.length > 0) {
      routeDownlinksForSource(cpuItem, idx, directGPUs, cpuZoneBottom + 10);
    } else if (ioZone && switchItems.length === 0) {
      // Only draw a CPU -> I/O trace when this CPU socket actually owns I/O cards in the graph.
      const ownedIO = ioCards.filter((c) => cpuParentByNode[c.id] === cpuItem.node.id);
      if (ownedIO.length > 0) {
        const firstIO = byId[ownedIO[0].id];
        if (firstIO) {
          const startX = cpuItem.x + cpuItem.w / 2;
          const startY = cpuItem.y + cpuItem.h;
          const targetX = firstIO.x + firstIO.w * 0.68;
          const midY = startY + 18 + (idx % 4) * 10;
          const pts: Array<[number, number]> = [
            [startX, startY],
            [startX, midY],
            [targetX, midY],
            [targetX, ioZone.y],
          ];
          links.push({
            id: `pcie-feed:io:${cpuItem.node.id}`,
            edge: { id: `feed-io-${idx}`, from: cpuItem.node.id, to: firstIO.node.id, relation: "CONTAINS" },
            kind: "pcie",
            from: cpuItem,
            to: firstIO,
            path: pcbMiterPath(pts, 8),
            startDot: { x: startX, y: startY },
            endDot: { x: targetX, y: ioZone.y },
          });
        }
      }
    }
  });

  const maxX = zones.reduce((m, z) => Math.max(m, z.x + z.w), 900) + 32;
  const maxY = zones.reduce((m, z) => Math.max(m, z.y + z.h), 420) + 32;

  return { architectureMode: "server", width: maxX, height: maxY, zones, items, byId, links, hccsFabricBus };
}

/**
 * Computes a dedicated Apple Silicon SoC unified-package layout:
 *   Zone 1 (Top):    Apple Silicon Unified SoC Package (CPU + GPU + Unified Memory + Fabric)
 *   Zone 2 (Bottom): Storage NAND & Peripherals (Direct SoC-to-NVMe/USB traces, no fake DIMM/HBA)
 *   Zone 3 (Bottom): Network & Wireless Fabric (Wi-Fi, Thunderbolt/USB Ethernet, Bridges)
 */
function computeAppleSocLayout(topo: NodeTopologyResponse): TwinLayoutResult {
  const nodes = topo.graph.nodes ?? [];
  const overrides = topo.layout ?? {};

  const items: PositionedNode[] = [];
  const byId: Record<string, PositionedNode> = {};
  const zones: PCBZone[] = [];
  const links: RoutedLink[] = [];

  const placeItem = (node: GraphNode, defaultX: number, defaultY: number, w: number, h: number, colIdx: number) => {
    const ov: NodeLayoutOverride | undefined = overrides[node.id];
    const p: PositionedNode = {
      node,
      x: ov ? ov.x : defaultX,
      y: ov ? ov.y : defaultY,
      w,
      h,
      columnIndex: colIdx,
      displayLabel: ov?.label || node.name,
      heatRatio: 0,
      attachedChildren: [],
    };
    items.push(p);
    byId[node.id] = p;
    return p;
  };

  const socNode = nodes.find((n) => n.kind === "CPU_SOCKET");
  const drives = nodes
    .filter((n) => n.kind === "DRIVE")
    .sort((a, b) => {
      const aNvme = String(a.metadata?.transport ?? "").toLowerCase() === "nvme" ? 0 : 1;
      const bNvme = String(b.metadata?.transport ?? "").toLowerCase() === "nvme" ? 0 : 1;
      if (aNvme !== bNvme) return aNvme - bNvme;
      return a.name.localeCompare(b.name, undefined, { numeric: true });
    });
  const nics = nodes
    .filter((n) => n.kind === "NIC")
    .sort((a, b) => {
      const aUp = a.status === "online" ? 0 : 1;
      const bUp = b.status === "online" ? 0 : 1;
      if (aUp !== bUp) return aUp - bUp;
      return a.name.localeCompare(b.name, undefined, { numeric: true });
    });
  const extGPUs = nodes.filter((n) => n.kind === "GPU");
  const guests = nodes.filter((n) => n.kind === "VM" || n.kind === "LXC");

  const boardX = 28;
  const cardW = 224;
  const cardH = 74;
  const gapX = 20;
  const gapY = 18;

  const storageCols = Math.min(3, Math.max(1, drives.length));
  const netCols = Math.min(3, Math.max(1, nics.length));
  const storageZoneW = Math.max(280, storageCols * cardW + Math.max(0, storageCols - 1) * gapX + 36);
  const netZoneW = Math.max(280, netCols * cardW + Math.max(0, netCols - 1) * gapX + 36);
  const splitGap = 24;
  const combinedBottomW =
    drives.length > 0 && nics.length > 0
      ? storageZoneW + splitGap + netZoneW
      : Math.max(storageZoneW, netZoneW);

  const zoneW = Math.max(760, combinedBottomW);

  // Zone 1: Apple Silicon Unified SoC Package
  const socW = Math.min(680, zoneW - 80);
  const socH = 186;
  const socX = boardX + Math.round((zoneW - socW) / 2);
  const socY = 54;

  let socItem: PositionedNode | undefined;
  if (socNode) {
    socItem = placeItem(socNode, socX, socY, socW, socH, 0);
  }
  const socZoneBottom = socY + socH + 26;
  const chipLabel = socNode?.name ? `Apple Silicon 统一芯片封装 (${socNode.name})` : "Apple Silicon 统一芯片封装 (SoC)";
  zones.push({
    id: "zone-soc-package",
    label: chipLabel,
    x: boardX,
    y: 22,
    w: zoneW,
    h: socZoneBottom - 22,
    tone: "board",
  });

  let curY = socZoneBottom + 48;

  // Optional External eGPU zone (Intel Mac / Thunderbolt eGPU only)
  if (extGPUs.length > 0) {
    const extTop = curY;
    extGPUs.forEach((g, idx) => {
      const gx = boardX + 24 + idx * (GPU_W + 24);
      const item = placeItem(g, gx, extTop + 26, GPU_W, GPU_H, idx);
      if (socItem) {
        const sx = socItem.x + socItem.w / 2;
        const sy = socItem.y + socItem.h;
        const tx = item.x + item.w / 2;
        const ty = item.y;
        const midY = sy + 18;
        links.push({
          id: `soc-egpu:${socItem.node.id}->${item.node.id}`,
          edge: { id: `egpu-${idx}`, from: socItem.node.id, to: item.node.id, relation: "CONTAINS" },
          kind: "pcie",
          from: socItem,
          to: item,
          path: pcbMiterPath([[sx, sy], [sx, midY], [tx, midY], [tx, ty]], 7),
          startDot: { x: sx, y: sy },
          endDot: { x: tx, y: ty },
        });
      }
    });
    const extH = GPU_H + 52;
    zones.push({
      id: "zone-soc-egpu",
      label: "外接雷雳 / PCIe 独立显卡 (eGPU)",
      x: boardX,
      y: extTop,
      w: zoneW,
      h: extH,
      tone: "baseboard",
    });
    curY = extTop + extH + 40;
  }

  // Bottom Zones: Left = Storage (Drives), Right = Network (NICs)
  const hasDrives = drives.length > 0;
  const hasNICs = nics.length > 0;
  const storageRows = hasDrives ? Math.ceil(drives.length / storageCols) : 0;
  const nicRows = hasNICs ? Math.ceil(nics.length / netCols) : 0;
  const bottomRows = Math.max(1, storageRows, nicRows);
  const bottomH = bottomRows * cardH + Math.max(0, bottomRows - 1) * gapY + 52;

  const actualStorageW =
    hasDrives && hasNICs
      ? Math.max(storageZoneW, Math.round(((zoneW - splitGap) * storageZoneW) / (storageZoneW + netZoneW)))
      : zoneW;
  const actualNetX = hasDrives ? boardX + actualStorageW + splitGap : boardX;
  const actualNetW = hasDrives ? zoneW - actualStorageW - splitGap : zoneW;

  if (hasDrives) {
    drives.forEach((d, idx) => {
      const col = idx % storageCols;
      const row = Math.floor(idx / storageCols);
      const dx = boardX + 18 + col * (cardW + gapX);
      const dy = curY + 26 + row * (cardH + gapY);
      const item = placeItem(d, dx, dy, cardW, cardH, col);
      if (socItem) {
        const sx = socItem.x + socItem.w * 0.3;
        const sy = socItem.y + socItem.h;
        const tx = item.x + item.w / 2;
        const ty = item.y;
        const busY = sy + 16 + (idx % 3) * 8;
        links.push({
          id: `soc-drive:${socItem.node.id}->${item.node.id}`,
          edge: { id: `drive-${idx}`, from: socItem.node.id, to: item.node.id, relation: "CONTAINS" },
          kind: "storage",
          from: socItem,
          to: item,
          path: pcbMiterPath([[sx, sy], [sx, busY], [tx, busY], [tx, ty]], 7),
          startDot: { x: sx, y: sy },
          endDot: { x: tx, y: ty },
        });
      }
    });
    zones.push({
      id: "zone-soc-storage",
      label: "板载闪存与外部存储 (Apple Fabric NVMe / USB)",
      x: boardX,
      y: curY,
      w: actualStorageW,
      h: bottomH,
      tone: "io",
    });
  }

  if (hasNICs) {
    nics.forEach((nic, idx) => {
      const col = idx % netCols;
      const row = Math.floor(idx / netCols);
      const nx = actualNetX + 18 + col * (cardW + gapX);
      const ny = curY + 26 + row * (cardH + gapY);
      const item = placeItem(nic, nx, ny, cardW, cardH, col);
      if (socItem) {
        const sx = hasDrives ? socItem.x + socItem.w * 0.72 : socItem.x + socItem.w * 0.5;
        const sy = socItem.y + socItem.h;
        const tx = item.x + item.w / 2;
        const ty = item.y;
        const busY = sy + 16 + (idx % 3) * 8;
        links.push({
          id: `soc-nic:${socItem.node.id}->${item.node.id}`,
          edge: { id: `nic-${idx}`, from: socItem.node.id, to: item.node.id, relation: "CONTAINS" },
          kind: "pcie",
          from: socItem,
          to: item,
          path: pcbMiterPath([[sx, sy], [sx, busY], [tx, busY], [tx, ty]], 7),
          startDot: { x: sx, y: sy },
          endDot: { x: tx, y: ty },
        });
      }
    });
    zones.push({
      id: "zone-soc-network",
      label: "网络与无线接口 (Wi-Fi / Thunderbolt / Bridge)",
      x: actualNetX,
      y: curY,
      w: actualNetW,
      h: bottomH,
      tone: "io",
    });
  }

  let totalBottom = curY + (hasDrives || hasNICs ? bottomH : 0);

  if (guests.length > 0) {
    const guestTop = totalBottom + 32;
    const guestCols = Math.min(3, Math.max(1, guests.length));
    const guestRows = Math.ceil(guests.length / guestCols);
    guests.forEach((g, idx) => {
      const col = idx % guestCols;
      const row = Math.floor(idx / guestCols);
      const gx = boardX + 18 + col * (cardW + gapX);
      const gy = guestTop + 26 + row * (cardH + gapY);
      const item = placeItem(g, gx, gy, cardW, cardH, col);
      if (socItem) {
        const sx = socItem.x + socItem.w / 2;
        const sy = socItem.y + socItem.h;
        const tx = item.x + item.w / 2;
        const ty = item.y;
        links.push({
          id: `soc-guest:${socItem.node.id}->${item.node.id}`,
          edge: { id: `guest-${idx}`, from: socItem.node.id, to: item.node.id, relation: "CONTAINS" },
          kind: "virt",
          from: socItem,
          to: item,
          path: pcbMiterPath([[sx, sy], [tx, ty]], 7),
        });
      }
    });
    const gH = guestRows * cardH + Math.max(0, guestRows - 1) * gapY + 52;
    zones.push({
      id: "zone-soc-guests",
      label: "虚拟化与容器实例",
      x: boardX,
      y: guestTop,
      w: zoneW,
      h: gH,
      tone: "virt",
    });
    totalBottom = guestTop + gH;
  }

  return {
    architectureMode: "apple_soc",
    width: boardX + zoneW + 32,
    height: Math.max(460, totalBottom + 32),
    zones,
    items,
    byId,
    links,
  };
}
