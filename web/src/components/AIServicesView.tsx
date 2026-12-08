import { useCallback, useEffect, useMemo, useState } from "react";
import clsx from "clsx";
import {
  Activity,
  Box,
  Check,
  Copy,
  Cpu,
  Download,
  ExternalLink,
  Flame,
  Gauge,
  Layers,
  Loader2,
  Play,
  Plus,
  RefreshCw,
  RotateCw,
  ScrollText,
  Search,
  Sparkles,
  Square,
  Trash2,
  X,
  Zap,
} from "lucide-react";
import { toast } from "sonner";
import type {
  AIBenchmarkResult,
  AINodeDetailResponse,
  AINodeSummary,
  AIOverviewResponse,
  AIOverviewSummary,
  AIServiceRecord,
  AITrendPoint,
  GPUDynamicMetric,
  ManualAIEndpoint,
  NodeRecord,
} from "../types/backplane";
import { CustomSelect } from "./CustomSelect";
import { TimeSeriesChart, type TimeSeriesPoint, type TimeSeriesPreset } from "./TimeSeriesChart";

const AI_CHART_PRESETS: TimeSeriesPreset[] = [
  { id: "5m", label: "5m", sec: 5 * 60 },
  { id: "15m", label: "15m", sec: 15 * 60 },
  { id: "30m", label: "30m", sec: 30 * 60 },
];
const AI_CHART_MAX_SPAN_SEC = 30 * 60;

interface AIServicesViewProps {
  nodes: NodeRecord[];
  nodeId?: string;
  onSelectNode?: (nodeId: string, tab?: string) => void;
}

const ENGINE_META: Record<string, { label: string; badge: string }> = {
  vllm: { label: "vLLM", badge: "border-sky-500/35 bg-sky-500/15 text-sky-300" },
  sglang: { label: "SGLang", badge: "border-indigo-500/35 bg-indigo-500/15 text-indigo-300" },
  ollama: { label: "Ollama", badge: "border-emerald-500/35 bg-emerald-500/15 text-emerald-300" },
  "llama.cpp": { label: "llama.cpp", badge: "border-amber-500/35 bg-amber-500/15 text-amber-300" },
  xinference: { label: "Xinference", badge: "border-cyan-500/35 bg-cyan-500/15 text-cyan-300" },
  comfyui: { label: "ComfyUI", badge: "border-fuchsia-500/35 bg-fuchsia-500/15 text-fuchsia-300" },
  triton: { label: "Triton", badge: "border-teal-500/35 bg-teal-500/15 text-teal-300" },
  router: { label: "PD Router", badge: "border-violet-500/35 bg-violet-500/15 text-violet-300" },
  training: { label: "训练任务", badge: "border-orange-500/35 bg-orange-500/15 text-orange-300" },
  openai: { label: "OpenAI API", badge: "border-sky-500/35 bg-sky-500/15 text-sky-300" },
  custom: { label: "自定义", badge: "border-zinc-700 bg-zinc-800 text-zinc-300" },
};

const ROLE_META: Record<string, { label: string; cls: string }> = {
  prefill: { label: "Prefill", cls: "border-cyan-500/30 bg-cyan-500/10 text-cyan-300" },
  decode: { label: "Decode", cls: "border-violet-500/30 bg-violet-500/10 text-violet-300" },
  router: { label: "Router", cls: "border-blue-500/30 bg-blue-500/10 text-blue-300" },
  training: { label: "训练", cls: "border-orange-500/30 bg-orange-500/10 text-orange-300" },
  inference: { label: "推理", cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300" },
};

function formatGiBFromMB(mb?: number): string {
  if (!mb || mb <= 0) return "0 GiB";
  if (mb < 1024) return `${Math.round(mb)} MiB`;
  return `${(mb / 1024).toFixed(1)} GiB`;
}

function formatBytesCompact(bytes?: number): string {
  if (!bytes || bytes <= 0) return "-";
  const gib = bytes / (1024 * 1024 * 1024);
  if (gib >= 1) return `${gib.toFixed(1)} GiB`;
  const mib = bytes / (1024 * 1024);
  return `${mib.toFixed(0)} MiB`;
}

function formatCtxLen(n?: number): string {
  if (!n || n <= 0) return "";
  if (n >= 1024) {
    const k = n / 1024;
    return Number.isInteger(k) ? `${k}K` : `${Math.round(n / 1000)}K`;
  }
  return String(n);
}

function formatUptime(sec?: number): string {
  if (!sec || sec <= 0) return "-";
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  if (d > 0) return `${d}d ${h}h`;
  if (h > 0) return `${h}h ${m}m`;
  return `${Math.max(1, m)}m`;
}

function formatGPUChips(vendor?: string, indices?: number[]): string {
  if (!indices || indices.length === 0) return "";
  const prefix = vendor === "huawei" ? "NPU" : "GPU";
  const sorted = [...indices].sort((a, b) => a - b);
  if (sorted.length >= 3 && sorted[sorted.length - 1] - sorted[0] === sorted.length - 1) {
    return `${prefix} ${sorted[0]}-${sorted[sorted.length - 1]} (${sorted.length}卡)`;
  }
  return `${prefix} ${sorted.join(",")}`;
}

function statusPill(status: string): { label: string; dot: string; cls: string } {
  switch (status) {
    case "healthy":
      return {
        label: "健康",
        dot: "bg-emerald-400",
        cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300",
      };
    case "running":
      return {
        label: "运行中",
        dot: "bg-sky-400",
        cls: "border-sky-500/30 bg-sky-500/10 text-sky-300",
      };
    case "degraded":
      return {
        label: "降级",
        dot: "bg-amber-400",
        cls: "border-amber-500/30 bg-amber-500/10 text-amber-300",
      };
    case "error":
      return {
        label: "异常",
        dot: "bg-rose-400",
        cls: "border-rose-500/30 bg-rose-500/10 text-rose-300",
      };
    default:
      return {
        label: status || "未知",
        dot: "bg-zinc-400",
        cls: "border-zinc-700 bg-zinc-800 text-zinc-300",
      };
  }
}

export function AIServicesView({ nodes, nodeId, onSelectNode }: AIServicesViewProps) {
  const [overview, setOverview] = useState<AIOverviewResponse | null>(null);
  const [nodeDetail, setNodeDetail] = useState<AINodeDetailResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);

  // Filters
  const [categoryFilter, setCategoryFilter] = useState<"all" | "inference" | "training">("all");
  const [engineFilter, setEngineFilter] = useState<string>("all");
  const [searchQuery, setSearchQuery] = useState("");

  // Active modals
  const [benchmarkTarget, setBenchmarkTarget] = useState<AIServiceRecord | null>(null);
  const [logsTarget, setLogsTarget] = useState<AIServiceRecord | null>(null);
  const [ollamaTarget, setOllamaTarget] = useState<AIServiceRecord | null>(null);
  const [addEndpointOpen, setAddEndpointOpen] = useState(false);
  const [controlConfirm, setControlConfirm] = useState<{
    service: AIServiceRecord;
    operation: "restart" | "stop";
  } | null>(null);
  const [controlRunning, setControlRunning] = useState(false);
  const [copiedId, setCopiedId] = useState<string | null>(null);
  const [expandedCmdIds, setExpandedCmdIds] = useState<Record<string, boolean>>({});

  const fetchData = useCallback(
    async (forceRefresh = false) => {
      if (forceRefresh) {
        setRefreshing(true);
      }
      try {
        const url = nodeId
          ? `/api/v1/nodes/${encodeURIComponent(nodeId)}/ai${forceRefresh ? "?refresh=1" : ""}`
          : `/api/v1/ai/overview${forceRefresh ? "?refresh=1" : ""}`;
        const res = await fetch(url);
        if (!res.ok) {
          throw new Error(`HTTP ${res.status}`);
        }
        const data = await res.json();
        if (nodeId) {
          setNodeDetail(data as AINodeDetailResponse);
        } else {
          setOverview(data as AIOverviewResponse);
        }
      } catch (err) {
        if (forceRefresh) {
          toast.error(`刷新 AI 服务失败: ${String(err)}`);
        }
      } finally {
        setLoading(false);
        setRefreshing(false);
      }
    },
    [nodeId]
  );

  useEffect(() => {
    setLoading(true);
    void fetchData(false);
    const timer = window.setInterval(() => {
      if (!document.hidden) {
        void fetchData(false);
      }
    }, 15000);
    return () => window.clearInterval(timer);
  }, [fetchData]);

  const summary: AIOverviewSummary | null = nodeId ? (nodeDetail?.summary ?? null) : (overview?.summary ?? null);
  const services: AIServiceRecord[] = useMemo(
    () => (nodeId ? (nodeDetail?.services ?? []) : (overview?.services ?? [])),
    [nodeId, nodeDetail, overview]
  );
  const trends: AITrendPoint[] = useMemo(
    () => (nodeId ? (nodeDetail?.trends ?? []) : (overview?.trends ?? [])),
    [nodeId, nodeDetail, overview]
  );
  const utilTrendPoints: TimeSeriesPoint[] = useMemo(
    () =>
      trends.map((p) => ({
        ts: p.timestamp_unix,
        values: {
          gpu_util: p.gpu_util_avg_pct,
          vram_util: p.vram_util_pct,
          kv_cache: p.kv_cache_avg_pct,
        },
      })),
    [trends]
  );
  const throughputTrendPoints: TimeSeriesPoint[] = useMemo(
    () =>
      trends.map((p) => ({
        ts: p.timestamp_unix,
        values: {
          gen_toks: p.gen_toks_per_sec,
          prompt_toks: p.prompt_toks_per_sec,
        },
      })),
    [trends]
  );
  const aiNodes: AINodeSummary[] = useMemo(() => overview?.nodes ?? [], [overview]);
  const nodeGPUs: GPUDynamicMetric[] = useMemo(() => nodeDetail?.gpus ?? [], [nodeDetail]);
  const manualEndpoints: ManualAIEndpoint[] = useMemo(
    () => (nodeId ? (nodeDetail?.manual_endpoints ?? []) : (overview?.manual_endpoints ?? [])),
    [nodeId, nodeDetail, overview]
  );
  const collectedAtUnix = nodeId ? nodeDetail?.collected_at_unix : overview?.collected_at_unix;

  const availableEngines = useMemo(() => {
    const set = new Set<string>();
    for (const s of services) {
      if (s.engine) set.add(s.engine);
    }
    return Array.from(set).sort();
  }, [services]);

  const filteredServices = useMemo(() => {
    const q = searchQuery.trim().toLowerCase();
    return services.filter((s) => {
      const isTraining = s.role === "training" || s.engine === "training";
      if (categoryFilter === "training" && !isTraining) return false;
      if (categoryFilter === "inference" && isTraining) return false;
      if (engineFilter !== "all" && s.engine !== engineFilter) return false;
      if (!q) return true;
      const hay = [
        s.name,
        s.engine,
        s.role,
        s.hostname,
        s.container_name,
        s.systemd_unit,
        s.endpoint,
        s.cmdline,
        ...(s.models?.map((m) => m.id) ?? []),
      ]
        .filter(Boolean)
        .join(" ")
        .toLowerCase();
      return hay.includes(q);
    });
  }, [services, categoryFilter, engineFilter, searchQuery]);

  const handleCopy = (id: string, text: string) => {
    void navigator.clipboard.writeText(text);
    setCopiedId(id);
    toast.success("已复制到剪贴板");
    window.setTimeout(() => setCopiedId((prev) => (prev === id ? null : prev)), 1800);
  };

  const executeControl = async () => {
    if (!controlConfirm) return;
    const { service, operation } = controlConfirm;
    const targetNodeId = service.node_id || nodeId;
    if (!targetNodeId) return;
    const target =
      service.source === "docker"
        ? service.container_name || service.container_id
        : service.source === "systemd"
          ? service.systemd_unit
          : String(service.pid || "");
    setControlRunning(true);
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(targetNodeId)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "ai_service_control",
          params: {
            source: service.source,
            target,
            operation,
            pid: service.pid ?? 0,
          },
        }),
      });
      const data = await res.json();
      if (!res.ok || !data.ok) {
        toast.error(data.error || `操作失败 (HTTP ${res.status})`);
        return;
      }
      toast.success(data.output || "操作已执行");
      setControlConfirm(null);
      window.setTimeout(() => void fetchData(true), 1200);
    } catch (err) {
      toast.error(`远程操作异常: ${String(err)}`);
    } finally {
      setControlRunning(false);
    }
  };

  const deleteManualEndpoint = async (manualId: string, name: string) => {
    try {
      const res = await fetch(`/api/v1/ai/endpoints/${encodeURIComponent(manualId)}`, {
        method: "DELETE",
      });
      const data = await res.json();
      if (!res.ok) {
        toast.error(data.error || "删除端点失败");
        return;
      }
      toast.success(`已删除自定义端点「${name}」`);
      void fetchData(true);
    } catch (err) {
      toast.error(`删除失败: ${String(err)}`);
    }
  };

  if (loading && !summary) {
    return (
      <div className="flex min-h-[260px] items-center justify-center rounded-xl border border-zinc-800/80 bg-zinc-900/50">
        <div className="flex items-center gap-2.5 text-sm text-zinc-400">
          <Loader2 className="h-4 w-4 animate-spin text-sky-400" />
          <span>正在探测集群 AI 服务与算力指标...</span>
        </div>
      </div>
    );
  }

  return (
    <div className="space-y-5">
      {/* Header action bar */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <h2 className="text-base font-semibold text-zinc-100">
              {nodeId ? "本机 AI 服务与算力负载" : "集群 AI 服务与算力监控"}
            </h2>
            {collectedAtUnix ? (
              <span className="rounded-full border border-zinc-800 bg-zinc-900 px-2 py-0.5 text-[11px] tabular-nums text-zinc-400">
                更新于 {new Date(collectedAtUnix * 1000).toLocaleTimeString([], { hour12: false })}
              </span>
            ) : null}
          </div>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => setAddEndpointOpen(true)}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/35 bg-sky-500/10 px-3 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20"
          >
            <Plus className="h-3.5 w-3.5" />
            添加自定义端点
          </button>
          <button
            type="button"
            disabled={refreshing}
            onClick={() => void fetchData(true)}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-200 hover:border-zinc-700 disabled:opacity-50"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", refreshing && "animate-spin")} />
            {refreshing ? "探测中..." : "立即刷新"}
          </button>
        </div>
      </div>

      {/* KPI Cards */}
      {summary && (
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
      )}

      {/* 30-Minute Trend Charts (reusing shared TimeSeriesChart from NodeSensorsView) */}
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
          resetKey={nodeId || "cluster"}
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
          resetKey={nodeId || "cluster"}
        />
      </div>

      {/* Accelerator Strip: Per-Node GPU Cards OR Cluster AI Nodes */}
      {nodeId ? (
        nodeGPUs.length > 0 && (
          <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/60 p-4">
            <div className="mb-3 flex items-center justify-between">
              <div className="flex items-center gap-2 text-xs font-semibold text-zinc-200">
                <Cpu className="h-3.5 w-3.5 text-sky-400" />
                <span>本机加速器实时状态 ({nodeGPUs.length} 卡)</span>
              </div>
              <span className="text-[11px] text-zinc-500">
                {nodeDetail?.gpu_processes?.length ?? 0} 个活跃显存进程
              </span>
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
                      <span className="truncate text-[11px] text-zinc-400">{g.name}</span>
                    </div>
                    <div className="mt-2 space-y-1.5 text-[11px] tabular-nums">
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
        )
      ) : (
        aiNodes.length > 0 && (
          <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/60 p-4">
            <div className="mb-3 flex items-center justify-between">
              <div className="flex items-center gap-2 text-xs font-semibold text-zinc-200">
                <Activity className="h-3.5 w-3.5 text-sky-400" />
                <span>算力与 AI 节点分布 ({aiNodes.length})</span>
              </div>
              <span className="text-[11px] text-zinc-500">点击节点查看单机 AI 详情与单卡显存分布</span>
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
                      <span className="shrink-0 rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-[10px] text-zinc-300">
                        {n.gpu_count} 卡
                      </span>
                    </div>
                    <div className="mt-2 flex items-center justify-between text-[11px] text-zinc-400 tabular-nums">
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
                        <div className="mt-1 text-right text-[10px] tabular-nums text-zinc-500">
                          VRAM {formatGiBFromMB(n.vram_used_mb)} / {formatGiBFromMB(n.vram_total_mb)}
                        </div>
                      </div>
                    )}
                  </button>
                );
              })}
            </div>
          </div>
        )
      )}

      {/* Filter Bar */}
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
              onClick={() => setCategoryFilter(tab.id)}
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
              onChange={setEngineFilter}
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
            onChange={(e) => setSearchQuery(e.target.value)}
            placeholder="搜索服务名、模型、节点、端口..."
            className="w-full rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-3 text-xs text-zinc-200 placeholder-zinc-500 outline-none focus:border-sky-500/50"
          />
        </div>
      </div>

      {/* Services Cards */}
      {filteredServices.length === 0 ? (
        <div className="rounded-xl border border-dashed border-zinc-800 bg-zinc-900/30 px-6 py-12 text-center">
          <Sparkles className="mx-auto h-7 w-7 text-zinc-600" />
          <p className="mt-2.5 text-sm font-medium text-zinc-300">
            {services.length === 0 ? "暂未发现运行中的 AI 服务或训练任务" : "没有符合筛选条件的 AI 服务"}
          </p>
          <p className="mt-1 text-xs text-zinc-500">
            Agent 会自动探测 vLLM、SGLang、Ollama、llama.cpp、ComfyUI、Triton 及 GPU/NPU 训练进程，也可手动添加非标端口或带鉴权的端点
          </p>
          <button
            type="button"
            onClick={() => setAddEndpointOpen(true)}
            className="bp-btn mt-4 inline-flex items-center gap-1.5 rounded-lg border border-sky-500/35 bg-sky-500/10 px-3 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20"
          >
            <Plus className="h-3.5 w-3.5" />
            添加自定义端点
          </button>
        </div>
      ) : (
        <div className="space-y-3">
          {filteredServices.map((svc) => {
            const eng = ENGINE_META[svc.engine] ?? ENGINE_META.custom;
            const role = ROLE_META[svc.role] ?? ROLE_META.inference;
            const st = statusPill(svc.status);
            const gpuText = formatGPUChips(svc.gpu_vendor, svc.gpu_indices);
            const isTraining = svc.role === "training" || svc.engine === "training";
            const kvPct = svc.metrics?.kv_cache_usage_pct ?? 0;

            return (
              <div
                key={`${svc.node_id}-${svc.id}`}
                className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 transition-colors hover:border-zinc-700/90"
              >
                {/* Row 1: Identity + Status + Actions */}
                <div className="flex flex-wrap items-start justify-between gap-3">
                  <div className="min-w-0 space-y-1.5">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className={clsx("rounded border px-1.5 py-0.5 text-[11px] font-semibold", eng.badge)}>
                        {eng.label}
                      </span>
                      <span className={clsx("rounded border px-1.5 py-0.5 text-[10px] font-medium", role.cls)}>
                        {role.label}
                      </span>
                      <h3 className="truncate text-sm font-semibold text-zinc-100">{svc.name}</h3>
                      <span className={clsx("inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11px]", st.cls)}>
                        <span className={clsx("h-1.5 w-1.5 rounded-full", st.dot)} />
                        {st.label}
                      </span>
                      {!nodeId && svc.hostname && svc.node_id && (
                        <button
                          type="button"
                          onClick={() => onSelectNode?.(svc.node_id!, "ai")}
                          className="inline-flex items-center gap-1 rounded border border-zinc-800 bg-zinc-950 px-2 py-0.5 text-[11px] text-zinc-300 hover:border-sky-500/40 hover:text-sky-300"
                        >
                          <span>{svc.hostname}</span>
                          <ExternalLink className="h-2.5 w-2.5" />
                        </button>
                      )}
                      <span className="rounded bg-zinc-800/90 px-1.5 py-0.5 text-[10px] uppercase tracking-wide text-zinc-400">
                        {svc.source}
                      </span>
                      {svc.tensor_parallel && svc.tensor_parallel > 1 ? (
                        <span className="rounded bg-zinc-800/90 px-1.5 py-0.5 font-mono text-[10px] text-zinc-300">
                          TP={svc.tensor_parallel}
                        </span>
                      ) : null}
                    </div>

                    {/* Endpoint / Container / PID sub-line */}
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-zinc-400 tabular-nums">
                      {svc.endpoint && (
                        <span className="inline-flex items-center gap-1 font-mono text-zinc-300">
                          {svc.endpoint}
                          <button
                            type="button"
                            onClick={() => handleCopy(svc.id, svc.endpoint!)}
                            title="复制端点地址"
                            className="rounded p-0.5 text-zinc-500 hover:bg-zinc-800 hover:text-zinc-200"
                          >
                            {copiedId === svc.id ? (
                              <Check className="h-3 w-3 text-emerald-400" />
                            ) : (
                              <Copy className="h-3 w-3" />
                            )}
                          </button>
                        </span>
                      )}
                      {svc.container_name && (
                        <span className="font-mono text-zinc-400">容器 {svc.container_name}</span>
                      )}
                      {svc.systemd_unit && <span className="font-mono text-zinc-400">Unit {svc.systemd_unit}</span>}
                      {svc.pid ? <span>PID {svc.pid}</span> : null}
                      {svc.uptime_sec ? <span>运行 {formatUptime(svc.uptime_sec)}</span> : null}
                      {svc.rss_bytes ? <span>RAM {formatBytesCompact(svc.rss_bytes)}</span> : null}
                    </div>
                  </div>

                  {/* Action Buttons */}
                  <div className="flex flex-wrap items-center gap-1.5">
                    {svc.capabilities?.can_benchmark && (
                      <button
                        type="button"
                        onClick={() => setBenchmarkTarget(svc)}
                        className="bp-btn inline-flex items-center gap-1 rounded-lg border border-sky-500/35 bg-sky-500/10 px-2.5 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20"
                      >
                        <Gauge className="h-3.5 w-3.5" />
                        测速
                      </button>
                    )}
                    {svc.capabilities?.can_manage_models && (
                      <button
                        type="button"
                        onClick={() => setOllamaTarget(svc)}
                        className="bp-btn inline-flex items-center gap-1 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-2.5 py-1.5 text-xs font-medium text-emerald-300 hover:bg-emerald-500/20"
                      >
                        <Box className="h-3.5 w-3.5" />
                        模型管理
                      </button>
                    )}
                    {svc.capabilities?.can_logs && (
                      <button
                        type="button"
                        onClick={() => setLogsTarget(svc)}
                        className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100"
                      >
                        <ScrollText className="h-3.5 w-3.5" />
                        日志
                      </button>
                    )}
                    {svc.capabilities?.can_restart && (
                      <button
                        type="button"
                        onClick={() => setControlConfirm({ service: svc, operation: "restart" })}
                        className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-amber-500/40 hover:text-amber-300"
                      >
                        <RotateCw className="h-3.5 w-3.5" />
                        重启
                      </button>
                    )}
                    {svc.capabilities?.can_stop && (
                      <button
                        type="button"
                        onClick={() => setControlConfirm({ service: svc, operation: "stop" })}
                        className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-rose-500/40 hover:text-rose-300"
                      >
                        <Square className="h-3 w-3" />
                        停止
                      </button>
                    )}
                    {svc.manual_id && (
                      <button
                        type="button"
                        onClick={() => void deleteManualEndpoint(svc.manual_id!, svc.name)}
                        className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1.5 text-xs text-zinc-400 hover:border-rose-500/40 hover:text-rose-300"
                        title="删除此自定义端点"
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                      </button>
                    )}
                  </div>
                </div>

                {/* Row 2: Models + GPU/VRAM + Live Inference Metrics */}
                <div className="mt-3 grid grid-cols-1 gap-3 border-t border-zinc-800/70 pt-3 lg:grid-cols-12">
                  {/* Models or Training Cmd */}
                  <div className="lg:col-span-5">
                    {isTraining ? (
                      <div>
                        <div className="flex items-center justify-between gap-2 text-[11px] font-medium text-zinc-400">
                          <span className="inline-flex items-center gap-1.5">
                            <Flame className="h-3 w-3 text-orange-400" />
                            <span>训练命令</span>
                          </span>
                          {svc.cmdline && (
                            <div className="flex items-center gap-2">
                              <button
                                type="button"
                                onClick={() =>
                                  setExpandedCmdIds((prev) => ({ ...prev, [svc.id]: !prev[svc.id] }))
                                }
                                className="text-[10px] text-sky-400 hover:text-sky-300"
                              >
                                {expandedCmdIds[svc.id] ? "收起" : "展开"}
                              </button>
                              <button
                                type="button"
                                onClick={() => handleCopy(`cmd:${svc.id}`, svc.cmdline!)}
                                className="inline-flex items-center gap-0.5 text-[10px] text-zinc-400 hover:text-zinc-200"
                                title="复制完整命令"
                              >
                                {copiedId === `cmd:${svc.id}` ? (
                                  <Check className="h-3 w-3 text-emerald-400" />
                                ) : (
                                  <Copy className="h-3 w-3" />
                                )}
                                复制
                              </button>
                            </div>
                          )}
                        </div>
                        <div
                          className={clsx(
                            "mt-1 overflow-y-auto whitespace-pre-wrap break-all rounded-md border border-zinc-800/80 bg-zinc-950/80 px-2.5 py-2 font-mono text-[11px] leading-relaxed text-zinc-300",
                            expandedCmdIds[svc.id] ? "max-h-72" : "max-h-24"
                          )}
                        >
                          {svc.cmdline || svc.image || "-"}
                        </div>
                      </div>
                    ) : (
                      <div>
                        <div className="text-[11px] font-medium text-zinc-400">
                          承载模型 ({svc.models?.length ?? 0})
                        </div>
                        {svc.models && svc.models.length > 0 ? (
                          <div className="mt-1.5 flex flex-wrap gap-1.5">
                            {svc.models.map((mod) => {
                              const ctx = formatCtxLen(mod.max_model_len || svc.max_model_len);
                              return (
                                <span
                                  key={mod.id}
                                  className={clsx(
                                    "inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 font-mono text-[11px]",
                                    svc.engine === "ollama" && !mod.loaded
                                      ? "border-zinc-800 bg-zinc-950 text-zinc-400"
                                      : "border-sky-500/25 bg-sky-500/10 text-sky-200"
                                  )}
                                >
                                  {svc.engine === "ollama" && (
                                    <span
                                      className={clsx(
                                        "h-1.5 w-1.5 rounded-full",
                                        mod.loaded ? "bg-emerald-400" : "bg-zinc-600"
                                      )}
                                      title={mod.loaded ? "已加载至显存" : "未加载"}
                                    />
                                  )}
                                  <span className="max-w-[260px] truncate">{mod.id}</span>
                                  {ctx && <span className="text-[10px] text-zinc-400">{ctx}</span>}
                                  {mod.quantization && (
                                    <span className="text-[10px] text-amber-300/90">{mod.quantization}</span>
                                  )}
                                  {mod.vram_bytes ? (
                                    <span className="text-[10px] text-indigo-300">
                                      {formatBytesCompact(mod.vram_bytes)}
                                    </span>
                                  ) : null}
                                </span>
                              );
                            })}
                          </div>
                        ) : (
                          <p className="mt-1 text-xs text-zinc-500">
                            {svc.role === "router" ? "调度路由层（后端模型由 Worker 节点承载）" : "未上报模型列表"}
                          </p>
                        )}
                      </div>
                    )}
                  </div>

                  {/* Bound GPU / VRAM */}
                  <div className="lg:col-span-3">
                    <div className="text-[11px] font-medium text-zinc-400">算力卡与显存占用</div>
                    {gpuText || (svc.vram_used_mb ?? 0) > 0 ? (
                      <div className="mt-1.5 space-y-1">
                        <div className="flex items-center gap-2 text-xs tabular-nums">
                          {gpuText && (
                            <span className="rounded border border-indigo-500/30 bg-indigo-500/10 px-1.5 py-0.5 font-mono text-[11px] text-indigo-300">
                              {gpuText}
                            </span>
                          )}
                          {(svc.vram_used_mb ?? 0) > 0 && (
                            <span className="font-mono font-semibold text-zinc-100">
                              {formatGiBFromMB(svc.vram_used_mb)}
                            </span>
                          )}
                        </div>
                        {svc.gpu_processes && svc.gpu_processes.length > 0 && (
                          <div className="text-[10px] tabular-nums text-zinc-500">
                            {svc.gpu_processes.length} 个显存进程句柄
                          </div>
                        )}
                      </div>
                    ) : (
                      <p className="mt-1 text-xs text-zinc-500">无本地显存占用</p>
                    )}
                  </div>

                  {/* Live Prometheus / Queue Metrics */}
                  <div className="lg:col-span-4">
                    <div className="text-[11px] font-medium text-zinc-400">实时性能遥测</div>
                    {svc.metrics?.has_prometheus_metrics ? (
                      <div className="mt-1.5 space-y-1.5 text-[11px] tabular-nums">
                        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-zinc-200">
                          <span>
                            吞吐 <strong className="text-emerald-300">{svc.metrics.gen_toks_per_sec.toFixed(1)}</strong>{" "}
                            tok/s
                          </span>
                          {svc.metrics.prompt_toks_per_sec > 0 && (
                            <span className="text-zinc-400">
                              Prompt {svc.metrics.prompt_toks_per_sec.toFixed(1)}/s
                            </span>
                          )}
                          <span>
                            并发 <strong className="text-sky-300">{svc.metrics.requests_running}</strong>
                            {svc.metrics.requests_waiting > 0 && (
                              <span className="ml-1 text-amber-300">(排队 {svc.metrics.requests_waiting})</span>
                            )}
                          </span>
                        </div>

                        <div>
                          <div className="flex items-center justify-between text-[10px] text-zinc-400">
                            <span>KV Cache</span>
                            <span
                              className={clsx(
                                kvPct >= 90
                                  ? "text-rose-300"
                                  : kvPct >= 75
                                    ? "text-amber-300"
                                    : "text-zinc-300"
                              )}
                            >
                              {kvPct.toFixed(1)}%
                            </span>
                          </div>
                          <div className="mt-0.5 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                            <div
                              className={clsx(
                                "h-full rounded-full transition-all",
                                kvPct >= 90 ? "bg-rose-400" : kvPct >= 75 ? "bg-amber-400" : "bg-sky-400"
                              )}
                              style={{ width: `${Math.min(100, Math.max(0, kvPct))}%` }}
                            />
                          </div>
                        </div>

                        {(svc.metrics.avg_ttft_ms || svc.metrics.avg_e2e_ms || svc.metrics.spec_accept_rate_pct) ? (
                          <div className="flex flex-wrap items-center gap-x-3 text-[10px] text-zinc-400">
                            {svc.metrics.avg_ttft_ms ? (
                              <span>TTFT {svc.metrics.avg_ttft_ms.toFixed(0)}ms</span>
                            ) : null}
                            {svc.metrics.avg_e2e_ms ? (
                              <span>E2E {(svc.metrics.avg_e2e_ms / 1000).toFixed(2)}s</span>
                            ) : null}
                            {svc.metrics.spec_accept_rate_pct ? (
                              <span className="text-cyan-300">
                                投机接收率 {svc.metrics.spec_accept_rate_pct.toFixed(1)}%
                              </span>
                            ) : null}
                          </div>
                        ) : null}
                      </div>
                    ) : svc.engine === "comfyui" && svc.metrics ? (
                      <div className="mt-1.5 text-xs tabular-nums text-zinc-300">
                        队列运行中 {svc.metrics.queue_running ?? 0} · 等待中 {svc.metrics.queue_pending ?? 0}
                      </div>
                    ) : (
                      <p className="mt-1 text-xs text-zinc-500">
                        {isTraining ? "通过显存与进程状态监控" : "未暴露 Prometheus /metrics"}
                      </p>
                    )}
                  </div>
                </div>

                {svc.error && (
                  <div className="mt-2.5 rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-1.5 text-xs text-rose-300">
                    探测告警：{svc.error}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}

      {/* Registered Manual Endpoints summary (if any aren't matched or for management) */}
      {manualEndpoints.length > 0 && (
        <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 p-4">
          <div className="mb-2.5 flex items-center justify-between">
            <span className="text-xs font-semibold text-zinc-300">
              已注册自定义端点 ({manualEndpoints.length})
            </span>
          </div>
          <div className="flex flex-wrap gap-2">
            {manualEndpoints.map((ep) => (
              <div
                key={ep.id}
                className="inline-flex items-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs"
              >
                <span className="font-medium text-zinc-200">{ep.name}</span>
                <span className="font-mono text-[11px] text-zinc-400">{ep.url}</span>
                {ep.has_key && (
                  <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] text-amber-300">
                    API Key
                  </span>
                )}
                <button
                  type="button"
                  onClick={() => void deleteManualEndpoint(ep.id, ep.name)}
                  className="text-zinc-500 hover:text-rose-400"
                  title="删除自定义端点"
                >
                  <X className="h-3.5 w-3.5" />
                </button>
              </div>
            ))}
          </div>
        </div>
      )}

      {/* Modals */}
      {benchmarkTarget && (
        <BenchmarkModal
          service={benchmarkTarget}
          defaultNodeId={nodeId}
          onClose={() => setBenchmarkTarget(null)}
        />
      )}
      {logsTarget && (
        <LogsModal service={logsTarget} defaultNodeId={nodeId} onClose={() => setLogsTarget(null)} />
      )}
      {ollamaTarget && (
        <OllamaModelsModal
          service={ollamaTarget}
          defaultNodeId={nodeId}
          onClose={() => setOllamaTarget(null)}
          onChanged={() => void fetchData(true)}
        />
      )}
      {addEndpointOpen && (
        <AddEndpointModal
          nodes={nodes}
          lockedNodeId={nodeId}
          onClose={() => setAddEndpointOpen(false)}
          onSaved={() => {
            setAddEndpointOpen(false);
            void fetchData(true);
          }}
        />
      )}
      {controlConfirm && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
          <div className="w-full max-w-md rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
            <h3 className="text-sm font-semibold text-zinc-100">
              确认{controlConfirm.operation === "restart" ? "重启" : "停止"} AI 服务
            </h3>
            <p className="mt-2 text-xs leading-relaxed text-zinc-400">
              即将对节点 <strong className="text-zinc-200">{controlConfirm.service.hostname || nodeId}</strong> 上的{" "}
              <strong className="text-zinc-100">{controlConfirm.service.name}</strong> ({controlConfirm.service.source})
              执行
              <strong className={controlConfirm.operation === "stop" ? "text-rose-300" : "text-amber-300"}>
                {controlConfirm.operation === "restart" ? "重启" : "停止"}
              </strong>
              操作，正在进行中的推理或训练请求将被中断。
            </p>
            <div className="mt-5 flex justify-end gap-2">
              <button
                type="button"
                disabled={controlRunning}
                onClick={() => setControlConfirm(null)}
                className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
              >
                取消
              </button>
              <button
                type="button"
                disabled={controlRunning}
                onClick={() => void executeControl()}
                className={clsx(
                  "inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium text-white disabled:opacity-50",
                  controlConfirm.operation === "stop"
                    ? "bg-rose-600 hover:bg-rose-500"
                    : "bg-amber-600 hover:bg-amber-500"
                )}
              >
                {controlRunning && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                确认{controlConfirm.operation === "restart" ? "重启" : "停止"}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

function KpiCard({
  icon,
  label,
  value,
  sub,
  badge,
  progressPct,
  progressColor,
}: {
  icon: React.ReactNode;
  label: string;
  value: string;
  sub: string;
  badge?: { text: string; tone: "emerald" | "rose" };
  progressPct?: number;
  progressColor?: string;
}) {
  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-3.5">
      <div className="flex items-center justify-between gap-2">
        <span className="inline-flex items-center gap-1.5 text-xs text-zinc-400">
          {icon}
          {label}
        </span>
        {badge && (
          <span
            className={clsx(
              "rounded-full px-1.5 py-0.5 text-[10px] font-medium",
              badge.tone === "emerald"
                ? "bg-emerald-500/15 text-emerald-300"
                : "bg-rose-500/15 text-rose-300"
            )}
          >
            {badge.text}
          </span>
        )}
      </div>
      <div className="mt-2 text-xl font-semibold tracking-tight text-zinc-100 tabular-nums">{value}</div>
      {typeof progressPct === "number" && (
        <div className="mt-2 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
          <div
            className={clsx("h-full rounded-full transition-all", progressColor || "bg-sky-400")}
            style={{ width: `${Math.min(100, Math.max(0, progressPct))}%` }}
          />
        </div>
      )}
      <div className="mt-1.5 truncate text-[11px] tabular-nums text-zinc-400">{sub}</div>
    </div>
  );
}

function BenchmarkModal({
  service,
  defaultNodeId,
  onClose,
}: {
  service: AIServiceRecord;
  defaultNodeId?: string;
  onClose: () => void;
}) {
  const targetNodeId = service.node_id || defaultNodeId || "";
  const defaultModel = service.models?.find((m) => m.loaded)?.id || service.models?.[0]?.id || "";
  const [model, setModel] = useState(defaultModel);
  const [prompt, setPrompt] = useState("用一句话简要说明分布式推理中 Prefill 和 Decode 分离的优势。");
  const [maxTokens, setMaxTokens] = useState(64);
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<AIBenchmarkResult | null>(null);

  const runTest = async () => {
    if (!targetNodeId || !service.endpoint) return;
    setRunning(true);
    setResult(null);
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(targetNodeId)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "ai_service_benchmark",
          params: {
            endpoint: service.endpoint,
            api_type: service.api_type || "openai",
            model: model.trim(),
            prompt: prompt.trim(),
            max_tokens: maxTokens,
            manual_id: service.manual_id || "",
          },
        }),
      });
      const data = await res.json();
      const bench = data?.data?.benchmark as AIBenchmarkResult | undefined;
      if (bench) {
        setResult(bench);
        if (!bench.ok) {
          toast.error(bench.error || "测速失败");
        }
      } else if (!res.ok || !data.ok) {
        toast.error(data.error || `测速失败 (HTTP ${res.status})`);
      }
    } catch (err) {
      toast.error(`测速请求异常: ${String(err)}`);
    } finally {
      setRunning(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="flex max-h-[88vh] w-full max-w-2xl flex-col rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
        <div className="flex shrink-0 items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">在线推理测速 · {service.name}</h3>
            <p className="mt-0.5 font-mono text-[11px] text-zinc-400">{service.endpoint}</p>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="mt-4 min-h-0 flex-1 space-y-3 overflow-y-auto pr-0.5">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div className="sm:col-span-2">
              <label className="mb-1 block text-xs text-zinc-400">模型 ID</label>
              {service.models && service.models.length > 0 ? (
                <CustomSelect
                  value={model}
                  onChange={setModel}
                  mono
                  className="w-full"
                  ariaLabel="选择模型"
                  options={service.models.map((m) => ({
                    value: m.id,
                    label: m.id,
                  }))}
                />
              ) : (
                <input
                  type="text"
                  value={model}
                  onChange={(e) => setModel(e.target.value)}
                  placeholder="输入模型名，例如 qwen4"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
                />
              )}
            </div>
            <div>
              <label className="mb-1 block text-xs text-zinc-400">Max Tokens</label>
              <input
                type="number"
                min={8}
                max={2048}
                value={maxTokens}
                onChange={(e) => setMaxTokens(Math.max(8, Math.min(2048, Number(e.target.value) || 64)))}
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
            </div>
          </div>

          <div>
            <label className="mb-1 block text-xs text-zinc-400">测试 Prompt</label>
            <textarea
              rows={2}
              value={prompt}
              onChange={(e) => setPrompt(e.target.value)}
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
          </div>

          {result && (
            <div
              className={clsx(
                "rounded-xl border p-3.5",
                result.ok
                  ? "border-emerald-500/30 bg-emerald-500/5"
                  : "border-rose-500/30 bg-rose-500/10"
              )}
            >
              {result.ok ? (
                <>
                  <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
                    <div>
                      <div className="text-[10px] text-zinc-400">首字延迟 (TTFT)</div>
                      <div className="mt-0.5 text-base font-semibold text-sky-300 tabular-nums">
                        {result.ttft_ms.toFixed(0)} ms
                      </div>
                    </div>
                    <div>
                      <div className="text-[10px] text-zinc-400">生成速度</div>
                      <div className="mt-0.5 text-base font-semibold text-emerald-300 tabular-nums">
                        {result.toks_per_sec.toFixed(1)} tok/s
                      </div>
                    </div>
                    <div>
                      <div className="text-[10px] text-zinc-400">总耗时</div>
                      <div className="mt-0.5 text-base font-semibold text-zinc-100 tabular-nums">
                        {result.total_ms.toFixed(0)} ms
                      </div>
                    </div>
                    <div>
                      <div className="text-[10px] text-zinc-400">输出 Tokens</div>
                      <div className="mt-0.5 text-base font-semibold text-zinc-100 tabular-nums">
                        {result.completion_tokens}
                      </div>
                    </div>
                  </div>
                  {result.output_preview && (
                    <div className="mt-3">
                      <div className="mb-1 flex items-center justify-between text-[11px] text-zinc-400">
                        <span>模型输出</span>
                        <button
                          type="button"
                          onClick={() => {
                            void navigator.clipboard.writeText(result.output_preview || "");
                            toast.success("已复制模型输出");
                          }}
                          className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[10px] text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
                        >
                          <Copy className="h-3 w-3" />
                          复制
                        </button>
                      </div>
                      <div className="max-h-72 overflow-y-auto whitespace-pre-wrap break-words rounded-lg border border-zinc-800 bg-zinc-950/90 p-3 font-mono text-xs leading-relaxed text-zinc-200">
                        {result.output_preview}
                      </div>
                    </div>
                  )}
                </>
              ) : (
                <div className="max-h-48 overflow-y-auto whitespace-pre-wrap break-words text-xs text-rose-300">
                  测速失败：{result.error}
                </div>
              )}
            </div>
          )}
        </div>

        <div className="mt-4 flex shrink-0 justify-end gap-2">
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
          >
            关闭
          </button>
          <button
            type="button"
            disabled={running}
            onClick={() => void runTest()}
            className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
          >
            {running ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Play className="h-3.5 w-3.5" />}
            {running ? "流式测速中..." : "开始测速"}
          </button>
        </div>
      </div>
    </div>
  );
}

function LogsModal({
  service,
  defaultNodeId,
  onClose,
}: {
  service: AIServiceRecord;
  defaultNodeId?: string;
  onClose: () => void;
}) {
  const targetNodeId = service.node_id || defaultNodeId || "";
  const target =
    service.source === "docker"
      ? service.container_name || service.container_id || ""
      : service.systemd_unit || "";
  const [lines, setLines] = useState(150);
  const [filter, setFilter] = useState("");
  const [loading, setLoading] = useState(true);
  const [logsText, setLogsText] = useState("");
  const [error, setError] = useState("");

  const fetchLogs = useCallback(async () => {
    if (!targetNodeId || !target) return;
    setLoading(true);
    setError("");
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(targetNodeId)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "ai_service_logs",
          params: { source: service.source, target, lines },
        }),
      });
      const data = await res.json();
      if (!res.ok || !data.ok) {
        setError(data.error || `获取日志失败 (HTTP ${res.status})`);
      } else {
        setLogsText(String(data?.data?.logs || ""));
      }
    } catch (err) {
      setError(String(err));
    } finally {
      setLoading(false);
    }
  }, [targetNodeId, service.source, target, lines]);

  useEffect(() => {
    void fetchLogs();
  }, [fetchLogs]);

  const displayedLogs = useMemo(() => {
    if (!filter.trim()) return logsText;
    const q = filter.trim().toLowerCase();
    return logsText
      .split("\n")
      .filter((line) => line.toLowerCase().includes(q))
      .join("\n");
  }, [logsText, filter]);

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="flex h-[80vh] max-h-[85vh] w-full max-w-4xl flex-col rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">实时服务日志 · {service.name}</h3>
            <p className="mt-0.5 font-mono text-[11px] text-zinc-400">
              {service.hostname || targetNodeId} · {service.source}: {target}
            </p>
          </div>
          <div className="flex items-center gap-2">
            <CustomSelect
              value={String(lines)}
              onChange={(v) => setLines(Number(v))}
              className="min-w-[108px]"
              ariaLabel="日志行数"
              options={[
                { value: "80", label: "最近 80 行" },
                { value: "150", label: "最近 150 行" },
                { value: "300", label: "最近 300 行" },
              ]}
            />
            <input
              type="text"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              placeholder="过滤关键词..."
              className="w-40 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1 text-xs text-zinc-200 placeholder-zinc-500 outline-none focus:border-sky-500/50"
            />
            <button
              type="button"
              onClick={() => void fetchLogs()}
              className="rounded-lg border border-zinc-800 bg-zinc-900 p-1.5 text-zinc-300 hover:bg-zinc-800"
              title="刷新日志"
            >
              <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            </button>
            <button
              type="button"
              onClick={() => {
                void navigator.clipboard.writeText(displayedLogs);
                toast.success("已复制日志内容");
              }}
              className="rounded-lg border border-zinc-800 bg-zinc-900 p-1.5 text-zinc-300 hover:bg-zinc-800"
              title="复制日志"
            >
              <Copy className="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              onClick={onClose}
              className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
            >
              <X className="h-4 w-4" />
            </button>
          </div>
        </div>

        <div className="mt-3 min-h-0 flex-1 overflow-auto rounded-xl border border-zinc-800 bg-zinc-950 p-3 font-mono text-[11px] leading-relaxed text-zinc-300">
          {loading ? (
            <div className="flex h-full items-center justify-center gap-2 text-zinc-500">
              <Loader2 className="h-4 w-4 animate-spin" />
              <span>正在拉取日志...</span>
            </div>
          ) : error ? (
            <div className="text-rose-400">{error}</div>
          ) : (
            <pre className="whitespace-pre-wrap break-all">{displayedLogs || "(日志为空)"}</pre>
          )}
        </div>
      </div>
    </div>
  );
}

function OllamaModelsModal({
  service,
  defaultNodeId,
  onClose,
  onChanged,
}: {
  service: AIServiceRecord;
  defaultNodeId?: string;
  onClose: () => void;
  onChanged: () => void;
}) {
  const targetNodeId = service.node_id || defaultNodeId || "";
  const [pullModel, setPullModel] = useState("");
  const [busyKey, setBusyKey] = useState<string | null>(null);

  const runAction = async (action: "load" | "unload" | "pull" | "delete", model: string) => {
    if (!targetNodeId || !service.endpoint || !model.trim()) return;
    setBusyKey(`${action}:${model}`);
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(targetNodeId)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "ai_ollama_action",
          params: { endpoint: service.endpoint, action, model: model.trim() },
        }),
      });
      const data = await res.json();
      if (!res.ok || !data.ok) {
        toast.error(data.error || `Ollama 操作失败 (HTTP ${res.status})`);
        return;
      }
      toast.success(data.output || "操作成功");
      if (action === "pull") setPullModel("");
      onChanged();
    } catch (err) {
      toast.error(`请求异常: ${String(err)}`);
    } finally {
      setBusyKey(null);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="flex max-h-[88vh] w-full max-w-2xl flex-col rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
        <div className="flex items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">Ollama 模型管理 · {service.name}</h3>
            <p className="mt-0.5 font-mono text-[11px] text-zinc-400">{service.endpoint}</p>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Pull new model */}
        <div className="mt-4 flex gap-2">
          <input
            type="text"
            value={pullModel}
            onChange={(e) => setPullModel(e.target.value)}
            placeholder="拉取新模型，例如 qwen2.5:14b 或 llama3.2:latest"
            className="flex-1 rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-1.5 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-emerald-500/50"
          />
          <button
            type="button"
            disabled={!pullModel.trim() || busyKey !== null}
            onClick={() => void runAction("pull", pullModel)}
            className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
          >
            {busyKey?.startsWith("pull:") ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Download className="h-3.5 w-3.5" />
            )}
            拉取模型
          </button>
        </div>

        {/* Model list */}
        <div className="mt-4 max-h-[360px] space-y-2 overflow-y-auto">
          {service.models && service.models.length > 0 ? (
            service.models.map((m) => (
              <div
                key={m.id}
                className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-zinc-800 bg-zinc-950/70 px-3 py-2"
              >
                <div className="min-w-0">
                  <div className="flex items-center gap-2">
                    <span
                      className={clsx(
                        "h-2 w-2 rounded-full",
                        m.loaded ? "bg-emerald-400" : "bg-zinc-600"
                      )}
                    />
                    <span className="truncate font-mono text-xs font-medium text-zinc-100">{m.id}</span>
                    {m.quantization && (
                      <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-[10px] text-amber-300">
                        {m.quantization}
                      </span>
                    )}
                  </div>
                  <div className="mt-0.5 flex gap-3 text-[11px] tabular-nums text-zinc-400">
                    <span>体积 {formatBytesCompact(m.size_bytes)}</span>
                    {m.loaded && m.vram_bytes ? (
                      <span className="text-indigo-300">显存 {formatBytesCompact(m.vram_bytes)}</span>
                    ) : null}
                    <span>{m.loaded ? "已加载" : "未加载"}</span>
                  </div>
                </div>
                <div className="flex items-center gap-1.5">
                  {m.loaded ? (
                    <button
                      type="button"
                      disabled={busyKey !== null}
                      onClick={() => void runAction("unload", m.id)}
                      className="rounded-md border border-amber-500/35 bg-amber-500/10 px-2.5 py-1 text-[11px] text-amber-300 hover:bg-amber-500/20 disabled:opacity-50"
                    >
                      卸载显存
                    </button>
                  ) : (
                    <button
                      type="button"
                      disabled={busyKey !== null}
                      onClick={() => void runAction("load", m.id)}
                      className="rounded-md border border-sky-500/35 bg-sky-500/10 px-2.5 py-1 text-[11px] text-sky-300 hover:bg-sky-500/20 disabled:opacity-50"
                    >
                      预热加载
                    </button>
                  )}
                  <button
                    type="button"
                    disabled={busyKey !== null}
                    onClick={() => void runAction("delete", m.id)}
                    className="rounded-md border border-zinc-800 bg-zinc-900 p-1 text-zinc-400 hover:border-rose-500/40 hover:text-rose-300 disabled:opacity-50"
                    title="删除模型"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                </div>
              </div>
            ))
          ) : (
            <div className="py-8 text-center text-xs text-zinc-500">当前 Ollama 实例尚未安装任何模型</div>
          )}
        </div>
      </div>
    </div>
  );
}

function AddEndpointModal({
  nodes,
  lockedNodeId,
  onClose,
  onSaved,
}: {
  nodes: NodeRecord[];
  lockedNodeId?: string;
  onClose: () => void;
  onSaved: () => void;
}) {
  const onlineNodes = useMemo(
    () => [...nodes].sort((a, b) => (a.status === "online" ? -1 : 1) - (b.status === "online" ? -1 : 1)),
    [nodes]
  );
  const [selectedNode, setSelectedNode] = useState(lockedNodeId || onlineNodes[0]?.id || "");
  const [name, setName] = useState("");
  const [engine, setEngine] = useState("vllm");
  const [url, setUrl] = useState("http://127.0.0.1:8000");
  const [apiKey, setApiKey] = useState("");
  const [saving, setSaving] = useState(false);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!selectedNode || !name.trim() || !url.trim()) {
      toast.error("请完整填写节点、服务名称与地址");
      return;
    }
    setSaving(true);
    try {
      const res = await fetch("/api/v1/ai/endpoints", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          node_id: selectedNode,
          name: name.trim(),
          engine,
          url: url.trim(),
          api_key: apiKey.trim(),
        }),
      });
      const data = await res.json();
      if (!res.ok) {
        toast.error(data.error || `保存失败 (HTTP ${res.status})`);
        return;
      }
      toast.success("已添加自定义 AI 端点并完成首次探测");
      onSaved();
    } catch (err) {
      toast.error(`请求异常: ${String(err)}`);
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <form
        onSubmit={(e) => void handleSubmit(e)}
        className="max-h-[90vh] w-full max-w-md overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
      >
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-zinc-100">添加自定义 AI 端点</h3>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
        <p className="mt-1 text-xs text-zinc-400">
          由所选节点的 Agent 发起内网健康检查、模型列表拉取、Prometheus 指标抓取与流式测速
        </p>

        <div className="mt-4 space-y-3">
          {!lockedNodeId && (
            <div>
              <label className="mb-1 block text-xs text-zinc-400">探测代理节点</label>
              <CustomSelect
                value={selectedNode}
                onChange={setSelectedNode}
                className="w-full"
                ariaLabel="选择探测代理节点"
                options={onlineNodes.map((n) => ({
                  value: n.id,
                  label: n.host.hostname || n.id,
                  sublabel: n.status === "online" ? "在线" : "离线",
                }))}
              />
            </div>
          )}

          <div className="grid grid-cols-2 gap-2.5">
            <div>
              <label className="mb-1 block text-xs text-zinc-400">服务名称</label>
              <input
                type="text"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="例如 Qwen3-72B 生产池"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
            </div>
            <div>
              <label className="mb-1 block text-xs text-zinc-400">引擎类型</label>
              <CustomSelect
                value={engine}
                onChange={setEngine}
                className="w-full"
                ariaLabel="选择引擎类型"
                options={[
                  { value: "vllm", label: "vLLM" },
                  { value: "sglang", label: "SGLang" },
                  { value: "ollama", label: "Ollama" },
                  { value: "llama.cpp", label: "llama.cpp" },
                  { value: "openai", label: "OpenAI 兼容" },
                  { value: "comfyui", label: "ComfyUI" },
                  { value: "triton", label: "Triton" },
                  { value: "custom", label: "自定义" },
                ]}
              />
            </div>
          </div>

          <div>
            <label className="mb-1 block text-xs text-zinc-400">端点 URL</label>
            <input
              type="text"
              value={url}
              onChange={(e) => setUrl(e.target.value)}
              placeholder="http://127.0.0.1:8000"
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
          </div>

          <div>
            <label className="mb-1 block text-xs text-zinc-400">Bearer API Key（可选，加密仅存 Master）</label>
            <input
              type="password"
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              placeholder="留空表示无需鉴权"
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
          </div>
        </div>

        <div className="mt-5 flex justify-end gap-2">
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
          >
            取消
          </button>
          <button
            type="submit"
            disabled={saving}
            className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
          >
            {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            保存并探测
          </button>
        </div>
      </form>
    </div>
  );
}
