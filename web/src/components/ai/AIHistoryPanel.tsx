import { useCallback, useMemo, useState } from "react";
import clsx from "clsx";
import { Activity, Gauge, Layers, ScrollText, Zap } from "lucide-react";
import { TimeSeriesChart, type TimeSeriesPoint, type TimeSeriesPreset } from "../TimeSeriesChart";
import { usePolling } from "../../utils/usePolling";
import { isAbortError } from "../../utils/api";
import type { AIServiceRecord, AIHistoryResponse, AITrendPoint } from "../../types/backplane";
import { AI_HISTORY_RANGES, aiHistoryPointsToSeries, aiServiceKey, buildAiHistoryQuery, splitAiServiceKey } from "../../utils/aiRegression";
import { formatCompactCount } from "./aiFormat";

// ===========================================================================
// 「指标历史」标签页：延迟/吞吐/队列/缓存趋势图、KV 卸载与抢占累计量图、采样明细表。
// F-05 增强：服务选择器 + 时间范围选择器（30m/1h/6h/24h/7d/30d）。
//   - 30m 且未选服务：沿用内存 30 分钟环形缓冲（父组件传入的 trend points）。
//   - 其余组合：拉取 GET /api/v1/ai/history 持久化分桶历史（含 coverage/gap）。
// ===========================================================================

const AI_CHART_PRESETS: TimeSeriesPreset[] = [
  { id: "5m", label: "5m", sec: 5 * 60 },
  { id: "15m", label: "15m", sec: 15 * 60 },
  { id: "30m", label: "30m", sec: 30 * 60 },
];
const AI_CHART_MAX_SPAN_SEC = 30 * 60;

export function AIHistoryPanel({
  latencyTrendPoints,
  throughputTrendPoints,
  queueTrendPoints,
  cacheTrendPoints,
  counterTrendPoints,
  historyRows,
  resetKey,
  services,
  nodeId,
  selectedServiceId,
  onSelectService,
}: {
  latencyTrendPoints: TimeSeriesPoint[];
  throughputTrendPoints: TimeSeriesPoint[];
  queueTrendPoints: TimeSeriesPoint[];
  cacheTrendPoints: TimeSeriesPoint[];
  counterTrendPoints: TimeSeriesPoint[];
  historyRows: AITrendPoint[];
  resetKey: string;
  services?: AIServiceRecord[];
  nodeId?: string;
  selectedServiceId?: string;
  onSelectService?: (serviceId: string) => void;
}) {
  const [range, setRange] = useState("30m");
  const [historyResp, setHistoryResp] = useState<AIHistoryResponse | null>(null);

  // selectedServiceId 为 (node_id, service_id) 二元组键（aiServiceKey）；空串 = 全部聚合。
  const selectedKey = selectedServiceId ?? "";
  const sel = splitAiServiceKey(selectedKey);
  const serviceId = sel.serviceId;
  // 查询用 node_id：选中服务自带的节点优先，否则回退当前视图节点。
  const queryNodeId = sel.nodeId || nodeId;
  const fetchMode = range !== "30m" || serviceId !== "";
  const rangeSec = AI_HISTORY_RANGES.find((r) => r.id === range)?.sec ?? 3600;

  const fetchHistory = useCallback(
    async (signal?: AbortSignal) => {
      if (!fetchMode) return;
      try {
        const res = await fetch(buildAiHistoryQuery({ nodeId: queryNodeId, serviceId, range }), { signal });
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        setHistoryResp((await res.json()) as AIHistoryResponse);
      } catch (err) {
        if (isAbortError(err)) return;
        setHistoryResp(null);
      }
    },
    [fetchMode, queryNodeId, serviceId, range]
  );

  usePolling((signal) => fetchHistory(signal), {
    intervalMs: 30_000,
    deps: [fetchHistory],
  });

  const fetchedPoints = useMemo(
    () => (fetchMode && historyResp ? aiHistoryPointsToSeries(historyResp.points) : []),
    [fetchMode, historyResp]
  );

  const latencyPts = fetchMode ? fetchedPoints : latencyTrendPoints;
  const throughputPts = fetchMode ? fetchedPoints : throughputTrendPoints;
  const queuePts = fetchMode ? fetchedPoints : queueTrendPoints;
  const cachePts = fetchMode ? fetchedPoints : cacheTrendPoints;
  const counterPts = fetchMode ? fetchedPoints : counterTrendPoints;

  const chartPresets: TimeSeriesPreset[] = fetchMode
    ? [{ id: range, label: range, sec: rangeSec }]
    : AI_CHART_PRESETS;
  const chartMaxSpan = fetchMode ? rangeSec : AI_CHART_MAX_SPAN_SEC;
  const chartDefaultPreset = fetchMode ? range : "15m";
  const chartResetKey = `${resetKey}:${range}:${serviceId}`;

  const rowCount = fetchMode ? (historyResp?.points.length ?? 0) : historyRows.length;

  return (
    <>
      {/* F-05 工具条：服务选择 + 时间范围 */}
      <div className="flex flex-wrap items-center gap-2 rounded-xl border border-zinc-800/80 bg-zinc-900/50 px-3 py-2">
        {services && services.length > 0 && onSelectService ? (
          <select
            value={selectedKey}
            onChange={(e) => onSelectService(e.target.value)}
            className="max-w-[260px] rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-xs text-zinc-200"
            aria-label="选择 AI 服务"
          >
            <option value="">全部服务（聚合）</option>
            {services.map((svc) => {
              const key = aiServiceKey(svc.node_id, svc.id);
              return (
                <option key={key} value={key}>
                  {(svc.node_id ? `[${svc.node_id}] ` : "") + svc.name} ({svc.id})
                </option>
              );
            })}
          </select>
        ) : null}
        <div className="flex items-center gap-1">
          {AI_HISTORY_RANGES.map((r) => (
            <button
              key={r.id}
              type="button"
              onClick={() => setRange(r.id)}
              className={clsx(
                "rounded-md border px-2 py-0.5 text-[11px] font-medium transition-colors",
                range === r.id
                  ? "border-sky-400/60 bg-sky-500/15 text-sky-200"
                  : "border-zinc-800 bg-zinc-900 text-zinc-400 hover:border-zinc-700"
              )}
            >
              {r.label}
            </button>
          ))}
        </div>
        {fetchMode && historyResp && historyResp.points.length > 0 && (
          <span className="ml-auto text-[11px] tabular-nums text-zinc-500">
            {historyResp.points.length} 桶 · step {historyResp.step_sec}s
            {serviceId ? "" : " · 多服务聚合"}
          </span>
        )}
      </div>

      {/* 指标历史：详细图表 + 采样记录 */}
      <div className="grid grid-cols-1 gap-3 lg:grid-cols-2">
        <TimeSeriesChart
          title="延迟趋势（TTFT / TPOT / IPL / 排队 / E2E）"
          icon={<Gauge className="h-4 w-4 text-violet-400" />}
          points={latencyPts}
          series={[
            { key: "ttft", label: "TTFT", color: "#38bdf8" },
            { key: "tpot", label: "TPOT", color: "#34d399" },
            { key: "ipl", label: "IPL (prefill)", color: "#fbbf24" },
            { key: "queue", label: "排队", color: "#a78bfa" },
            { key: "e2e", label: "E2E", color: "#f472b6" },
          ]}
          presets={chartPresets}
          defaultPresetId={chartDefaultPreset}
          maxSpanSec={chartMaxSpan}
          emptyText={fetchMode ? "该范围暂无历史采样" : "等待趋势采样数据"}
          formatYTick={(v) => (v >= 1000 ? `${(v / 1000).toFixed(1)}s` : `${v.toFixed(0)}ms`)}
          formatValue={(v) => (v >= 1000 ? `${(v / 1000).toFixed(2)}s` : `${v.toFixed(1)}ms`)}
          yMinFixed={0}
          height={216}
          resetKey={chartResetKey}
          syncGroup="ai-history"
          enableCompareToggle
          defaultAggMode="both"
        />
        <TimeSeriesChart
          title="吞吐趋势（IPT Prefill / Decode）"
          icon={<Zap className="h-4 w-4 text-emerald-400" />}
          points={throughputPts}
          series={[
            { key: "prompt_toks", label: "IPT (输入)", color: "#38bdf8" },
            { key: "gen_toks", label: "Decode (输出)", color: "#34d399" },
          ]}
          presets={chartPresets}
          defaultPresetId={chartDefaultPreset}
          maxSpanSec={chartMaxSpan}
          emptyText={fetchMode ? "该范围暂无历史采样" : "等待趋势采样数据"}
          formatYTick={(v) => `${Math.round(v)}`}
          formatValue={(v) => `${v.toFixed(1)} tok/s`}
          yMinFixed={0}
          yStep={10}
          height={216}
          resetKey={chartResetKey}
          syncGroup="ai-history"
          defaultAggMode="both"
        />
        <TimeSeriesChart
          title="请求队列与并发"
          icon={<Layers className="h-4 w-4 text-sky-400" />}
          points={queuePts}
          series={[
            { key: "running", label: "运行中", color: "#38bdf8" },
            { key: "waiting", label: "排队等待", color: "#fbbf24" },
          ]}
          presets={chartPresets}
          defaultPresetId={chartDefaultPreset}
          maxSpanSec={chartMaxSpan}
          emptyText={fetchMode ? "该范围暂无历史采样" : "等待趋势采样数据"}
          formatYTick={(v) => `${Math.round(v)}`}
          formatValue={(v) => `${v}`}
          yMinFixed={0}
          yStep={2}
          height={216}
          resetKey={chartResetKey}
          syncGroup="ai-history"
          defaultAggMode="both"
        />
        <TimeSeriesChart
          title="缓存与算力利用率"
          icon={<Activity className="h-4 w-4 text-amber-400" />}
          points={cachePts}
          series={
            fetchMode
              ? [
                  { key: "kv", label: "KV Cache", color: "#fbbf24" },
                  { key: "prefix", label: "前缀缓存命中", color: "#34d399" },
                ]
              : [
                  { key: "kv", label: "KV Cache", color: "#fbbf24" },
                  { key: "prefix", label: "前缀缓存命中", color: "#34d399" },
                  { key: "gpu", label: "GPU 利用率", color: "#38bdf8" },
                  { key: "vram", label: "显存占用", color: "#a78bfa" },
                ]
          }
          presets={chartPresets}
          defaultPresetId={chartDefaultPreset}
          maxSpanSec={chartMaxSpan}
          emptyText={fetchMode ? "该范围暂无历史采样" : "等待趋势采样数据"}
          formatYTick={(v) => `${v.toFixed(0)}%`}
          formatValue={(v) => `${v.toFixed(1)}%`}
          yMinFixed={0}
          yMaxFixed={100}
          height={216}
          resetKey={chartResetKey}
          syncGroup="ai-history"
          defaultAggMode="both"
        />
      </div>

      <TimeSeriesChart
        title="KV 卸载与抢占累计量"
        icon={<ScrollText className="h-4 w-4 text-rose-400" />}
        points={counterPts}
        series={
          fetchMode
            ? [{ key: "preempt", label: "抢占次数", color: "#fb7185" }]
            : [
                { key: "offload", label: "KV 卸载 tokens", color: "#38bdf8" },
                { key: "preempt", label: "抢占次数", color: "#fb7185" },
              ]
        }
        presets={chartPresets}
        defaultPresetId={chartDefaultPreset}
        maxSpanSec={chartMaxSpan}
        emptyText="暂无卸载/抢占记录"
        formatYTick={(v) => formatCompactCount(v)}
        formatValue={(v) => formatCompactCount(v)}
        yMinFixed={0}
        height={200}
        resetKey={chartResetKey}
        syncGroup="ai-history"
      />

      {fetchMode && (
        <TimeSeriesChart
          title="网关请求 / 错误 / 错误率（窗口增量）"
          icon={<Zap className="h-4 w-4 text-rose-400" />}
          points={fetchedPoints}
          series={[
            { key: "gw_req", label: "请求增量", color: "#38bdf8" },
            { key: "gw_err", label: "错误增量", color: "#fb7185" },
            { key: "gw_rate", label: "错误率 %", color: "#fbbf24" },
          ]}
          presets={chartPresets}
          defaultPresetId={chartDefaultPreset}
          maxSpanSec={chartMaxSpan}
          emptyText="该范围暂无网关请求增量"
          formatYTick={(v) => (v >= 1000 ? `${(v / 1000).toFixed(1)}k` : `${Math.round(v)}`)}
          formatValue={(v) => `${Math.round(v)}`}
          yMinFixed={0}
          height={200}
          resetKey={chartResetKey}
          syncGroup="ai-history"
        />
      )}

      {/* 详细记录：最近采样明细（最新在上） */}
      <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 p-4">
        <div className="mb-2.5 flex items-center gap-1.5 text-xs font-semibold text-zinc-300">
          <ScrollText className="h-3.5 w-3.5 text-sky-400" />
          {fetchMode
            ? `采样记录（最近 ${rowCount} 桶 · ${range} 范围持久化历史）`
            : `采样记录（最近 ${rowCount} 条 · 每 15s 一条 · 保留 30 分钟）`}
        </div>
        {rowCount > 0 ? (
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
                  {!fetchMode && <th className="pb-1.5 pr-3 text-right font-medium">GPU%</th>}
                  <th className="pb-1.5 pr-3 text-right font-medium">卸载</th>
                  <th className="pb-1.5 text-right font-medium">抢占</th>
                  {fetchMode && <th className="pb-1.5 pl-3 text-right font-medium">覆盖</th>}
                </tr>
              </thead>
              <tbody>
                {fetchMode && historyResp
                  ? [...historyResp.points]
                      .reverse()
                      .slice(0, 30)
                      .map((row) => (
                        <tr
                          key={row.timestamp_unix}
                          className="border-b border-zinc-800/60 text-zinc-300 last:border-0"
                        >
                          <td className="py-1.5 pr-3 text-zinc-400">
                            {new Date(row.timestamp_unix * 1000).toLocaleTimeString([], { hour12: false })}
                          </td>
                          <td className="py-1.5 pr-3 text-right">
                            {row.avg_ttft_ms ? `${row.avg_ttft_ms.toFixed(0)}ms` : "—"}
                          </td>
                          <td className="py-1.5 pr-3 text-right">
                            {row.avg_tpot_ms ? `${row.avg_tpot_ms.toFixed(1)}ms` : "—"}
                          </td>
                          <td className="py-1.5 pr-3 text-right">
                            {row.avg_prefill_ms ? `${row.avg_prefill_ms.toFixed(0)}ms` : "—"}
                          </td>
                          <td className="py-1.5 pr-3 text-right">
                            {row.avg_e2e_ms ? `${(row.avg_e2e_ms / 1000).toFixed(2)}s` : "—"}
                          </td>
                          <td className="py-1.5 pr-3 text-right">
                            {row.avg_queue_time_ms ? `${row.avg_queue_time_ms.toFixed(0)}ms` : "—"}
                          </td>
                          <td className="py-1.5 pr-3 text-right text-sky-300">
                            {row.prompt_toks_per_sec ? row.prompt_toks_per_sec.toFixed(1) : "—"}
                          </td>
                          <td className="py-1.5 pr-3 text-right text-emerald-300">
                            {row.gen_toks_per_sec ? row.gen_toks_per_sec.toFixed(1) : "—"}
                          </td>
                          <td className="py-1.5 pr-3 text-right">
                            {row.requests_running ?? 0}
                            {(row.requests_waiting ?? 0) > 0 ? (
                              <span className="text-amber-300"> / {row.requests_waiting}</span>
                            ) : null}
                          </td>
                          <td className="py-1.5 pr-3 text-right">
                            {row.kv_cache_usage_pct ? row.kv_cache_usage_pct.toFixed(1) : "—"}
                          </td>
                          <td className="py-1.5 pr-3 text-right">
                            {row.prefix_cache_hit_rate_pct ? row.prefix_cache_hit_rate_pct.toFixed(1) : "—"}
                          </td>
                          <td className="py-1.5 pr-3 text-right">—</td>
                          <td className="py-1.5 pr-3 text-right text-sky-300">
                            {row.preemption_total ? formatCompactCount(row.preemption_total) : "—"}
                          </td>
                          <td
                            className={clsx(
                              "py-1.5 pl-3 text-right",
                              row.gap ? "text-rose-300" : row.coverage_pct < 80 ? "text-amber-300" : "text-zinc-400"
                            )}
                          >
                            {row.gap ? "缺失" : `${row.coverage_pct.toFixed(0)}%`}
                          </td>
                        </tr>
                      ))
                  : historyRows.map((row) => (
                      <tr
                        key={row.timestamp_unix}
                        className="border-b border-zinc-800/60 text-zinc-300 last:border-0"
                      >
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
  );
}