import { describe, expect, it } from "vitest";
import type { CoreCPUStat, DiagFinding, DiskPerfStat, SoftirqCoreStat } from "../types/backplane";
import {
  classifyDiskSaturation,
  coreModePct,
  cpuAnomalyLabel,
  cpuAnomalyLabels,
  diagSeverityBadge,
  formatCpuSlices,
  formatSoftirqRate,
  formatTimeSlicePct,
  rankCoresByMode,
  rankSoftirqCores,
  severityRank,
  sortFindingsBySeverity,
  summarizeSaturatedDisks,
} from "./perf";

function disk(partial: Partial<DiskPerfStat> = {}): DiskPerfStat {
  return {
    name: "sda",
    kind: "disk",
    size_bytes: 0,
    read_bps: 0,
    write_bps: 0,
    read_iops: 0,
    write_iops: 0,
    in_flight: 0,
    util_pct: 0,
    await_ms: 0,
    saturation_level: "none",
    ...partial,
  };
}

function core(partial: Partial<CoreCPUStat> = {}): CoreCPUStat {
  return {
    core_id: "cpu0",
    user_pct: 0,
    nice_pct: 0,
    system_pct: 0,
    idle_pct: 100,
    iowait_pct: 0,
    irq_pct: 0,
    softirq_pct: 0,
    steal_pct: 0,
    busy_pct: 0,
    ...partial,
  };
}

describe("classifyDiskSaturation", () => {
  it("classifies critical at util_pct >= 95 boundary", () => {
    expect(classifyDiskSaturation(disk({ util_pct: 94.9 }))).toBe("high");
    expect(classifyDiskSaturation(disk({ util_pct: 95 }))).toBe("critical");
    expect(classifyDiskSaturation(disk({ util_pct: 100 }))).toBe("critical");
  });

  it("classifies critical via in_flight >= 32 && await_ms >= 50", () => {
    expect(classifyDiskSaturation(disk({ util_pct: 50, in_flight: 32, await_ms: 50 }))).toBe("critical");
    // 单一条件不满足时不算 critical
    expect(classifyDiskSaturation(disk({ util_pct: 50, in_flight: 31, await_ms: 50 }))).toBe("high");
    expect(classifyDiskSaturation(disk({ util_pct: 50, in_flight: 32, await_ms: 49.9 }))).toBe("high");
  });

  it("classifies high at util_pct >= 80 or await_ms >= 20 boundaries", () => {
    expect(classifyDiskSaturation(disk({ util_pct: 79.9 }))).toBe("none");
    expect(classifyDiskSaturation(disk({ util_pct: 80 }))).toBe("high");
    expect(classifyDiskSaturation(disk({ await_ms: 19.9 }))).toBe("none");
    expect(classifyDiskSaturation(disk({ await_ms: 20 }))).toBe("high");
  });

  it("returns none for healthy disks and treats invalid numbers as zero", () => {
    expect(classifyDiskSaturation(disk({ util_pct: 12.5, await_ms: 1.2, in_flight: 0 }))).toBe("none");
    expect(classifyDiskSaturation({ util_pct: NaN, await_ms: undefined as never, in_flight: NaN } as never)).toBe("none");
  });
});

describe("summarizeSaturatedDisks", () => {
  it("filters out healthy disks and partitions", () => {
    const summary = summarizeSaturatedDisks([
      disk({ name: "sda", util_pct: 5 }),
      disk({ name: "sda1", kind: "partition", util_pct: 99 }),
    ]);
    expect(summary).toHaveLength(0);
  });

  it("sorts critical before high and by util/await descending within level", () => {
    const summary = summarizeSaturatedDisks([
      disk({ name: "sdb", util_pct: 82, await_ms: 3 }),
      disk({ name: "sdc", util_pct: 96, await_ms: 5 }),
      disk({ name: "sdd", util_pct: 97, await_ms: 55, in_flight: 40 }),
    ]);
    expect(summary.map((s) => s.disk.name)).toEqual(["sdd", "sdc", "sdb"]);
    expect(summary[0].level).toBe("critical");
    expect(summary[2].level).toBe("high");
  });

  it("builds Chinese reasons describing the triggering metrics", () => {
    const summary = summarizeSaturatedDisks([
      disk({ name: "nvme0n1", util_pct: 96, await_ms: 55, in_flight: 40 }),
    ]);
    expect(summary[0].reasons.join(" | ")).toContain("util 96.0%");
    expect(summary[0].reasons.join(" | ")).toContain("积压 40 · await 55.0ms");
  });

  it("attributes top IO processes only on path-level command match", () => {
    const summary = summarizeSaturatedDisks([disk({ name: "nvme0n1", util_pct: 96 })], [
      { pid: 101, command: "dd of=/dev/nvme0n1 bs=1M", read_bps: 0, write_bps: 300 * 1024 * 1024 },
      { pid: 202, command: "mkfs.ext4 /dev/nvme0n1p1", read_bps: 1024, write_bps: 512 },
      // 仅含裸设备名（非路径）不视为命中，避免 vda 误归 nvme0n1
      { pid: 303, command: "cat nvme0n1.log", read_bps: 9, write_bps: 0 },
      { pid: 404, command: "mysqld", read_bps: 5, write_bps: 2 },
    ]);
    expect(summary[0].top_io.map((p) => p.pid)).toEqual([101, 202]);
    expect(summary[0].top_io[0].total_bps).toBe(300 * 1024 * 1024);
  });

  it("yields no attribution when no path-level match exists", () => {
    const summary = summarizeSaturatedDisks([disk({ name: "vda", util_pct: 99 })], [
      { pid: 9, command: "fio --filename=/data", read_bps: 5, write_bps: 1 },
      { pid: 8, command: "dd if=/dev/zero", read_bps: 3, write_bps: 0 },
    ]);
    expect(summary[0].top_io).toEqual([]);
  });

  it("coerces non-finite metrics before building reasons and keeps sorting stable", () => {
    // 后端正常不会下发 NaN（in_flight 为 uint64），此处防御极端脏数据：
    // NaN 参与比较恒为 false，不会命中阈值，也不会漏进 "NaN%" 脏文案。
    const summary = summarizeSaturatedDisks([
      disk({ name: "sdx", util_pct: NaN, await_ms: NaN, in_flight: NaN }),
      disk({ name: "sdy", util_pct: 96 }),
    ]);
    expect(summary.map((s) => s.disk.name)).toEqual(["sdy"]);
  });
});

describe("CPU anomaly labels", () => {
  it("maps frozen anomaly ids to Chinese labels", () => {
    expect(cpuAnomalyLabel("high_iowait")).toBe("单核 IO-Wait 过高");
    expect(cpuAnomalyLabel("high_softirq")).toBe("单核 SoftIRQ 过高");
    expect(cpuAnomalyLabel("high_steal")).toBe("CPU Steal 过高");
    expect(cpuAnomalyLabel("single_core_saturated")).toBe("单核打满");
    expect(cpuAnomalyLabel("high_user_or_sys")).toBe("user/sys 时间片过高");
  });

  it("passes through unknown anomalies and handles missing lists", () => {
    expect(cpuAnomalyLabel("custom_flag")).toBe("custom_flag");
    expect(cpuAnomalyLabels()).toEqual([]);
    expect(cpuAnomalyLabels(["high_steal", "unknown_x"])).toEqual(["CPU Steal 过高", "unknown_x"]);
  });
});

describe("coreModePct & rankCoresByMode", () => {
  it("picks the right slice per mode, falling back to 100-idle when busy_pct missing", () => {
    const c = core({ busy_pct: 35, iowait_pct: 12, softirq_pct: 8, steal_pct: 3 });
    expect(coreModePct(c, "busy")).toBe(35);
    expect(coreModePct(c, "iowait")).toBe(12);
    expect(coreModePct(c, "softirq")).toBe(8);
    expect(coreModePct(c, "steal")).toBe(3);
    const noBusy = core({ busy_pct: undefined as never, idle_pct: 60 });
    expect(coreModePct(noBusy, "busy")).toBe(40);
  });

  it("ranks cores with anomalies first, then by mode percentage, then core_id", () => {
    const cores = [
      core({ core_id: "cpu1", busy_pct: 99 }),
      core({ core_id: "cpu0", busy_pct: 40, anomalies: ["high_steal"] }),
      core({ core_id: "cpu3", busy_pct: 88, anomalies: ["high_iowait"] }),
      core({ core_id: "cpu2", busy_pct: 40 }),
    ];
    const ranked = rankCoresByMode(cores, "busy").map((c) => c.core_id);
    // 异常核在前（按 busy 降序），随后无异常核按 busy 降序、cpu_id 兜底
    expect(ranked).toEqual(["cpu3", "cpu0", "cpu1", "cpu2"]);
  });

  it("sorts iowait mode by iowait percentage", () => {
    const cores = [
      core({ core_id: "cpu0", iowait_pct: 5 }),
      core({ core_id: "cpu1", iowait_pct: 45 }),
      core({ core_id: "cpu2", iowait_pct: 45 }),
    ];
    expect(rankCoresByMode(cores, "iowait").map((c) => c.core_id)).toEqual(["cpu1", "cpu2", "cpu0"]);
  });
});

describe("severity sorting & badges", () => {
  const finding = (id: string, severity: DiagFinding["severity"]): DiagFinding => ({
    id,
    category: "cpu",
    severity,
    title: id,
    summary: "",
    evidence: [],
    culprits: [],
    suggestions: [],
  });

  it("orders critical > warning > info stably", () => {
    const sorted = sortFindingsBySeverity([
      finding("a", "info"),
      finding("b", "critical"),
      finding("c", "warning"),
      finding("d", "info"),
      finding("e", "critical"),
    ]);
    expect(sorted.map((f) => f.id)).toEqual(["b", "e", "c", "a", "d"]);
  });

  it("exposes numeric severity ranks and badge tones", () => {
    expect(severityRank("critical")).toBeGreaterThan(severityRank("warning"));
    expect(severityRank("warning")).toBeGreaterThan(severityRank("info"));
    expect(severityRank("none")).toBe(0);
    expect(diagSeverityBadge("critical").label).toBe("严重");
    expect(diagSeverityBadge("none").label).toBe("健康");
  });
});

describe("formatters", () => {
  it("formatTimeSlicePct clamps negatives/invalid to 0.0% and caps at 100", () => {
    expect(formatTimeSlicePct(12.34)).toBe("12.3%");
    expect(formatTimeSlicePct(0)).toBe("0.0%");
    expect(formatTimeSlicePct(-3)).toBe("0.0%");
    expect(formatTimeSlicePct(undefined)).toBe("0.0%");
    expect(formatTimeSlicePct(137)).toBe("100.0%");
  });

  it("formatCpuSlices skips zero slices and keeps order", () => {
    const c = core({ user_pct: 20.5, system_pct: 5, idle_pct: 74.5, iowait_pct: 0 });
    expect(formatCpuSlices(c)).toBe("user 20.5% · system 5.0% · idle 74.5%");
    expect(formatCpuSlices(null)).toBe("-");
    expect(formatCpuSlices(core())).toBe("idle 100.0%");
    expect(formatCpuSlices(c, false)).toContain("nice 0.0%");
  });

  it("formatSoftirqRate scales with k/s suffix", () => {
    expect(formatSoftirqRate(0)).toBe("0/s");
    expect(formatSoftirqRate(12.34)).toBe("12.3/s");
    expect(formatSoftirqRate(999)).toBe("999.0/s");
    expect(formatSoftirqRate(12345)).toBe("12.3k/s");
    expect(formatSoftirqRate(undefined)).toBe("0/s");
  });

  it("rankSoftirqCores sorts by total rate descending", () => {
    const rows: SoftirqCoreStat[] = [
      { core_id: "cpu0", net_rx_per_sec: 1, net_tx_per_sec: 0, block_per_sec: 0, timer_per_sec: 0, tasklet_per_sec: 0, rcu_per_sec: 0, sched_per_sec: 0, total_per_sec: 1 },
      { core_id: "cpu3", net_rx_per_sec: 500, net_tx_per_sec: 10, block_per_sec: 5, timer_per_sec: 2, tasklet_per_sec: 0, rcu_per_sec: 0, sched_per_sec: 0, total_per_sec: 517 },
      { core_id: "cpu2", net_rx_per_sec: 0, net_tx_per_sec: 0, block_per_sec: 0, timer_per_sec: 0, tasklet_per_sec: 0, rcu_per_sec: 0, sched_per_sec: 0, total_per_sec: 0 },
    ];
    expect(rankSoftirqCores(rows).map((r) => r.core_id)).toEqual(["cpu3", "cpu0", "cpu2"]);
  });
});
