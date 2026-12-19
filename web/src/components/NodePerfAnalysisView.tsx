import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Activity,
  AlertTriangle,
  ChevronDown,
  ChevronRight,
  Cpu,
  Gauge,
  HardDrive,
  MemoryStick,
  Network,
  Pause,
  Play,
  RefreshCw,
  Stethoscope,
  Timer,
  UserRoundX,
  Zap,
} from "lucide-react";
import { toast } from "sonner";
import { isAbortError } from "../utils/api";
import { usePolling } from "../utils/usePolling";
import type {
  CoreCPUStat,
  DiagCategory,
  DiagFinding,
  NodeRecord,
  NodeTopologyResponse,
  PerfAnalysisReport,
  ProcessPerfItem,
  PSIMetric,
  SoftirqCoreStat,
} from "../types/backplane";
import { formatBytes, formatThroughput } from "../utils/thermal";
import {
  cpuAnomalyLabel,
  diagSeverityBadge,
  DISK_SATURATION_LABELS,
  DIAG_CATEGORY_LABELS,
  formatSoftirqRate,
  formatTimeSlicePct,
  rankSoftirqCores,
  sortFindingsBySeverity,
  summarizeSaturatedDisks,
} from "../utils/perf";
import { CpuCoreHeatmap } from "./CpuCoreHeatmap";
import { ChartSkeleton, SkeletonBlock, TableSkeleton } from "./Skeleton";

interface NodePerfAnalysisViewProps {
  node: NodeRecord;
  topo?: NodeTopologyResponse;
}

type CategoryFilter = "all" | DiagCategory;
type SeverityFilter = "all" | "critical" | "warning" | "info";

const CATEGORY_FILTERS: Array<{ id: CategoryFilter; label: string }> = [
  { id: "all", label: "全部" },
  { id: "cpu", label: "CPU" },
  { id: "io", label: "磁盘 IO" },
  { id: "memory", label: "内存" },
  { id: "network", label: "网络" },
  { id: "web_service", label: "Web 服务" },
  { id: "ai", label: "AI 推理" },
];

const SEVERITY_FILTERS: Array<{ id: SeverityFilter; label: string }> = [
  { id: "all", label: "全部级别" },
  { id: "critical", label: "严重" },
  { id: "warning", label: "警告" },
  { id: "info", label: "提示" },
];

function severityBadge(severity: "critical" | "warning" | "info") {
  return diagSeverityBadge(severity);
}

function Card({
  title,
  icon,
  right,
  children,
  className,
}: {
  title: string;
  icon: React.ReactNode;
  right?: React.ReactNode;
  children: React.ReactNode;
  className?: string;
}) {
  return (
    <section className={clsx("rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4", className)}>
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 pb-2.5">
        <div className="flex items-center gap-2 text-xs font-semibold text-zinc-200">
          {icon}
          <span>{title}</span>
        </div>
        {right && <div className="text-[13px] tabular-nums text-zinc-500">{right}</div>}
      </div>
      {children}
    </section>
  );
}

function StatRow({
  label,
  value,
  tone,
  title,
}: {
  label: string;
  value: string;
  tone?: "ok" | "warn" | "bad";
  title?: string;
}) {
  return (
    <div className="flex items-center justify-between gap-2 text-[13px]" title={title}>
      <span className="text-zinc-400">{label}</span>
      <span
        className={clsx(
          "tabular-nums",
          tone === "bad" ? "text-red-300" : tone === "warn" ? "text-amber-300" : "text-zinc-200"
        )}
      >
        {value}
      </span>
    </div>
  );
}

function PsiCard({ title, metric }: { title: string; metric: PSIMetric | null }) {
  return (
    <div className="rounded-lg border border-zinc-800 bg-zinc-950/70 p-2.5">
      <div className="mb-1.5 text-[13px] font-medium text-zinc-300">{title}</div>
      {metric ? (
        <div className="space-y-1">
          <StatRow label="avg10" value={`${metric.avg10.toFixed(1)}%`} tone={metric.avg10 >= 20 ? "bad" : metric.avg10 >= 5 ? "warn" : undefined} />
          <StatRow label="avg60" value={`${metric.avg60.toFixed(1)}%`} />
          <StatRow label="avg300" value={`${metric.avg300.toFixed(1)}%`} />
          <StatRow label="累计 stall" value={formatTotalUs(metric.total_us)} title="PSI total_us 为内核累计 stall 时长" />
        </div>
      ) : (
        <div className="py-2 text-[13px] text-zinc-500">当前内核未启用 PSI（/proc/pressure 不可用）</div>
      )}
    </div>
  );
}

function formatTotalUs(totalUs: number): string {
  if (!totalUs || totalUs <= 0) return "0";
  const sec = totalUs / 1e6;
  if (sec >= 3600) return `${(sec / 3600).toFixed(1)}h`;
  if (sec >= 60) return `${Math.floor(sec / 60)}m ${Math.floor(sec % 60)}s`;
  return `${sec.toFixed(1)}s`;
}

function ProcessTable({
  rows,
  emptyText,
  showWchan,
  sortKey,
}: {
  rows: ProcessPerfItem[] | null | undefined;
  emptyText: string;
  showWchan?: boolean;
  sortKey: "io" | "cpu" | "mem" | "none";
}) {
  const sorted = useMemo(() => {
    const list = Array.isArray(rows) ? rows.slice() : [];
    switch (sortKey) {
      case "io":
        return list.sort((a, b) => ((b.read_bps ?? 0) + (b.write_bps ?? 0)) - ((a.read_bps ?? 0) + (a.write_bps ?? 0)));
      case "cpu":
        return list.sort((a, b) => (b.cpu_pct ?? 0) - (a.cpu_pct ?? 0));
      case "mem":
        return list.sort((a, b) => (b.rss_bytes ?? 0) - (a.rss_bytes ?? 0));
      default:
        return list;
    }
  }, [rows, sortKey]);

  if (sorted.length === 0) {
    return <div className="py-6 text-center text-[13px] text-zinc-500">{emptyText}</div>;
  }
  return (
    <div className="max-h-[300px] overflow-auto rounded-lg border border-zinc-800/80">
      <table className="w-full border-collapse text-left text-xs">
        <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[13px] text-zinc-400">
          <tr>
            <th className="px-2.5 py-1.5 font-medium">PID</th>
            <th className="px-2.5 py-1.5 font-medium">进程</th>
            <th className="px-2.5 py-1.5 font-medium">CPU / 内存</th>
            <th className="px-2.5 py-1.5 font-medium">IO</th>
            {showWchan && <th className="px-2.5 py-1.5 font-medium">阻塞点 wchan</th>}
          </tr>
        </thead>
        <tbody className="divide-y divide-zinc-800/70">
          {sorted.map((p) => (
            <tr key={`${p.pid}:${p.command}`} className="hover:bg-zinc-900/80">
              <td className="px-2.5 py-1.5 font-mono tabular-nums text-zinc-300">{p.pid}</td>
              <td className="max-w-[280px] px-2.5 py-1.5">
                <div className="truncate font-mono text-[13px] text-zinc-100" title={p.command}>
                  {p.command}
                </div>
                {p.unit && <div className="truncate text-xs text-zinc-500">{p.unit}</div>}
              </td>
              <td className="whitespace-nowrap px-2.5 py-1.5 tabular-nums text-[13px]">
                <span className={clsx((p.cpu_pct ?? 0) >= 80 ? "text-red-300" : "text-zinc-300")}>
                  {(p.cpu_pct ?? 0).toFixed(1)}%
                </span>
                <span className="ml-2 text-zinc-500">{formatBytes(p.rss_bytes ?? 0)}</span>
              </td>
              <td className="whitespace-nowrap px-2.5 py-1.5 tabular-nums text-[13px] text-zinc-300">
                {(p.read_bps ?? 0) + (p.write_bps ?? 0) > 0 ? (
                  <>
                    <span className="text-sky-300">R {formatThroughput(p.read_bps ?? 0)}</span>
                    <span className="ml-1.5 text-amber-300">W {formatThroughput(p.write_bps ?? 0)}</span>
                  </>
                ) : (
                  <span className="text-zinc-600">-</span>
                )}
              </td>
              {showWchan && (
                <td className="max-w-[220px] px-2.5 py-1.5">
                  <span className="block truncate font-mono text-[13px] text-amber-300/90" title={p.wchan}>
                    {p.wchan || "-"}
                  </span>
                </td>
              )}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export function NodePerfAnalysisView({ node }: NodePerfAnalysisViewProps) {
  const [report, setReport] = useState<PerfAnalysisReport | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [autoRefresh, setAutoRefresh] = useState(false);
  const inFlightRef = useRef(false);

  const [categoryFilter, setCategoryFilter] = useState<CategoryFilter>("all");
  const [severityFilter, setSeverityFilter] = useState<SeverityFilter>("all");
  const [expandedFindingIds, setExpandedFindingIds] = useState<Record<string, boolean>>({});

  const fetchReport = useCallback(
    async (refresh = false, quiet = false, signal?: AbortSignal) => {
      if (quiet && (inFlightRef.current || node.status !== "online")) return;
      inFlightRef.current = true;
      if (!quiet) setLoading(true);
      setError(null);
      try {
        const url = `/api/v1/nodes/${encodeURIComponent(node.id)}/perf-analysis${refresh ? "?refresh=1" : ""}`;
        const resp = await fetch(url, { signal });
        const data = await resp.json();
        if (!resp.ok || !data || typeof data !== "object") {
          setError(data?.error || `获取性能分析报告失败 (HTTP ${resp.status})`);
          return;
        }
        setReport(data as PerfAnalysisReport);
        if (refresh) toast.success("已触发实时诊断采集");
      } catch (err) {
        if (!isAbortError(err)) setError(`请求性能分析异常: ${String(err)}`);
      } finally {
        inFlightRef.current = false;
        if (!quiet) setLoading(false);
      }
    },
    [node.id, node.status]
  );

  useEffect(() => {
    setReport(null);
    void fetchReport(false, false);
  }, [fetchReport]);

  // 自动刷新：usePolling 管理周期执行 / hidden 暂停 / 请求取消（离线判定在 fetchReport 内）
  usePolling((signal) => fetchReport(true, true, signal), {
    intervalMs: 5000,
    enabled: autoRefresh,
    deps: [fetchReport],
  });

  const snapshot = report?.snapshot ?? null;
  const platformSupported = report?.platform_supported ?? false;
  const online = node.status === "online";

  // 磁盘吃满摘要（复用 perf.ts 冻结签名）
  const saturatedDisks = useMemo(
    () => summarizeSaturatedDisks(snapshot?.disks ?? [], snapshot?.top_io_processes),
    [snapshot]
  );

  // 每核 softirq 映射
  const softirqByCore = useMemo(() => {
    const map: Record<string, SoftirqCoreStat> = {};
    for (const c of snapshot?.softirqs?.per_core ?? []) map[c.core_id] = c;
    return map;
  }, [snapshot]);
  const softirqRows = useMemo(
    () => rankSoftirqCores(snapshot?.softirqs?.per_core ?? []).slice(0, 12),
    [snapshot]
  );

  // 综合诊断 findings：过滤 + 排序 + 计数（兼容后端 nil 切片序列化为 null）
  const perCoreCPU = useMemo(
    () => (Array.isArray(snapshot?.per_core_cpu) ? snapshot.per_core_cpu : []),
    [snapshot]
  );
  const dStateProcesses = useMemo(
    () => (Array.isArray(snapshot?.d_state_processes) ? snapshot.d_state_processes : []),
    [snapshot]
  );
  const topIOProcesses = useMemo(
    () => (Array.isArray(snapshot?.top_io_processes) ? snapshot.top_io_processes : []),
    [snapshot]
  );
  const findings = useMemo(
    () => (Array.isArray(report?.findings) ? report.findings : []),
    [report]
  );
  const severityCounts = useMemo(() => {
    const counts = { critical: 0, warning: 0, info: 0 };
    for (const f of findings) {
      if (f.severity in counts) counts[f.severity]++;
    }
    return counts;
  }, [findings]);
  const filteredFindings = useMemo(() => {
    const list = findings.filter((f) => {
      if (categoryFilter !== "all" && f.category !== categoryFilter) return false;
      if (severityFilter !== "all" && f.severity !== severityFilter) return false;
      return true;
    });
    return sortFindingsBySeverity(list);
  }, [findings, categoryFilter, severityFilter]);

  const overallBadge = diagSeverityBadge(report?.overall_severity ?? "none");
  const collectedAt = report?.analyzed_at_unix ?? snapshot?.collected_at_unix ?? 0;

  return (
    <div className="space-y-4">
      {/* 顶部操作栏：整体健康摘要 + 立即诊断 + 自动刷新 */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-3.5 py-2.5">
        <div className="flex flex-wrap items-center gap-2.5">
          <span className="inline-flex items-center gap-1.5 text-sm font-semibold text-zinc-100">
            <Stethoscope className="h-4 w-4 text-sky-400" />
            系统性能分析
          </span>
          {report && (
            <span className={clsx("rounded border px-2 py-0.5 text-[13px] font-medium", overallBadge.cls)}>
              整体健康：{overallBadge.label}
            </span>
          )}
          {collectedAt > 0 && (
            <span className="rounded-full border border-zinc-800 bg-zinc-950 px-2 py-0.5 text-[13px] tabular-nums text-zinc-400">
              采集于 {new Date(collectedAt * 1000).toLocaleTimeString([], { hour12: false })}
            </span>
          )}
          {report && (severityCounts.critical > 0 || severityCounts.warning > 0) && (
            <span className="text-[13px] tabular-nums text-zinc-400">
              诊断 {findings.length} 项（严重 {severityCounts.critical} · 警告 {severityCounts.warning} · 提示 {severityCounts.info}）
            </span>
          )}
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => setAutoRefresh((v) => !v)}
            disabled={!online}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs",
              autoRefresh
                ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            )}
            title="每 5 秒触发实时诊断采集"
          >
            {autoRefresh ? <Pause className="h-3.5 w-3.5" /> : <Play className="h-3.5 w-3.5" />}
            <span>自动刷新</span>
          </button>
          <button
            type="button"
            disabled={loading || !online}
            onClick={() => void fetchReport(true, false)}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/35 bg-sky-500/10 px-2.5 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20 disabled:opacity-50"
            title="带 ?refresh=1 强制 Agent 实时采集"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            <span>{loading ? "诊断中..." : "立即诊断"}</span>
          </button>
        </div>
      </div>

      {error && (
        <div className="flex items-center gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-300">
          <AlertTriangle className="h-4 w-4 shrink-0" />
          <span>{error}</span>
        </div>
      )}

      {loading && !report && (
        <div className="space-y-4">
          <ChartSkeleton heightClass="h-56" />
          <div className="grid grid-cols-1 gap-4 xl:grid-cols-2">
            <TableSkeleton rows={6} cols={7} />
            <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
              <SkeletonBlock className="h-4 w-1/3" />
              <div className="mt-3 grid grid-cols-1 gap-2.5 sm:grid-cols-3">
                {Array.from({ length: 3 }, (_, i) => (
                  <div key={i} className="space-y-2">
                    <SkeletonBlock className="h-3.5 w-2/3" />
                    <SkeletonBlock className="h-3.5 w-1/2" />
                    <SkeletonBlock className="h-3.5 w-3/5" />
                  </div>
                ))}
              </div>
            </div>
          </div>
          <TableSkeleton rows={4} cols={5} />
        </div>
      )}

      {/* 平台不支持提示：不展示任何虚假数据 */}
      {report && !platformSupported && (
        <div className="flex items-start gap-2 rounded-xl border border-red-500/35 bg-red-500/10 px-3.5 py-2.5 text-xs text-red-300">
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
          <div className="space-y-0.5">
            <div className="font-medium">当前节点平台不支持性能深度诊断</div>
            <div className="text-[13px] text-red-300/80">
              {snapshot?.unavailable_reason ||
                "性能分析依赖 Linux /proc 与 /sys 指标（stat / softirqs / PSI / vmstat），当前系统或容器环境无法采集。"}
              以下所有面板已隐藏，不展示任何推测数据。
            </div>
          </div>
        </div>
      )}

      {report && platformSupported && snapshot && (
        <>
          {/* 磁盘 IO 吃满告警横幅 */}
          {saturatedDisks.length > 0 && (
            <div className="space-y-2 rounded-xl border border-red-500/40 bg-red-500/10 px-3.5 py-3">
              <div className="flex items-center gap-2 text-xs font-semibold text-red-200">
                <AlertTriangle className="h-4 w-4 shrink-0" />
                <span>检测到 {saturatedDisks.length} 个块设备 IO 高压/吃满</span>
              </div>
              <div className="grid grid-cols-1 gap-2 lg:grid-cols-2">
                {saturatedDisks.map((s) => {
                  const badge = DISK_SATURATION_LABELS[s.level];
                  return (
                    <div key={s.disk.name} className="rounded-lg border border-red-500/25 bg-zinc-950/60 p-2.5">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="font-mono text-xs font-semibold text-zinc-100">
                          <HardDrive className="mr-1 inline h-3.5 w-3.5 text-red-300" />
                          {s.disk.name}
                        </span>
                        {s.disk.model && (
                          <span className="truncate text-xs text-zinc-400">{s.disk.model}</span>
                        )}
                        <span className={clsx("rounded border px-1.5 py-0.5 text-xs", badge.cls)}>
                          {badge.label}
                        </span>
                        {Array.isArray(s.reasons) && s.reasons.length > 0 && (
                          <span className="text-xs text-red-300/90">{s.reasons.join(" · ")}</span>
                        )}
                      </div>
                      <div className="mt-1.5 grid grid-cols-3 gap-2 text-[13px] tabular-nums">
                        <span className={clsx((s.disk.util_pct ?? 0) >= 95 ? "text-red-300" : (s.disk.util_pct ?? 0) >= 80 ? "text-amber-300" : "text-zinc-300")}>
                          util {(s.disk.util_pct ?? 0).toFixed(1)}%
                        </span>
                        <span className={clsx((s.disk.await_ms ?? 0) >= 50 ? "text-red-300" : (s.disk.await_ms ?? 0) >= 20 ? "text-amber-300" : "text-zinc-300")}>
                          await {(s.disk.await_ms ?? 0).toFixed(1)}ms
                        </span>
                        <span className={(s.disk.in_flight ?? 0) >= 32 ? "text-amber-300" : "text-zinc-300"}>
                          in_flight {Math.round(s.disk.in_flight ?? 0)}
                        </span>
                        <span className="text-sky-300">R {formatThroughput(s.disk.read_bps ?? 0)}</span>
                        <span className="text-amber-300">W {formatThroughput(s.disk.write_bps ?? 0)}</span>
                        <span className="text-zinc-400">
                          IOPS {(s.disk.read_iops ?? 0).toFixed(0)}/{(s.disk.write_iops ?? 0).toFixed(0)}
                        </span>
                      </div>
                      {Array.isArray(s.top_io) && s.top_io.length > 0 && (
                        <div className="mt-1.5 border-t border-red-500/20 pt-1.5 text-[13px]">
                          <span className="text-zinc-400">Top IO 归因：</span>
                          {s.top_io.map((p) => (
                            <span key={p.pid} className="mr-2 font-mono text-zinc-300">
                              [{p.pid}] {(p.command ?? "").slice(0, 40)} ({formatThroughput(p.total_bps ?? 0)})
                            </span>
                          ))}
                        </div>
                      )}
                    </div>
                  );
                })}
              </div>
            </div>
          )}

          {/* 采集告警（后端 warnings，如部分 /proc 字段缺失） */}
          {(report.warnings?.length ?? 0) > 0 && (
            <div className="rounded-xl border border-amber-500/30 bg-amber-500/10 px-3.5 py-2 text-[13px] text-amber-300">
              采集告警：{report.warnings!.join("；")}
            </div>
          )}

          {/* CPU 每核热力图 */}
          <Card
            title="CPU 每核热力图"
            icon={<Cpu className="h-3.5 w-3.5 text-sky-400" />}
            right={snapshot.aggregate_cpu ? `${perCoreCPU.length} 核 · Busy ${formatTimeSlicePct(snapshot.aggregate_cpu.busy_pct)}` : undefined}
          >
            <CpuCoreHeatmap
              aggregate={snapshot.aggregate_cpu}
              perCore={perCoreCPU}
              softirqByCore={softirqByCore}
            />
          </Card>

          <div className="grid grid-cols-1 gap-4 xl:grid-cols-2">
            {/* /proc/softirqs 核间对比表 */}
            <Card
              title="/proc/softirqs 核间对比"
              icon={<Zap className="h-3.5 w-3.5 text-violet-400" />}
              right={snapshot.softirqs ? `采样于 ${new Date(snapshot.softirqs.collected_at_unix * 1000).toLocaleTimeString([], { hour12: false })} · 速率按 total/s 降序` : undefined}
            >
              {softirqRows.length === 0 ? (
                <div className="py-6 text-center text-[13px] text-zinc-500">未采集到每核 softirq 速率</div>
              ) : (
                <div className="max-h-[320px] overflow-auto rounded-lg border border-zinc-800/80">
                  <table className="w-full border-collapse text-left text-xs">
                    <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[13px] text-zinc-400">
                      <tr>
                        <th className="px-2.5 py-1.5 font-medium">核心</th>
                        <th className="px-2.5 py-1.5 font-medium">NET_RX</th>
                        <th className="px-2.5 py-1.5 font-medium">NET_TX</th>
                        <th className="px-2.5 py-1.5 font-medium">BLOCK</th>
                        <th className="px-2.5 py-1.5 font-medium">TIMER</th>
                        <th className="px-2.5 py-1.5 font-medium">Total</th>
                        <th className="px-2.5 py-1.5 font-medium">异常</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-zinc-800/70">
                      {softirqRows.map((row) => {
                        const coreStat = perCoreCPU.find((c: CoreCPUStat) => c.core_id === row.core_id);
                        return (
                          <tr key={row.core_id} className="hover:bg-zinc-900/80">
                            <td className="px-2.5 py-1.5 font-mono text-[13px] text-zinc-200">{row.core_id}</td>
                            <td className={clsx("px-2.5 py-1.5 tabular-nums text-[13px]", row.net_rx_per_sec > 5000 ? "text-sky-300" : "text-zinc-300")}>
                              {formatSoftirqRate(row.net_rx_per_sec)}
                            </td>
                            <td className="px-2.5 py-1.5 tabular-nums text-[13px] text-zinc-300">{formatSoftirqRate(row.net_tx_per_sec)}</td>
                            <td className={clsx("px-2.5 py-1.5 tabular-nums text-[13px]", row.block_per_sec > 2000 ? "text-amber-300" : "text-zinc-300")}>
                              {formatSoftirqRate(row.block_per_sec)}
                            </td>
                            <td className="px-2.5 py-1.5 tabular-nums text-[13px] text-zinc-300">{formatSoftirqRate(row.timer_per_sec)}</td>
                            <td className="px-2.5 py-1.5 tabular-nums text-[13px] font-medium text-zinc-100">{formatSoftirqRate(row.total_per_sec)}</td>
                            <td className="max-w-[160px] px-2.5 py-1.5">
                              {(coreStat?.anomalies?.length ?? 0) > 0 ? (
                                <span className="block truncate text-xs text-amber-300" title={coreStat!.anomalies!.map(cpuAnomalyLabel).join("、")}>
                                  {coreStat!.anomalies!.map(cpuAnomalyLabel).join("、")}
                                </span>
                              ) : (
                                <span className="text-xs text-zinc-600">-</span>
                              )}
                            </td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </div>
              )}
            </Card>

            {/* 调度 / 中断 / PSI / 内存 / 网络 KPI 卡片 */}
            <div className="space-y-4">
              <Card title="调度与中断" icon={<Timer className="h-3.5 w-3.5 text-sky-400" />}>
                {snapshot.proc_counters ? (
                  <div className="grid grid-cols-2 gap-x-4 gap-y-1.5 sm:grid-cols-4">
                    <StatRow label="上下文切换 ctxt/s" value={snapshot.proc_counters.ctxt_per_sec.toFixed(0)} tone={snapshot.proc_counters.ctxt_per_sec > 50000 ? "warn" : undefined} />
                    <StatRow label="中断 intr/s" value={snapshot.proc_counters.intr_per_sec.toFixed(0)} />
                    <StatRow label="运行队列 procs_running" value={String(snapshot.proc_counters.procs_running)} tone={snapshot.proc_counters.procs_running > (node.host.cpu_cores || 4) * 2 ? "bad" : undefined} />
                    <StatRow label="阻塞 procs_blocked (D)" value={String(snapshot.proc_counters.procs_blocked)} tone={snapshot.proc_counters.procs_blocked > 0 ? "warn" : undefined} />
                  </div>
                ) : (
                  <div className="py-2 text-[13px] text-zinc-500">/proc/stat 与 /proc/interrupts 采样不可用</div>
                )}
              </Card>

              <Card title="PSI 压力失速指标" icon={<Gauge className="h-3.5 w-3.5 text-amber-400" />} right={snapshot.psi?.available ? "cpu / io / mem · some+full" : undefined}>
                {snapshot.psi?.available ? (
                  <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
                    <div className="space-y-2">
                      <PsiCard title="CPU (some)" metric={snapshot.psi.cpu_some} />
                      <PsiCard title="CPU (full)" metric={snapshot.psi.cpu_full} />
                    </div>
                    <div className="space-y-2">
                      <PsiCard title="IO (some)" metric={snapshot.psi.io_some} />
                      <PsiCard title="IO (full)" metric={snapshot.psi.io_full} />
                    </div>
                    <div className="space-y-2">
                      <PsiCard title="MEM (some)" metric={snapshot.psi.mem_some} />
                      <PsiCard title="MEM (full)" metric={snapshot.psi.mem_full} />
                    </div>
                  </div>
                ) : (
                  <div className="py-4 text-center text-[13px] text-zinc-500">
                    当前内核未启用 PSI（need_psi=0 或容器内不可见），不展示任何推测数值
                  </div>
                )}
              </Card>

              <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
                <Card title="内存与换页压力" icon={<MemoryStick className="h-3.5 w-3.5 text-indigo-400" />}>
                  {snapshot.memory_pressure ? (
                    <div className="space-y-1.5">
                      <StatRow
                        label={`内存占用 (${formatBytes(snapshot.memory_pressure.mem_available_bytes)} 可用)`}
                        value={formatTimeSlicePct(snapshot.memory_pressure.mem_used_pct)}
                        tone={snapshot.memory_pressure.mem_used_pct >= 90 ? "bad" : snapshot.memory_pressure.mem_used_pct >= 75 ? "warn" : undefined}
                      />
                      <StatRow
                        label="Swap 已用"
                        value={
                          snapshot.memory_pressure.swap_total_bytes > 0
                            ? `${formatBytes(snapshot.memory_pressure.swap_total_bytes - snapshot.memory_pressure.swap_free_bytes)} / ${formatBytes(snapshot.memory_pressure.swap_total_bytes)}`
                            : "无 Swap"
                        }
                      />
                      <StatRow label="pswpin/s" value={snapshot.memory_pressure.pswpin_per_sec.toFixed(1)} tone={snapshot.memory_pressure.pswpin_per_sec > 10 ? "bad" : snapshot.memory_pressure.pswpin_per_sec > 0 ? "warn" : undefined} />
                      <StatRow label="pswpout/s" value={snapshot.memory_pressure.pswpout_per_sec.toFixed(1)} tone={snapshot.memory_pressure.pswpout_per_sec > 10 ? "bad" : snapshot.memory_pressure.pswpout_per_sec > 0 ? "warn" : undefined} />
                      <div className="mt-1 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                        <div
                          className={clsx("h-full rounded-full", snapshot.memory_pressure.mem_used_pct >= 90 ? "bg-red-400" : snapshot.memory_pressure.mem_used_pct >= 75 ? "bg-amber-400" : "bg-indigo-400")}
                          style={{ width: `${Math.min(100, Math.max(0, snapshot.memory_pressure.mem_used_pct))}%` }}
                        />
                      </div>
                    </div>
                  ) : (
                    <div className="py-2 text-[13px] text-zinc-500">/proc/meminfo 与 vmstat 采样不可用</div>
                  )}
                </Card>

                <Card title="网络与 TCP" icon={<Network className="h-3.5 w-3.5 text-sky-400" />}>
                  {snapshot.network_perf ? (
                    <div className="space-y-1.5">
                      <StatRow
                        label="TCP 重传率"
                        value={formatTimeSlicePct(snapshot.network_perf.retrans_pct)}
                        tone={snapshot.network_perf.retrans_pct >= 5 ? "bad" : snapshot.network_perf.retrans_pct >= 1 ? "warn" : undefined}
                        title={`${snapshot.network_perf.retrans_segs_per_sec.toFixed(0)} retrans/s ÷ ${snapshot.network_perf.out_segs_per_sec.toFixed(0)} out/s`}
                      />
                      <StatRow label="rx_drop/s" value={snapshot.network_perf.rx_drop_per_sec.toFixed(1)} tone={snapshot.network_perf.rx_drop_per_sec > 0 ? "warn" : undefined} />
                      <StatRow label="tx_drop/s" value={snapshot.network_perf.tx_drop_per_sec.toFixed(1)} tone={snapshot.network_perf.tx_drop_per_sec > 0 ? "warn" : undefined} />
                      <StatRow label="rx_err/s · tx_err/s" value={`${snapshot.network_perf.rx_err_per_sec.toFixed(1)} · ${snapshot.network_perf.tx_err_per_sec.toFixed(1)}`} />
                      <div className="mt-1.5 flex flex-wrap gap-x-3 gap-y-1 border-t border-zinc-800/70 pt-1.5 text-[13px] tabular-nums text-zinc-400">
                        <span>TCP established <strong className="text-emerald-300">{snapshot.network_perf.tcp_established}</strong></span>
                        <span>time_wait {snapshot.network_perf.tcp_time_wait}</span>
                        <span className={snapshot.network_perf.tcp_close_wait > 10 ? "text-amber-300" : undefined}>
                          close_wait {snapshot.network_perf.tcp_close_wait}
                        </span>
                      </div>
                    </div>
                  ) : (
                    <div className="py-2 text-[13px] text-zinc-500">/proc/net/snmp 采样不可用</div>
                  )}
                </Card>
              </div>
            </div>
          </div>

          {/* D 状态阻塞 & Top IO 进程 */}
          <div className="grid grid-cols-1 gap-4 xl:grid-cols-2">
            <Card
              title="D 状态阻塞进程"
              icon={<UserRoundX className="h-3.5 w-3.5 text-red-400" />}
              right={`${dStateProcesses.length} 个 · wchan 为内核阻塞点`}
            >
              <ProcessTable rows={dStateProcesses} emptyText="当前无 D (Uninterruptible Sleep) 状态进程" showWchan sortKey="none" />
            </Card>

            <Card title="Top IO 进程" icon={<HardDrive className="h-3.5 w-3.5 text-amber-400" />} right="按 read+write 吞吐降序">
              <ProcessTable rows={topIOProcesses} emptyText="当前未检测到活跃磁盘 IO 进程" sortKey="io" />
            </Card>
          </div>

          {/* 综合性能瓶颈诊断 */}
          <Card
            title="综合性能瓶颈诊断"
            icon={<Activity className="h-3.5 w-3.5 text-emerald-400" />}
            right={`共 ${findings.length} 项 · 点击展开证据与排查建议`}
          >
            <div className="mb-3 flex flex-wrap items-center gap-1.5">
              {CATEGORY_FILTERS.map((cf) => {
                const count = cf.id === "all" ? findings.length : findings.filter((f) => f.category === cf.id).length;
                return (
                  <button
                    key={cf.id}
                    type="button"
                    onClick={() => setCategoryFilter(cf.id)}
                    className={clsx(
                      "rounded-lg border px-2.5 py-1 text-[13px] font-medium transition-colors",
                      categoryFilter === cf.id
                        ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                        : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                    )}
                  >
                    {cf.label}
                    <span className="ml-1 tabular-nums opacity-75">{count}</span>
                  </button>
                );
              })}
              <span className="mx-1 h-4 w-px bg-zinc-800" />
              {SEVERITY_FILTERS.map((sf) => {
                const count = sf.id === "all" ? findings.length : findings.filter((f) => f.severity === sf.id).length;
                return (
                  <button
                    key={sf.id}
                    type="button"
                    onClick={() => setSeverityFilter(sf.id)}
                    className={clsx(
                      "rounded-lg border px-2.5 py-1 text-[13px] font-medium transition-colors",
                      severityFilter === sf.id
                        ? "border-sky-500/50 bg-sky-500/15 text-sky-200"
                        : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                    )}
                  >
                    {sf.label}
                    <span className="ml-1 tabular-nums opacity-75">{count}</span>
                  </button>
                );
              })}
            </div>

            {filteredFindings.length === 0 ? (
              <div className="rounded-lg border border-emerald-500/25 bg-emerald-500/5 px-4 py-6 text-center text-xs text-emerald-300/80">
                {findings.length === 0 ? "未检出性能瓶颈，系统当前运行健康" : "没有符合筛选条件的诊断项"}
              </div>
            ) : (
              <div className="space-y-2">
                {filteredFindings.map((f) => (
                  <FindingRow
                    key={f.id}
                    finding={f}
                    expanded={Boolean(expandedFindingIds[f.id])}
                    onToggle={() => setExpandedFindingIds((prev) => ({ ...prev, [f.id]: !prev[f.id] }))}
                  />
                ))}
              </div>
            )}
          </Card>
        </>
      )}
    </div>
  );
}

export function FindingRow({ finding, expanded, onToggle }: { finding: DiagFinding; expanded: boolean; onToggle: () => void }) {
  const badge = severityBadge(finding.severity);
  const evidence = Array.isArray(finding.evidence) ? finding.evidence : [];
  const culprits = Array.isArray(finding.culprits) ? finding.culprits : [];
  const suggestions = Array.isArray(finding.suggestions) ? finding.suggestions : [];
  return (
    <div className={clsx("rounded-lg border bg-zinc-950/60", finding.severity === "critical" ? "border-red-500/35" : finding.severity === "warning" ? "border-amber-500/30" : "border-zinc-800")}>
      <button type="button" onClick={onToggle} className="flex w-full items-start gap-2.5 px-3 py-2.5 text-left">
        <span className="mt-0.5 shrink-0 text-zinc-500">
          {expanded ? <ChevronDown className="h-3.5 w-3.5" /> : <ChevronRight className="h-3.5 w-3.5" />}
        </span>
        <span className={clsx("mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-xs font-medium", badge.cls)}>
          {badge.label}
        </span>
        <span className="mt-0.5 shrink-0 rounded bg-zinc-800/90 px-1.5 py-0.5 text-xs uppercase tracking-wide text-zinc-400">
          {DIAG_CATEGORY_LABELS[finding.category] ?? finding.category}
        </span>
        <span className="min-w-0 flex-1">
          <span className="block truncate text-xs font-medium text-zinc-100">{finding.title}</span>
          <span className="mt-0.5 line-clamp-2 block text-[13px] leading-relaxed text-zinc-400">{finding.summary}</span>
        </span>
        {culprits.length > 0 && (
          <span className="hidden max-w-[220px] shrink-0 truncate text-xs text-zinc-500 sm:block" title={culprits.join("、")}>
            关联：{culprits.join("、")}
          </span>
        )}
      </button>

      {expanded && (
        <div className="space-y-3 border-t border-zinc-800/70 px-3.5 py-3">
          {evidence.length > 0 && (
            <div>
              <div className="mb-1 text-[13px] font-medium text-zinc-300">证据</div>
              <ul className="space-y-1">
                {evidence.map((e, i) => (
                  <li key={i} className="flex gap-1.5 font-mono text-[13px] leading-relaxed text-zinc-400">
                    <span className="shrink-0 text-zinc-600">›</span>
                    <span className="break-all">{e}</span>
                  </li>
                ))}
              </ul>
            </div>
          )}
          {culprits.length > 0 && (
            <div>
              <div className="mb-1 text-[13px] font-medium text-zinc-300">关联主体</div>
              <div className="flex flex-wrap gap-1.5">
                {culprits.map((c) => (
                  <span key={c} className="rounded border border-zinc-700 bg-zinc-900 px-1.5 py-0.5 font-mono text-[13px] text-zinc-300">
                    {c}
                  </span>
                ))}
              </div>
            </div>
          )}
          {suggestions.length > 0 && (
            <div>
              <div className="mb-1 text-[13px] font-medium text-zinc-300">排查建议</div>
              <ol className="list-decimal space-y-1 pl-4 text-[13px] leading-relaxed text-zinc-400">
                {suggestions.map((s, i) => (
                  <li key={i}>{s}</li>
                ))}
              </ol>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

// 注意：formatTotalUs 为本组件局部实现的格式化器（PSI total_us → 人读时长）。
void formatTotalUs;

// 说明：NodePerfAnalysisView 当前仅依赖 /perf-analysis 冻结契约（快照已含 CPU 核数等主机摘要），
// topo 为 Wave 3 任务 8 挂载预留入参，本视图暂不消费。
