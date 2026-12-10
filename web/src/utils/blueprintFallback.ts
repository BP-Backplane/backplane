import type { GPUDynamicMetric, GraphNode, NodeRecord, NodeTopologyResponse } from "../types/backplane";
import type { BlueprintAcceleratorsSpec, HardwareBlueprint3D } from "../types/blueprint";

export const DEFAULT_NON_PCIE_ACCELERATOR_GLB =
  "components/accelerators/nvidia/tesla-v100-sxm2/model.glb";

export const DEFAULT_NON_PCIE_HEATSINK_GLB =
  "components/accelerators/nvidia/tesla-v100-sxm2/heatsink.glb";

export function resolveAcceleratorGlbAssetPath(
  acc: Pick<BlueprintAcceleratorsSpec, "layout" | "model_glb"> | undefined | null
): string | null {
  if (!acc) return null;
  if (acc.model_glb && acc.model_glb.trim() !== "") {
    return acc.model_glb.trim().replace(/^\/+/, "");
  }
  const layout = (acc.layout || "").trim().toLowerCase();
  if (!layout || layout.includes("pcie")) {
    return null;
  }
  return DEFAULT_NON_PCIE_ACCELERATOR_GLB;
}

export function resolveAcceleratorHeatsinkGlbAssetPath(
  acc: Pick<BlueprintAcceleratorsSpec, "layout" | "heatsink_glb"> | undefined | null
): string | null {
  if (!acc) return null;
  if (acc.heatsink_glb && acc.heatsink_glb.trim() !== "") {
    return acc.heatsink_glb.trim().replace(/^\/+/, "");
  }
  const layout = (acc.layout || "").trim().toLowerCase();
  if (!layout || layout.includes("pcie")) {
    return null;
  }
  return DEFAULT_NON_PCIE_HEATSINK_GLB;
}

export interface MappedDriveSlot {
  bayIndex: number;
  drive?: GraphNode;
}

export interface MappedGPUSlot {
  slotIndex: number;
  gpuNode?: GraphNode;
  metric?: GPUDynamicMetric;
}

/**
 * 为未收录进 Backplane-Blueprint 仓库的机型或虚拟机生成参数化 3D 兜底蓝图，
 * 确保任意节点都能流畅进行 360° 立体旋转与硬件组件查看。
 */
export function buildParametricFallbackBlueprint(
  node: NodeRecord,
  topo: NodeTopologyResponse
): HardwareBlueprint3D {
  const nodes = topo.graph.nodes;
  const cpuNodes = nodes.filter((n) => n.kind === "CPU_SOCKET");
  const gpuNodes = nodes.filter((n) => n.kind === "GPU");
  const dimmNodes = nodes.filter((n) => n.kind === "DIMM_SLOT");
  const driveNodes = nodes.filter((n) => n.kind === "DRIVE");
  const nicNodes = nodes.filter((n) => n.kind === "NIC");

  const cpuCount = Math.max(1, Math.min(4, cpuNodes.length || 1));
  const gpuCount = gpuNodes.length;
  const uHeight = gpuCount > 4 ? 4 : 2;
  const heightMm = uHeight === 4 ? 175 : 87.5;
  const depthMm = gpuCount > 0 ? 780 : 680;
  const widthMm = 446;

  const vendor = node.host.dmi?.sys_vendor || node.host.os.toUpperCase();
  const product = node.host.dmi?.product_name || `${node.host.arch} Compute Node`;

  const cpus = Array.from({ length: cpuCount }, (_, idx) => {
    if (cpuCount >= 4) {
      const col = idx % 2;
      const row = Math.floor(idx / 2);
      return {
        id: `CPU${idx}`,
        label: `CPU ${idx}`,
        x_mm: col === 0 ? -90 : 90,
        y_mm: -heightMm / 2 + 16,
        z_mm: row === 0 ? -40 : -190,
        size_mm: 64,
        heatsink_h_mm: 40,
      };
    }
    if (cpuCount === 1) {
      return {
        id: "CPU0",
        label: "CPU 0",
        x_mm: 0,
        y_mm: -heightMm / 2 + 16,
        z_mm: -80,
        size_mm: 72,
        heatsink_h_mm: 42,
      };
    }
    return {
      id: `CPU${idx}`,
      label: `CPU ${idx}`,
      x_mm: idx === 0 ? -88 : 88,
      y_mm: -heightMm / 2 + 16,
      z_mm: -80,
      size_mm: 72,
      heatsink_h_mm: 42,
    };
  });

  const perCpuDimms = Math.max(2, Math.min(8, Math.ceil((dimmNodes.length || 8) / cpuCount / 2)));
  const dimmBanks = cpus.flatMap((cpu, idx) => [
    {
      id: `CPU${idx}_L`,
      cpu_index: idx,
      x_mm: cpu.x_mm - 66,
      z_mm: cpu.z_mm,
      slots: perCpuDimms,
      pitch_mm: 9,
      length_mm: 120,
      orientation: "z" as const,
    },
    {
      id: `CPU${idx}_R`,
      cpu_index: idx,
      x_mm: cpu.x_mm + 66,
      z_mm: cpu.z_mm,
      slots: perCpuDimms,
      pitch_mm: 9,
      length_mm: 120,
      orientation: "z" as const,
    },
  ]);

  const bayCols = Math.max(4, Math.min(8, Math.max(4, Math.ceil(driveNodes.length / 2) * 2)));
  const bayRows = driveNodes.length > 8 ? 2 : 1;

  const accelerators =
    gpuCount > 0
      ? {
          layout: uHeight === 4 ? "pcie-fhfl" : "sxm-baseboard",
          x_mm: 0,
          y_mm: uHeight === 4 ? 18 : -6,
          z_mm: 60,
          width_mm: 408,
          depth_mm: 250,
          interconnect: "pcie-switch",
          slots: Array.from({ length: Math.max(gpuCount, 4) }, (_, idx) => {
            if (uHeight === 4) {
              const span = 350;
              const total = Math.max(gpuCount, 4);
              const x = -span / 2 + (span / Math.max(1, total - 1)) * idx;
              return {
                index: idx,
                label: `GPU ${idx}`,
                x_mm: x,
                y_mm: 20,
                z_mm: 60,
                width_mm: 34,
                height_mm: 104,
                depth_mm: 245,
                orientation: "vertical" as const,
              };
            }
            const col = idx % 4;
            const row = Math.floor(idx / 4);
            return {
              index: idx,
              label: `GPU ${idx}`,
              x_mm: -140 + col * 93,
              y_mm: -6,
              z_mm: row === 0 ? 115 : 0,
              width_mm: 78,
              height_mm: 24,
              depth_mm: 98,
              orientation: "horizontal" as const,
            };
          }),
        }
      : undefined;

  return {
    schema_version: "1.0",
    id: `generic/${uHeight}u-parametric`,
    category: "servers",
    brand: vendor,
    model: product,
    display_name: `${vendor} ${product}`,
    subtitle: "未命中蓝图库预设 · 已依据 SMBIOS 与硬件拓扑实时生成参数化 3D 机箱",
    form_factor: `${uHeight}U`,
    match: { vendors: [], products: [] },
    chassis: {
      width_mm: widthMm,
      height_mm: heightMm,
      depth_mm: depthMm,
      u_height: uHeight,
      accent_color: "#38bdf8",
      bezel_style: "honeycomb",
      ear_label: product.slice(0, 24),
    },
    front_bays: {
      form_factor: bayCols >= 8 ? "2.5" : "3.5",
      cols: bayCols,
      rows: bayRows,
      start_x_mm: -172,
      start_y_mm: -heightMm / 2 + 22,
      bay_w_mm: Math.floor(340 / bayCols) - 4,
      bay_h_mm: bayRows > 1 ? 22 : 26,
      bay_d_mm: 110,
      gap_x_mm: 4,
      gap_y_mm: 4,
      z_mm: depthMm / 2 - 58,
    },
    fan_wall: {
      count: 6,
      diameter_mm: uHeight === 4 ? 66 : 56,
      depth_mm: 40,
      z_mm: depthMm / 2 - 155,
      y_mm: 0,
      span_w_mm: 404,
      rows: uHeight === 4 ? 2 : 1,
    },
    motherboard: {
      width_mm: 412,
      depth_mm: depthMm * 0.56,
      x_mm: 0,
      y_mm: -heightMm / 2 + 12,
      z_mm: -depthMm * 0.16,
      color: "#0f2e28",
      cpus,
      dimm_banks: dimmBanks,
      pcie_switches: [],
    },
    accelerators,
    rear_io: {
      psus: [
        { label: "PSU 1", x_mm: -172, y_mm: -heightMm / 2 + 28, width_mm: 70, height_mm: 40 },
        { label: "PSU 2", x_mm: -96, y_mm: -heightMm / 2 + 28, width_mm: 70, height_mm: 40 },
      ],
      nic_ports: Math.max(2, Math.min(8, nicNodes.length)),
      nic_y_mm: -heightMm / 2 + 18,
    },
  };
}

/**
 * 将拓扑中的物理 GPU 与动态 GPU 指标对齐映射到蓝图加速卡槽位。
 */
export function mapGPUsToBlueprintSlots(
  slotCount: number,
  gpuNodes: GraphNode[],
  gpuMetrics: GPUDynamicMetric[]
): MappedGPUSlot[] {
  const sortedGPUs = [...gpuNodes].sort((a, b) => {
    const ia = Number(a.metadata?.gpu_index ?? 999);
    const ib = Number(b.metadata?.gpu_index ?? 999);
    if (ia !== ib) return ia - ib;
    return a.name.localeCompare(b.name, undefined, { numeric: true });
  });
  const hasExplicitIndices = sortedGPUs.some(
    (n) => n.metadata?.gpu_index !== undefined && n.metadata?.gpu_index !== null
  );
  return Array.from({ length: slotCount }, (_, slotIndex) => {
    const directMetric = gpuMetrics.find((m) => m.index === slotIndex);
    const matchedNode = hasExplicitIndices
      ? sortedGPUs.find((n) => Number(n.metadata?.gpu_index) === slotIndex)
      : sortedGPUs[slotIndex];
    const fallbackMetric =
      directMetric ??
      (matchedNode && matchedNode.metadata?.gpu_index !== undefined
        ? gpuMetrics.find((m) => m.index === Number(matchedNode.metadata?.gpu_index))
        : undefined);
    return {
      slotIndex,
      gpuNode: matchedNode,
      metric: fallbackMetric,
    };
  });
}
