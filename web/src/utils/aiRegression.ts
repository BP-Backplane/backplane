import type { AIHistoryPoint, AIRegressionFinding, AIRegressionsResponse } from "../types/backplane";
import type { TimeSeriesPoint } from "../components/TimeSeriesChart";

// ===========================================================================
// F-05：AI 每服务历史 & 回归检测的纯逻辑层（无 I/O、无 React）。
// 查询串构造、发现排序/严重度元数据、历史点 → TimeSeriesChart 点映射。
// ===========================================================================

export interface AiWindowOption {
  id: string;
  label: string;
  sec: number;
}

/** 回归检测窗口（与后端 aiHistoryRanges 对齐，回归最大 7d）。 */
export const AI_REGRESSION_WINDOWS: AiWindowOption[] = [
  { id: "30m", label: "30m", sec: 30 * 60 },
  { id: "1h", label: "1h", sec: 3600 },
  { id: "6h", label: "6h", sec: 6 * 3600 },
  { id: "24h", label: "24h", sec: 24 * 3600 },
  { id: "7d", label: "7d", sec: 7 * 24 * 3600 },
];

/** 历史查询范围（30m 走内存 30 分钟环形缓冲，其余走持久化历史 API）。 */
export const AI_HISTORY_RANGES: AiWindowOption[] = [
  ...AI_REGRESSION_WINDOWS,
  { id: "30d", label: "30d", sec: 30 * 24 * 3600 },
];

export function buildAiHistoryQuery(params: {
  nodeId?: string;
  serviceId?: string;
  range: string;
  stepSec?: number;
}): string {
  const q = new URLSearchParams();
  if (params.nodeId) q.set("node_id", params.nodeId);
  if (params.serviceId) q.set("service_id", params.serviceId);
  q.set("range", params.range);
  if (params.stepSec && params.stepSec > 0) q.set("step", String(params.stepSec));
  return `/api/v1/ai/history?${q.toString()}`;
}

export function buildAiRegressionsQuery(params: {
  nodeId?: string;
  serviceId?: string;
  window: string;
}): string {
  const q = new URLSearchParams();
  if (params.nodeId) q.set("node_id", params.nodeId);
  if (params.serviceId) q.set("service_id", params.serviceId);
  q.set("window", params.window);
  q.set("baseline", "previous");
  return `/api/v1/ai/regressions?${q.toString()}`;
}

export const AI_REGRESSION_METRIC_LABELS: Record<string, string> = {
  ttft: "TTFT",
  tpot: "TPOT",
  throughput: "Decode 吞吐",
  queue: "排队",
  preemption: "抢占",
  cache_hit: "前缀缓存命中",
  telemetry: "遥测",
};

export function aiRegressionMetricLabel(metric: string): string {
  return AI_REGRESSION_METRIC_LABELS[metric] ?? metric;
}

export interface AiSeverityMeta {
  label: string;
  cls: string;
  rank: number;
}

const SEVERITY_META: Record<string, AiSeverityMeta> = {
  critical: { label: "严重", cls: "border-rose-500/40 bg-rose-500/15 text-rose-300", rank: 0 },
  warn: { label: "警告", cls: "border-amber-500/40 bg-amber-500/15 text-amber-300", rank: 1 },
  info: { label: "信息", cls: "border-zinc-700 bg-zinc-800/60 text-zinc-400", rank: 2 },
};

export function aiRegressionSeverity(severity: string): AiSeverityMeta {
  return SEVERITY_META[severity] ?? SEVERITY_META.info;
}

/** 按严重度（critical→warn→info）再按 |change_pct| 降序排序，保证 UI 顺序确定。 */
export function sortAiRegressionFindings(findings: AIRegressionFinding[]): AIRegressionFinding[] {
  return [...findings].sort((a, b) => {
    const ra = aiRegressionSeverity(a.severity).rank;
    const rb = aiRegressionSeverity(b.severity).rank;
    if (ra !== rb) return ra - rb;
    return Math.abs(b.change_pct) - Math.abs(a.change_pct);
  });
}

export interface AiRegressionSummary {
  critical: number;
  warn: number;
  info: number;
  total: number;
}

export function summarizeAiRegressionFindings(findings: AIRegressionFinding[]): AiRegressionSummary {
  const summary: AiRegressionSummary = { critical: 0, warn: 0, info: 0, total: findings.length };
  for (const f of findings) {
    if (f.severity === "critical") summary.critical++;
    else if (f.severity === "warn") summary.warn++;
    else summary.info++;
  }
  return summary;
}

/** 覆盖率徽章色调：<50% 红，50–80% 琥珀，≥80% 绿。 */
export function aiCoverageTone(pct: number): string {
  if (pct < 50) return "text-rose-300";
  if (pct < 80) return "text-amber-300";
  return "text-emerald-300";
}

/**
 * 历史点 → TimeSeriesChart 点。gap/无采样桶输出 undefined（图表断点），
 * 绝不把缺失当 0：延迟类指标字段缺省即为未知（undefined）；吞吐/并发/抢占等
 * 计数类字段在有效桶内缺省才是真 0（引擎空闲）。coverage 始终输出供覆盖率展示。
 */
export function aiHistoryPointsToSeries(points: AIHistoryPoint[]): TimeSeriesPoint[] {
  return points.map((p) => {
    const missing = p.gap === true || p.sample_count === 0;
    const latency = (v?: number) => (missing ? undefined : v);
    const counter = (v?: number) => (missing ? undefined : (v ?? 0));
    return {
      ts: p.timestamp_unix,
      values: {
        ttft: latency(p.avg_ttft_ms),
        ttft_max: latency(p.max_ttft_ms),
        tpot: latency(p.avg_tpot_ms),
        ipl: latency(p.avg_prefill_ms),
        queue: latency(p.avg_queue_time_ms),
        e2e: latency(p.avg_e2e_ms),
        prompt_toks: counter(p.prompt_toks_per_sec),
        gen_toks: counter(p.gen_toks_per_sec),
        running: counter(p.requests_running),
        waiting: counter(p.requests_waiting),
        kv: counter(p.kv_cache_usage_pct),
        prefix: counter(p.prefix_cache_hit_rate_pct),
        preempt: counter(p.preemption_total),
        // S1 网关窗口增量与加权错误率（error_rate_pct 为百分比，缺失桶不计）。
        gw_rate: latency(p.error_rate_pct),
        gw_req: counter(p.requests_delta),
        gw_err: counter(p.request_errors_delta),
        coverage: p.coverage_pct,
      },
    };
  });
}

/** 服务选择键：(node_id, service_id) 二元组，避免不同节点同名/同 ID 服务互相合并。 */
export function aiServiceKey(nodeId: string | undefined, serviceId: string): string {
  const node = (nodeId ?? "").trim();
  return node ? `${node}|${serviceId}` : serviceId;
}

/** 拆解 aiServiceKey；无前缀时 nodeId 为空串。 */
export function splitAiServiceKey(key: string): { nodeId: string; serviceId: string } {
  const idx = key.indexOf("|");
  if (idx < 0) return { nodeId: "", serviceId: key };
  return { nodeId: key.slice(0, idx), serviceId: key.slice(idx + 1) };
}

/** 聚合响应是否应展示"数据不足"提示（后端显式标记；空 findings 且未标记 = 健康）。 */
export function aiRegressionsInsufficient(resp: AIRegressionsResponse | null): boolean {
  if (!resp) return false;
  return Boolean(resp.insufficient_data);
}