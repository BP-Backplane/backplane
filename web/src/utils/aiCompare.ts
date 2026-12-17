import type { AIServiceRecord, AIMetricsSnapshot } from "../types/backplane";

// ===========================================================================
// F-05：AI 推理服务并排对比的纯逻辑层（无 I/O、无 React）。
//
// 数据来源约定（非常重要）：
// - 单服务实时快照来自 /api/v1/ai/overview 的 services[].metrics
//   （AIMetricsSnapshot，has_prometheus_metrics 标记引擎是否暴露指标）。
// - 节点级聚合历史 overview.trends（AITrendPoint）是全节点聚合值，
//   与单服务历史不可混用：本模块只读 AIServiceRecord，绝不读 trends。
// ===========================================================================

export const AI_COMPARE_MIN = 2;
export const AI_COMPARE_MAX = 6;

export type CompareCompareDirection = "higher" | "lower" | "neutral";

export type CompareMetricKey =
  | "decodeTokPerSec"
  | "promptTokPerSec"
  | "ttftMs"
  | "tpotMs"
  | "e2eMs"
  | "queuedRequests"
  | "runningRequests"
  | "kvCachePct"
  | "prefillMs"
  | "queueTimeMs"
  | "specAcceptRatePct"
  | "vramUsedMb";

export interface CompareMetricDef {
  key: CompareMetricKey;
  label: string;
  unit: string;
  decimals: number;
  direction: CompareCompareDirection;
}

export const COMPARE_METRICS: CompareMetricDef[] = [
  { key: "decodeTokPerSec", label: "Decode 吞吐", unit: "tok/s", decimals: 1, direction: "higher" },
  { key: "promptTokPerSec", label: "Prompt 吞吐", unit: "tok/s", decimals: 1, direction: "higher" },
  { key: "ttftMs", label: "TTFT", unit: "ms", decimals: 0, direction: "lower" },
  { key: "tpotMs", label: "TPOT", unit: "ms", decimals: 1, direction: "lower" },
  { key: "e2eMs", label: "E2E 延迟", unit: "ms", decimals: 0, direction: "lower" },
  { key: "queuedRequests", label: "排队请求", unit: "", decimals: 0, direction: "lower" },
  { key: "runningRequests", label: "并发请求", unit: "", decimals: 0, direction: "neutral" },
  { key: "kvCachePct", label: "KV Cache", unit: "%", decimals: 1, direction: "lower" },
  { key: "prefillMs", label: "Prefill", unit: "ms", decimals: 1, direction: "lower" },
  { key: "queueTimeMs", label: "排队等待", unit: "ms", decimals: 1, direction: "lower" },
  { key: "specAcceptRatePct", label: "投机接收率", unit: "%", decimals: 1, direction: "higher" },
  { key: "vramUsedMb", label: "显存占用", unit: "MB", decimals: 0, direction: "neutral" },
];

export interface AICompareSnapshot {
  serviceKey: string;
  name: string;
  model: string | null;
  node: string | null;
  engine: string | null;
  hasPrometheus: boolean;
  values: Record<CompareMetricKey, number | null>;
  estimated: Partial<Record<CompareMetricKey, boolean>>;
}

export type CompareSortDir = "asc" | "desc";
export type CompareSortKey = CompareMetricKey | "name";

export interface CompareSortSpec {
  key: CompareSortKey;
  dir: CompareSortDir;
}

export function serviceCompareKey(svc: AIServiceRecord): string {
  return `${svc.node_id ?? ""}:${svc.id}`;
}

export function selectionGuidance(count: number): string | null {
  if (count < AI_COMPARE_MIN) {
    return `请至少选择 ${AI_COMPARE_MIN} 个 AI 服务进行并排对比（当前已选 ${count} 个）`;
  }
  if (count > AI_COMPARE_MAX) {
    return `最多支持 ${AI_COMPARE_MAX} 个服务同屏对比，请移除 ${count - AI_COMPARE_MAX} 个`;
  }
  return null;
}

function num(v: unknown): number | null {
  return typeof v === "number" && Number.isFinite(v) ? v : null;
}

function pickModel(svc: AIServiceRecord): string | null {
  const models = svc.models ?? [];
  const loaded = models.find((m) => modelIsLoaded(svc, m));
  return loaded?.id ?? models[0]?.id ?? null;
}

function modelIsLoaded(svc: AIServiceRecord, m: { loaded?: boolean }): boolean {
  // ollama 显式上报 loaded；其余引擎默认视为已加载。
  return svc.engine === "ollama" ? Boolean(m.loaded) : true;
}

export function buildCompareSnapshots(services: AIServiceRecord[]): AICompareSnapshot[] {
  const guidance = selectionGuidance(services.length);
  if (guidance) {
    throw new Error(`AI 对比服务数量超限：${services.length}（需 ${AI_COMPARE_MIN}–${AI_COMPARE_MAX} 个）`);
  }
  return services.map((svc) => {
    const m: AIMetricsSnapshot | undefined = svc.metrics;
    const hasPrometheus = Boolean(m?.has_prometheus_metrics);
    // 队列深度（排队/并发请求）即使无 Prometheus 指标也可用（如 ComfyUI queue_*）。
    const queuedRequests = num(m?.requests_waiting) ?? num(m?.queue_pending);
    const runningRequests = num(m?.requests_running) ?? num(m?.queue_running);
    const prom = (v: number | undefined) => (hasPrometheus ? num(v) : null);
    const values: Record<CompareMetricKey, number | null> = {
      decodeTokPerSec: prom(m?.gen_toks_per_sec),
      promptTokPerSec: prom(m?.prompt_toks_per_sec),
      ttftMs: prom(m?.avg_ttft_ms),
      tpotMs: prom(m?.avg_tpot_ms),
      e2eMs: prom(m?.avg_e2e_ms),
      queuedRequests,
      runningRequests,
      kvCachePct: prom(m?.kv_cache_usage_pct),
      prefillMs: prom(m?.avg_prefill_ms),
      queueTimeMs: prom(m?.avg_queue_time_ms),
      specAcceptRatePct: prom(m?.spec_accept_rate_pct),
      vramUsedMb: num(svc.vram_used_mb),
    };
    const estimated: Partial<Record<CompareMetricKey, boolean>> = {};
    if (hasPrometheus && m?.tpot_approx) {
      estimated.tpotMs = true;
    }
    return {
      serviceKey: serviceCompareKey(svc),
      name: svc.name,
      model: pickModel(svc),
      node: svc.hostname ?? svc.node_id ?? null,
      engine: svc.engine || null,
      hasPrometheus,
      values,
      estimated,
    };
  });
}

export function sortCompareSnapshots(
  snapshots: AICompareSnapshot[],
  spec: CompareSortSpec
): AICompareSnapshot[] {
  const sign = spec.dir === "asc" ? 1 : -1;
  if (spec.key === "name") {
    return [...snapshots].sort((a, b) => {
      if (a.name === b.name) return 0;
      if (a.name == null) return 1;
      if (b.name == null) return -1;
      return sign * a.name.localeCompare(b.name);
    });
  }
  const key: CompareMetricKey = spec.key;
  const withValues: AICompareSnapshot[] = [];
  const missing: AICompareSnapshot[] = [];
  for (const snap of snapshots) {
    const v = snap.values[key];
    if (v == null) missing.push(snap);
    else withValues.push(snap);
  }
  withValues.sort((a, b) => sign * ((a.values[key] as number) - (b.values[key] as number)));
  return [...withValues, ...missing];
}

export interface CompareBestWorst {
  bestKey: string;
  worstKey: string;
}

export function compareBestWorst(
  snapshots: AICompareSnapshot[],
  key: CompareMetricKey
): CompareBestWorst | null {
  const def = COMPARE_METRICS.find((m) => m.key === key);
  if (!def || def.direction === "neutral") return null;
  let best: AICompareSnapshot | null = null;
  let worst: AICompareSnapshot | null = null;
  for (const snap of snapshots) {
    const v = snap.values[key];
    if (v == null) continue;
    if (best == null || (def.direction === "higher" ? v > (best.values[key] as number) : v < (best.values[key] as number))) {
      best = snap;
    }
    if (worst == null || (def.direction === "higher" ? v < (worst.values[key] as number) : v > (worst.values[key] as number))) {
      worst = snap;
    }
  }
  if (!best || !worst) return null;
  return { bestKey: best.serviceKey, worstKey: worst.serviceKey };
}

export interface FormattedCompareValue {
  text: string;
  missing: boolean;
  estimated: boolean;
}

export function formatCompareValue(
  snap: AICompareSnapshot,
  key: CompareMetricKey
): FormattedCompareValue {
  const def = COMPARE_METRICS.find((m) => m.key === key)!;
  const v = snap.values[key];
  if (v == null) {
    return { text: "—", missing: true, estimated: false };
  }
  const isEstimated = Boolean(snap.estimated[key]);
  const body = `${v.toFixed(def.decimals)}${def.unit ? ` ${def.unit}` : ""}`;
  return { text: isEstimated ? `~${body}` : body, missing: false, estimated: isEstimated };
}