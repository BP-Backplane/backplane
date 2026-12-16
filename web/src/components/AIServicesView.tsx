import { useCallback, useEffect, useMemo, useState } from "react";
import clsx from "clsx";
import {
  Activity,
  Box,
  Copy,
  Check,
  Cpu,
  ExternalLink,
  Flame,
  Gauge,
  Layers,
  Loader2,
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
import { isAbortError } from "../utils/api";
import { usePolling } from "../utils/usePolling";
import type {
  AINodeDetailResponse,
  AINodeSummary,
  AIOverviewResponse,
  AIOverviewSummary,
  AIServiceRecord,
  AITrendPoint,
  GPUDynamicMetric,
  ManualAIEndpoint,
  NodeRecord,
  AIIPStatsResponse,
} from "../types/backplane";
import { CustomSelect } from "./CustomSelect";
import { TimeSeriesChart, type TimeSeriesPoint, type TimeSeriesPreset } from "./TimeSeriesChart";
import { KpiCard } from "./ai/KpiCard";
import {
  AddEndpointModal,
  BenchmarkModal,
  LogsModal,
  OllamaModelsModal,
} from "./ai/AIServiceModals";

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
  onDetailChange?: (detail: AINodeDetailResponse) => void;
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

function DetailMetric({
  label,
  value,
  title,
  tone = "text-zinc-200",
}: {
  label: string;
  value: string | null;
  title?: string;
  tone?: string;
}) {
  return (
    <span className="flex items-baseline gap-1" title={title}>
      <span className="shrink-0 text-zinc-500">{label}</span>
      <span className={tone}>{value ?? "—"}</span>
    </span>
  );
}

function formatCompactCount(n?: number): string {
  if (!n || n <= 0) return "0";
  if (n >= 1e9) return `${(n / 1e9).toFixed(1)}B`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(1)}M`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(1)}K`;
  return String(Math.round(n));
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

export function AIServicesView({ nodes, nodeId, onSelectNode, onDetailChange }: AIServicesViewProps) {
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
  const [ipStats, setIpStats] = useState<AIIPStatsResponse | null>(null);
  const [ipStatsLoading, setIpStatsLoading] = useState(false);
  const [aiPanelTab, setAIPanelTab] = useState<"services" | "charts">("services");

  const fetchData = useCallback(
    async (forceRefresh = false, signal?: AbortSignal) => {
      if (forceRefresh) {
        setRefreshing(true);
      }
      try {
        const url = nodeId
          ? `/api/v1/nodes/${encodeURIComponent(nodeId)}/ai${forceRefresh ? "?refresh=1" : ""}`
          : `/api/v1/ai/overview${forceRefresh ? "?refresh=1" : ""}`;
        const res = await fetch(url, { signal });
        if (!res.ok) {
          throw new Error(`HTTP ${res.status}`);
        }
        const data = await res.json();
        if (nodeId) {
          const detail = data as AINodeDetailResponse;
          setNodeDetail(detail);
          onDetailChange?.(detail);
        } else {
          setOverview(data as AIOverviewResponse);
        }
      } catch (err) {
        if (isAbortError(err)) return;
        if (forceRefresh) {
          toast.error(`刷新 AI 服务失败: ${String(err)}`);
        }
      } finally {
        setLoading(false);
        setRefreshing(false);
      }
    },
    [nodeId, onDetailChange]
  );

  useEffect(() => {
    setLoading(true);
  }, [fetchData]);

  // 首次拉取 + 周期轮询：usePolling 立即执行一次；fetchData 随节点变化时中止旧请求并重拉
  usePolling((signal) => fetchData(false, signal), { intervalMs: 15_000, deps: [fetchData] });

  // 客户端 IP 请求量（来自 Master AI 反向代理计数，无数据时静默降级）。
  const fetchIPStats = useCallback(
    async (signal?: AbortSignal) => {
      setIpStatsLoading(true);
      try {
        const params = new URLSearchParams();
        if (nodeId) params.set("node_id", nodeId);
        const res = await fetch(`/api/v1/ai/ip-stats?${params.toString()}`, { signal });
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        setIpStats((await res.json()) as AIIPStatsResponse);
      } catch (err) {
        if (isAbortError(err)) return;
        setIpStats(null);
      } finally {
        setIpStatsLoading(false);
      }
    },
    [nodeId]
  );

  usePolling((signal) => fetchIPStats(signal), { intervalMs: 30_000, deps: [fetchIPStats] });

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
  const latencyTrendPoints: TimeSeriesPoint[] = useMemo(
    () =>
      trends.map((p) => ({
        ts: p.timestamp_unix,
        values: {
          ttft: p.avg_ttft_ms,
          tpot: p.avg_tpot_ms,
          ipl: p.avg_prefill_ms,
          queue: p.avg_queue_time_ms,
          e2e: p.avg_e2e_ms,
        },
      })),
    [trends]
  );
  const queueTrendPoints: TimeSeriesPoint[] = useMemo(
    () =>
      trends.map((p) => ({
        ts: p.timestamp_unix,
        values: { running: p.requests_running, waiting: p.requests_waiting },
      })),
    [trends]
  );
  const cacheTrendPoints: TimeSeriesPoint[] = useMemo(
    () =>
      trends.map((p) => ({
        ts: p.timestamp_unix,
        values: {
          kv: p.kv_cache_avg_pct,
          prefix: p.prefix_cache_hit_rate_pct,
          gpu: p.gpu_util_avg_pct,
          vram: p.vram_util_pct,
        },
      })),
    [trends]
  );
  const counterTrendPoints: TimeSeriesPoint[] = useMemo(
    () =>
      trends.map((p) => ({
        ts: p.timestamp_unix,
        values: { offload: p.kv_offload_tokens_total, preempt: p.preemption_total },
      })),
    [trends]
  );
  const historyRows: AITrendPoint[] = useMemo(() => [...trends].reverse().slice(0, 30), [trends]);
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
              <span className="rounded-full border border-zinc-800 bg-zinc-900 px-2 py-0.5 text-[13px] tabular-nums text-zinc-400">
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

      {/* Panel sub-tabs: 服务列表 / 指标历史 */}
      <div className="flex items-center gap-1 border-b border-zinc-800/80" role="tablist" aria-label="AI 监控视图切换">
        {(
          [
            { id: "services", label: "服务列表", icon: <Sparkles className="h-3.5 w-3.5" /> },
            { id: "charts", label: "指标历史", icon: <Activity className="h-3.5 w-3.5" /> },
          ] as const
        ).map((t) => (
          <button
            key={t.id}
            type="button"
            role="tab"
            aria-selected={aiPanelTab === t.id}
            onClick={() => setAIPanelTab(t.id)}
            className={clsx(
              "inline-flex items-center gap-1.5 rounded-t-lg border-b-2 px-3 py-1.5 text-xs font-medium transition-colors",
              aiPanelTab === t.id
                ? "border-sky-400 text-sky-300"
                : "border-transparent text-zinc-500 hover:text-zinc-300"
            )}
          >
            {t.icon}
            {t.label}
          </button>
        ))}
      </div>

      {aiPanelTab === "services" ? (
      <>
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
              <span className="text-[13px] text-zinc-500">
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
        )
      ) : (
        aiNodes.length > 0 && (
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
                      <span className={clsx("rounded border px-1.5 py-0.5 text-[13px] font-semibold", eng.badge)}>
                        {eng.label}
                      </span>
                      <span className={clsx("rounded border px-1.5 py-0.5 text-xs font-medium", role.cls)}>
                        {role.label}
                      </span>
                      <h3 className="truncate text-sm font-semibold text-zinc-100">{svc.name}</h3>
                      <span className={clsx("inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[13px]", st.cls)}>
                        <span className={clsx("h-1.5 w-1.5 rounded-full", st.dot)} />
                        {st.label}
                      </span>
                      {!nodeId && svc.hostname && svc.node_id && (
                        <button
                          type="button"
                          onClick={() => onSelectNode?.(svc.node_id!, "ai")}
                          className="inline-flex items-center gap-1 rounded border border-zinc-800 bg-zinc-950 px-2 py-0.5 text-[13px] text-zinc-300 hover:border-sky-500/40 hover:text-sky-300"
                        >
                          <span>{svc.hostname}</span>
                          <ExternalLink className="h-3 w-3" />
                        </button>
                      )}
                      <span className="rounded bg-zinc-800/90 px-1.5 py-0.5 text-xs uppercase tracking-wide text-zinc-400">
                        {svc.source}
                      </span>
                      {svc.tensor_parallel && svc.tensor_parallel > 1 ? (
                        <span className="rounded bg-zinc-800/90 px-1.5 py-0.5 font-mono text-xs text-zinc-300">
                          TP={svc.tensor_parallel}
                        </span>
                      ) : null}
                    </div>

                    {/* Endpoint / Container / PID sub-line */}
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[13px] text-zinc-400 tabular-nums">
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
                        <div className="flex items-center justify-between gap-2 text-[13px] font-medium text-zinc-400">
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
                                className="text-xs text-sky-400 hover:text-sky-300"
                              >
                                {expandedCmdIds[svc.id] ? "收起" : "展开"}
                              </button>
                              <button
                                type="button"
                                onClick={() => handleCopy(`cmd:${svc.id}`, svc.cmdline!)}
                                className="inline-flex items-center gap-0.5 text-xs text-zinc-400 hover:text-zinc-200"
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
                            "mt-1 overflow-y-auto whitespace-pre-wrap break-all rounded-md border border-zinc-800/80 bg-zinc-950/80 px-2.5 py-2 font-mono text-[13px] leading-relaxed text-zinc-300",
                            expandedCmdIds[svc.id] ? "max-h-72" : "max-h-24"
                          )}
                        >
                          {svc.cmdline || svc.image || "-"}
                        </div>
                      </div>
                    ) : (
                      <div>
                        <div className="text-[13px] font-medium text-zinc-400">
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
                                    "inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 font-mono text-[13px]",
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
                                  {ctx && <span className="text-xs text-zinc-400">{ctx}</span>}
                                  {mod.quantization && (
                                    <span className="text-xs text-amber-300/90">{mod.quantization}</span>
                                  )}
                                  {mod.vram_bytes ? (
                                    <span className="text-xs text-indigo-300">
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
                    <div className="text-[13px] font-medium text-zinc-400">算力卡与显存占用</div>
                    {gpuText || (svc.vram_used_mb ?? 0) > 0 ? (
                      <div className="mt-1.5 space-y-1">
                        <div className="flex items-center gap-2 text-xs tabular-nums">
                          {gpuText && (
                            <span className="rounded border border-indigo-500/30 bg-indigo-500/10 px-1.5 py-0.5 font-mono text-[13px] text-indigo-300">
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
                          <div className="text-xs tabular-nums text-zinc-500">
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
                    <div className="text-[13px] font-medium text-zinc-400">实时性能遥测</div>
                    {svc.metrics?.has_prometheus_metrics ? (
                      <div className="mt-1.5 space-y-1.5 text-[13px] tabular-nums">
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
                          <div className="flex items-center justify-between text-xs text-zinc-400">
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
                          <div className="flex flex-wrap items-center gap-x-3 text-xs text-zinc-400">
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

                        {/* 详细指标面板：TTFT / TPOT / IPT / IPL / Prefill·Decode 吞吐 / KV 卸载 / 抢占 */}
                        <div className="rounded-lg border border-zinc-800/80 bg-zinc-950/60 p-2">
                          <div className="mb-1.5 flex items-center gap-1.5 text-xs font-medium text-zinc-400">
                            <Gauge className="h-3 w-3 text-violet-400" />
                            <span>详细指标</span>
                          </div>
                          <div className="grid grid-cols-2 gap-x-3 gap-y-1 text-xs tabular-nums sm:grid-cols-3 lg:grid-cols-4">
                            <DetailMetric
                              label="TTFT"
                              title="首 token 延迟（time_to_first_token 均值）"
                              value={svc.metrics.avg_ttft_ms ? `${svc.metrics.avg_ttft_ms.toFixed(0)}ms` : null}
                            />
                            <DetailMetric
                              label="TPOT"
                              title={svc.metrics.tpot_approx ? "近似值：(E2E−TTFT)/生成 token" : "单输出 token 时间（time_per_output_token 均值）"}
                              value={svc.metrics.avg_tpot_ms ? `${svc.metrics.avg_tpot_ms.toFixed(1)}ms${svc.metrics.tpot_approx ? "≈" : ""}` : null}
                            />
                            <DetailMetric
                              label="IPT"
                              tone="text-sky-300"
                              title="Input Tokens/sec：prefill 阶段输入 token 吞吐（prompt_tokens_total 速率）"
                              value={`${svc.metrics.prompt_toks_per_sec.toFixed(1)}/s`}
                            />
                            <DetailMetric
                              label="IPL"
                              title="Input Prefill Latency：vllm:request_prefill_time_seconds 均值；引擎未暴露时显示 —"
                              value={svc.metrics.avg_prefill_ms ? `${svc.metrics.avg_prefill_ms.toFixed(1)}ms` : null}
                            />
                            <DetailMetric
                              label="Decode"
                              tone="text-emerald-300"
                              title="decoding 阶段吞吐（generation_tokens_total 速率）"
                              value={`${svc.metrics.gen_toks_per_sec.toFixed(1)}/s`}
                            />
                            <DetailMetric
                              label="排队"
                              title="平均排队等待时间（queue_time_seconds 均值）"
                              value={svc.metrics.avg_queue_time_ms ? `${svc.metrics.avg_queue_time_ms.toFixed(1)}ms` : null}
                            />
                            <DetailMetric
                              label="E2E"
                              title="端到端请求延迟均值"
                              value={svc.metrics.avg_e2e_ms ? `${(svc.metrics.avg_e2e_ms / 1000).toFixed(2)}s` : null}
                            />
                            <DetailMetric
                              label="前缀缓存"
                              tone="text-emerald-300"
                              title="前缀缓存命中率（hits/queries）"
                              value={svc.metrics.prefix_cache_hit_rate_pct ? `${svc.metrics.prefix_cache_hit_rate_pct.toFixed(1)}%` : null}
                            />
                            <DetailMetric
                              label="KV Cache"
                              value={`${kvPct.toFixed(1)}%`}
                              tone={kvPct >= 90 ? "text-rose-300" : kvPct >= 75 ? "text-amber-300" : "text-zinc-200"}
                              title="KV cache 使用率"
                            />
                            <DetailMetric
                              label="KV 卸载"
                              title="KV cache 外部卸载累计 token 数（Mooncake/LMCache/NIXL 等 connector）"
                              value={svc.metrics.kv_offload_tokens_total ? formatCompactCount(svc.metrics.kv_offload_tokens_total) : null}
                            />
                            <DetailMetric
                              label="抢占"
                              tone={svc.metrics.preemption_total ? "text-rose-300" : "text-zinc-200"}
                              title="累计抢占次数（调度器驱逐重算）"
                              value={svc.metrics.preemption_total ? formatCompactCount(svc.metrics.preemption_total) : null}
                            />
                            <DetailMetric
                              label="投机接收率"
                              tone="text-cyan-300"
                              title="投机解码接受率"
                              value={svc.metrics.spec_accept_rate_pct ? `${svc.metrics.spec_accept_rate_pct.toFixed(1)}%` : null}
                            />
                          </div>
                        </div>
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

      {/* 客户端 IP 请求量（Master AI 反向代理计数） */}
      {ipStats && ipStats.stats.length > 0 && (
        <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 p-4">
          <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
            <span className="inline-flex items-center gap-1.5 text-xs font-semibold text-zinc-300">
              <Activity className="h-3.5 w-3.5 text-sky-400" />
              客户端 IP 请求量 ({ipStats.total_ips} 个 IP · 共 {formatCompactCount(ipStats.total_requests)} 次)
            </span>
            {ipStats.proxy_base && ipStats.proxy_enabled !== false ? (
              <span className="text-xs text-zinc-500">
                代理入口：<code className="font-mono text-zinc-400">{ipStats.proxy_base}</code>
              </span>
            ) : null}
          </div>
          <div className="overflow-x-auto">
            <table className="w-full text-left text-xs tabular-nums">
              <thead>
                <tr className="border-b border-zinc-800 text-zinc-500">
                  <th className="pb-1.5 pr-3 font-medium">客户端 IP</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">请求数</th>
                  <th className="pb-1.5 text-right font-medium">最近请求</th>
                </tr>
              </thead>
              <tbody>
                {ipStats.stats.slice(0, 20).map((row) => (
                  <tr key={row.ip} className="border-b border-zinc-800/50 last:border-0">
                    <td className="py-1.5 pr-3 font-mono text-zinc-200">{row.ip}</td>
                    <td className="py-1.5 pr-3 text-right text-zinc-200">{formatCompactCount(row.requests)}</td>
                    <td className="py-1.5 text-right text-zinc-400">
                      {row.last_seen_unix
                        ? new Date(row.last_seen_unix * 1000).toLocaleString([], { hour12: false })
                        : "-"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {ipStats.stats.length > 20 ? (
            <p className="mt-2 text-xs text-zinc-500">仅展示请求量 Top 20（共 {ipStats.stats.length} 个 IP）</p>
          ) : null}
          {ipStatsLoading ? <p className="mt-1 text-xs text-zinc-600">刷新中...</p> : null}
        </div>
      )}
      {ipStats && ipStats.proxy_enabled === false && (
        <p className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 px-3 py-2 text-xs text-zinc-500">
          AI 反向代理已在系统设置中关闭，不再记录客户端 IP 请求量；如需按 IP 归因，请到「系统设置 → AI 反向代理」开启。
        </p>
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
                <span className="font-mono text-[13px] text-zinc-400">{ep.url}</span>
                {ep.has_key && (
                  <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-xs text-amber-300">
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

      </>
      ) : (
      <>
      {/* 指标历史：详细图表 + 采样记录 */}
      <div className="grid grid-cols-1 gap-3 lg:grid-cols-2">
        <TimeSeriesChart
          title="延迟趋势（TTFT / TPOT / IPL / 排队 / E2E）"
          icon={<Gauge className="h-4 w-4 text-violet-400" />}
          points={latencyTrendPoints}
          series={[
            { key: "ttft", label: "TTFT", color: "#38bdf8" },
            { key: "tpot", label: "TPOT", color: "#34d399" },
            { key: "ipl", label: "IPL (prefill)", color: "#fbbf24" },
            { key: "queue", label: "排队", color: "#a78bfa" },
            { key: "e2e", label: "E2E", color: "#f472b6" },
          ]}
          presets={AI_CHART_PRESETS}
          defaultPresetId="15m"
          maxSpanSec={AI_CHART_MAX_SPAN_SEC}
          emptyText="等待趋势采样数据"
          formatYTick={(v) => (v >= 1000 ? `${(v / 1000).toFixed(1)}s` : `${v.toFixed(0)}ms`)}
          formatValue={(v) => (v >= 1000 ? `${(v / 1000).toFixed(2)}s` : `${v.toFixed(1)}ms`)}
          yMinFixed={0}
          height={216}
          resetKey={nodeId || "cluster"}
        />
        <TimeSeriesChart
          title="吞吐趋势（IPT Prefill / Decode）"
          icon={<Zap className="h-4 w-4 text-emerald-400" />}
          points={throughputTrendPoints}
          series={[
            { key: "prompt_toks", label: "IPT (输入)", color: "#38bdf8" },
            { key: "gen_toks", label: "Decode (输出)", color: "#34d399" },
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
        <TimeSeriesChart
          title="请求队列与并发"
          icon={<Layers className="h-4 w-4 text-sky-400" />}
          points={queueTrendPoints}
          series={[
            { key: "running", label: "运行中", color: "#38bdf8" },
            { key: "waiting", label: "排队等待", color: "#fbbf24" },
          ]}
          presets={AI_CHART_PRESETS}
          defaultPresetId="15m"
          maxSpanSec={AI_CHART_MAX_SPAN_SEC}
          emptyText="等待趋势采样数据"
          formatYTick={(v) => `${Math.round(v)}`}
          formatValue={(v) => `${v}`}
          yMinFixed={0}
          yStep={2}
          height={216}
          resetKey={nodeId || "cluster"}
        />
        <TimeSeriesChart
          title="缓存与算力利用率"
          icon={<Activity className="h-4 w-4 text-amber-400" />}
          points={cacheTrendPoints}
          series={[
            { key: "kv", label: "KV Cache", color: "#fbbf24" },
            { key: "prefix", label: "前缀缓存命中", color: "#34d399" },
            { key: "gpu", label: "GPU 利用率", color: "#38bdf8" },
            { key: "vram", label: "显存占用", color: "#a78bfa" },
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
      </div>

      <TimeSeriesChart
        title="KV 卸载与抢占累计量"
        icon={<ScrollText className="h-4 w-4 text-rose-400" />}
        points={counterTrendPoints}
        series={[
          { key: "offload", label: "KV 卸载 tokens", color: "#38bdf8" },
          { key: "preempt", label: "抢占次数", color: "#fb7185" },
        ]}
        presets={AI_CHART_PRESETS}
        defaultPresetId="15m"
        maxSpanSec={AI_CHART_MAX_SPAN_SEC}
        emptyText="暂无卸载/抢占记录"
        formatYTick={(v) => formatCompactCount(v)}
        formatValue={(v) => formatCompactCount(v)}
        yMinFixed={0}
        height={200}
        resetKey={nodeId || "cluster"}
      />

      {/* 详细记录：最近采样明细（最新在上） */}
      <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 p-4">
        <div className="mb-2.5 flex items-center gap-1.5 text-xs font-semibold text-zinc-300">
          <ScrollText className="h-3.5 w-3.5 text-sky-400" />
          采样记录（最近 {historyRows.length} 条 · 每 15s 一条 · 保留 30 分钟）
        </div>
        {historyRows.length > 0 ? (
          <div className="overflow-x-auto">
            <table className="w-full text-left text-xs tabular-nums">
              <thead>
                <tr className="border-b border-zinc-800 text-zinc-500">
                  <th className="pb-1.5 pr-3 font-medium">时间</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">TTFT</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">TPOT</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">IPL</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">E2E</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">排队</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">IPT</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">Decode</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">运行/等待</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">KV%</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">前缀%</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">GPU%</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">卸载</th>
                  <th className="pb-1.5 text-right font-medium">抢占</th>
                </tr>
              </thead>
              <tbody>
                {historyRows.map((row) => (
                  <tr key={row.timestamp_unix} className="border-b border-zinc-800/60 text-zinc-300 last:border-0">
                    <td className="py-1.5 pr-3 text-zinc-400">
                      {new Date(row.timestamp_unix * 1000).toLocaleTimeString([], { hour12: false })}
                    </td>
                    <td className="py-1.5 pr-3 text-right">{row.avg_ttft_ms ? `${row.avg_ttft_ms.toFixed(0)}ms` : "—"}</td>
                    <td className="py-1.5 pr-3 text-right">{row.avg_tpot_ms ? `${row.avg_tpot_ms.toFixed(1)}ms` : "—"}</td>
                    <td className="py-1.5 pr-3 text-right">{row.avg_prefill_ms ? `${row.avg_prefill_ms.toFixed(0)}ms` : "—"}</td>
                    <td className="py-1.5 pr-3 text-right">{row.avg_e2e_ms ? `${(row.avg_e2e_ms / 1000).toFixed(2)}s` : "—"}</td>
                    <td className="py-1.5 pr-3 text-right">{row.avg_queue_time_ms ? `${row.avg_queue_time_ms.toFixed(0)}ms` : "—"}</td>
                    <td className="py-1.5 pr-3 text-right text-sky-300">{row.prompt_toks_per_sec > 0 ? row.prompt_toks_per_sec.toFixed(1) : "—"}</td>
                    <td className="py-1.5 pr-3 text-right text-emerald-300">{row.gen_toks_per_sec > 0 ? row.gen_toks_per_sec.toFixed(1) : "—"}</td>
                    <td className="py-1.5 pr-3 text-right">
                      {row.requests_running}
                      {row.requests_waiting > 0 ? <span className="text-amber-300"> / {row.requests_waiting}</span> : ""}
                    </td>
                    <td className="py-1.5 pr-3 text-right">{row.kv_cache_avg_pct > 0 ? `${row.kv_cache_avg_pct.toFixed(1)}` : "—"}</td>
                    <td className="py-1.5 pr-3 text-right">{row.prefix_cache_hit_rate_pct ? `${row.prefix_cache_hit_rate_pct.toFixed(1)}` : "—"}</td>
                    <td className="py-1.5 pr-3 text-right">{row.gpu_util_avg_pct > 0 ? `${row.gpu_util_avg_pct.toFixed(0)}` : "—"}</td>
                    <td className="py-1.5 pr-3 text-right">{row.kv_offload_tokens_total ? formatCompactCount(row.kv_offload_tokens_total) : "—"}</td>
                    <td className={clsx("py-1.5 text-right", row.preemption_total ? "text-rose-300" : "")}>
                      {row.preemption_total ? formatCompactCount(row.preemption_total) : "—"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <p className="text-xs text-zinc-500">等待趋势采样数据</p>
        )}
      </div>
      </>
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
