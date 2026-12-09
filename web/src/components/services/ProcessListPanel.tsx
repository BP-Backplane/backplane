/**
 * 资源占用面板（Sub-tab 2）：整机 CPU/内存趋势图 + Top 服务内存排行 + 进程列表（排序/搜索）。
 * 行为与样式与拆解前完全一致，仅做结构内聚。
 */
import clsx from "clsx";
import { Search } from "lucide-react";
import type { ProcessMetric, ServiceUnit } from "../../types/backplane";
import type { ServiceManagerKind } from "../../utils/serviceManager";
import { formatBytes } from "../../utils/thermal";
import { MultiLineChart, type ChartDataPoint } from "../MultiLineChart";
import {
  formatCPUTime,
  formatRate,
  SortableTh,
  toggleSortState,
  type ProcessSortKey,
  type SortState,
} from "./formatters";

interface ProcessListPanelProps {
  managerKind: ServiceManagerKind;
  managerMeta: { tabTitle: string };
  resourceChartData: ChartDataPoint[];
  topMemServices: ServiceUnit[];
  sortedProcesses: ProcessMetric[];
  procSort: SortState<ProcessSortKey>;
  onSort: (updater: (prev: SortState<ProcessSortKey>) => SortState<ProcessSortKey>) => void;
  procSearch: string;
  setProcSearch: (v: string) => void;
  snapLoading: boolean;
  /** 点击服务名跳转服务页签并选中该服务 */
  onOpenService: (unit: string) => void;
}

export function ProcessListPanel({
  managerKind,
  managerMeta,
  resourceChartData,
  topMemServices,
  sortedProcesses,
  procSort,
  onSort,
  procSearch,
  setProcSearch,
  snapLoading,
  onOpenService,
}: ProcessListPanelProps) {
  return (
    <div className="space-y-4">
      <MultiLineChart
        showWeek
        title="整机 CPU 与内存使用率趋势"
        subtitle="近 24 小时历史 · 支持时间段切换与滚轮缩放"
        series={[
          { key: "cpu_pct", label: "CPU 使用率", color: "#38bdf8" },
          { key: "mem_used_pct", label: "内存占用率", color: "#f59e0b" },
        ]}
        data={resourceChartData}
        minY={0}
        maxY={100}
        formatValue={(v) => `${v.toFixed(1)}%`}
      />

      {topMemServices.length > 0 && (
        <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
          <div className="mb-2.5 text-xs font-semibold text-zinc-200">
            {managerKind === "systemd" ? "Systemd 服务内存占用排行（MemoryCurrent）" : `${managerMeta.tabTitle}内存占用排行`}
          </div>
          <div className="grid gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
            {topMemServices.map((s) => (
              <button
                key={s.name}
                type="button"
                onClick={() => onOpenService(s.name)}
                className="flex items-center justify-between rounded-lg border border-zinc-800 bg-zinc-950/80 px-3 py-2 text-left text-xs hover:border-zinc-700"
              >
                <div className="min-w-0 pr-2">
                  <div className="truncate font-mono font-medium text-zinc-200">{s.name}</div>
                  <div className="mt-0.5 text-[11px] text-zinc-500">
                    CPU 累计：{formatCPUTime(s.cpu_usage_nsec)} · PID {s.main_pid || "-"}
                  </div>
                </div>
                <span className="shrink-0 font-mono font-semibold text-sky-300 tabular-nums">
                  {formatBytes(s.memory_bytes ?? 0)}
                </span>
              </button>
            ))}
          </div>
        </section>
      )}

      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-3">
          <div className="flex flex-wrap items-center gap-1.5 text-xs">
            <span className="mr-1 text-zinc-400">排序：</span>
            {(
              [
                { id: "cpu", label: "CPU%" },
                { id: "rss", label: "RSS 内存" },
                { id: "io", label: "硬盘 IO" },
                { id: "net", label: "网络速率" },
                { id: "pid", label: "PID" },
              ] as const
            ).map((s) => (
              <button
                key={s.id}
                type="button"
                onClick={() => onSort((p) => toggleSortState(p, s.id, s.id === "pid" ? "asc" : "desc"))}
                className={clsx(
                  "bp-btn rounded-lg border px-2.5 py-1 text-xs",
                  procSort.key === s.id
                    ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                    : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                )}
              >
                {s.label}
              </button>
            ))}
          </div>

          <div className="relative">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
            <input
              type="text"
              value={procSearch}
              onChange={(e) => setProcSearch(e.target.value)}
              placeholder="搜索进程名、PID、归属服务..."
              className="w-56 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
            />
          </div>
        </div>

        <div className="max-h-[540px] overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
          {sortedProcesses.length === 0 ? (
            <div className="py-12 text-center text-xs text-zinc-500">
              {snapLoading ? "正在采集进程资源占用..." : "暂无匹配进程"}
            </div>
          ) : (
            <table className="w-full border-collapse text-left text-xs">
              <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                <tr>
                  <SortableTh label="PID / PPID" sortKey="pid" sort={procSort} defaultDir="asc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="进程命令" sortKey="command" sort={procSort} defaultDir="asc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="归属服务" sortKey="unit" sort={procSort} defaultDir="asc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="CPU%" sortKey="cpu" sort={procSort} defaultDir="desc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="RSS / MEM%" sortKey="rss" sort={procSort} defaultDir="desc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="硬盘 IO (读/写)" sortKey="io" sort={procSort} defaultDir="desc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="网络 (收/发)" sortKey="net" sort={procSort} defaultDir="desc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="STAT" sortKey="stat" sort={procSort} defaultDir="asc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} className="px-3" />
                </tr>
              </thead>
              <tbody className="divide-y divide-zinc-800/70 tabular-nums">
                {sortedProcesses.map((p) => (
                  <tr key={p.pid} className="hover:bg-zinc-900/70">
                    <td className="px-3 py-2 font-mono text-zinc-300">
                      {p.pid}
                      <span className="ml-1 text-[10px] text-zinc-500">/ {p.ppid}</span>
                    </td>
                    <td className="px-3 py-2 font-mono font-medium text-zinc-100">
                      {p.command}
                    </td>
                    <td className="px-3 py-2">
                      {p.unit ? (
                        <button
                          type="button"
                          onClick={() => onOpenService(p.unit!)}
                          className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 font-mono text-[11px] text-sky-300 hover:bg-sky-500/20"
                        >
                          {p.unit}
                        </button>
                      ) : (
                        <span className="text-zinc-500">-</span>
                      )}
                    </td>
                    <td className="px-3 py-2 font-mono text-zinc-200 whitespace-nowrap">
                      {p.cpu_pct.toFixed(1)}%
                    </td>
                    <td className="px-3 py-2 font-mono text-zinc-200 whitespace-nowrap">
                      {formatBytes(p.rss_bytes)}
                      <span className="ml-1.5 text-[11px] text-zinc-500">
                        ({p.mem_pct.toFixed(1)}%)
                      </span>
                    </td>
                    <td className="px-3 py-2 font-mono text-[11px] text-zinc-300 whitespace-nowrap">
                      {formatRate(p.disk_read_bps)} / {formatRate(p.disk_write_bps)}
                    </td>
                    <td className="px-3 py-2 font-mono text-[11px] text-zinc-300 whitespace-nowrap">
                      {formatRate(p.net_rx_bps)} / {formatRate(p.net_tx_bps)}
                    </td>
                    <td className="px-3 py-2 font-mono text-[11px] text-zinc-400">{p.stat}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      </section>
    </div>
  );
}