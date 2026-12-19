import type {
  CoreCPUStat,
  DiagCategory,
  DiagFinding,
  DiagSeverity,
  DiskPerfStat,
  DiskSaturationLevel,
  SoftirqCoreStat,
} from "../types/backplane";

/**
 * P2 任务 7：性能分析视图纯函数工具集。
 * 与 pkg/protocol/perf.go 的后端阈值/标签语义对齐；本文件不做任何 I/O，
 * 供 NodePerfAnalysisView / CpuCoreHeatmap 以及 NodeServicesView（Wave 3 任务 8）复用。
 */

// ============================================================================
// 磁盘 IO 吃满判定（阈值严格对齐后端，签名冻结供 NodeServicesView 复用）
// ============================================================================

/**
 * 磁盘吃满判定输入：只要求阈值相关三字段。
 * 与 DiskPerfStat / DiskIOStat 均结构兼容，便于服务视图快照与性能快照直接复用。
 */
export type DiskSaturationInput = Partial<
  Pick<DiskPerfStat, "name" | "kind" | "util_pct" | "await_ms" | "in_flight">
>;

/**
 * 单盘吃满判定。阈值与后端严格一致：
 * - critical: util_pct >= 95 || (in_flight >= 32 && await_ms >= 50)
 * - high:     util_pct >= 80 || await_ms >= 20
 * - none:     其余
 * 非法/缺失数值按 0 处理，避免误报。
 */
export function classifyDiskSaturation(
  disk: Partial<Pick<DiskPerfStat, "util_pct" | "await_ms" | "in_flight">>
): DiskSaturationLevel {
  const util = disk.util_pct != null && Number.isFinite(disk.util_pct) ? disk.util_pct : 0;
  const awaitMs = disk.await_ms != null && Number.isFinite(disk.await_ms) ? disk.await_ms : 0;
  const inFlight = disk.in_flight != null && Number.isFinite(disk.in_flight) ? disk.in_flight : 0;
  if (util >= 95 || (inFlight >= 32 && awaitMs >= 50)) return "critical";
  if (util >= 80 || awaitMs >= 20) return "high";
  return "none";
}

/** 吃满盘告警摘要：按 critical > high 排序，保留入参盘引用与阈值指标快照。 */
export interface SaturatedDiskSummary {
  /** 阈值相关字段快照（非法/缺省数值已归一为有限数，文案层可放心使用） */
  disk: Partial<
    Pick<
      DiskPerfStat,
      | "name"
      | "kind"
      | "model"
      | "size_bytes"
      | "util_pct"
      | "await_ms"
      | "in_flight"
      | "read_bps"
      | "write_bps"
      | "read_iops"
      | "write_iops"
    >
  >;
  /** 原始入参盘引用（DiskPerfStat / DiskIOStat 等），供完整字段展示 */
  source: DiskSaturationInput;
  level: DiskSaturationLevel;
  /** 命中判定的原因列表（中文），如 ["util 96.0%", "积压 35 · await 55ms"] */
  reasons: string[];
  /** 命中判定时该盘 Top IO 进程（按 read_bps+write_bps 降序，最多 3 个） */
  top_io: Array<{ pid: number; command: string; total_bps: number }>;
}

/**
 * 汇总吃满/高危块设备。
 * @param disks 盘列表（仅关注 kind === "disk" 的整盘，避免与分区重复计数；无 kind 时全部纳入）
 * @param topIoProcesses Top IO 进程列表，用于按设备路径关键字归因（可缺省；无路径级命中时不归因）
 * @returns 按 critical > high > none 排序后的摘要列表；none 级被过滤
 */
export function summarizeSaturatedDisks(
  disks: DiskSaturationInput[],
  topIoProcesses?: Array<{ pid: number; command: string; read_bps: number; write_bps: number }>
): SaturatedDiskSummary[] {
  const levelRank: Record<DiskSaturationLevel, number> = { critical: 0, high: 1, none: 2 };
  const out: SaturatedDiskSummary[] = [];
  for (const disk of disks ?? []) {
    if (disk && disk.kind && disk.kind !== "disk") continue; // 分区不重复计入
    const level = classifyDiskSaturation(disk);
    if (level === "none") continue;
    // 统一使用与 classifyDiskSaturation 相同的归一化结果，
    // 防止极端 NaN/缺省值漏进 reasons 文案（产生 "NaN%" 之类的脏文本）。
    const util = disk.util_pct != null && Number.isFinite(disk.util_pct) ? disk.util_pct : 0;
    const awaitMs = disk.await_ms != null && Number.isFinite(disk.await_ms) ? disk.await_ms : 0;
    const inFlight = disk.in_flight != null && Number.isFinite(disk.in_flight) ? disk.in_flight : 0;
    const reasons: string[] = [];
    if (util >= 95) reasons.push(`util ${util.toFixed(1)}%`);
    else if (util >= 80) reasons.push(`util 偏高 ${util.toFixed(1)}%`);
    if (inFlight >= 32 && awaitMs >= 50) {
      reasons.push(`积压 ${Math.round(inFlight)} · await ${awaitMs.toFixed(1)}ms`);
    } else if (awaitMs >= 20) {
      reasons.push(`await 偏高 ${awaitMs.toFixed(1)}ms`);
    }
    const src = disk as Partial<
      Pick<
        DiskPerfStat,
        | "name"
        | "kind"
        | "model"
        | "size_bytes"
        | "util_pct"
        | "await_ms"
        | "in_flight"
        | "read_bps"
        | "write_bps"
        | "read_iops"
        | "write_iops"
      >
    >;
    out.push({
      disk: {
        name: src.name,
        kind: src.kind,
        model: src.model,
        size_bytes: src.size_bytes,
        util_pct: util,
        await_ms: awaitMs,
        in_flight: inFlight,
        read_bps: src.read_bps,
        write_bps: src.write_bps,
        read_iops: src.read_iops,
        write_iops: src.write_iops,
      },
      source: disk,
      level,
      reasons,
      top_io: attributeTopIo(disk, topIoProcesses),
    });
  }
  return out.sort((a, b) => {
    const byLevel = levelRank[a.level] - levelRank[b.level];
    if (byLevel !== 0) return byLevel;
    // 数值已在构建时归一为有限数，直接降序即可
    return (b.disk.util_pct ?? 0) - (a.disk.util_pct ?? 0) || (b.disk.await_ms ?? 0) - (a.disk.await_ms ?? 0);
  });
}

/**
 * 将 Top IO 进程按设备路径关键字归因到某块盘：
 * 仅匹配带路径的命令（如 /dev/nvme0n1、/data/nvme0n1），
 * 避免裸设备名子串（如 vda 之于 nvme0n1）误归因；无路径级命中时不归因。
 */
function attributeTopIo(
  disk: DiskSaturationInput,
  topIoProcesses?: Array<{ pid: number; command: string; read_bps: number; write_bps: number }>
): SaturatedDiskSummary["top_io"] {
  if (!topIoProcesses || topIoProcesses.length === 0) return [];
  const base = (disk.name ?? "").replace(/^\/dev\//, "");
  if (!base) return [];
  // 分区盘同时匹配整盘路径前缀（/dev/nvme0n1 也命中 nvme0n1p1 的命令）
  const pathKeys = [`/dev/${base}`, `/${base}`];
  const matched = topIoProcesses.filter((p) => {
    const cmd = (p.command ?? "").toLowerCase();
    return pathKeys.some((k) => cmd.includes(k.toLowerCase()));
  });
  if (matched.length === 0) return [];
  return matched
    .map((p) => ({ pid: p.pid, command: p.command, total_bps: (p.read_bps ?? 0) + (p.write_bps ?? 0) }))
    .filter((p) => p.total_bps > 0)
    .sort((a, b) => b.total_bps - a.total_bps)
    .slice(0, 3);
}

// ============================================================================
// CPU 异常标签中文映射（anomalies 取值与 CoreCPUStat.anomalies 冻结契约一致）
// ============================================================================

export const CPU_ANOMALY_LABELS: Record<string, string> = {
  high_iowait: "单核 IO-Wait 过高",
  high_softirq: "单核 SoftIRQ 过高",
  high_steal: "CPU Steal 过高",
  single_core_saturated: "单核打满",
  high_user_or_sys: "user/sys 时间片过高",
};

export function cpuAnomalyLabel(anomaly: string): string {
  return CPU_ANOMALY_LABELS[anomaly] ?? anomaly;
}

export function cpuAnomalyLabels(anomalies?: string[]): string[] {
  return (anomalies ?? []).map(cpuAnomalyLabel);
}

/** 单核热力图高亮模式 */
export type CoreHeatmapMode = "busy" | "iowait" | "softirq" | "steal";

export const CORE_HEATMAP_MODES: Array<{ id: CoreHeatmapMode; label: string; color: string }> = [
  { id: "busy", label: "综合 Busy", color: "#f97316" },
  { id: "iowait", label: "IO-Wait", color: "#38bdf8" },
  { id: "softirq", label: "SoftIRQ", color: "#a78bfa" },
  { id: "steal", label: "Steal", color: "#f43f5e" },
];

/** 按模式取单核对应百分比；busy 优先使用后端预算的 busy_pct，缺省用 100 - idle。 */
export function coreModePct(core: CoreCPUStat, mode: CoreHeatmapMode): number {
  switch (mode) {
    case "busy":
      return Number.isFinite(core.busy_pct) ? core.busy_pct : Math.max(0, 100 - (core.idle_pct ?? 0));
    case "iowait":
      return core.iowait_pct ?? 0;
    case "softirq":
      return core.softirq_pct ?? 0;
    case "steal":
      return core.steal_pct ?? 0;
  }
}

/** 单核按“异常优先 → 该模式占比”降序，供热力图排布与选中详情。 */
export function rankCoresByMode(cores: CoreCPUStat[], mode: CoreHeatmapMode): CoreCPUStat[] {
  const withAnomaly = (c: CoreCPUStat) => (c.anomalies && c.anomalies.length > 0 ? 1 : 0);
  return cores.slice().sort((a, b) => {
    const byAnom = withAnomaly(b) - withAnomaly(a);
    if (byAnom !== 0) return byAnom;
    const byPct = coreModePct(b, mode) - coreModePct(a, mode);
    if (byPct !== 0) return byPct;
    return a.core_id.localeCompare(b.core_id);
  });
}

// ============================================================================
// 严重度排序 / 徽标映射 / 时间片格式器
// ============================================================================

/** severity 数值排序：critical > warning > info > none。 */
const SEVERITY_RANK: Record<DiagSeverity | "none", number> = {
  critical: 3,
  warning: 2,
  info: 1,
  none: 0,
};

export function severityRank(severity: DiagSeverity | "none" | undefined): number {
  return SEVERITY_RANK[severity ?? "none"] ?? 0;
}

/** 按 critical > warning > info 排序 findings（稳定：保持原相对顺序）。 */
export function sortFindingsBySeverity(findings: DiagFinding[]): DiagFinding[] {
  return findings
    .map((f, idx) => ({ f, idx }))
    .sort((a, b) => {
      const bySev = severityRank(b.f.severity) - severityRank(a.f.severity);
      if (bySev !== 0) return bySev;
      return a.idx - b.idx;
    })
    .map((e) => e.f);
}

/** 严重度徽标样式（Tailwind 深色风格），与节点服务视图徽标色系一致。 */
export const DIAG_SEVERITY_BADGES: Record<DiagSeverity | "none", { label: string; cls: string }> = {
  critical: { label: "严重", cls: "border-red-500/40 bg-red-500/15 text-red-300" },
  warning: { label: "警告", cls: "border-amber-500/40 bg-amber-500/15 text-amber-300" },
  info: { label: "提示", cls: "border-sky-500/40 bg-sky-500/15 text-sky-300" },
  none: { label: "健康", cls: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300" },
};

export function diagSeverityBadge(severity: DiagSeverity | "none"): { label: string; cls: string } {
  return DIAG_SEVERITY_BADGES[severity] ?? DIAG_SEVERITY_BADGES.none;
}

export const DISK_SATURATION_LABELS: Record<DiskSaturationLevel, { label: string; cls: string }> = {
  critical: { label: "吃满", cls: "border-red-500/40 bg-red-500/15 text-red-300" },
  high: { label: "高压", cls: "border-amber-500/40 bg-amber-500/15 text-amber-300" },
  none: { label: "正常", cls: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300" },
};

export const DIAG_CATEGORY_LABELS: Record<DiagCategory, string> = {
  cpu: "CPU",
  io: "磁盘 IO",
  memory: "内存",
  network: "网络",
  web_service: "Web 服务",
  ai: "AI 推理",
};

/** 时间片百分比格式器：1 位小数，非法值回退 "0.0%"。 */
export function formatTimeSlicePct(pct: number | undefined | null): string {
  if (pct === undefined || pct === null || !Number.isFinite(pct) || pct < 0) return "0.0%";
  return `${Math.min(pct, 100).toFixed(1)}%`;
}

/** 8 维 CPU 时间片（user..idle）格式化为 "k v% · k v% ..."，跳过 0 值。 */
export const CPU_SLICE_KEYS: Array<{ key: keyof CoreCPUStat; label: string; color: string }> = [
  { key: "user_pct", label: "user", color: "#38bdf8" },
  { key: "nice_pct", label: "nice", color: "#22d3ee" },
  { key: "system_pct", label: "system", color: "#818cf8" },
  { key: "iowait_pct", label: "iowait", color: "#f59e0b" },
  { key: "irq_pct", label: "irq", color: "#f472b6" },
  { key: "softirq_pct", label: "softirq", color: "#a78bfa" },
  { key: "steal_pct", label: "steal", color: "#ef4444" },
  { key: "idle_pct", label: "idle", color: "#3f3f46" },
];

export function formatCpuSlices(core: CoreCPUStat | null, skipZero = true): string {
  if (!core) return "-";
  const parts: string[] = [];
  for (const { key, label } of CPU_SLICE_KEYS) {
    const v = core[key] as number;
    if (skipZero && (!v || v <= 0)) continue;
    parts.push(`${label} ${formatTimeSlicePct(v)}`);
  }
  return parts.length > 0 ? parts.join(" · ") : "idle 100.0%";
}

/** softirq 每核速率格式器（次/秒）。 */
export function formatSoftirqRate(perSec: number | undefined): string {
  const v = Number.isFinite(perSec) ? (perSec as number) : 0;
  if (v <= 0) return "0/s";
  if (v >= 10000) return `${(v / 1000).toFixed(1)}k/s`;
  if (v >= 1000) return `${(v / 1000).toFixed(2)}k/s`;
  return `${v.toFixed(1)}/s`;
}

/** 软中断核心对比表行构造：提取 4 个关键类型速率。 */
export function softirqKeyRates(core: SoftirqCoreStat): {
  net_rx: number;
  net_tx: number;
  block: number;
  timer: number;
  total: number;
} {
  return {
    net_rx: core.net_rx_per_sec ?? 0,
    net_tx: core.net_tx_per_sec ?? 0,
    block: core.block_per_sec ?? 0,
    timer: core.timer_per_sec ?? 0,
    total: core.total_per_sec ?? 0,
  };
}

/** softirq 每核速率行按 total 降序（供核间对比表）。 */
export function rankSoftirqCores(perCore: SoftirqCoreStat[]): SoftirqCoreStat[] {
  return perCore.slice().sort((a, b) => (b.total_per_sec ?? 0) - (a.total_per_sec ?? 0));
}
