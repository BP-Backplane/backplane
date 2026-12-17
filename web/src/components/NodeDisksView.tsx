import { useCallback, useEffect, useState } from "react";
import clsx from "clsx";
import {
  ChevronDown,
  ChevronRight,
  Disc3,
  FolderTree,
  HardDrive,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  Thermometer,
} from "lucide-react";
import type {
  DiskManagementReport,
  DiskPartitionDetail,
  NodeRecord,
  NodeTopologyResponse,
  PhysicalDiskDetail,
  SMARTAttribute,
} from "../types/backplane";
import { formatBytes } from "../utils/thermal";
import { NodeRaidView } from "./NodeRaidView";
import { SmartComparison } from "./disks/SmartComparison";

interface NodeDisksViewProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
}

function smartStatusBadge(status: string): { cls: string; text: string } {
  switch (status) {
    case "critical":
      return { cls: "border-red-500/40 bg-red-500/15 text-red-300", text: "异常" };
    case "warn":
      return { cls: "border-amber-500/40 bg-amber-500/15 text-amber-300", text: "需关注" };
    case "healthy":
      return { cls: "border-emerald-500/35 bg-emerald-500/15 text-emerald-300", text: "健康" };
    default:
      return { cls: "border-zinc-700 bg-zinc-800/80 text-zinc-400", text: "参考" };
  }
}

function diskHealthTone(status: string, attrs?: SMARTAttribute[]): { cls: string; healthy: boolean; label: string } {
  const s = (status || "").trim().toLowerCase();
  const hasCritical = attrs?.some((a) => a.status === "critical");
  const hasWarn = attrs?.some((a) => a.status === "warn");

  if (hasCritical || s.includes("fail") || s.includes("fault") || s.includes("bad") || s.includes("off") || s.includes("degrad")) {
    return { cls: "border-red-500/40 bg-red-500/15 text-red-300", healthy: false, label: "异常" };
  }
  if (hasWarn || s.includes("warn") || s.includes("rebuild")) {
    return { cls: "border-amber-500/40 bg-amber-500/15 text-amber-300", healthy: false, label: "需关注" };
  }
  if (s.includes("spare")) {
    return { cls: "border-amber-500/40 bg-amber-500/15 text-amber-300", healthy: false, label: "热备" };
  }
  if (s === "passed" || s === "online" || s === "onln" || s === "optimal" || s === "optl" || s === "ok" || s === "healthy" || s === "good" || s === "active") {
    return { cls: "border-emerald-500/35 bg-emerald-500/15 text-emerald-300", healthy: true, label: "健康" };
  }
  return { cls: "border-zinc-700 bg-zinc-800/80 text-zinc-300", healthy: false, label: "未知" };
}

function tempColorClass(tempC: number): string {
  if (tempC >= 70) return "text-red-400";
  if (tempC >= 55) return "text-amber-300";
  return "text-emerald-300";
}

export function NodeDisksView({ node, topo }: NodeDisksViewProps) {
  const [report, setReport] = useState<DiskManagementReport | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [expandedIds, setExpandedIds] = useState<Record<string, boolean>>({});

  const fetchDiskSmart = useCallback(async () => {
    if (node.status !== "online") return;
    setLoading(true);
    setError(null);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ action: "disk_smart" }),
      });
      const json = await resp.json();
      if (!resp.ok || !json.ok) {
        throw new Error(json.error || `HTTP ${resp.status}`);
      }
      const dm = json.data?.disk_management as DiskManagementReport | undefined;
      if (dm) {
        setReport(dm);
        // Auto-expand drives that have warnings/criticals, or the first drive when list is small.
        setExpandedIds((prev) => {
          if (Object.keys(prev).length > 0) return prev;
          const next: Record<string, boolean> = {};
          for (const d of dm.physical_disks ?? []) {
            if (d.attributes?.some((a) => a.status === "critical" || a.status === "warn")) {
              next[d.id] = true;
            }
          }
          if (Object.keys(next).length === 0 && (dm.physical_disks?.length ?? 0) > 0) {
            next[dm.physical_disks[0].id] = true;
          }
          return next;
        });
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : "采集磁盘与 SMART 信息失败");
    } finally {
      setLoading(false);
    }
  }, [node.id, node.status]);

  useEffect(() => {
    setReport(null);
    setExpandedIds({});
    void fetchDiskSmart();
  }, [fetchDiskSmart]);

  const fallbackPartitions: DiskPartitionDetail[] = (
    node.last_heartbeat?.storage_partitions ??
    node.host.storage_partitions ??
    []
  ).map((p) => ({
    device: p.device,
    mount_point: p.mount_point,
    fs_type: p.fs_type || "-",
    total_bytes: p.total_bytes,
    used_bytes: p.used_bytes,
    used_pct: p.total_bytes > 0 ? (p.used_bytes * 100) / p.total_bytes : 0,
  }));

  const partitions = report?.partitions ?? fallbackPartitions;
  const disks: PhysicalDiskDetail[] = report?.physical_disks ?? [];
  const raidArrays = topo.raid_arrays ?? [];

  const toggleExpand = (id: string) => {
    setExpandedIds((prev) => ({ ...prev, [id]: !prev[id] }));
  };

  return (
    <div className="space-y-5">
      {/* Toolbar */}
      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-xl border border-zinc-800/90 bg-zinc-900/60 px-3.5 py-3 sm:px-4">
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 text-xs text-zinc-300">
          <span className="inline-flex items-center gap-1.5">
            <FolderTree className="h-3.5 w-3.5 text-sky-400" />
            挂载分区：<strong className="text-zinc-100">{partitions.length}</strong>
          </span>
          <span className="inline-flex items-center gap-1.5">
            <HardDrive className="h-3.5 w-3.5 text-emerald-400" />
            物理硬盘：<strong className="text-zinc-100">{disks.length}</strong>
          </span>
          {raidArrays.length > 0 && (
            <span className="inline-flex items-center gap-1.5">
              <Disc3 className="h-3.5 w-3.5 text-purple-400" />
              RAID 阵列：<strong className="text-zinc-100">{raidArrays.length}</strong>
            </span>
          )}
          {report && (
            <span className="text-[13px] text-zinc-500">
              采集于 {new Date(report.collected_at_unix * 1000).toLocaleTimeString([], { hour12: false })}
              {!report.has_smartctl && " · 未安装 smartctl（已启用原生 NVMe/BMIC 直采）"}
            </span>
          )}
        </div>

        <button
          type="button"
          disabled={loading || node.status !== "online"}
          onClick={() => void fetchDiskSmart()}
          className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-800 px-3 py-1.5 text-xs font-medium text-zinc-200 hover:bg-zinc-700 disabled:opacity-40"
        >
          <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
          {loading ? "采集中..." : "刷新磁盘与 SMART"}
        </button>
      </div>

      {error && (
        <div className="rounded-lg border border-amber-500/40 bg-amber-500/10 px-4 py-2.5 text-xs text-amber-200">
          实时 SMART 采集异常（{error}），当前仅展示心跳基础分区信息
        </div>
      )}

      {/* 1. Mounted Partitions */}
      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4 sm:p-5">
        <div className="mb-3 flex items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <FolderTree className="h-4 w-4 text-sky-400" />
            <h3 className="text-sm font-semibold text-zinc-100">挂载分区明细</h3>
          </div>
          <span className="text-[13px] text-zinc-500">包含文件系统类型、底层所属盘/阵列与实时温度</span>
        </div>

        {partitions.length === 0 ? (
          <div className="py-6 text-center text-xs text-zinc-500">暂无本地磁盘分区挂载记录</div>
        ) : (
          <div className="overflow-x-auto rounded-lg border border-zinc-800/80 bg-zinc-950/50">
            <table className="w-full min-w-[720px] text-left text-xs">
              <thead>
                <tr className="border-b border-zinc-800/80 text-[13px] text-zinc-500">
                  <th className="px-3 py-2">挂载点</th>
                  <th className="px-3 py-2">分区设备</th>
                  <th className="px-3 py-2">类型 / 介质</th>
                  <th className="px-3 py-2">挂载所属硬盘 / 阵列</th>
                  <th className="px-3 py-2">温度</th>
                  <th className="px-3 py-2 min-w-[200px]">容量与占用</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-zinc-800/50">
                {partitions.map((p) => {
                  const pct = Math.min(100, Math.max(0, p.used_pct));
                  const barTone =
                    pct >= 90 ? "bg-red-500" : pct >= 75 ? "bg-amber-400" : "bg-sky-400";
                  return (
                    <tr key={`${p.device}:${p.mount_point}`} className="hover:bg-zinc-900/60">
                      <td className="px-3 py-2.5 font-mono font-medium text-zinc-100 whitespace-nowrap">
                        {p.mount_point}
                      </td>
                      <td className="px-3 py-2.5 font-mono text-zinc-300 whitespace-nowrap">
                        {p.device}
                      </td>
                      <td className="px-3 py-2.5">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <span className="rounded border border-zinc-700 bg-zinc-800/80 px-1.5 py-0.5 font-mono text-xs uppercase text-zinc-200">
                            {p.fs_type}
                          </span>
                          {p.media_type && (
                            <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 text-xs text-sky-300">
                              {p.media_type}
                            </span>
                          )}
                        </div>
                      </td>
                      <td className="px-3 py-2.5 text-zinc-300">
                        {p.backing_summary || (p.backing_disks?.length ? p.backing_disks.join(", ") : loading ? "解析中..." : "-")}
                      </td>
                      <td className="px-3 py-2.5 font-mono tabular-nums whitespace-nowrap">
                        {p.temp_range ? (
                          <span className={clsx("inline-flex items-center gap-1", tempColorClass(p.temp_c ?? 0))}>
                            <Thermometer className="h-3 w-3" />
                            {p.temp_range}
                          </span>
                        ) : (
                          <span className="text-zinc-500">-</span>
                        )}
                      </td>
                      <td className="px-3 py-2.5 tabular-nums">
                        <div className="flex items-center justify-between text-[13px] text-zinc-300">
                          <span>
                            {formatBytes(p.used_bytes)} / {formatBytes(p.total_bytes)}
                          </span>
                          <span className={clsx("font-medium", pct >= 90 ? "text-red-400" : pct >= 75 ? "text-amber-300" : "text-zinc-300")}>
                            {pct.toFixed(1)}%
                          </span>
                        </div>
                        <div className="mt-1 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                          <div className={clsx("h-full rounded-full", barTone)} style={{ width: `${pct}%` }} />
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {/* 2. Physical Disks & S.M.A.R.T. Health */}
      <section className="space-y-3 rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4 sm:p-5">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <HardDrive className="h-4 w-4 text-emerald-400" />
            <h3 className="text-sm font-semibold text-zinc-100">物理硬盘与 S.M.A.R.T. 健康详情</h3>
          </div>
          <span className="text-[13px] text-zinc-500">
            点击任意硬盘展开查看各项 S.M.A.R.T. 当前值、合适值与告警阈值
          </span>
        </div>

        {loading && disks.length === 0 ? (
          <div className="py-8 text-center text-xs text-zinc-400">正在采集物理硬盘型号、温度与 S.M.A.R.T. 指标...</div>
        ) : disks.length === 0 ? (
          <div className="py-8 text-center text-xs text-zinc-500">未检测到物理硬盘或节点离线</div>
        ) : (
          <div className="space-y-3">
            {disks.map((d) => {
              const isOpen = Boolean(expandedIds[d.id]);
              const tone = diskHealthTone(d.health_status, d.attributes);
              const attrs = d.attributes ?? [];
              return (
                <div
                  key={d.id}
                  className="overflow-hidden rounded-lg border border-zinc-800/90 bg-zinc-950/60"
                >
                  <button
                    type="button"
                    onClick={() => toggleExpand(d.id)}
                    className="flex w-full flex-wrap items-center justify-between gap-3 px-4 py-3 text-left hover:bg-zinc-900/60"
                  >
                    <div className="flex min-w-0 items-center gap-3">
                      {isOpen ? (
                        <ChevronDown className="h-4 w-4 shrink-0 text-zinc-400" />
                      ) : (
                        <ChevronRight className="h-4 w-4 shrink-0 text-zinc-400" />
                      )}
                      <div className="min-w-0">
                        <div className="flex flex-wrap items-center gap-2">
                          {d.slot && (
                            <span className="rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-xs text-zinc-300">
                              {d.slot}
                            </span>
                          )}
                          <span className="font-mono text-xs font-semibold text-zinc-100">
                            {d.model || d.device}
                          </span>
                          <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 font-mono text-xs text-zinc-400">
                            {d.device}
                          </span>
                          {d.protocol && (
                            <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 text-xs text-sky-300">
                              {d.protocol}
                            </span>
                          )}
                          {d.raid_array && (
                            <span className="rounded border border-purple-500/30 bg-purple-500/10 px-1.5 py-0.5 font-mono text-xs text-purple-300">
                              属于 {d.raid_array}
                            </span>
                          )}
                        </div>
                        <div className="mt-1 flex flex-wrap gap-x-4 gap-y-0.5 font-mono text-[13px] text-zinc-400 tabular-nums">
                          {d.size_text && <span>容量：{d.size_text}</span>}
                          {d.serial && <span>序列号：{d.serial}</span>}
                          {d.firmware && <span>固件：{d.firmware}</span>}
                          {d.power_on_hours !== undefined && d.power_on_hours > 0 && (
                            <span>通电：{d.power_on_hours}h</span>
                          )}
                          {d.controller && <span className="text-zinc-500">{d.controller}</span>}
                        </div>
                      </div>
                    </div>

                    <div className="flex shrink-0 items-center gap-3">
                      {d.temp_c !== undefined && d.temp_c > 0 && (
                        <span className={clsx("inline-flex items-center gap-1 font-mono text-xs tabular-nums", tempColorClass(d.temp_c))}>
                          <Thermometer className="h-3.5 w-3.5" />
                          {d.temp_c}°C
                        </span>
                      )}
                      <span
                        className={clsx(
                          "inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-[13px] font-medium",
                          tone.cls
                        )}
                      >
                        {tone.healthy ? (
                          <ShieldCheck className="h-3 w-3" />
                        ) : (
                          <ShieldAlert className="h-3 w-3" />
                        )}
                        {tone.label}
                      </span>
                    </div>
                  </button>

                  {isOpen && (
                    <div className="border-t border-zinc-800/80 bg-zinc-950/90 px-4 py-3">
                      {d.note && (
                        <p className="mb-2.5 text-[13px] text-zinc-400">
                          采集说明：{d.note}
                        </p>
                      )}
                      <SmartComparison nodeId={node.id} disk={d} report={report} />
                      {attrs.length === 0 ? (
                        <div className="py-3 text-xs text-zinc-500">
                          当前设备未获取到详细 S.M.A.R.T. 指标（可能需在目标机安装 <code className="font-mono text-zinc-400">smartmontools</code>）
                        </div>
                      ) : (
                        <div className="overflow-x-auto rounded-lg border border-zinc-800/80">
                          <table className="w-full min-w-[640px] text-left text-xs">
                            <thead>
                              <tr className="border-b border-zinc-800/80 bg-zinc-900/70 text-[13px] text-zinc-400">
                                <th className="px-3 py-2">指标名称</th>
                                <th className="px-3 py-2">当前值</th>
                                <th className="px-3 py-2">合适的值（健康）</th>
                                <th className="px-3 py-2">不健康的值（告警）</th>
                                <th className="px-3 py-2">状态</th>
                              </tr>
                            </thead>
                            <tbody className="divide-y divide-zinc-800/50">
                              {attrs.map((a) => {
                                const badge = smartStatusBadge(a.status);
                                return (
                                  <tr key={`${d.id}:${a.id}:${a.name}`} className="hover:bg-zinc-900/40">
                                    <td className="px-3 py-2 align-top">
                                      <div className="font-medium text-zinc-100">{a.label}</div>
                                      <div className="font-mono text-xs text-zinc-500">
                                        {a.name}
                                        {/^\d+$/.test(a.id) ? ` (ID ${a.id})` : ""}
                                      </div>
                                    </td>
                                    <td className="px-3 py-2 align-top font-mono tabular-nums whitespace-nowrap">
                                      <div className="font-semibold text-zinc-100">{a.current_display}</div>
                                      {a.norm_value !== undefined && (
                                        <div className="text-xs text-zinc-500">
                                          Val {a.norm_value}
                                          {a.worst_value !== undefined ? ` / Worst ${a.worst_value}` : ""}
                                          {a.thresh_value !== undefined ? ` / Thresh ${a.thresh_value}` : ""}
                                        </div>
                                      )}
                                    </td>
                                    <td className="px-3 py-2 align-top font-mono tabular-nums whitespace-nowrap text-emerald-300/90">
                                      {a.healthy_range}
                                    </td>
                                    <td className="px-3 py-2 align-top font-mono tabular-nums whitespace-nowrap text-amber-200/90">
                                      {a.unhealthy_rule}
                                    </td>
                                    <td className="px-3 py-2 align-top whitespace-nowrap">
                                      <span className={clsx("inline-block rounded border px-1.5 py-0.5 text-xs font-medium", badge.cls)}>
                                        {badge.text}
                                      </span>
                                    </td>
                                  </tr>
                                );
                              })}
                            </tbody>
                          </table>
                        </div>
                      )}
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </section>

      {/* 3. RAID Arrays (shown only when present) */}
      {raidArrays.length > 0 && (
        <div className="space-y-3">
          <div className="flex items-center gap-2 px-1">
            <Disc3 className="h-4 w-4 text-purple-400" />
            <h3 className="text-sm font-semibold text-zinc-100">RAID 阵列状态</h3>
            <span className="text-[13px] text-zinc-500">（各物理成员盘型号与 SMART 详情见上方「物理硬盘」区域）</span>
          </div>
          <NodeRaidView arrays={raidArrays} />
        </div>
      )}
    </div>
  );
}
