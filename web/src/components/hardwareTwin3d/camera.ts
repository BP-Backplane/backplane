// HardwareTwin3D 的相机预设坐标计算（从 HardwareTwin3D.tsx 拆出的纯函数）。

import type { HardwareBlueprint3D } from "../../types/blueprint";
import { MM_TO_UNIT } from "../../utils/server3DParts";
import type { CameraPreset } from "./types";

export function presetCoordinates(preset: CameraPreset, bp: HardwareBlueprint3D): [number, number, number] {
  const span = Math.max(bp.chassis.width_mm, bp.chassis.depth_mm) * MM_TO_UNIT;
  const dist = span * 1.12;
  switch (preset) {
    case "front":
      return [0, bp.chassis.height_mm * MM_TO_UNIT * 0.55, dist];
    case "rear":
      return [0, bp.chassis.height_mm * MM_TO_UNIT * 0.55, -dist];
    case "top":
      return [0, dist * 1.08, 0.08];
    case "left":
      return [-dist, bp.chassis.height_mm * MM_TO_UNIT * 0.78, 0];
    case "right":
      return [dist, bp.chassis.height_mm * MM_TO_UNIT * 0.78, 0];
    case "iso":
    default:
      return [dist * 0.66, dist * 0.54, dist * 0.72];
  }
}
