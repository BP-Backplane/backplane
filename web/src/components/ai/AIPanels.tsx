import clsx from "clsx";
import { Activity, Box, Cpu, Layers, Search, Sparkles, Zap } from "lucide-react";
import { CustomSelect } from "../CustomSelect";
import { TimeSeriesChart, type TimeSeriesPoint, type TimeSeriesPreset } from "../TimeSeriesChart";
import type {
  AINodeSummary,
  AIOverviewSummary,
  AIServiceRecord,
  GPUDynamicMetric,
} from "../../types/backplane";
import { formatGiBFromMB, ENGINE_META } from "./aiFormat";
import { KpiCard } from "./KpiCard";

// ===========================================================================
// AI 监控面板（自 AIServicesView 拆出，行为与视觉 100% 不变）：
// KPI 指标卡、服务列表页顶部的 30 分钟趋势图、加速器卡片（本机单卡 /
// 集群 AI 节点分布）、服务筛选栏。
// ===========================================================================

const AI_CHART_PRESETS: TimeSeriesPreset[] = [
  { id: "5m", label: "5m", sec: 5 * 60 },
  { id: "15m", label: "15m", sec: 15 * 60 },
  { id: "30m", label: "30m", sec: 30 * 60 },
];
const AI_CHART_MAX_SPAN_SEC = 30 * 60;

export function AISummaryKpis({ summary, nodeId }: { summary: AIOverviewSummary; nodeId?: string }) {
  return (
    <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-5">
      <KpiCard
        icon={<Sparkles className="h-4 w-4 text-sky-400" />}
        label="AI 服务 / 任务"
        value={String(summary.total_services)}
        sub={`推理 ${summary.inference_services} · 训练 ${summary.training_jobs}`}
        badge={
          summary.degraded_services > 0
            ? { text: `${summary.degraded_services} 异常`, tone: "rose" }
            : summary.healthy_services > 0
              ? { text: `${summary.healthy_services} 健康`, tone: "emerald" }
              : undefined
        }
      />
      <KpiCard
        icon={<Box className="h-4 w-4 text-violet-400" />}
        label="已加载模型"
        value={String(summary.loaded_models)}
        sub={nodeId ? "本机活跃模型实例" : `分布于 ${summary.nodes_with_ai} 个节点`}
      />
      <KpiCard
        icon={<Layers className="h-4 w-4 text-indigo-400" />}
        label="显存占用 (VRAM)"
        value={`${summary.vram_util_pct.toFixed(1)}%`}
        sub={`${formatGiBFromMB(summary.vram_used_mb)} / ${formatGiBFromMB(summary.vram_total_mb)}`}
        progressPct={summary.vram_util_pct}
        progressColor="bg-indigo-400"
      />
      <KpiCard
        icon={<Cpu className="h-4 w-4 text-emerald-400" />}
        label="算力平均利用率"
        value={`${summary.gpu_util_avg_pct.toFixed(1)}%`}
        sub={`共 ${summary.total_gpus} 张 GPU / NPU`}
        progressPct={summary.gpu_util_avg_pct}
        progressColor="bg-emerald-400"
      />
      <KpiCard
        icon={<Zap className="h-4 w-4 text-amber-400" />}
        label="实时推理吞吐"
        value={`${summary.gen_toks_per_sec.toFixed(1)} tok/s`}
        sub={`并发 ${summary.requests_running} · 排队 ${summary.requests_waiting} · KV ${summary.kv_cache_avg_pct.toFixed(1)}%`}
      />
    </div>
  );
}

export function AIServiceTrendCharts({
  utilTrendPoints,
  throughputTrendPoints,
  resetKey,
}: {
  utilTrendPoints: TimeSeriesPoint[];
  throughputTrendPoints: TimeSeriesPoint[];
  resetKey: string;
}) {
  return (
    <div className="grid grid-cols-1 gap-3 lg:grid-cols-2">
      <TimeSeriesChart
        title="算力、显存与 KV Cache 利用率"
        icon={<Activity className="h-4 w-4 text-sky-400" />}
        points={utilTrendPoints}
        series={[
          { key: "gpu_util", label: "算力利用率", color: "#38bdf8" },
          { key: "vram_util", label: "显存占用率", color: "#a78bfa" },
          { key: "kv_cache", label: "KV Cache", color: "#fbbf24" },
        ]}
        presets={AI_CHART_PRESETS}
        defaultPresetId="15m"
        maxSpanSec={AI_CHART_MAX_SPAN_SEC}
        emptyText="等待趋势采样数据"
        formatYTick={(v) => `${v.toFixed(0)}%`}
        formatValue={(v) => `${v.toFixed(1)}%`}
        yMinFixed={0}
        yMaxFixed={100}
        height={216}
        resetKey={resetKey}
        defaultAggMode="both"
      />
      <TimeSeriesChart
        title="推理吞吐变化趋势"
        icon={<Zap className="h-4 w-4 text-emerald-400" />}
        points={throughputTrendPoints}
        series={[
          { key: "gen_toks", label: "生成吞吐", color: "#34d399" },
          { key: "prompt_toks", label: "Prompt 吞吐", color: "#38bdf8" },
        ]}
        presets={AI_CHART_PRESETS}
        defaultPresetId="15m"
        maxSpanSec={AI_CHART_MAX_SPAN_SEC}
        emptyText="等待趋势采样数据"
        formatYTick={(v) => `${Math.round(v)}`}
        formatValue={(v) => `${v.toFixed(1)} tok/s`}
        yMinFixed={0}
        yStep={10}
        height={216}
        resetKey={resetKey}
        defaultAggMode="both"
      />
    </div>
  );
}

export function AIAcceleratorStrip({
  nodeId,
  nodeGPUs,
  gpuProcessCount,
  aiNodes,
  onSelectNode,
}: {
  nodeId?: string;
  nodeGPUs: GPUDynamicMetric[];
  gpuProcessCount: number;
  aiNodes: AINodeSummary[];
  onSelectNode?: (nodeId: string, tab?: string) => void;
}) {
  if (nodeId) {
    return nodeGPUs.length > 0 ? (
      <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/60 p-4">
        <div className="mb-3 flex items-center justify-between">
          <div className="flex items-center gap-2 text-xs font-semibold text-zinc-200">
            <Cpu className="h-3.5 w-3.5 text-sky-400" />
            <span>本机加速器实时状态 ({nodeGPUs.length} 卡)</span>
          </div>
          <span className="text-[13px] text-zinc-500">{gpuProcessCount} 个活跃显存进程</span>
        </div>
        <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
          {nodeGPUs.map((g) => {
            const vramPct = g.mem_total_mb > 0 ? (g.mem_used_mb * 100) / g.mem_total_mb : 0;
            const prefix = g.vendor === "huawei" ? "NPU" : "GPU";
            return (
              <div
                key={`${g.vendor}-${g.index}-${g.bdf}`}
                className="rounded-lg border border-zinc-800 bg-zinc-950/70 p-2.5"
              >
                <div className="flex items-center justify-between gap-2 text-xs">
                  <span className="font-mono font-semibold text-zinc-100">
                    {prefix} {g.index}
                  </span>
                  <span className="truncate text-[13px] text-zinc-400">{g.name}</span>
                </div>
                <div className="mt-2 space-y-1.5 text-[13px] tabular-nums">
                  <div>
                    <div className="flex justify-between text-zinc-400">
                      <span>显存</span>
                      <span className="text-zinc-200">
                        {formatGiBFromMB(g.mem_used_mb)} / {formatGiBFromMB(g.mem_total_mb)}
                      </span>
                    </div>
                    <div className="mt-0.5 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                      <div
                        className="h-full rounded-full bg-indigo-400 transition-all"
                        style={{ width: `${Math.min(100, Math.max(0, vramPct))}%` }}
                      />
                    </div>
                  </div>
                  <div className="flex items-center justify-between text-zinc-400">
                    <span>算力 {g.util_gpu_pct.toFixed(0)}%</span>
                    <span>
                      {g.temp_c > 0 ? `${g.temp_c.toFixed(0)}°C` : "-"}
                      {g.power_w > 0 ? ` · ${g.power_w.toFixed(0)}W` : ""}
                    </span>
                  </div>
                </div>
              </div>
            );
          })}
        </div>
      </div>
    ) : null;
  }

  return aiNodes.length > 0 ? (
    <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/60 p-4">
      <div className="mb-3 flex items-center justify-between">
        <div className="flex items-center gap-2 text-xs font-semibold text-zinc-200">
          <Activity className="h-3.5 w-3.5 text-sky-400" />
          <span>算力与 AI 节点分布 ({aiNodes.length})</span>
        </div>
        <span className="text-[13px] text-zinc-500">点击节点查看单机 AI 详情与单卡显存分布</span>
      </div>
      <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
        {aiNodes.map((n) => {
          const vramPct = n.vram_total_mb > 0 ? (n.vram_used_mb * 100) / n.vram_total_mb : 0;
          return (
            <button
              key={n.node_id}
              type="button"
              onClick={() => onSelectNode?.(n.node_id, "ai")}
              className="group rounded-lg border border-zinc-800 bg-zinc-950/70 p-3 text-left transition-colors hover:border-sky-500/40 hover:bg-zinc-900/90"
            >
              <div className="flex items-center justify-between gap-2">
                <div className="flex items-center gap-1.5 truncate">
                  <span
                    className={clsx(
                      "h-2 w-2 shrink-0 rounded-full",
                      n.status === "online" ? "bg-emerald-400" : "bg-zinc-600"
                    )}
                  />
                  <span className="truncate text-xs font-semibold text-zinc-100 group-hover:text-sky-300">
                    {n.hostname || n.node_id}
                  </span>
                </div>
                <span className="shrink-0 rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-xs text-zinc-300">
                  {n.gpu_count} 卡
                </span>
              </div>
              <div className="mt-2 flex items-center justify-between text-[13px] text-zinc-400 tabular-nums">
                <span>
                  推理 {n.service_count} · 训练 {n.training_count}
                </span>
                <span>算力 {n.gpu_util_avg_pct.toFixed(0)}%</span>
              </div>
              {n.vram_total_mb > 0 && (
                <div className="mt-1.5">
                  <div className="h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                    <div
                      className="h-full rounded-full bg-indigo-400"
                      style={{ width: `${Math.min(100, Math.max(0, vramPct))}%` }}
                    />
                  </div>
                  <div className="mt-1 text-right text-xs tabular-nums text-zinc-500">
                    VRAM {formatGiBFromMB(n.vram_used_mb)} / {formatGiBFromMB(n.vram_total_mb)}
                  </div>
                </div>
              )}
            </button>
          );
        })}
      </div>
    </div>
  ) : null;
}

export function AIServiceFilterBar({
  services,
  categoryFilter,
  onCategoryChange,
  availableEngines,
  engineFilter,
  onEngineChange,
  searchQuery,
  onSearchChange,
}: {
  services: AIServiceRecord[];
  categoryFilter: "all" | "inference" | "training";
  onCategoryChange: (v: "all" | "inference" | "training") => void;
  availableEngines: string[];
  engineFilter: string;
  onEngineChange: (v: string) => void;
  searchQuery: string;
  onSearchChange: (v: string) => void;
}) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-2.5 rounded-xl border border-zinc-800/80 bg-zinc-900/60 px-3.5 py-2.5">
      <div className="flex flex-wrap items-center gap-1.5">
        {(
          [
            { id: "all", label: `全部 (${services.length})` },
            {
              id: "inference",
              label: `推理服务 (${services.filter((s) => s.role !== "training" && s.engine !== "training").length})`,
            },
            {
              id: "training",
              label: `训练任务 (${services.filter((s) => s.role === "training" || s.engine === "training").length})`,
            },
          ] as const
        ).map((tab) => (
          <button
            key={tab.id}
            type="button"
            onClick={() => onCategoryChange(tab.id)}
            className={clsx(
              "rounded-lg px-2.5 py-1 text-xs font-medium transition-colors",
              categoryFilter === tab.id
                ? "bg-sky-500/20 text-sky-200"
                : "text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
            )}
          >
            {tab.label}
          </button>
        ))}

        {availableEngines.length > 1 && (
          <CustomSelect
            value={engineFilter}
            onChange={onEngineChange}
            ariaLabel="按引擎筛选"
            className="ml-1 min-w-[116px]"
            options={[
              { value: "all", label: "全部引擎" },
              ...availableEngines.map((eng) => ({
                value: eng,
                label: ENGINE_META[eng]?.label ?? eng,
              })),
            ]}
          />
        )}
      </div>

      <div className="relative min-w-[220px] flex-1 sm:max-w-xs">
        <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
        <input
          type="text"
          value={searchQuery}
          onChange={(e) => onSearchChange(e.target.value)}
          placeholder="搜索服务名、模型、节点、端口..."
          className="w-full rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-3 text-xs text-zinc-200 placeholder-zinc-500 outline-none focus:border-sky-500/50"
        />
      </div>
    </div>
  );
}