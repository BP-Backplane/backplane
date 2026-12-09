import { useCallback, useEffect, useMemo, useState } from "react";
import clsx from "clsx";
import {
  ArrowDown,
  ArrowUp,
  Cpu,
  HardDrive,
  Network,
  Pencil,
  Server,
  Sparkles,
  StickyNote,
  Tags,
  Trash2,
  X,
} from "lucide-react";
import type { ClusterSummary, NodeRecord } from "../types/backplane";
import { computeNodeHeatScore, formatBytes, formatThroughput, formatUptime, heatToColor } from "../utils/thermal";
import { CustomSelect } from "./CustomSelect";
import { useConsoleRole } from "./ConsoleAuth";
import { NodeDeleteConfirmModal, NodeMetaEditModal } from "./overview/NodeModals";
import { ResourceGauge } from "./overview/ResourceGauge";
import { InventoryTable } from "./overview/InventoryTable";
import { GroupInspectionModal } from "./overview/GroupInspectionModal";

const UNGROUPED = "__ungrouped__";

interface ClusterOverviewProps {
  nodes: NodeRecord[];
  onSelectNode: (nodeId: string) => void;
  /** 节点 meta 保存成功后回调（App 乐观更新本地列表 + 延迟重拉） */
  onNodeMetaSaved?: (updated: NodeRecord) => void;
  /** 节点删除成功后回调（App 从列表移除 + 重置 selectedNodeId） */
  onNodeDeleted?: (nodeId: string) => void;
}

export function ClusterOverview({ nodes, onSelectNode, onNodeMetaSaved, onNodeDeleted }: ClusterOverviewProps) {
  const role = useConsoleRole();
  const [summary, setSummary] = useState<ClusterSummary | null>(null);
  // == 分组 / 标签筛选状态（与现有状态筛选、搜索关键词 AND 协同）==
  const [groupFilter, setGroupFilter] = useState<string>(""); // "" 全部；__ungrouped__ 未分组；其余为具体分组名
  const [tagFilters, setTagFilters] = useState<Set<string>>(() => new Set());
  // == 节点 meta 编辑 / 删除确认弹窗目标 ==
  const [metaEditNode, setMetaEditNode] = useState<NodeRecord | null>(null);
  const [deleteConfirmNode, setDeleteConfirmNode] = useState<NodeRecord | null>(null);
  const [inspectionOpen, setInspectionOpen] = useState(false);

  const fetchSummary = useCallback(async () => {
    try {
      const res = await fetch("/api/v1/cluster/summary");
      if (!res.ok) return;
      const data: ClusterSummary = await res.json();
      setSummary(data);
    } catch {
      // ignore transient network error
    }
  }, []);

  useEffect(() => {
    fetchSummary();
    const timer = window.setInterval(() => {
      if (!document.hidden) void fetchSummary();
    }, 15000);
    return () => window.clearInterval(timer);
  }, [fetchSummary]);

  const liveMetrics = useMemo(() => {
    const onlineNodes = nodes.filter((n) => n.status === "online");
    const totalCores = nodes.reduce((sum, n) => sum + (n.host.cpu_cores || 0), 0);

    let onlineCores = 0;
    let weightedCPUSum = 0;
    let onlineMemTotal = 0;
    let memUsed = 0;
    let stTotal = 0;
    let stUsed = 0;
    let rxBps = 0;
    let txBps = 0;

    for (const n of nodes) {
      const nodeStTotal = n.last_heartbeat?.storage_total_bytes ?? n.host.storage_total_bytes ?? 0;
      const nodeStUsed =
        n.last_heartbeat?.storage_total_bytes !== undefined
          ? n.last_heartbeat.storage_used_bytes ?? 0
          : n.host.storage_used_bytes ?? 0;
      stTotal += nodeStTotal;
      stUsed += nodeStUsed;

      if (n.status === "online") {
        onlineMemTotal += n.host.mem_total_bytes || 0;
        memUsed += n.last_heartbeat?.mem_used_bytes ?? n.host.mem_used_bytes ?? 0;
        rxBps += n.last_heartbeat?.net_rx_bps ?? 0;
        txBps += n.last_heartbeat?.net_tx_bps ?? 0;
        if (n.host.cpu_cores > 0) {
          onlineCores += n.host.cpu_cores;
          weightedCPUSum += (n.last_heartbeat?.cpu_usage_pct ?? 0) * n.host.cpu_cores;
        }
      }
    }

    const totalMem = nodes.reduce((sum, n) => sum + (n.host.mem_total_bytes || 0), 0);
    const cpuPct = onlineCores > 0 ? weightedCPUSum / onlineCores : summary?.cpu_usage_pct ?? 0;
    // Use online nodes' total RAM as the denominator so offline nodes (whose usage isn't counted)
    // do not artificially depress cluster memory utilization.
    const memPct = onlineMemTotal > 0 ? (memUsed / onlineMemTotal) * 100 : 0;
    const effStTotal = stTotal > 0 ? stTotal : summary?.storage_total_bytes ?? 0;
    const effStUsed = stTotal > 0 ? stUsed : summary?.storage_used_bytes ?? 0;
    const stPct = effStTotal > 0 ? (effStUsed / effStTotal) * 100 : 0;

    return {
      onlineCount: onlineNodes.length,
      totalCount: nodes.length,
      totalCores: totalCores || summary?.cpu_cores_total || 0,
      cpuPct,
      totalMem,
      memUsed,
      memPct,
      stTotal: effStTotal,
      stUsed: effStUsed,
      stPct,
      rxBps,
      txBps,
    };
  }, [nodes, summary]);

  const cpuModels = summary?.cpu_models ?? [];
  const gpuModels = summary?.gpu_models ?? [];
  const totalSockets = cpuModels.reduce((s, x) => s + x.count, 0);
  const totalGPUs = gpuModels.reduce((s, x) => s + x.count, 0);

  // == 分组选项与全部标签（去重排序）==
  const allGroups = useMemo(
    () =>
      Array.from(
        new Set(
          nodes.map((n) => n.meta?.group).filter((g): g is string => Boolean(g && g.trim()))
        )
      ).sort((a, b) => a.localeCompare(b)),
    [nodes]
  );
  const allTags = useMemo(
    () =>
      Array.from(new Set(nodes.flatMap((n) => n.meta?.tags ?? [])))
        .filter((t) => t && t.trim())
        .sort((a, b) => a.localeCompare(b),),
    [nodes]
  );

  // == 筛选：分组 AND 标签（需全部命中） AND 现有搜索；无任何 meta 筛选条件时按原顺序 ==
  const hasMetaFilters = Boolean(groupFilter) || tagFilters.size > 0;
  const filteredNodes = useMemo(() => {
    if (!hasMetaFilters) return nodes;
    return nodes.filter((n) => {
      if (groupFilter) {
        const g = n.meta?.group?.trim() ?? "";
        if (groupFilter === UNGROUPED) {
          if (g) return false;
        } else if (g !== groupFilter) {
          return false;
        }
      }
      if (tagFilters.size > 0) {
        const tags = new Set(n.meta?.tags ?? []);
        for (const t of tagFilters) {
          if (!tags.has(t)) return false;
        }
      }
      return true;
    });
  }, [nodes, groupFilter, tagFilters, hasMetaFilters]);

  const clearMetaFilters = useCallback(() => {
    setGroupFilter("");
    setTagFilters(new Set());
  }, []);

  const toggleTagFilter = useCallback((tag: string) => {
    setTagFilters((prev) => {
      const next = new Set(prev);
      if (next.has(tag)) next.delete(tag);
      else next.add(tag);
      return next;
    });
  }, []);

  return (
    <div className="space-y-6">
      {/* Resource Gauges + Network Throughput */}
      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4 sm:p-5">
        <div className="mb-4 flex flex-wrap items-center justify-between gap-3 border-b border-zinc-800/80 pb-3">
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
            <Server className="h-4 w-4 text-sky-400" />
            <span>集群资源与网络总览</span>
            <span className="ml-1 rounded-md border border-zinc-700/80 bg-zinc-800/80 px-2 py-0.5 text-xs font-medium tabular-nums text-zinc-300">
              在线 {liveMetrics.onlineCount} / {liveMetrics.totalCount}
            </span>
          </div>

          <div className="flex flex-wrap items-center gap-4 text-xs sm:text-sm tabular-nums">
            <span className="inline-flex items-center gap-1.5 text-zinc-300">
              <Network className="h-3.5 w-3.5 text-zinc-400" />
              <span className="text-zinc-400">总吞吐</span>
            </span>
            <span className="inline-flex items-center gap-1 text-emerald-400">
              <ArrowDown className="h-3.5 w-3.5" />
              <span>下行 {formatThroughput(liveMetrics.rxBps)}</span>
            </span>
            <span className="inline-flex items-center gap-1 text-sky-400">
              <ArrowUp className="h-3.5 w-3.5" />
              <span>上行 {formatThroughput(liveMetrics.txBps)}</span>
            </span>
          </div>
        </div>

        <div className="grid grid-cols-1 gap-6 sm:grid-cols-3">
          <ResourceGauge
            title="CPU"
            percent={liveMetrics.cpuPct}
            subtitle={`共 ${liveMetrics.totalCores} 个逻辑核心`}
          />
          <ResourceGauge
            title="内存"
            percent={liveMetrics.memPct}
            subtitle={`${formatBytes(liveMetrics.totalMem)} 中的 ${formatBytes(liveMetrics.memUsed)}`}
          />
          <ResourceGauge
            title="存储"
            percent={liveMetrics.stPct}
            subtitle={
              liveMetrics.stTotal > 0
                ? `${formatBytes(liveMetrics.stTotal)} 中的 ${formatBytes(liveMetrics.stUsed)}`
                : "等待探针上报存储数据"
            }
          />
        </div>
      </section>

      {/* GPU & CPU Inventory Tables (descending by count) */}
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        <InventoryTable
          title="GPU / 加速卡型号分布"
          icon={<Sparkles className="h-4 w-4 text-amber-400" />}
          totalLabel={`共 ${totalGPUs} 张`}
          items={gpuModels}
          countLabel="张"
          emptyText="集群未检测到离散 GPU / 加速卡"
          showVendor
          accentClass="bg-amber-500/75"
        />

        <InventoryTable
          title="CPU 型号分布"
          icon={<Cpu className="h-4 w-4 text-sky-400" />}
          totalLabel={`共 ${totalSockets} 颗 / ${liveMetrics.totalCores} 核`}
          items={cpuModels}
          countLabel="颗"
          emptyText="暂无 CPU 型号统计"
          showCores
          accentClass="bg-sky-500/75"
        />
      </div>

      {/* Node grid */}
      <div className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-2.5">
          <span className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
            节点明细 ({filteredNodes.length}{hasMetaFilters ? ` / ${nodes.length}` : ""})
          </span>

          {/* 分组 / 标签筛选栏 */}
          <div className="flex flex-wrap items-center gap-2">
            {role !== "viewer" && allGroups.length > 0 && (
              <button type="button" onClick={() => setInspectionOpen(true)} className="bp-btn rounded-lg border border-zinc-700 px-3 py-1.5 text-xs text-zinc-200 hover:border-sky-500">
                分组巡检
              </button>
            )}
            <CustomSelect
              value={groupFilter}
              onChange={(v: string) => setGroupFilter(v)}
              ariaLabel="按分组筛选节点"
              className="w-40"
              options={[
                { value: "", label: "全部分组" },
                { value: UNGROUPED, label: "未分组" },
                ...allGroups.map((g) => ({ value: g, label: `分组：${g}` })),
              ]}
            />
            {allTags.length > 0 && (
              <div className="flex flex-wrap items-center gap-1.5">
                <Tags className="h-3.5 w-3.5 text-zinc-500" />
                {allTags.map((tag) => {
                  const active = tagFilters.has(tag);
                  return (
                    <button
                      key={tag}
                      type="button"
                      onClick={() => toggleTagFilter(tag)}
                      className={clsx(
                        "bp-btn rounded-full border px-2 py-0.5 text-[11px] transition-colors",
                        active
                          ? "border-sky-500/50 bg-sky-500/15 text-sky-200"
                          : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                      )}
                    >
                      {tag}
                    </button>
                  );
                })}
              </div>
            )}
            {hasMetaFilters && (
              <button
                type="button"
                onClick={clearMetaFilters}
                className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[11px] text-zinc-300 hover:border-zinc-700"
              >
                <X className="h-3 w-3" />
                <span>清筛选</span>
              </button>
            )}
          </div>
        </div>

        {filteredNodes.length === 0 && nodes.length > 0 && (
          <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-8 text-center text-xs text-zinc-500">
            当前筛选条件下无匹配节点
          </div>
        )}

        <div className="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
          {filteredNodes.map((node) => {
            const isOnline = node.status === "online";
            const memTotal = node.host.mem_total_bytes || 1;
            const memUsed = node.last_heartbeat?.mem_used_bytes ?? node.host.mem_used_bytes ?? 0;
            const memPct = Math.min(100, Math.round((memUsed / memTotal) * 100));
            const cpuPct = Math.max(0, Math.min(100, node.last_heartbeat?.cpu_usage_pct ?? 0));
            const load1 = node.last_heartbeat?.load1 ?? 0;
            const heat = computeNodeHeatScore(node);
            const heatColor = isOnline ? heatToColor(heat) : "#52525b";
            const cpuBarColor = isOnline ? heatToColor(cpuPct / 100) : "#52525b";
            const memBarColor = isOnline ? heatToColor((memUsed / memTotal) * 0.9) : "#52525b";
            const partitions = node.last_heartbeat?.storage_partitions ?? node.host.storage_partitions ?? [];
            const rxBps = isOnline ? node.last_heartbeat?.net_rx_bps ?? 0 : 0;
            const txBps = isOnline ? node.last_heartbeat?.net_tx_bps ?? 0 : 0;
            const netInterfaces = isOnline ? node.last_heartbeat?.net_interfaces ?? [] : [];
            const latencyMs = node.last_heartbeat?.latency_ms;
            const history = node.status_history ?? [];
            const upSlots = history.filter((b) => b.up).length;
            const uptimePct = history.length > 0 ? (upSlots / history.length) * 100 : isOnline ? 100 : 0;
            const dmiName = [node.host.dmi?.sys_vendor, node.host.dmi?.product_name]
              .filter(Boolean)
              .join(" ");
            const nodeMeta = node.meta;
            const nodeTags = nodeTagsList(node);
            const hasNotes = Boolean(nodeMeta?.notes?.trim());

            return (
              <div
                key={node.id}
                role="button"
                tabIndex={0}
                onClick={() => onSelectNode(node.id)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" || e.key === " ") {
                    e.preventDefault();
                    onSelectNode(node.id);
                  }
                }}
                className={clsx(
                  "bp-btn group relative flex cursor-pointer flex-col justify-between rounded-xl border bg-zinc-900/70 p-4 text-left",
                  "border-zinc-800/90 hover:border-zinc-600/80 hover:bg-zinc-900"
                )}
              >
                <div className="space-y-3">
                  {/* Host header + RTT latency */}
                  <div className="flex items-start justify-between gap-2">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2">
                        <span
                          className="inline-block h-2 w-2 shrink-0 rounded-full"
                          style={{ backgroundColor: isOnline ? "#10b981" : "#ef4444" }}
                        />
                        <span className="truncate text-sm font-semibold text-zinc-100">
                          {nodeMeta?.alias?.trim() ? `${nodeMeta.alias.trim()} (${node.host.hostname || node.id})` : node.host.hostname || node.id}
                        </span>
                        <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-[10px] font-medium text-zinc-300">
                          {node.host.arch}
                        </span>
                        {node.host.virtualization?.platform === "pve" && (
                          <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-300">
                            PVE
                          </span>
                        )}
                        {nodeMeta?.group?.trim() && (
                          <span
                            className="shrink-0 truncate rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 text-[10px] font-medium text-sky-300"
                            title={`分组：${nodeMeta.group.trim()}`}
                          >
                            {nodeMeta.group.trim()}
                          </span>
                        )}
                        {hasNotes && (
                          <span className="shrink-0" title={`备注：${nodeMeta?.notes}`}>
                            <StickyNote className="h-3 w-3 text-amber-400" />
                          </span>
                        )}
                      </div>
                      {nodeTags.length > 0 && (
                        <div className="mt-1 flex flex-wrap items-center gap-1">
                          {nodeTags.map((tag) => (
                            <span
                              key={tag}
                              className="rounded-full border border-zinc-700/80 bg-zinc-800/70 px-1.5 py-px text-[10px] text-zinc-300"
                            >
                              {tag}
                            </span>
                          ))}
                        </div>
                      )}
                      <p className="mt-1 truncate text-xs text-zinc-400">
                        {dmiName || node.host.os_pretty || node.host.os}
                      </p>
                    </div>

                    <span
                      className={clsx(
                        "shrink-0 rounded-md border px-2 py-0.5 text-[11px] font-medium tabular-nums",
                        isOnline
                          ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-300"
                          : "border-red-500/30 bg-red-500/10 text-red-300"
                      )}
                      title="Agent ↔ Master 心跳往返时延"
                    >
                      {isOnline
                        ? latencyMs !== undefined && latencyMs > 0
                          ? `${latencyMs.toFixed(2)} ms`
                          : "在线"
                        : "离线"}
                    </span>
                  </div>

                  {/* CPU + Memory bars */}
                  <div className="space-y-2 text-xs text-zinc-400">
                    <div>
                      <div className="flex items-center justify-between text-[11px]">
                        <span className="truncate pr-2">
                          CPU ({node.host.cpu_cores}C · Load {load1.toFixed(2)})
                        </span>
                        <span className="shrink-0 tabular-nums font-medium text-zinc-200">
                          {cpuPct.toFixed(1)}%
                        </span>
                      </div>
                      <div className="mt-1 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                        <div
                          className="h-full rounded-full transition-[width] duration-300"
                          style={{
                            width: `${isOnline ? Math.max(cpuPct, 2) : 0}%`,
                            backgroundColor: cpuBarColor,
                          }}
                        />
                      </div>
                    </div>

                    <div>
                      <div className="flex items-center justify-between text-[11px]">
                        <span>
                          内存 {formatBytes(memUsed)} / {formatBytes(memTotal)}
                        </span>
                        <span className="tabular-nums font-medium text-zinc-200">{memPct}%</span>
                      </div>
                      <div className="mt-1 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                        <div
                          className="h-full rounded-full transition-[width] duration-300"
                          style={{
                            width: `${memPct}%`,
                            backgroundColor: memBarColor,
                          }}
                        />
                      </div>
                    </div>
                  </div>

                  {/* Storage partitions */}
                  <div className="rounded-lg border border-zinc-800/80 bg-zinc-950/50 p-2.5">
                    <div className="mb-1.5 flex items-center justify-between text-[11px] text-zinc-400">
                      <span className="flex items-center gap-1 font-medium text-zinc-300">
                        <HardDrive className="h-3 w-3 text-zinc-400" />
                        硬盘分区
                      </span>
                      <span className="tabular-nums text-zinc-500">
                        {partitions.length > 0 ? `${partitions.length} 个挂载` : "等待上报"}
                      </span>
                    </div>
                    {partitions.length > 0 && (
                      <div className="max-h-24 space-y-1.5 overflow-y-auto pr-0.5">
                        {partitions.map((part) => {
                          const pTotal = part.total_bytes || 1;
                          const pPct = Math.min(100, Math.round((part.used_bytes / pTotal) * 100));
                          const pColor = pPct >= 90 ? "#ef4444" : pPct >= 75 ? "#f59e0b" : "#0ea5e9";
                          return (
                            <div key={part.mount_point} className="text-[11px]">
                              <div className="flex items-center justify-between gap-2">
                                <span className="truncate font-mono text-zinc-300" title={`${part.device} (${part.fs_type || ""})`}>
                                  {part.mount_point}
                                </span>
                                <span className="shrink-0 tabular-nums text-zinc-400">
                                  {formatBytes(part.used_bytes)} / {formatBytes(part.total_bytes)} ({pPct}%)
                                </span>
                              </div>
                              <div className="mt-0.5 h-1 w-full overflow-hidden rounded-full bg-zinc-800">
                                <div
                                  className="h-full rounded-full"
                                  style={{ width: `${pPct}%`, backgroundColor: pColor }}
                                />
                              </div>
                            </div>
                          );
                        })}
                      </div>
                    )}
                  </div>

                  {/* Network throughput (per-IP / per-NIC) */}
                  <div className="rounded-lg border border-zinc-800/70 bg-zinc-950/40 p-2.5 text-[11px] tabular-nums">
                    <div className="flex items-center justify-between gap-2">
                      <span className="flex items-center gap-1 font-medium text-zinc-300">
                        <Network className="h-3 w-3 text-zinc-400" />
                        网络吞吐
                      </span>
                      <div className="flex items-center gap-2.5 text-zinc-400">
                        <span className="inline-flex items-center gap-0.5 text-emerald-400">
                          <ArrowDown className="h-3 w-3" />
                          {formatThroughput(rxBps)}
                        </span>
                        <span className="inline-flex items-center gap-0.5 text-sky-400">
                          <ArrowUp className="h-3 w-3" />
                          {formatThroughput(txBps)}
                        </span>
                      </div>
                    </div>

                    {netInterfaces.length > 0 && (
                      <div className="mt-1.5 space-y-1 border-t border-zinc-800/70 pt-1.5">
                        {netInterfaces.map((nic) => {
                          const nicTag = nic.master ? `${nic.name} → ${nic.master}` : nic.name;
                          const ipLabel =
                            nic.ips && nic.ips.length > 0
                              ? nic.ips.join(", ")
                              : nic.master
                                ? `${nic.master} (无主机IP)`
                                : nic.name;
                          return (
                            <div key={nic.name} className="flex items-center justify-between gap-2">
                              <span className="min-w-0 truncate text-zinc-300" title={nicTag}>
                                <span>{ipLabel}</span>
                                <span className="ml-1 text-[10px] text-zinc-500">({nicTag})</span>
                              </span>
                              <div className="flex shrink-0 items-center gap-2">
                                <span className="text-emerald-400">↓ {formatThroughput(nic.rx_bps)}</span>
                                <span className="text-sky-400">↑ {formatThroughput(nic.tx_bps)}</span>
                              </div>
                            </div>
                          );
                        })}
                      </div>
                    )}
                  </div>

                  {/* 24-slot segmented status pill bar */}
                  <div>
                    <div className="mb-1 flex items-center justify-between text-[11px]">
                      <span className="text-zinc-400">状态</span>
                      <span className="tabular-nums font-medium text-zinc-200">{uptimePct.toFixed(2)}%</span>
                    </div>
                    <div className="flex items-center gap-[3px]" aria-label={`在线率 ${uptimePct.toFixed(2)}%`}>
                      {Array.from({ length: 24 }, (_, idx) => {
                        const offset = 24 - history.length;
                        const bucket = idx >= offset ? history[idx - offset] : undefined;
                        if (!bucket) {
                          return <span key={idx} className="h-4 flex-1 rounded-[3px] bg-zinc-800/80" />;
                        }
                        const tLabel = new Date(bucket.m * 1000).toLocaleTimeString([], {
                          hour: "2-digit",
                          minute: "2-digit",
                          hour12: false,
                        });
                        return (
                          <span
                            key={bucket.m}
                            title={`${tLabel} · ${bucket.up ? "在线" : "离线"}`}
                            className={clsx(
                              "h-4 flex-1 rounded-[3px] transition-colors",
                              bucket.up ? "bg-emerald-500" : "bg-red-500"
                            )}
                          />
                        );
                      })}
                    </div>
                  </div>
                </div>

                <div className="mt-3 flex items-center justify-between gap-2 border-t border-zinc-800/80 pt-2.5 text-[11px] text-zinc-400">
                  <span className="truncate text-zinc-500" title={node.host.cpu_model || undefined}>
                    {node.host.cpu_model || node.host.os_pretty || node.host.os}
                  </span>
                  <span className="flex shrink-0 items-center gap-2">
                    {role !== "viewer" && <button
                      type="button"
                      onClick={(e) => {
                        e.stopPropagation();
                        setMetaEditNode(node);
                      }}
                      title="编辑分组 / 标签 / 备注"
                      className="bp-btn inline-flex items-center gap-1 rounded-md border border-zinc-800 bg-zinc-950 px-1.5 py-0.5 text-[10px] text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
                    >
                      <Pencil className="h-3 w-3" />
                      <span>编辑</span>
                    </button>}
                    {role === "admin" && !isOnline && (
                      <button
                        type="button"
                        onClick={(e) => {
                          e.stopPropagation();
                          setDeleteConfirmNode(node);
                        }}
                        title="删除离线节点"
                        className="bp-btn inline-flex items-center gap-1 rounded-md border border-rose-500/35 bg-rose-500/10 px-1.5 py-0.5 text-[10px] text-rose-300 hover:bg-rose-500/20"
                      >
                        <Trash2 className="h-3 w-3" />
                        <span>删除</span>
                      </button>
                    )}
                    <span className="flex items-center gap-1 tabular-nums text-zinc-500 group-hover:text-zinc-300">
                      <span
                        className="inline-block h-1.5 w-1.5 rounded-full"
                        style={{ backgroundColor: heatColor }}
                      />
                      运行 {formatUptime(node.last_heartbeat?.uptime_sec ?? node.host.uptime_sec)}
                    </span>
                  </span>
                </div>
              </div>
            );
          })}
        </div>
      </div>

      {inspectionOpen && <GroupInspectionModal groups={allGroups} initialGroup={groupFilter} onClose={() => setInspectionOpen(false)} />}

      {/* 节点 meta 编辑弹窗 */}
      {metaEditNode && (
        <NodeMetaEditModal
          node={metaEditNode}
          knownGroups={allGroups}
          onClose={() => setMetaEditNode(null)}
          onSaved={(updated) => {
            onNodeMetaSaved?.(updated);
            setMetaEditNode(null);
          }}
        />
      )}

      {/* 离线节点删除二次确认弹窗 */}
      {deleteConfirmNode && (
        <NodeDeleteConfirmModal
          node={deleteConfirmNode}
          onClose={() => setDeleteConfirmNode(null)}
          onDeleted={(id) => {
            onNodeDeleted?.(id);
            setDeleteConfirmNode(null);
          }}
        />
      )}
    </div>
  );
}


function nodeTagsList(node: NodeRecord): string[] {
  return node.meta?.tags ?? [];
}
