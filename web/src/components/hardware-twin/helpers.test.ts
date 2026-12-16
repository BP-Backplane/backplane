import { describe, expect, it } from "vitest";
import {
  buildFabricLinkMap,
  cardLinkHealth,
  compactDimmLabel,
  compactDimmSize,
  detectFabricTypes,
  dimmTooltip,
  fabricPanelTitle,
  groupListeningPorts,
  hccsBadgeText,
  hccsPeerLabels,
  isHccsHealthy,
  isPersistentMemory,
  linkColorForKind,
  linkUnitNameFor,
  persistentMemoryBadgeLabel,
  showCumulativeTraffic,
  showLiveTraffic,
  sortGpuNodes,
  uniquePeerEdges,
} from "./helpers";
import type {
  GPUDynamicMetric,
  GraphNode,
  HCCSCardStatus,
} from "../../types/backplane";

function node(id: string, kind: GraphNode["kind"], metadata?: Record<string, unknown>): GraphNode {
  return { id, kind, name: id, status: "online", metadata };
}

describe("linkColorForKind", () => {
  it("maps each semantic link kind to its legend color", () => {
    expect(linkColorForKind("pcie")).toBe("#38bdf8");
    expect(linkColorForKind("upi")).toBe("#64748b");
    expect(linkColorForKind("nvlink")).toBe("#10b981");
    expect(linkColorForKind("p2p")).toBe("#a855f7");
    expect(linkColorForKind("storage")).toBe("#f59e0b");
    expect(linkColorForKind("virt")).toBe("#14b8a6");
  });
});

describe("groupListeningPorts", () => {
  it("groups by proto|port|process, strips zone suffixes and dedupes addresses", () => {
    const grouped = groupListeningPorts([
      { proto: "tcp", port: 8080, address: "0.0.0.0:8080", process: "nginx" },
      { proto: "tcp", port: 8080, address: "127.0.0.1:8080%eth0", process: "nginx" },
      { proto: "tcp", port: 8080, address: "0.0.0.0:8080", process: "nginx" },
      { proto: "udp", port: 53, address: "*", pid: 123 },
      { proto: "udp", port: 53, address: "*% wlan0" },
    ]);
    expect(grouped).toHaveLength(3);
    expect(grouped[0]).toEqual({
      proto: "tcp",
      port: 8080,
      process: "nginx",
      pid: undefined,
      addresses: ["0.0.0.0:8080", "127.0.0.1:8080"],
    });
    expect(grouped[1].process).toBe("pid 123");
    expect(grouped[2].process).toBe("-");
  });

  it("returns empty array for undefined input", () => {
    expect(groupListeningPorts(undefined)).toEqual([]);
  });
});

describe("persistent memory detection", () => {
  it("detects pmem via is_pmem flag or type/technology text", () => {
    expect(isPersistentMemory(node("d1", "DIMM_SLOT", { is_pmem: true }))).toBe(true);
    expect(isPersistentMemory(node("d2", "DIMM_SLOT", { type: "NVDIMM" }))).toBe(true);
    expect(isPersistentMemory(node("d3", "DIMM_SLOT", { memory_technology: "Persistent" }))).toBe(true);
    expect(isPersistentMemory(node("d4", "DIMM_SLOT", { type: "DDR4" }))).toBe(false);
  });

  it("prefers Optane label when brand matches, else generic NVDIMM label", () => {
    const optane = node("d1", "DIMM_SLOT", { manufacturer: "Intel Optane", is_pmem: true });
    expect(persistentMemoryBadgeLabel(optane)).toBe("持久内存 (Optane PMem)");
    const generic = { ...node("d2", "DIMM_SLOT", { is_pmem: true }), name: "CPU0_DIMM_A1" };
    expect(persistentMemoryBadgeLabel(generic)).toBe("持久内存 (NVDIMM / PMem)");
    expect(persistentMemoryBadgeLabel(node("d3", "DIMM_SLOT", {}))).toBeNull();
  });
});

describe("DIMM label & size compaction", () => {
  it("compacts MB sizes >= 1024 to G and normalizes units", () => {
    expect(compactDimmSize("32768 MB")).toBe("32G");
    expect(compactDimmSize("512 MB")).toBe("512M");
    expect(compactDimmSize("16 GB")).toBe("16G");
    expect(compactDimmSize("Unknown")).toBe("Unknown");
  });

  it("strips DIMM/CPUx/Px prefixes from silkscreen labels", () => {
    expect(compactDimmLabel("DIMM_A1")).toBe("A1");
    expect(compactDimmLabel("CPU1_DIMM_B2")).toBe("DIMM_B2");
    expect(compactDimmLabel("P2-D4")).toBe("D4");
  });

  it("builds tooltip for populated and empty DIMMs", () => {
    expect(
      dimmTooltip({
        displayLabel: "DIMM_A1",
        populated: true,
        isPMem: true,
        rawSize: "32 GB",
        typeStr: "DDR5",
        speed: 4800,
      })
    ).toBe("DIMM_A1 [持久内存 PMem] · 32 GB DDR5 4800");
    expect(
      dimmTooltip({
        displayLabel: "DIMM_B1",
        populated: false,
        isPMem: false,
        rawSize: "",
        typeStr: "",
        speed: undefined,
      })
    ).toBe("DIMM_B1 · 空插槽");
  });
});

describe("HCCS helpers", () => {
  const healthy: HCCSCardStatus = {
    health_status: "OK",
    active_links: 4,
    total_links: 4,
    total_speed_gbps: 100,
    speed_per_link_gbps: 25,
  };

  it("judges fabric health from status, errors and link counts", () => {
    expect(isHccsHealthy(healthy)).toBe(true);
    expect(isHccsHealthy({ ...healthy, health_status: "" })).toBe(true);
    expect(isHccsHealthy({ ...healthy, total_errors: 1 })).toBe(false);
    expect(isHccsHealthy({ ...healthy, active_links: 3 })).toBe(false);
    expect(isHccsHealthy({ ...healthy, health_status: "Degraded" })).toBe(false);
  });

  it("formats badge text preferring per-link speed and falling back to average", () => {
    expect(hccsBadgeText(healthy)).toBe("HCCS 4×25G");
    expect(hccsBadgeText({ ...healthy, speed_per_link_gbps: undefined })).toBe("HCCS 4×25G");
    expect(hccsBadgeText({ ...healthy, speed_per_link_gbps: undefined, total_speed_gbps: 101 })).toBe("HCCS 4×25G");
  });

  it("derives peer labels preferring NPU index", () => {
    const mkPeer = (id: string, gpuIndex?: number, label?: string) =>
      ({
        node: node(id, "GPU", gpuIndex !== undefined ? { gpu_index: gpuIndex } : undefined),
        x: 0,
        y: 0,
        w: 0,
        h: 0,
        columnIndex: 0,
        displayLabel: label ?? id,
        heatRatio: 0,
        gpuMetric: gpuIndex !== undefined ? ({ index: gpuIndex } as GPUDynamicMetric) : undefined,
        attachedChildren: [],
      }) as const;

    const links = [
      {
        id: "l1",
        edge: { id: "e1", from: "g0", to: "g1", relation: "PEER_LINK", metadata: { link_type: "HCCS" } },
        kind: "nvlink" as const,
        from: mkPeer("g0", 0),
        to: mkPeer("g1", 1),
        path: "",
      },
      {
        id: "l2",
        edge: { id: "e2", from: "g0", to: "g2", relation: "PEER_LINK", metadata: { link_type: "PCIE" } },
        kind: "pcie" as const,
        from: mkPeer("g0", 0),
        to: mkPeer("g2", undefined, "GPU-2"),
        path: "",
      },
    ];
    expect(hccsPeerLabels(links as never, "g0")).toEqual(["NPU#1"]);
  });
});

describe("GPU interconnect helpers", () => {
  it("sorts GPU nodes by index with 999 fallback", () => {
    const a = { node: node("a", "GPU", { gpu_index: 2 }), gpuMetric: undefined };
    const b = { node: node("b", "GPU"), gpuMetric: { index: 0 } as GPUDynamicMetric };
    const c = { node: node("c", "NIC"), gpuMetric: undefined };
    const sorted = sortGpuNodes([a, b, c] as never);
    expect(sorted.map((n) => n.node.id)).toEqual(["b", "a"]);
  });

  it("builds bidirectional fabric link map from PEER_LINK edges only", () => {
    const map = buildFabricLinkMap([
      { id: "e1", from: "g0", to: "g1", relation: "PEER_LINK", metadata: { link_type: "hccs", speed_gbps: "25" } },
      { id: "e2", from: "g1", to: "g2", relation: "CONNECTS_TO" },
    ]);
    expect(map.get("g0|g1")).toEqual({ type: "HCCS", speed: 25 });
    expect(map.get("g1|g0")).toEqual({ type: "HCCS", speed: 25 });
    expect(map.has("g1|g2")).toBe(false);
  });

  it("dedupes peer edges by id", () => {
    expect(uniquePeerEdges([{ id: "a" }, { id: "b" }, { id: "a" }])).toEqual([{ id: "a" }, { id: "b" }]);
  });

  it("detects fabric types from edges and telemetry", () => {
    const edges = [
      { relation: "PEER_LINK", metadata: { link_type: "HCCS-1.0" } },
      { relation: "PEER_LINK", metadata: { link_type: "NVLink" } },
    ];
    expect(detectFabricTypes(edges, [])).toEqual({
      hasHCCS: true,
      hasNVLink: true,
      hasMetaXLink: false,
      hasXGMI: false,
    });
    expect(
      detectFabricTypes([], [{ index: 0, bdf: "", name: "", util_gpu_pct: 0, util_mem_pct: 0, mem_used_mb: 0, mem_total_mb: 0, temp_c: 0, power_w: 0, power_limit_w: 0, ecc_corrected: 0, ecc_uncorrected: 0, interconnect: { protocol: "MetaXLink", health_status: "OK", active_links: 1, total_links: 1 } }])
    ).toEqual({ hasHCCS: false, hasNVLink: false, hasMetaXLink: true, hasXGMI: false });
  });

  it("picks fabric panel title and unit labels by priority", () => {
    expect(fabricPanelTitle({ hasHCCS: true, hasNVLink: true, hasMetaXLink: true, isMetaX: true, hasXGMI: true, isNvidia: true })).toBe("HCCS 卡间互联矩阵与链路健康");
    expect(fabricPanelTitle({ hasHCCS: false, hasNVLink: true, hasMetaXLink: false, isMetaX: false, hasXGMI: false, isNvidia: true })).toBe("NVLink 卡间互联矩阵与链路健康");
    expect(fabricPanelTitle({ hasHCCS: false, hasNVLink: false, hasMetaXLink: false, isMetaX: true, hasXGMI: false, isNvidia: false })).toBe("MetaX PCIe / 卡间互联矩阵与链路健康");
    expect(fabricPanelTitle({ hasHCCS: false, hasNVLink: false, hasMetaXLink: false, isMetaX: false, hasXGMI: false, isNvidia: false })).toBe("加速卡互联矩阵与链路健康");
    expect(linkUnitNameFor({ hasHCCS: false, hasNVLink: false, hasMetaXLink: false, hasXGMI: true })).toBe("xGMI");
    expect(linkUnitNameFor({ hasHCCS: false, hasNVLink: false, hasMetaXLink: false, hasXGMI: false })).toBe("P2P/PIX");
  });

  it("chooses cumulative vs live traffic columns", () => {
    const withHccs = [{ gpuMetric: { hccs: {} as HCCSCardStatus } }];
    const withLive = [{ gpuMetric: { interconnect: { protocol: "MetaXLink", health_status: "OK", active_links: 1, total_links: 1, live_tx_mbs: 1 } } }];
    expect(showCumulativeTraffic(withHccs)).toBe(true);
    expect(showLiveTraffic(withHccs, true)).toBe(false);
    expect(showLiveTraffic(withLive, true)).toBe(true);
    expect(showLiveTraffic(withLive, false)).toBe(false);
  });

  it("summarizes per-card link health with ECC fallback for retries/errors", () => {
    const hccs = cardLinkHealth({
      h: { health_status: "OK", active_links: 4, total_links: 4, total_speed_gbps: 100, total_errors: 2, total_retries: 5 },
    });
    expect(hccs).toMatchObject({ health: "OK", activeLinks: 4, totalLinks: 4, retries: 5, errs: 2, ok: false, speedGbps: 100, uniGBs: 12.5, bidiGBs: 25 });

    const ic = cardLinkHealth({
      ic: { health_status: "", active_links: 2, total_links: 2 },
      eccCorrected: 3,
      eccUncorrected: 1,
    });
    expect(ic).toMatchObject({ health: "OK", retries: 3, errs: 1, ok: false });

    const empty = cardLinkHealth({});
    expect(empty).toMatchObject({ health: "OK", activeLinks: 0, totalLinks: 0, retries: 0, errs: 0, ok: true, speedGbps: 0, uniGBs: 0, bidiGBs: 0 });
  });
});