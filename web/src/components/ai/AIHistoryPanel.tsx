import clsx from "clsx";
import { Activity, Gauge, Layers, ScrollText, Zap } from "lucide-react";
import { TimeSeriesChart, type TimeSeriesPoint, type TimeSeriesPreset } from "../TimeSeriesChart";
import type { AITrendPoint } from "../../types/backplane";
import { formatCompactCount } from "./aiFormat";

// ===========================================================================
// 「指标历史」标签页（自 AIServicesView 拆出，行为与视觉 100% 不变）：
// 延迟/吞吐/队列/缓存趋势图、KV 卸载与抢占累计量图、最近采样明细表。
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
}: {
  latencyTrendPoints: TimeSeriesPoint[];
  throughputTrendPoints: TimeSeriesPoint[];
  queueTrendPoints: TimeSeriesPoint[];
  cacheTrendPoints: TimeSeriesPoint[];
  counterTrendPoints: TimeSeriesPoint[];
  historyRows: AITrendPoint[];
  resetKey: string;
}) {
  return (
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
          resetKey={resetKey}
          syncGroup="ai-history"
          enableCompareToggle
          defaultAggMode="both"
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
          resetKey={resetKey}
          syncGroup="ai-history"
          defaultAggMode="both"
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
          resetKey={resetKey}
          syncGroup="ai-history"
          defaultAggMode="both"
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
          resetKey={resetKey}
          syncGroup="ai-history"
          defaultAggMode="both"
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
        resetKey={resetKey}
        syncGroup="ai-history"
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
  );
}