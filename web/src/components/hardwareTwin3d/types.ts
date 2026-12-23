// HardwareTwin3D 的展示层类型契约（从 HardwareTwin3D.tsx 拆出的模块级类型）。

import type { GPUDynamicMetric, GraphNode, NodeRecord, NodeTopologyResponse } from "../../types/backplane";

export type LidMode = "xray" | "open" | "closed";
export type CameraPreset = "iso" | "front" | "rear" | "top" | "left" | "right";

export interface InspectablePayload {
  id: string;
  kind: string;
  title: string;
  subtitle?: string;
  accent?: string;
  graphNode?: GraphNode;
  gpuMetric?: GPUDynamicMetric;
}

export interface HardwareTwin3DProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
  showHeatmap: boolean;
  showPeerLinks: boolean;
  uidActive?: boolean;
  onToggleHeatmap: () => void;
  onTogglePeerLinks: () => void;
  onOpenIssueModal?: () => void;
  onSwitchTo2D?: () => void;
}

/** 展示类开关快照：用于判断哪些子组/材质需要增量更新。 */
export interface DisplayToggles {
  lidMode: LidMode;
  showSilkscreen: boolean;
  showHeatmap: boolean;
  showPeerLinks: boolean;
  showAccHeatsink: boolean;
  uidActive: boolean;
}

/**
 * 场景创建 effect 暴露的增量更新句柄：展示开关与实时指标只触碰对应
 * 材质/可见性/子组，避免重建 WebGLRenderer、环境贴图与动画循环。
 */
export interface TwinSceneHandles {
  syncGpuVisuals: () => void;
  syncFanSubtitles: () => void;
  rebuildLid: () => void;
  rebuildFans: () => void;
  regenSilkscreenTextures: () => void;
  rebuildPsus: () => void;
  rebuildRisers: () => void;
  rebuildRearIo: () => void;
  rebuildPeerLinks: () => void;
  applyAccHeatsinkGeometry: () => void;
  applyUid: () => void;
}
