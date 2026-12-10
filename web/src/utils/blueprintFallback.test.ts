import { describe, expect, it } from "vitest";
import {
  DEFAULT_NON_PCIE_ACCELERATOR_GLB,
  DEFAULT_NON_PCIE_HEATSINK_GLB,
  buildParametricFallbackBlueprint,
  mapGPUsToBlueprintSlots,
  resolveAcceleratorGlbAssetPath,
  resolveAcceleratorHeatsinkGlbAssetPath,
} from "./blueprintFallback";
import type { NodeRecord, NodeTopologyResponse } from "../types/backplane";

describe("blueprintFallback", () => {
  it("builds a 4U parametric blueprint for multi-GPU unmatched nodes", () => {
    const node = {
      id: "n1",
      status: "online",
      host: {
        hostname: "gpu-box",
        os: "linux",
        arch: "amd64",
        cpu_cores: 64,
        mem_total_bytes: 0,
        mem_used_bytes: 0,
        dmi: { sys_vendor: "Supermicro", product_name: "SYS-420GP-TNAR" },
      },
    } as NodeRecord;

    const topo: NodeTopologyResponse = {
      node_id: "n1",
      collected_at_unix: 1,
      topology_hash: "h",
      graph: {
        nodes: [
          { id: "c0", kind: "CPU_SOCKET", name: "CPU0", status: "online" },
          { id: "c1", kind: "CPU_SOCKET", name: "CPU1", status: "online" },
          ...Array.from({ length: 6 }, (_, i) => ({
            id: `g${i}`,
            kind: "GPU" as const,
            name: `GPU ${i}`,
            status: "online" as const,
            metadata: { gpu_index: i },
          })),
        ],
        edges: [],
      },
    };

    const bp = buildParametricFallbackBlueprint(node, topo);
    expect(bp.chassis.u_height).toBe(4);
    expect(bp.motherboard.cpus).toHaveLength(2);
    expect(bp.accelerators?.slots).toHaveLength(6);
  });

  it("maps GPUs and metrics by gpu_index cleanly", () => {
    const mapped = mapGPUsToBlueprintSlots(
      4,
      [
        { id: "g2", kind: "GPU", name: "Ascend", status: "online", metadata: { gpu_index: 2 } },
        { id: "g0", kind: "GPU", name: "Ascend", status: "online", metadata: { gpu_index: 0 } },
      ],
      [{ bdf: "0000:c3:00.0", vendor: "huawei", index: 2, name: "Ascend 910B4", util_gpu_pct: 55, util_mem_pct: 12, mem_used_mb: 100, mem_total_mb: 32768, temp_c: 48, power_w: 95, power_limit_w: 280, ecc_corrected: 0, ecc_uncorrected: 0 }]
    );
    expect(mapped[0].gpuNode?.id).toBe("g0");
    expect(mapped[1].gpuNode).toBeUndefined();
    expect(mapped[2].metric?.temp_c).toBe(48);
  });

  it("resolves non-PCIe accelerator layouts to the shared SXM2 GLB by default", () => {
    expect(resolveAcceleratorGlbAssetPath({ layout: "sxm-baseboard" })).toBe(
      DEFAULT_NON_PCIE_ACCELERATOR_GLB
    );
    expect(resolveAcceleratorGlbAssetPath({ layout: "oam-baseboard" })).toBe(
      DEFAULT_NON_PCIE_ACCELERATOR_GLB
    );
    expect(resolveAcceleratorGlbAssetPath({ layout: "pcie-fhfl" })).toBeNull();
    expect(
      resolveAcceleratorGlbAssetPath({
        layout: "pcie-fhfl",
        model_glb: "/components/accelerators/custom/card.glb",
      })
    ).toBe("components/accelerators/custom/card.glb");
    expect(resolveAcceleratorHeatsinkGlbAssetPath({ layout: "sxm-baseboard" })).toBe(
      DEFAULT_NON_PCIE_HEATSINK_GLB
    );
    expect(resolveAcceleratorHeatsinkGlbAssetPath({ layout: "pcie-fhfl" })).toBeNull();
  });
});
