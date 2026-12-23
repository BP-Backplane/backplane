// HardwareTwin3D 的实时指标轻量签名（从 HardwareTwin3D.tsx 拆出的纯函数）。

import type { NodeTopologyResponse } from "../../types/backplane";

/** GPU 温度/利用率/功率的轻量签名：仅 GPU 指标变化时才重绘导风罩贴图。 */
export function twinGpuLiveSig(topo: NodeTopologyResponse): string {
  return (topo.gpu_metrics ?? [])
    .map((m) => `${m.index}|${m.name}|${m.temp_c}|${m.util_gpu_pct}|${m.power_w}`)
    .join(";");
}

/** 风扇转速签名：变化时只需刷新悬停卡副标题，无需触碰 GPU 贴图。 */
export function twinFanLiveSig(topo: NodeTopologyResponse): string {
  return (topo.sensors ?? [])
    .filter((s) => s.kind === "fan")
    .map((s) => `${s.name}|${s.value}|${s.unit}`)
    .join(";");
}
