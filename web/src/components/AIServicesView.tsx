import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Activity,
  Columns2,
  Loader2,
  Plus,
  RefreshCw,
  Sparkles,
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
import type { TimeSeriesPoint } from "./TimeSeriesChart";
import {
  AddEndpointModal,
  BenchmarkModal,
  LogsModal,
  OllamaModelsModal,
} from "./ai/AIServiceModals";
import {
  AISummaryKpis,
  AIAcceleratorStrip,
  AIServiceFilterBar,
  AIServiceTrendCharts,
} from "./ai/AIPanels";
import { AIServiceCard } from "./ai/AIServiceCard";
import { AIComparePanel } from "./ai/AIComparePanel";
import { AI_COMPARE_MAX, serviceCompareKey } from "../utils/aiCompare";
import { aiServiceKey } from "../utils/aiRegression";
import { AIHistoryPanel } from "./ai/AIHistoryPanel";
import { AIRegressionPanel } from "./ai/AIRegressionPanel";
import { AIPStatsPanel, AIManualEndpointsPanel, AI_IP_STATS_DEFAULT_FILTER, type AIIPStatsFilter } from "./ai/AISidePanels";

// ===========================================================================
// 集群 / 单机 AI 服务与算力监控主视图：负责数据拉取（usePolling 轮询）、
// 筛选状态、远程操作与弹窗编排；展示层拆分为 ./ai/ 下的子组件。
// ===========================================================================

interface AIServicesViewProps {
  nodes: NodeRecord[];
  nodeId?: string;
  onSelectNode?: (nodeId: string, tab?: string) => void;
  onDetailChange?: (detail: AINodeDetailResponse) => void;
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
  // P1-08：请求错误单独显示（保留最后一次成功结果，面板与过滤控件不卸载）。
  const [ipStatsError, setIpStatsError] = useState<string | null>(null);
  // S2 IP 统计过滤器（来源 / 窗口 / 精确 IP）；S1 下钻附加 nodeId/serviceId。变化即触发立即重拉。
  const [ipFilter, setIpFilter] = useState<AIIPStatsFilter>(AI_IP_STATS_DEFAULT_FILTER);
  // S5 网关下钻：点击服务卡片来源 IP 后，IP 统计锁定到该节点与该服务。
  const [ipFocus, setIpFocus] = useState<{ nodeId: string; serviceId: string } | null>(null);
  // 请求代际计数：过期的响应绝不覆盖更新的选择。
  const ipStatsGenRef = useRef(0);
  // S1：IP 统计面板容器 ref，用于下钻时滚动/聚焦。
  const ipStatsPanelRef = useRef<HTMLDivElement | null>(null);
  const [aiPanelTab, setAIPanelTab] = useState<"services" | "charts">("services");
  // F-05：指标历史面板选中的服务（空 = 全部聚合）；服务卡片「历史」按钮会跳到该服务。
  const [historyServiceId, setHistoryServiceId] = useState<string>("");

  // F-05 并排对比：对比模式开关与选中服务 key（serviceCompareKey = node:id）
  const [compareMode, setCompareMode] = useState(false);
  const [selectedCompareKeys, setSelectedCompareKeys] = useState<string[]>([]);

  // onDetailChange 常是父组件每次渲染新建的内联闭包（如 NodeWorkspace）；经 ref 透传，
  // 使 fetchData 身份不随回调变化，避免 usePolling deps 重建导致"响应→父组件 setState→
  // 回调换身份→立即重拉"的轮询反馈循环（绕过 15s 间隔）。
  const onDetailChangeRef = useRef(onDetailChange);
  onDetailChangeRef.current = onDetailChange;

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
          onDetailChangeRef.current?.(detail);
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
    [nodeId]
  );

  useEffect(() => {
    setLoading(true);
  }, [fetchData]);

  // 首次拉取 + 周期轮询：usePolling 立即执行一次；fetchData 随节点变化时中止旧请求并重拉
  usePolling((signal) => fetchData(false, signal), { intervalMs: 15_000, deps: [fetchData] });

  // 客户端 IP 请求量（S2：来源区分 + 滚动窗口 + 精确 IP；无数据时静默降级）。
  const fetchIPStats = useCallback(
    async (signal?: AbortSignal) => {
      const gen = ++ipStatsGenRef.current;
      setIpStatsLoading(true);
      try {
        const params = new URLSearchParams();
        // S1：下钻携带的节点优先，否则回退视图节点；服务精确过滤随下钻携带。
        const targetNode = ipFilter.nodeId?.trim() || nodeId;
        const targetService = ipFilter.serviceId?.trim();
        if (targetNode) params.set("node_id", targetNode);
        if (targetService) params.set("service_id", targetService);
        if (ipFilter.source) params.set("source", ipFilter.source);
        params.set("window", ipFilter.window);
        params.set("group_by", "ip_source");
        if (ipFilter.ip.trim()) params.set("ip", ipFilter.ip.trim());
        const res = await fetch(`/api/v1/ai/ip-stats?${params.toString()}`, { signal });
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        const data = (await res.json()) as AIIPStatsResponse;
        if (gen !== ipStatsGenRef.current) return; // 过期响应：已有更新的选择
        setIpStats(data);
        setIpStatsError(null);
      } catch (err) {
        if (isAbortError(err)) return;
        if (gen !== ipStatsGenRef.current) return;
        // P1-08：请求失败保留最后一次成功结果并单独显示错误；面板、IP 输入与
        // 清除过滤按钮保持挂载（半截 IP 的 400 不再清除恢复控件）。
        setIpStatsError(String(err));
      } finally {
        if (gen === ipStatsGenRef.current) setIpStatsLoading(false);
      }
    },
    [nodeId, ipFilter, ipFocus]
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

  const toggleCompare = (key: string) => {
    setSelectedCompareKeys((prev) => {
      if (prev.includes(key)) return prev.filter((k) => key !== k);
      if (prev.length >= AI_COMPARE_MAX) return prev; // 已达上限，达上限时 UI 上复选框已禁用
      return [...prev, key];
    });
  };

  const handleCopy = (id: string, text: string) => {
    void navigator.clipboard.writeText(text);
    setCopiedId(id);
    toast.success("已复制到剪贴板");
    window.setTimeout(() => setCopiedId((prev) => (prev === id ? null : prev)), 1800);
  };

  // S1：从服务卡片点击 IP 下钻。保留来源节点、设置服务/网关来源/精确 IP，
  // 立即重拉 IP 统计（ipFilter 变化触发 usePolling），并滚动/聚焦面板。
  const handleShowIPStats = useCallback((svc: AIServiceRecord, ip: string) => {
    setIpFilter((prev) => ({
      ...prev,
      nodeId: svc.node_id || undefined,
      serviceId: svc.id,
      ip,
      source: "gateway",
    }));
    window.requestAnimationFrame(() => {
      ipStatsPanelRef.current?.scrollIntoView({ behavior: "smooth", block: "nearest" });
    });
  }, []);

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
            aria-pressed={compareMode}
            onClick={() => setCompareMode((v) => !v)}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs font-medium",
              compareMode
                ? "border-sky-400/60 bg-sky-500/20 text-sky-200"
                : "border-zinc-800 bg-zinc-900 text-zinc-300 hover:border-zinc-700"
            )}
          >
            <Columns2 className="h-3.5 w-3.5" />
            对比{selectedCompareKeys.length > 0 ? ` (${selectedCompareKeys.length})` : ""}
          </button>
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
      {summary && <AISummaryKpis summary={summary} nodeId={nodeId} />}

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
          <AIServiceTrendCharts
            utilTrendPoints={utilTrendPoints}
            throughputTrendPoints={throughputTrendPoints}
            resetKey={nodeId || "cluster"}
          />

          {/* Accelerator Strip: Per-Node GPU Cards OR Cluster AI Nodes */}
          <AIAcceleratorStrip
            nodeId={nodeId}
            nodeGPUs={nodeGPUs}
            gpuProcessCount={nodeDetail?.gpu_processes?.length ?? 0}
            aiNodes={aiNodes}
            onSelectNode={onSelectNode}
          />

          {/* Filter Bar */}
          <AIServiceFilterBar
            services={services}
            categoryFilter={categoryFilter}
            onCategoryChange={setCategoryFilter}
            availableEngines={availableEngines}
            engineFilter={engineFilter}
            onEngineChange={setEngineFilter}
            searchQuery={searchQuery}
            onSearchChange={setSearchQuery}
          />

          {/* F-05 并排对比：模式提示条 + 选中服务并排表格（缺失 — / 估算 ~） */}
          {compareMode && (
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-sky-500/25 bg-sky-500/5 px-3 py-2 text-xs text-sky-200">
              <span>
                对比模式：在下方服务卡片勾选 2–6 个服务进行并排对比（已选 {selectedCompareKeys.length}/{AI_COMPARE_MAX}）
              </span>
              {selectedCompareKeys.length > 0 && (
                <button
                  type="button"
                  onClick={() => setSelectedCompareKeys([])}
                  className="rounded border border-sky-500/35 px-2 py-0.5 text-[11px] text-sky-300 hover:bg-sky-500/15"
                >
                  清空选择
                </button>
              )}
            </div>
          )}
          {compareMode && <AIComparePanel services={filteredServices} selectedKeys={selectedCompareKeys} />}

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
                const compareKey = serviceCompareKey(svc);
                const checked = selectedCompareKeys.includes(compareKey);
                const atLimit = !checked && selectedCompareKeys.length >= AI_COMPARE_MAX;
                return (
                  <div key={`${svc.node_id}-${svc.id}`} className="space-y-1.5">
                    {compareMode && (
                      <label
                        className={clsx(
                          "inline-flex w-fit cursor-pointer items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs transition-colors",
                          checked
                            ? "border-sky-400/60 bg-sky-500/15 text-sky-200"
                            : atLimit
                              ? "cursor-not-allowed border-zinc-800 bg-zinc-900 text-zinc-600"
                              : "border-zinc-700 bg-zinc-900 text-zinc-300 hover:border-sky-500/40 hover:text-sky-300"
                        )}
                        title={atLimit ? `最多对比 ${AI_COMPARE_MAX} 个服务` : undefined}
                      >
                        <input
                          type="checkbox"
                          checked={checked}
                          disabled={atLimit}
                          onChange={() => toggleCompare(compareKey)}
                          className="h-3.5 w-3.5 accent-sky-400"
                        />
                        加入对比
                      </label>
                    )}
                    <AIServiceCard
                      svc={svc}
                      showNodeLink={!nodeId}
                      copiedId={copiedId}
                      cmdExpanded={!!expandedCmdIds[svc.id]}
                      onCopy={handleCopy}
                      onToggleCmd={() =>
                        setExpandedCmdIds((prev) => ({ ...prev, [svc.id]: !prev[svc.id] }))
                      }
                      onBenchmark={setBenchmarkTarget}
                      onManageModels={setOllamaTarget}
                      onLogs={setLogsTarget}
                      onControl={(service, operation) => setControlConfirm({ service, operation })}
                      onDeleteManual={(manualId, name) => void deleteManualEndpoint(manualId, name)}
                      onSelectNode={(id) => onSelectNode?.(id, "ai")}
                      onShowIPStats={handleShowIPStats}
                      onShowHistory={(svc) => {
                        setHistoryServiceId(aiServiceKey(svc.node_id, svc.id));
                        setAIPanelTab("charts");
                      }}
                      onIPClick={(svc, ip) => {
                        setIpFocus({ nodeId: svc.node_id || nodeId || "", serviceId: svc.id });
                        setIpFilter((prev) => ({ ...prev, ip }));
                      }}
                    />
                  </div>
                );
              })}
            </div>
          )}

          {/* 客户端 IP 请求量（S2：代理 + 网关上报，来源区分与滚动窗口；S1：下钻滚动/聚焦） */}
          <div ref={ipStatsPanelRef} tabIndex={-1} className="scroll-mt-4 outline-none">
            <AIPStatsPanel
              ipStats={ipStats}
              ipStatsLoading={ipStatsLoading}
              ipStatsError={ipStatsError}
              filter={ipFilter}
              onFilterChange={setIpFilter}
              onClearFilters={() => setIpFilter(AI_IP_STATS_DEFAULT_FILTER)}
            />
          </div>

          {/* 已注册自定义端点 */}
          <AIManualEndpointsPanel manualEndpoints={manualEndpoints} onDelete={(id, name) => void deleteManualEndpoint(id, name)} />
        </>
      ) : (
        <>
          <AIRegressionPanel
            nodeId={nodeId}
            serviceId={historyServiceId || undefined}
            onSelectService={(f) => setHistoryServiceId(aiServiceKey(f.node_id, f.service_id))}
          />
          <AIHistoryPanel
            latencyTrendPoints={latencyTrendPoints}
            throughputTrendPoints={throughputTrendPoints}
            queueTrendPoints={queueTrendPoints}
            cacheTrendPoints={cacheTrendPoints}
            counterTrendPoints={counterTrendPoints}
            historyRows={historyRows}
            resetKey={nodeId || "cluster"}
            services={filteredServices}
            nodeId={nodeId}
            selectedServiceId={historyServiceId}
            onSelectService={setHistoryServiceId}
          />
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