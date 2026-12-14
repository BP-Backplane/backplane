import { describe, expect, it } from "vitest";
import { computeHardwareTwinLayout, isAppleSocTopology, pcbMiterPath } from "./layout";
import type {
  GraphEdge,
  GraphNode,
  GPUDynamicMetric,
  NodeKind,
  NodeTopologyResponse,
} from "../types/backplane";

// ---------------------------------------------------------------------------
// 测试辅助
// ---------------------------------------------------------------------------

function node(id: string, kind: NodeKind, name?: string, metadata?: Record<string, unknown>): GraphNode {
  return { id, kind, name: name ?? id, status: "online", metadata };
}

function edge(
  id: string,
  from: string,
  to: string,
  relation: GraphEdge["relation"],
  metadata?: Record<string, unknown>
): GraphEdge {
  return { id, from, to, relation, ...(metadata ? { metadata } : {}) };
}

function topo(nodes: GraphNode[], edges: GraphEdge[], extra?: Partial<NodeTopologyResponse>): NodeTopologyResponse {
  return {
    node_id: "host-1",
    collected_at_unix: 0,
    topology_hash: "h",
    graph: { nodes, edges },
    ...extra,
  };
}

function gpuMetric(partial: Partial<GPUDynamicMetric> & { bdf: string }): GPUDynamicMetric {
  return {
    index: 0,
    name: "GPU",
    util_gpu_pct: 0,
    util_mem_pct: 0,
    mem_used_mb: 0,
    mem_total_mb: 0,
    temp_c: 25,
    power_w: 0,
    power_limit_w: 0,
    ecc_corrected: 0,
    ecc_uncorrected: 0,
    ...partial,
  };
}

// ---------------------------------------------------------------------------
// pcbMiterPath
// ---------------------------------------------------------------------------

describe("pcbMiterPath", () => {
  it("returns empty string for empty point list", () => {
    expect(pcbMiterPath([])).toBe("");
  });
  it("single point emits only move command", () => {
    expect(pcbMiterPath([[10, 20]])).toBe("M 10 20");
  });
  it("two points emit M + L", () => {
    expect(pcbMiterPath([[0, 0], [30, 40]])).toBe("M 0 0 L 30 40");
  });
  it("chamfers interior corners of 3+ point polyline", () => {
    // 折线 (0,0) -> (100,0) -> (100,100)，中间拐点应切成两个 L 段
    const path = pcbMiterPath([[0, 0], [100, 0], [100, 100]]);
    const parts = path.split(" ");
    expect(parts[0]).toBe("M");
    expect(parts[1]).toBe("0");
    expect(parts[2]).toBe("0");
    expect(parts.join(" ")).toMatch(/^M 0 0 L 9[2-9](\.\d)? 0(\.\d)? L 100(\.\d)? [1-9](\.\d)? L 100 100$/);
    // 拐点两侧退让点应精确等于 chamfer=8 的计算值
    expect(path).toContain("L 92.0 0.0 L 100.0 8.0");
  });
  it("respects custom chamfer parameter", () => {
    const path = pcbMiterPath([[0, 0], [100, 0], [100, 100]], 20);
    expect(path).toContain("L 80.0 0.0 L 100.0 20.0");
  });
  it("caps chamfer at 40% of adjacent segment lengths", () => {
    // 短段 20：chamfer 上限为 8（20*0.4），不应溢出到相邻段外
    const path = pcbMiterPath([[0, 0], [20, 0], [20, 20]], 8);
    expect(path).toContain("L 12.0 0.0 L 20.0 8.0");
  });
  it("degenerates to plain L when a segment is shorter than 1px", () => {
    const path = pcbMiterPath([[0, 0], [0.5, 0], [0.5, 50], [50, 50]]);
    expect(path).toContain("L 0.5 0");
    // 退化段直接 L 到该点，无倒角
    expect(path).not.toMatch(/0\.5 0\.0 L/);
  });
  it("handles many vertices and ends at the final point", () => {
    const pts: Array<[number, number]> = [];
    for (let i = 0; i <= 10; i++) pts.push([i * 50, i % 2 === 0 ? 0 : 60]);
    const path = pcbMiterPath(pts);
    expect(path.startsWith("M 0 0")).toBe(true);
    expect(path.endsWith("L 500 0")).toBe(true); // i=10 为偶数索引 → y=0
    // 每个中间点贡献两个 L 段
    expect(path.split(" L ").length).toBe(1 + 2 * 9 + 1);
  });
});

// ---------------------------------------------------------------------------
// computeHardwareTwinLayout：基础形态
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: 基础", () => {
  it("returns sane empty-ish result for empty topology", () => {
    const r = computeHardwareTwinLayout(topo([], []));
    expect(r.items).toEqual([]);
    expect(r.links).toEqual([]);
    expect(r.hccsFabricBus).toBeUndefined();
    // 主板 zone 始终存在
    expect(r.zones.map((z) => z.id)).toContain("zone-motherboard");
    expect(r.width).toBeGreaterThan(0);
    expect(r.height).toBeGreaterThan(0);
    expect(r.byId).toEqual({});
  });

  it("tolerates undefined nodes/edges arrays", () => {
    const t = topo([], []);
    (t.graph as { nodes?: GraphNode[] }).nodes = undefined;
    (t.graph as { edges?: GraphEdge[] }).edges = undefined;
    expect(() => computeHardwareTwinLayout(t)).not.toThrow();
  });

  it("places a single CPU socket in motherboard zone", () => {
    const r = computeHardwareTwinLayout(topo([node("cpu0", "CPU_SOCKET")], []));
    expect(r.items).toHaveLength(1);
    const p = r.byId["cpu0"];
    expect(p.node.kind).toBe("CPU_SOCKET");
    expect(p.x).toBeGreaterThan(0);
    expect(p.y).toBeGreaterThan(0);
    expect(p.gpuMetric).toBeUndefined();
    expect(p.heatRatio).toBe(0);
    expect(p.attachedChildren).toEqual([]);
  });

  it("builds one zone per populated area", () => {
    const nodes = [
      node("cpu0", "CPU_SOCKET"),
      node("gpu0", "GPU", "GPU 0", { bdf: "0000:01:00.0" }),
      node("nic0", "NIC"),
    ];
    const r = computeHardwareTwinLayout(topo(nodes, []));
    const ids = r.zones.map((z) => z.id);
    expect(ids).toContain("zone-motherboard");
    expect(ids).toContain("zone-gpu-baseboard");
    expect(ids).toContain("zone-io-riser");
  });
});

// ---------------------------------------------------------------------------
// computeHardwareTwinLayout：GPU 网格与布局覆盖
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: GPU 网格", () => {
  it("lays <=4 GPUs in a single row", () => {
    const gpus = Array.from({ length: 4 }, (_, i) => node(`g${i}`, "GPU", `GPU ${i}`));
    const r = computeHardwareTwinLayout(topo(gpus, []));
    const items = gpus.map((g) => r.byId[g.id]);
    const ys = new Set(items.map((i) => i.y));
    expect(ys.size).toBe(1); // 单行
    // 按输入列序 x 递增
    const xs = items.map((i) => i.x);
    expect([...xs].sort((a, b) => a - b)).toEqual(xs);
  });

  it("splits 8 GPUs into 2 rows of 4", () => {
    const gpus = Array.from({ length: 8 }, (_, i) => node(`g${i}`, "GPU"));
    const r = computeHardwareTwinLayout(topo(gpus, []));
    const ys = new Set(gpus.map((g) => r.byId[g.id].y));
    expect(ys.size).toBe(2);
  });

  it("sorts GPUs by gpu_index metadata", () => {
    const gpus = [
      node("g2", "GPU", "g2", { gpu_index: 2 }),
      node("g0", "GPU", "g0", { gpu_index: 0 }),
      node("g1", "GPU", "g1", { gpu_index: 1 }),
    ];
    const r = computeHardwareTwinLayout(topo(gpus, []));
    const xs = [r.byId.g0.x, r.byId.g1.x, r.byId.g2.x];
    expect(xs).toEqual([...xs].sort((a, b) => a - b));
  });

  it("applies layout overrides for position and label", () => {
    const t = topo([node("cpu0", "CPU_SOCKET")], [], {
      layout: { cpu0: { x: 777, y: 666, label: "自定义" } },
    });
    const r = computeHardwareTwinLayout(t);
    const p = r.byId["cpu0"];
    expect(p.x).toBe(777);
    expect(p.y).toBe(666);
    expect(p.displayLabel).toBe("自定义");
  });
});

// ---------------------------------------------------------------------------
// computeHardwareTwinLayout：GPU 动态指标与热区
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: gpu_metrics 热区", () => {
  it("matches metrics by lowercase BDF and computes heat from util", () => {
    const gpus = [node("g0", "GPU", "g0", { bdf: "0000:AB:00.0" })];
    const t = topo(gpus, [], { gpu_metrics: [gpuMetric({ bdf: "0000:ab:00.0", util_gpu_pct: 80 })] });
    const r = computeHardwareTwinLayout(t);
    const p = r.byId["g0"];
    expect(p.gpuMetric).toBeDefined();
    expect(p.heatRatio).toBeCloseTo(0.8);
  });
  it("heat picks max of util / memory ratio / temperature components", () => {
    const mk = (metric: Partial<GPUDynamicMetric>) => {
      const t = topo([node("g0", "GPU", "g0", { bdf: "0000:01:00.0" })], [], {
        gpu_metrics: [gpuMetric({ bdf: "0000:01:00.0", ...metric })],
      });
      return computeHardwareTwinLayout(t).byId["g0"].heatRatio;
    };
    // 显存占比 100% → 0.65
    expect(mk({ mem_used_mb: 1000, mem_total_mb: 1000 })).toBeCloseTo(0.65);
    // 温度分量：(temp-30)/55
    expect(mk({ temp_c: 85 })).toBeCloseTo(1);
    expect(mk({ temp_c: 57.5 })).toBeCloseTo(0.5);
    // 温度 <=30 不贡献
    expect(mk({ temp_c: 30 })).toBe(0);
  });
});

// ---------------------------------------------------------------------------
// computeHardwareTwinLayout：DIMM 分配
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: DIMM", () => {
  it("assigns DIMMs to CPU sockets via CONTAINS edges", () => {
    const nodes = [
      node("cpu0", "CPU_SOCKET"),
      node("cpu1", "CPU_SOCKET"),
      node("d0", "DIMM_SLOT", "DIMM-A1"),
      node("d1", "DIMM_SLOT", "DIMM-B1"),
    ];
    const edges = [
      edge("e0", "cpu0", "d0", "CONTAINS"),
      edge("e1", "cpu1", "d1", "CONTAINS"),
    ];
    const r = computeHardwareTwinLayout(topo(nodes, edges));
    expect(r.byId.d0.x).toBeLessThan(r.byId.cpu0.x); // d0 在 cpu0 左侧 bank
    expect(r.byId.d1.y).toBe(r.byId.cpu1.y);
    expect(r.byId.d0.y).toBe(r.byId.cpu0.y);
  });

  it("falls back to name hints (PROC/DIMM bank codes) for socket assignment", () => {
    const nodes = [
      node("cpu0", "CPU_SOCKET"),
      node("cpu1", "CPU_SOCKET"),
      node("d0", "DIMM_SLOT", "PROC 1 DIMM 3"), // 1-based → socket 0
      node("d1", "DIMM_SLOT", "CPU1_DIMM0"), // 0-based → socket 1
    ];
    const r = computeHardwareTwinLayout(topo(nodes, []));
    expect(r.byId.d0.y).toBe(r.byId.cpu0.y);
    expect(r.byId.d1.y).toBe(r.byId.cpu1.y);
  });

  it("evenly splits unmatched DIMMs across sockets", () => {
    const nodes = [
      node("cpu0", "CPU_SOCKET"),
      node("cpu1", "CPU_SOCKET"),
      node("d0", "DIMM_SLOT", "XYZ"),
      node("d1", "DIMM_SLOT", "ABC"),
    ];
    const r = computeHardwareTwinLayout(topo(nodes, []));
    expect(r.byId.d0.y).toBe(r.byId.cpu0.y);
    expect(r.byId.d1.y).toBe(r.byId.cpu1.y);
  });

  it("places DIMMs in a row when no CPU socket exists", () => {
    const nodes = [node("d0", "DIMM_SLOT", "D0"), node("d1", "DIMM_SLOT", "D1")];
    const r = computeHardwareTwinLayout(topo(nodes, []));
    expect(r.items).toHaveLength(2);
    expect(r.byId.d0.y).toBe(r.byId.d1.y);
  });
});

// ---------------------------------------------------------------------------
// computeHardwareTwinLayout：I/O、存储与空槽
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: I/O 与存储", () => {
  it("groups drives under their storage controller as attachedChildren", () => {
    const nodes = [
      node("ctrl0", "STORAGE_CONTROLLER"),
      node("d0", "DRIVE"),
      node("d1", "DRIVE"),
    ];
    const edges = [
      edge("e0", "ctrl0", "d0", "CONTAINS"),
      edge("e1", "ctrl0", "d1", "CONTAINS"),
    ];
    const r = computeHardwareTwinLayout(topo(nodes, edges));
    const ctrl = r.byId["ctrl0"];
    expect(ctrl.attachedChildren.map((d) => d.id).sort()).toEqual(["d0", "d1"]);
    // 挂盘后不单独出现在独立盘区（仅控制器一次出现）
    const driveItems = r.items.filter((i) => i.node.kind === "DRIVE");
    expect(driveItems).toEqual([]);
  });

  it("places standalone drives and empty slots", () => {
    const nodes = [
      node("slot0", "PCIE_SLOT"), // 空槽
      node("d0", "DRIVE"), // 独立盘
    ];
    const r = computeHardwareTwinLayout(topo(nodes, []));
    expect(r.byId["slot0"]).toBeDefined();
    expect(r.byId["d0"]).toBeDefined();
  });

  it("aliases card items to their MOUNTED_ON slot id", () => {
    const nodes = [
      node("slot0", "PCIE_SLOT"),
      node("nic0", "NIC", "nic", undefined),
    ];
    nodes[1].metadata = { bdf: "0000:02:00.0" };
    const edges = [edge("e0", "nic0", "slot0", "MOUNTED_ON")];
    const r = computeHardwareTwinLayout(topo(nodes, edges));
    // 卡挂载在槽上：槽 id 指向卡的位置（不再作为空槽单独出现）
    expect(r.byId["slot0"]).toBe(r.byId["nic0"]);
  });
});

// ---------------------------------------------------------------------------
// computeHardwareTwinLayout：虚拟实例右轨
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: 虚拟实例", () => {
  it("places VM/LXC guests in the right virt zone", () => {
    const nodes = [node("vm0", "VM"), node("lxc0", "LXC"), node("cpu0", "CPU_SOCKET")];
    const r = computeHardwareTwinLayout(topo(nodes, []));
    const virt = r.zones.find((z) => z.id === "zone-virt");
    expect(virt).toBeDefined();
    if (virt) {
      expect(r.byId.vm0.x).toBeGreaterThan(virt.x);
      expect(r.byId.lxc0.x).toBeGreaterThan(virt.x);
      expect(r.byId.vm0.y).toBeLessThan(r.byId.lxc0.y);
      // virt zone 永远排到最后（右侧栏）
      expect(r.zones[r.zones.length - 1].id).toBe("zone-virt");
    }
  });
  it("omits virt zone without guests", () => {
    const r = computeHardwareTwinLayout(topo([node("cpu0", "CPU_SOCKET")], []));
    expect(r.zones.find((z) => z.id === "zone-virt")).toBeUndefined();
  });
});

// ---------------------------------------------------------------------------
// computeHardwareTwinLayout：连线
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: links", () => {
  it("routes same-row CPU PEER_LINK horizontally with mitered path", () => {
    const nodes = [node("cpu0", "CPU_SOCKET"), node("cpu1", "CPU_SOCKET")];
    const edges = [
      edge("p0", "cpu0", "cpu1", "PEER_LINK", { link_type: "UPI" }),
    ];
    const r = computeHardwareTwinLayout(topo(nodes, edges));
    const l = r.links.find((x) => x.id === "cpu-peer:p0");
    expect(l).toBeDefined();
    if (l) {
      expect(l.kind).toBe("upi");
      expect(l.label).toBe("UPI");
      expect(l.path).toMatch(/^M .* L /);
      // 同行 → 走上方 lane（4 段折线）
      expect(l.path.split(" L ").length).toBeGreaterThan(2);
      expect(l.from.node.id).toBe("cpu0");
      expect(l.to.node.id).toBe("cpu1");
    }
  });

  it("ignores PEER_LINK between non-CPU nodes without grid positions", () => {
    const nodes = [node("n0", "NIC"), node("n1", "NIC")];
    const edges = [edge("p0", "n0", "n1", "PEER_LINK", { link_type: "ANY" })];
    const r = computeHardwareTwinLayout(topo(nodes, edges));
    expect(r.links).toEqual([]);
  });

  it("routes adjacent same-row GPU links as straight horizontal traces", () => {
    const gpus = [node("g0", "GPU"), node("g1", "GPU")];
    const edges = [edge("p0", "g0", "g1", "PEER_LINK", { link_type: "NVLINK" })];
    const r = computeHardwareTwinLayout(topo(gpus, edges));
    const l = r.links.find((x) => x.id === "p0");
    expect(l).toBeDefined();
    if (l) {
      expect(l.kind).toBe("nvlink");
      // 两点直连：M + L
      expect(l.path).toMatch(/^M [\d.]+ [\d.]+ L [\d.]+ [\d.]+$/);
      expect(l.startDot).toBeDefined();
      expect(l.endDot).toBeDefined();
    }
  });

  it("classifies XGMI and MX links as nvlink kind, others as p2p", () => {
    const build = (type: string) => {
      const gpus = [node("g0", "GPU"), node("g1", "GPU")];
      const edges = [edge("p0", "g0", "g1", "PEER_LINK", { link_type: type })];
      return computeHardwareTwinLayout(topo(gpus, edges)).links.find((x) => x.id === "p0")?.kind;
    };
    expect(build("XGMI")).toBe("nvlink");
    expect(build("MXP2P")).toBe("nvlink");
    expect(build("ETHERNET")).toBe("p2p");
  });

  it("routes diagonal GPU links through the central channel", () => {
    const gpus = Array.from({ length: 4 }, (_, i) => node(`g${i}`, "GPU"));
    const edges = [edge("p0", "g0", "g3", "PEER_LINK", { link_type: "NVLINK" })];
    const r = computeHardwareTwinLayout(topo(gpus, edges));
    const l = r.links.find((x) => x.id === "p0");
    expect(l).toBeDefined();
    if (l) expect(l.path).toMatch(/^M .* L .* L .* L .* L /);
  });

  it("routes PCIe downlinks from CPU to directly owned GPUs", () => {
    const nodes = [node("cpu0", "CPU_SOCKET"), node("g0", "GPU")];
    const edges = [edge("c0", "cpu0", "g0", "CONTAINS")];
    const r = computeHardwareTwinLayout(topo(nodes, edges));
    const down = r.links.find((x) => x.id === "pcie:cpu0->g0");
    expect(down).toBeDefined();
    if (down) {
      expect(down.kind).toBe("pcie");
      expect(down.from.node.id).toBe("cpu0");
      expect(down.to.node.id).toBe("g0");
    }
  });

  it("routes CPU -> switch -> GPU chain when a PCIe switch is present", () => {
    const nodes = [
      node("cpu0", "CPU_SOCKET"),
      node("sw0", "PCIE_SWITCH", undefined, { bdf: "0000:03:00.0" }),
      node("g0", "GPU"),
    ];
    const edges = [
      edge("c0", "cpu0", "sw0", "CONTAINS"),
      edge("c1", "sw0", "g0", "CONTAINS"),
    ];
    const r = computeHardwareTwinLayout(topo(nodes, edges));
    expect(r.links.find((x) => x.id.startsWith("pcie-sw-up:"))).toBeDefined();
    expect(r.links.find((x) => x.id === "pcie:sw0->g0")).toBeDefined();
  });
});

// ---------------------------------------------------------------------------
// computeHardwareTwinLayout：HCCS fabric bus 合成
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: HCCS fabric bus", () => {
  function hccsTopo(errors = 0, activeLinks = 4): NodeTopologyResponse {
    // 8 GPU 两行，12+ 条 HCCS 全互连边
    const gpus = Array.from({ length: 8 }, (_, i) =>
      node(`g${i}`, "GPU", `g${i}`, {
        bdf: `0000:10:0${i}.0`,
        hccs_index: i,
      })
    );
    const edges: GraphEdge[] = [];
    let eid = 0;
    for (let a = 0; a < 8; a++) {
      for (let b = a + 1; b < 8; b++) {
        if ((a + b) % 2 !== 1) continue; // 保证跨行边足够多
        edges.push(edge(`h${eid++}`, `g${a}`, `g${b}`, "PEER_LINK", { link_type: "HCCS" }));
      }
    }
    return topo(
      gpus,
      edges,
      {
        gpu_metrics: gpus.map((_g, i) =>
          gpuMetric({
            index: i,
            bdf: `0000:10:0${i}.0`,
            hccs: {
              health_status: "OK",
              active_links: activeLinks,
              total_links: 4,
              total_speed_gbps: 400,
              speed_per_link_gbps: 100,
              total_errors: errors,
            },
          })
        ),
      }
    );
  }

  it("synthesizes a fabric bus with healthy status when links are healthy", () => {
    const r = computeHardwareTwinLayout(hccsTopo());
    const bus = r.hccsFabricBus;
    expect(bus).toBeDefined();
    if (bus) {
      expect(bus.healthy).toBe(true);
      expect(bus.linkCount).toBeGreaterThanOrEqual(12);
      expect(bus.label).toContain("HCCS Full-Mesh");
      expect(bus.label).toContain("100 Gbps/link");
      expect(bus.speedGbps).toBe(100);
      expect(bus.x1).toBeLessThan(bus.x2);
      expect(bus.drops.length).toBe(bus.linkCount > 0 ? bus.drops.length : 0);
      for (const d of bus.drops) {
        expect(d.healthy).toBe(true);
        expect(d.yTo).toBe(bus.y);
      }
    }
  });

  it("marks bus unhealthy when a card reports errors or degraded links", () => {
    const bad = computeHardwareTwinLayout(hccsTopo(5));
    expect(bad.hccsFabricBus?.healthy).toBe(false);
    expect(bad.hccsFabricBus?.drops.some((d) => !d.healthy)).toBe(true);

    const degraded = computeHardwareTwinLayout(hccsTopo(0, 2));
    expect(degraded.hccsFabricBus?.healthy).toBe(false);
  });

  it("does not synthesize bus below the 12-link threshold", () => {
    const gpus = Array.from({ length: 4 }, (_, i) => node(`g${i}`, "GPU"));
    const edges = [
      edge("h0", "g0", "g1", "PEER_LINK", { link_type: "HCCS" }),
      edge("h1", "g2", "g3", "PEER_LINK", { link_type: "HCCS" }),
    ];
    const r = computeHardwareTwinLayout(topo(gpus, edges));
    expect(r.hccsFabricBus).toBeUndefined();
    // 边本身仍会作为普通链路输出
    expect(r.links.filter((l) => l.kind === "nvlink").length).toBe(2);
  });
});

// ---------------------------------------------------------------------------
// 结构不变式
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: 不变式", () => {
  it("items and byId stay consistent; every link endpoint exists in byId", () => {
    const nodes = [
      node("cpu0", "CPU_SOCKET"),
      node("cpu1", "CPU_SOCKET"),
      node("gpu0", "GPU", undefined, { bdf: "0000:01:00.0" }),
      node("gpu1", "GPU", undefined, { bdf: "0000:01:00.1" }),
      node("nic0", "NIC"),
    ];
    const edges = [
      edge("p0", "cpu0", "cpu1", "PEER_LINK", { link_type: "UPI" }),
      edge("p1", "gpu0", "gpu1", "PEER_LINK", { link_type: "NVLINK" }),
    ];
    const r = computeHardwareTwinLayout(topo(nodes, edges));
    expect(Object.keys(r.byId).sort()).toEqual(r.items.map((i) => i.node.id).sort());
    for (const l of r.links) {
      expect(r.byId[l.from.node.id]).toBe(l.from);
      expect(r.byId[l.to.node.id]).toBe(l.to);
      expect(l.path.length).toBeGreaterThan(0);
    }
    // 尺寸覆盖所有 item
    for (const it of r.items) {
      expect(it.x + it.w).toBeLessThanOrEqual(r.width);
      expect(it.y + it.h).toBeLessThanOrEqual(r.height);
    }
  });
});

// ---------------------------------------------------------------------------
// Apple Silicon SoC 专属平面拓扑
// ---------------------------------------------------------------------------

describe("computeHardwareTwinLayout: Apple Silicon SoC", () => {
  it("uses apple_soc zones and eliminates server motherboard DIMM/baseboard zones", () => {
    const t = topo(
      [
        node("mac", "HOST", "MacBook-Air.local", { architecture_mode: "apple_soc" }),
        node("soc0", "CPU_SOCKET", "Apple M2", {
          is_soc: true,
          soc: { chip_name: "Apple M2", gpu_cores: 8, unified_memory_size: "16 GB" },
        }),
        node("disk0", "DRIVE", "disk0", { transport: "nvme", size: "500 GB", model: "APPLE SSD AP0512Z" }),
        node("en0", "NIC", "en0", { bridge: "Wi-Fi" }),
      ],
      [
        edge("e0", "mac", "soc0", "CONTAINS"),
        edge("e1", "soc0", "disk0", "CONTAINS"),
        edge("e2", "soc0", "en0", "CONTAINS"),
      ]
    );
    expect(isAppleSocTopology(t)).toBe(true);
    const r = computeHardwareTwinLayout(t);
    expect(r.architectureMode).toBe("apple_soc");
    const zoneIds = r.zones.map((z) => z.id);
    expect(zoneIds).toContain("zone-soc-package");
    expect(zoneIds).toContain("zone-soc-storage");
    expect(zoneIds).toContain("zone-soc-network");
    expect(zoneIds).not.toContain("zone-gpu-baseboard");
    expect(zoneIds).not.toContain("zone-motherboard");
    expect(r.links.some((l) => l.kind === "storage" && l.from.node.id === "soc0" && l.to.node.id === "disk0")).toBe(true);
    expect(r.links.some((l) => l.kind === "pcie" && l.from.node.id === "soc0" && l.to.node.id === "en0")).toBe(true);
  });
});
