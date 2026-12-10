/**
 * 硬盘 IO 面板（Sub-tab 3）：饱和度告警条（顶部告警的页内双告警之一）+ 吞吐趋势图 + 块设备表 + 各服务硬盘 IO。
 * 行为与样式与拆解前完全一致，仅做结构内聚。
 */
import clsx from "clsx";
import { AlertTriangle, Gauge } from "lucide-react";
import type { DiskIOStat, ServiceUnit } from "../../types/backplane";
import type { ServiceManagerKind } from "../../utils/serviceManager";
import type { SaturatedDiskSummary } from "../../utils/perf";
import { DISK_SATURATION_LABELS } from "../../utils/perf";
import { formatBytes } from "../../utils/thermal";
import { MultiLineChart, type ChartDataPoint } from "../MultiLineChart";
import {
  formatRate,
  SortableTh,
  toggleSortState,
  type DiskSortKey,
  type ServiceDiskSortKey,
  type SortState,
} from "./formatters";

interface DiskIOTabPanelProps {
  managerKind: ServiceManagerKind;
  managerMeta: { tabTitle: string; unitTerm: string };
  saturatedDiskSummaries: SaturatedDiskSummary[];
  /** 可选：一键跳转主机「性能分析」页（磁盘 IO 吃满告警条使用） */
  onOpenPerf?: () => void;
  diskChartData: ChartDataPoint[];
  disks: DiskIOStat[];
  sortedDisks: DiskIOStat[];
  diskSort: SortState<DiskSortKey>;
  onDiskSort: (updater: (prev: SortState<DiskSortKey>) => SortState<DiskSortKey>) => void;
  serviceDiskIOList: ServiceUnit[];
  svcDiskSort: SortState<ServiceDiskSortKey>;
  onSvcDiskSort: (updater: (prev: SortState<ServiceDiskSortKey>) => SortState<ServiceDiskSortKey>) => void;
  /** 点击服务跳转服务页签并选中该服务 */
  onOpenService: (unit: string) => void;
}

export function DiskIOTabPanel({
  managerKind,
  managerMeta,
  saturatedDiskSummaries,
  onOpenPerf,
  diskChartData,
  disks,
  sortedDisks,
  diskSort,
  onDiskSort,
  serviceDiskIOList,
  svcDiskSort,
  onSvcDiskSort,
  onOpenService,
}: DiskIOTabPanelProps) {
  return (
    <div className="space-y-4">
      {saturatedDiskSummaries.length > 0 && (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-red-500/35 bg-red-500/10 px-3.5 py-2 text-[11px] text-red-300">
          <span className="inline-flex items-center gap-1.5">
            <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
            检测到 {saturatedDiskSummaries.length} 个块设备 IO 吃满：
            {saturatedDiskSummaries.map((s) => `${s.disk.name}（${DISK_SATURATION_LABELS[s.level].label}）`).join("、")}
          </span>
          {onOpenPerf && (
            <button
              type="button"
              onClick={onOpenPerf}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-red-500/45 bg-red-500/15 px-2 py-1 text-[11px] text-red-200 hover:bg-red-500/25"
            >
              <Gauge className="h-3 w-3" />
              查看性能分析
            </button>
          )}
        </div>
      )}
      <MultiLineChart
        showWeek
        title="物理磁盘总读写吞吐趋势"
        subtitle="近 24 小时历史 · 支持时间段切换与滚轮缩放"
        series={[
          { key: "disk_read_bps", label: "读取速率", color: "#10b981" },
          { key: "disk_write_bps", label: "写入速率", color: "#f59e0b" },
        ]}
        data={diskChartData}
        formatValue={(v) => formatRate(v)}
      />

      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        <div className="mb-2.5 flex items-center justify-between text-xs font-semibold text-zinc-200">
          <span>块设备与阵列实时硬盘 IO 状态（/proc/diskstats）</span>
          <span className="font-normal text-[11px] text-zinc-500">
            共 {disks.length} 个设备
          </span>
        </div>
        <div className="max-h-[380px] overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
          {disks.length === 0 ? (
            <div className="py-10 text-center text-xs text-zinc-500">暂无磁盘 IO 数据</div>
          ) : (
            <table className="w-full border-collapse text-left text-xs tabular-nums">
              <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                <tr>
                  <SortableTh label="设备" sortKey="name" sort={diskSort} defaultDir="asc" onSort={(k, d) => onDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="型号 / 容量" sortKey="size" sort={diskSort} defaultDir="desc" onSort={(k, d) => onDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="读取速率" sortKey="read_bps" sort={diskSort} defaultDir="desc" onSort={(k, d) => onDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="写入速率" sortKey="write_bps" sort={diskSort} defaultDir="desc" onSort={(k, d) => onDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="读 / 写 IOPS" sortKey="iops" sort={diskSort} defaultDir="desc" onSort={(k, d) => onDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="队列 / Await" sortKey="await" sort={diskSort} defaultDir="desc" onSort={(k, d) => onDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="忙碌率 %util" sortKey="util" sort={diskSort} defaultDir="desc" onSort={(k, d) => onDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                </tr>
              </thead>
              <tbody className="divide-y divide-zinc-800/70">
                {sortedDisks.map((d) => (
                  <tr key={d.name} className="hover:bg-zinc-900/70">
                    <td className="px-3 py-2 font-mono font-medium text-zinc-100">
                      <span>{d.name}</span>
                      {d.kind === "raid" && (
                        <span className="ml-1.5 rounded border border-sky-500/35 bg-sky-500/15 px-1 text-[10px] text-sky-300">
                          RAID
                        </span>
                      )}
                    </td>
                    <td className="px-3 py-2 text-zinc-400">
                      {d.model || "-"}
                      {d.size_bytes ? ` · ${formatBytes(d.size_bytes)}` : ""}
                    </td>
                    <td className="px-3 py-2 font-mono text-emerald-300">
                      {formatRate(d.read_bps)}
                    </td>
                    <td className="px-3 py-2 font-mono text-amber-300">
                      {formatRate(d.write_bps)}
                    </td>
                    <td className="px-3 py-2 font-mono text-zinc-300">
                      {d.read_iops.toFixed(1)} / {d.write_iops.toFixed(1)}
                    </td>
                    <td className="px-3 py-2 font-mono text-zinc-400">
                      Q={d.in_flight} · {d.await_ms ? `${d.await_ms.toFixed(1)}ms` : "-"}
                    </td>
                    <td className="px-3 py-2 w-36">
                      <div className="flex items-center gap-2">
                        <span className="w-11 font-mono text-zinc-200">{d.util_pct.toFixed(1)}%</span>
                        <div className="h-1.5 flex-1 overflow-hidden rounded-full bg-zinc-800">
                          <div
                            className={clsx(
                              "h-full rounded-full",
                              d.util_pct > 80
                                ? "bg-red-400"
                                : d.util_pct > 45
                                  ? "bg-amber-400"
                                  : "bg-emerald-400"
                            )}
                            style={{ width: `${Math.min(100, d.util_pct)}%` }}
                          />
                        </div>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      </section>

      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        <div className="mb-2.5 flex items-center justify-between text-xs font-semibold text-zinc-200">
          <span>
            {managerKind === "systemd"
              ? "各服务硬盘 IO 占用（按 /proc/<pid>/io 聚合 cgroup 服务）"
              : `${managerMeta.tabTitle}硬盘 IO 占用`}
          </span>
          <span className="font-normal text-[11px] text-zinc-500">点击服务可查看日志</span>
        </div>
        <div className="max-h-[420px] overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
          {serviceDiskIOList.length === 0 ? (
            <div className="py-10 text-center text-xs text-zinc-500">暂无活跃服务 IO 数据</div>
          ) : (
            <table className="w-full border-collapse text-left text-xs tabular-nums">
              <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                <tr>
                  <SortableTh label={managerMeta.unitTerm} sortKey="name" sort={svcDiskSort} defaultDir="asc" onSort={(k, d) => onSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="PID" sortKey="pid" sort={svcDiskSort} defaultDir="asc" onSort={(k, d) => onSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="读取速率" sortKey="read" sort={svcDiskSort} defaultDir="desc" onSort={(k, d) => onSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="写入速率" sortKey="write" sort={svcDiskSort} defaultDir="desc" onSort={(k, d) => onSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="总硬盘吞吐" sortKey="total" sort={svcDiskSort} defaultDir="desc" onSort={(k, d) => onSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="内存占用" sortKey="mem" sort={svcDiskSort} defaultDir="desc" onSort={(k, d) => onSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                </tr>
              </thead>
              <tbody className="divide-y divide-zinc-800/70">
                {serviceDiskIOList.map((s) => {
                  const totalIO = (s.disk_read_bps ?? 0) + (s.disk_write_bps ?? 0);
                  return (
                    <tr
                      key={s.name}
                      onClick={() => onOpenService(s.name)}
                      className="cursor-pointer hover:bg-zinc-900/70"
                    >
                      <td className="px-3 py-2 font-mono font-medium text-sky-300">
                        {s.name}
                      </td>
                      <td className="px-3 py-2 font-mono text-zinc-400">{s.main_pid || "-"}</td>
                      <td className="px-3 py-2 font-mono text-emerald-300">
                        {formatRate(s.disk_read_bps)}
                      </td>
                      <td className="px-3 py-2 font-mono text-amber-300">
                        {formatRate(s.disk_write_bps)}
                      </td>
                      <td
                        className={clsx(
                          "px-3 py-2 font-mono font-semibold",
                          totalIO > 0 ? "text-zinc-100" : "text-zinc-500"
                        )}
                      >
                        {formatRate(totalIO)}
                      </td>
                      <td className="px-3 py-2 font-mono text-zinc-400">
                        {s.memory_bytes ? formatBytes(s.memory_bytes) : "-"}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </div>
      </section>
    </div>
  );
}