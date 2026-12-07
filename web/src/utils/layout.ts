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

export interface TwinLayoutResult {
  width: number;
  height: number;
  zones: PCBZone[];
  items: PositionedNode[];
  byId: Record<string, PositionedNode>;
  links: RoutedLink[];
}

const GPU_W = 196;
const GPU_H = 74;
const GPU_GAP_X = 28;
const GPU_GAP_Y = 54;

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
export function computeHardwareTwinLayout(topo: NodeTopologyResponse): TwinLayoutResult {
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
  for (const e of edges) {
    if (e.relation === "CONTAINS" && nodeMap[e.from]?.kind === "CPU_SOCKET") {
      cpuParentByNode[e.to] = e.from;
    }
  }

  const cpuForNode = (n: GraphNode): string | undefined => {
    if (cpuParentByNode[n.id]) return cpuParentByNode[n.id];
    const slot = slotByCard[n.id];
    if (slot && cpuParentByNode[slot.id]) return cpuParentByNode[slot.id];
    return cpuSockets[0]?.id;
  };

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

    let heat = 0.08;
    if (gpuMetric) {
      heat = Math.max(
        (gpuMetric.util_gpu_pct ?? 0) / 100,
        gpuMetric.mem_total_mb > 0 ? (gpuMetric.mem_used_mb / gpuMetric.mem_total_mb) * 0.65 : 0,
        gpuMetric.temp_c > 30 ? Math.min(1, (gpuMetric.temp_c - 30) / 55) : 0
      );
    } else if (node.kind === "NIC") {
      heat = node.status === "online" ? 0.35 : 0.0;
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
    const cpuMatch = name.match(/(?:CPU|PROC|SOCKET)[_-]?(\d+)/i);
    if (cpuMatch) {
      const n = Number(cpuMatch[1]);
      if (n >= 0 && n < count) return n;
    }
    const pMatch = name.match(/^P(\d+)(?:[_-]|DIMM)/i);
    if (pMatch) {
      const n = Number(pMatch[1]) - 1; // P1 -> 0, P2 -> 1
      if (n >= 0 && n < count) return n;
    }
    return null;
  };

  if (cpuSockets.length > 0 && sortedDimms.length > 0) {
    let allMatched = true;
    const tentative: number[] = [];
    for (const d of sortedDimms) {
      const parentId = cpuParentByNode[d.id];
      if (parentId) {
        const idx = cpuSockets.findIndex((c) => c.id === parentId);
        if (idx >= 0) {
          tentative.push(idx);
          continue;
        }
      }
      const hint = matchCpuIndex(d.name, cpuSockets.length);
      if (hint !== null) {
        tentative.push(hint);
      } else {
        allMatched = false;
        break;
      }
    }

    if (allMatched && tentative.length === sortedDimms.length) {
      sortedDimms.forEach((d, i) => dimmBuckets[tentative[i]].push(d));
    } else {
      sortedDimms.forEach((d, i) => {
        const idx = Math.floor((i * cpuSockets.length) / sortedDimms.length);
        dimmBuckets[idx].push(d);
      });
    }
  }

  const cpuItems: PositionedNode[] = [];
  let assemblyX = boardX + 24;
  let dimmBottomY = cpuY + cpuH;

  if (cpuSockets.length > 0) {
    cpuSockets.forEach((sock, idx) => {
      const bucket = dimmBuckets[idx] ?? [];
      const leftCount = Math.ceil(bucket.length / 2);
      const rightCount = bucket.length - leftCount;
      const leftBankW = leftCount > 0 ? leftCount * dimmStep - dimmGap : 0;
      const rightBankW = rightCount > 0 ? rightCount * dimmStep - dimmGap : 0;

      // Left vertical DIMM bank
      for (let i = 0; i < leftCount; i++) {
        const dx = assemblyX + i * dimmStep;
        placeItem(bucket[i], dx, cpuY, dimmW, dimmH, -1);
      }

      // Centered CPU socket
      const cx = assemblyX + leftBankW + (leftCount > 0 ? bankCpuGap : 0);
      cpuItems.push(placeItem(sock, cx, cpuY, cpuW, cpuH, idx));

      // Right vertical DIMM bank
      const rightStartX = cx + cpuW + bankCpuGap;
      for (let i = 0; i < rightCount; i++) {
        const dx = rightStartX + i * dimmStep;
        placeItem(bucket[leftCount + i], dx, cpuY, dimmW, dimmH, -1);
      }

      const assemblyW =
        leftBankW +
        (leftCount > 0 ? bankCpuGap : 0) +
        cpuW +
        (rightCount > 0 ? bankCpuGap + rightBankW : 0);
      assemblyX += assemblyW + assemblyGap;
    });
  } else if (sortedDimms.length > 0) {
    sortedDimms.forEach((dimm, i) => {
      placeItem(dimm, assemblyX + i * dimmStep, cpuY, dimmW, dimmH, -1);
    });
    assemblyX += sortedDimms.length * dimmStep + assemblyGap;
  }

  const cpuZoneBottom = Math.max(cpuY + cpuH, dimmBottomY) + 22;
  const boardContentRight = Math.max(assemblyX - assemblyGap + 24, boardX + 680);

  zones.push({
    id: "zone-motherboard",
    label: "SYSTEM BOARD · CPU & MEMORY CHANNELS",
    x: boardX,
    y: 22,
    w: boardContentRight - boardX,
    h: cpuZoneBottom - 22,
    tone: "board",
  });

  // --- ZONE 2: GPU / Accelerator Baseboard (2x4 SXM2 / PCIe Matrix) ---
  let curY = cpuZoneBottom + 36;
  const gpuGridPos: Record<string, { row: number; col: number }> = {};

  if (gpus.length > 0) {
    // Group GPUs into 2 rows (max 4 per row) matching real 8-GPU HGX/SXM2 or 4x4 PCIe switch banks
    const perRow = gpus.length <= 4 ? gpus.length : 4;
    const numRows = Math.ceil(gpus.length / perRow);

    // Sort GPUs by gpu_index if present, else by BDF
    const sortedGPUs = [...gpus].sort((a, b) => {
      const ia = Number(a.metadata?.gpu_index ?? 999);
      const ib = Number(b.metadata?.gpu_index ?? 999);
      if (ia !== ib) return ia - ib;
      return String(a.metadata?.bdf ?? "").localeCompare(String(b.metadata?.bdf ?? ""));
    });

    const bbX = boardX;
    const bbPadX = 28;
    const bbTopPad = 48; // room for top NVLink/PIX skip-trace channel
    const bbBottomPad = 40; // room for bottom skip-trace channel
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
      label: `ACCELERATOR BASEBOARD · ${gpus.length}× GPU/NPU`,
      x: bbX,
      y: curY,
      w: bbW,
      h: bbH,
      tone: "baseboard",
    });

    curY += bbH + 34;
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
      label: "I/O RISER & STORAGE BACKPLANE",
      x: ioX,
      y: curY,
      w: Math.max(460, ioZoneW),
      h: ioBottomY - curY + 18,
      tone: "io",
    });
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
      label: `HYPERVISOR GUESTS · ${guests.length}`,
      x: gx,
      y: 22,
      w: 242,
      h: Math.max(120, gy - 22 + 8),
      tone: "virt",
    });
  }

  // --- ROUTING: Real PCB 45° Mitered Traces ---
  const links: RoutedLink[] = [];

  // 1. CPU-to-CPU UPI / HCCS Interconnect (routed cleanly above DIMM banks)
  for (let i = 0; i + 1 < cpuItems.length; i++) {
    const a = cpuItems[i];
    const b = cpuItems[i + 1];
    const laneY = a.y - 11 - (i % 2) * 5;
    const ax = a.x + a.w * 0.72;
    const bx = b.x + b.w * 0.28;
    links.push({
      id: `upi:${a.node.id}<->${b.node.id}`,
      edge: { id: `upi:${i}`, from: a.node.id, to: b.node.id, relation: "PEER_LINK" },
      kind: "upi",
      label: "UPI",
      from: a,
      to: b,
      path: pcbMiterPath([
        [ax, a.y],
        [ax, laneY],
        [bx, laneY],
        [bx, b.y],
      ]),
    });
  }

  // 2. Peer Links (NVLink / MetaX PIX) routed inside GPU Baseboard PCB channels!
  const peerEdges = edges.filter((e) => e.relation === "PEER_LINK");
  let topChanIdx = 0;
  let botChanIdx = 0;
  let midChanIdx = 0;

  for (const edge of peerEdges) {
    const from = byId[edge.from];
    const to = byId[edge.to];
    if (!from || !to) continue;

    const posA = gpuGridPos[edge.from];
    const posB = gpuGridPos[edge.to];
    const linkType = String(edge.metadata?.link_type ?? "P2P");
    const kind: SemanticLinkKind = linkType.startsWith("NV") ? "nvlink" : "p2p";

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
        const ax = from.x + from.w / 2 + (posA.col < posB.col ? 12 : -12);
        const bx = to.x + to.w / 2 + (posA.col < posB.col ? -12 : 12);
        if (posA.row === 0) {
          const laneY = from.y - 12 - (topChanIdx % 4) * 7;
          topChanIdx++;
          pts = [
            [ax, from.y],
            [ax, laneY],
            [bx, laneY],
            [bx, to.y],
          ];
        } else {
          const laneY = from.y + from.h + 12 + (botChanIdx % 4) * 7;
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
      // Diagonal cross-bank link routed through the central inter-row PCB channel
      const top = posA.row < posB.row ? from : to;
      const bot = posA.row < posB.row ? to : from;
      const laneY = top.y + top.h + 14 + (midChanIdx % 4) * 7;
      midChanIdx++;
      pts = [
        [top.x + top.w / 2, top.y + top.h],
        [top.x + top.w / 2, laneY],
        [bot.x + bot.w / 2, laneY],
        [bot.x + bot.w / 2, bot.y],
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

  // 3. CPU -> GPU PCIe Root Complex bus-bar + spur routing (never crosses GPU cards)
  const gpuZone = zones.find((z) => z.id === "zone-gpu-baseboard");
  const ioZone = zones.find((z) => z.id === "zone-io-riser");

  cpuItems.forEach((cpuItem, idx) => {
    const startX = cpuItem.x + cpuItem.w / 2;
    const startY = cpuItem.y + cpuItem.h;
    const busY = cpuZoneBottom + 10 + idx * 6;

    const ownedGPUs = gpus
      .filter((g) => cpuForNode(g) === cpuItem.node.id)
      .map((g) => byId[g.id])
      .filter((g): g is PositionedNode => Boolean(g));

    if (gpuZone && ownedGPUs.length > 0) {
      const gutterX =
        idx === 0
          ? gpuZone.x + 12
          : gpuZone.x + gpuZone.w - 12 - (idx - 1) * 7;

      for (const gpuItem of ownedGPUs) {
        const pos = gpuGridPos[gpuItem.node.id];
        const targetX = gpuItem.x + gpuItem.w * 0.22;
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
          // Route Row 1+ GPUs cleanly down the baseboard side gutter, then along inter-row channel
          const rowBusY = targetY - 10 - idx * 6;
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
          id: `pcie:${cpuItem.node.id}->${gpuItem.node.id}`,
          edge: {
            id: `pcie-${cpuItem.node.id}-${gpuItem.node.id}`,
            from: cpuItem.node.id,
            to: gpuItem.node.id,
            relation: "CONTAINS",
          },
          kind: "pcie",
          from: cpuItem,
          to: gpuItem,
          path: pcbMiterPath(pts, 7),
          startDot: { x: startX, y: startY },
          endDot: { x: targetX, y: targetY },
        });
      }
    } else if (ioZone && idx === 0) {
      const targetX = ioZone.x + 80;
      const midY = startY + 18;
      const pts: Array<[number, number]> = [
        [startX, startY],
        [startX, midY],
        [targetX, midY],
        [targetX, ioZone.y],
      ];
      const firstIO = ioCards[0] ? byId[ioCards[0].id] : cpuItem;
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
  });

  const maxX = zones.reduce((m, z) => Math.max(m, z.x + z.w), 900) + 32;
  const maxY = zones.reduce((m, z) => Math.max(m, z.y + z.h), 420) + 32;

  return { width: maxX, height: maxY, zones, items, byId, links };
}
