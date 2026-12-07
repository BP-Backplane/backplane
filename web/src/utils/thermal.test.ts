import { describe, expect, it } from "vitest";
import { computeHardwareTwinLayout } from "./layout";
import { generateBlueprintIssueMarkdown, heatToColor } from "./thermal";
import type { NodeRecord, NodeTopologyResponse } from "../types/backplane";

describe("thermal & layout utilities", () => {
  it("clamps heatToColor between blue and red", () => {
    expect(heatToColor(0)).toBe("rgb(59, 130, 246)");
    expect(heatToColor(1)).toBe("rgb(239, 68, 68)");
    expect(heatToColor(5)).toBe("rgb(239, 68, 68)");
  });

  it("computes non-overlapping hardware twin layout and preserves peer links", () => {
    const topo: NodeTopologyResponse = {
      node_id: "node-1",
      collected_at_unix: 1000,
      topology_hash: "abc",
      gpu_metrics: [
        {
          vendor: "nvidia",
          index: 0,
          bdf: "0000:1c:00.0",
          name: "Tesla V100",
          util_gpu_pct: 85,
          util_mem_pct: 50,
          mem_used_mb: 16384,
          mem_total_mb: 32768,
          temp_c: 62,
          power_w: 180,
          power_limit_w: 300,
          ecc_corrected: 0,
          ecc_uncorrected: 0,
        },
        {
          vendor: "nvidia",
          index: 1,
          bdf: "0000:1d:00.0",
          name: "Tesla V100",
          util_gpu_pct: 10,
          util_mem_pct: 10,
          mem_used_mb: 1024,
          mem_total_mb: 32768,
          temp_c: 35,
          power_w: 55,
          power_limit_w: 300,
          ecc_corrected: 0,
          ecc_uncorrected: 0,
        },
      ],
      graph: {
        nodes: [
          { id: "node-1:cpu:0", kind: "CPU_SOCKET", name: "CPU0", status: "online" },
          { id: "node-1:pcie-slot:0", kind: "PCIE_SLOT", name: "GPU0_SW2", status: "online" },
          { id: "node-1:pcie-slot:1", kind: "PCIE_SLOT", name: "GPU1_SW2", status: "online" },
          { id: "node-1:gpu:0000:1c:00.0", kind: "GPU", name: "Tesla V100", status: "online", metadata: { bdf: "0000:1c:00.0" } },
          { id: "node-1:gpu:0000:1d:00.0", kind: "GPU", name: "Tesla V100", status: "online", metadata: { bdf: "0000:1d:00.0" } },
        ],
        edges: [
          { id: "e1", from: "node-1:cpu:0", to: "node-1:pcie-slot:0", relation: "CONTAINS" },
          { id: "e2", from: "node-1:cpu:0", to: "node-1:pcie-slot:1", relation: "CONTAINS" },
          { id: "e3", from: "node-1:gpu:0000:1c:00.0", to: "node-1:pcie-slot:0", relation: "MOUNTED_ON" },
          { id: "e4", from: "node-1:gpu:0000:1d:00.0", to: "node-1:pcie-slot:1", relation: "MOUNTED_ON" },
          { id: "e5", from: "node-1:gpu:0000:1c:00.0", to: "node-1:gpu:0000:1d:00.0", relation: "PEER_LINK", metadata: { link_type: "NV2" } },
        ],
      },
    };

    const res = computeHardwareTwinLayout(topo);
    expect(res.byId["node-1:gpu:0000:1c:00.0"].heatRatio).toBeCloseTo(0.85, 2);
    expect(res.links.some((l) => l.edge.relation === "PEER_LINK")).toBe(true);

    const nodeRec: NodeRecord = {
      id: "node-1",
      status: "online",
      agent_version: "0.1.0",
      host: {
        hostname: "debian",
        os: "linux",
        kernel: "6.12",
        arch: "amd64",
        cpu_cores: 96,
        mem_total_bytes: 1024,
        mem_used_bytes: 512,
        uptime_sec: 100,
        dmi: { sys_vendor: "Inspur", product_name: "NF5288M5" },
      },
      last_seen: "",
      created_at: "",
    };
    const issue = generateBlueprintIssueMarkdown(nodeRec, topo);
    expect(issue).toContain("Inspur NF5288M5");
    expect(issue).toContain("GPU0_SW2");
  });

  it("places 32 DIMMs symmetrically flanking dual CPUs without overlap", () => {
    const dimmNodes = Array.from({ length: 32 }, (_, i) => {
      const cpuIdx = i < 16 ? 0 : 1;
      const slotIdx = i % 16;
      return {
        id: `n:dimm:${i}`,
        kind: "DIMM_SLOT" as const,
        name: `CPU${cpuIdx}_DIMM_${slotIdx}`,
        status: "online" as const,
        metadata: { populated: i % 2 === 0, size: "32 GB" },
      };
    });
    const topo: NodeTopologyResponse = {
      node_id: "n",
      collected_at_unix: 1000,
      topology_hash: "h",
      graph: {
        nodes: [
          { id: "n:cpu:0", kind: "CPU_SOCKET", name: "CPU0", status: "online" },
          { id: "n:cpu:1", kind: "CPU_SOCKET", name: "CPU1", status: "online" },
          ...dimmNodes,
        ],
        edges: [],
      },
    };

    const res = computeHardwareTwinLayout(topo);
    const items = res.items;
    expect(items.length).toBe(34);

    // Check pairwise non-overlap across all CPUs and DIMMs
    for (let i = 0; i < items.length; i++) {
      for (let j = i + 1; j < items.length; j++) {
        const a = items[i];
        const b = items[j];
        const overlapX = a.x < b.x + b.w && a.x + a.w > b.x;
        const overlapY = a.y < b.y + b.h && a.y + a.h > b.y;
        expect(overlapX && overlapY).toBe(false);
      }
    }

    const cpu0 = res.byId["n:cpu:0"];
    const cpu0Dimms = items.filter((it) => it.node.name.startsWith("CPU0_"));
    expect(cpu0Dimms.some((d) => d.x + d.w < cpu0.x)).toBe(true);
    expect(cpu0Dimms.some((d) => d.x > cpu0.x + cpu0.w)).toBe(true);
  });
});
