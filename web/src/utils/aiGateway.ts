import type { AIGatewayRequestSample } from "../types/backplane";

// ===========================================================================
// S1 网关失败请求下钻纯函数：失败判定、耗时格式化、有界失败摘要。
// 失败 = status >= 400 或 error_code 非空；摘要先过滤失败再截取展示上限，
// 均值/最慢只统计有 elapsed_ms 的失败请求（缺失不计入，避免误导性 p95）。
// ===========================================================================

/** 报告一条网关请求样本是否为失败（status >= 400 或非空 error_code）。 */
export function isFailedGatewayRequest(req: AIGatewayRequestSample): boolean {
  if (req.status >= 400) return true;
  return typeof req.error_code === "string" && req.error_code.trim() !== "";
}

/** 耗时格式化：缺失/非正显示 —；>=1000ms 显示秒（2 位小数），否则整数 ms。 */
export function formatGatewayDuration(ms?: number): string {
  if (ms === undefined || !Number.isFinite(ms) || ms <= 0) return "—";
  if (ms >= 1000) return `${(ms / 1000).toFixed(2)}s`;
  return `${Math.round(ms)}ms`;
}

export interface GatewayFailureSummary {
  /** 失败总数（过滤后、截取前）。 */
  total: number;
  /** 有 elapsed_ms 的失败请求平均耗时（ms）；无则 null。 */
  avgElapsedMs: number | null;
  /** 有 elapsed_ms 的失败请求最慢耗时（ms）；无则 null。 */
  maxElapsedMs: number | null;
  /** 摘要文本：「最近失败 N 次 · 平均耗时 X · 最慢 Y」（缺省段省略）。 */
  summary: string;
  /** 截取后的失败请求列表（先过滤失败再截取）。 */
  rows: AIGatewayRequestSample[];
}

/**
 * 汇总有界 recent_requests 的失败请求。先过滤失败，再按 limit 截取展示。
 * 均值/最慢基于全部失败请求（非截取子集）中有 elapsed_ms 者。
 */
export function summarizeGatewayFailures(
  requests: AIGatewayRequestSample[] | undefined,
  limit = 5
): GatewayFailureSummary {
  const failures = (requests ?? []).filter(isFailedGatewayRequest);
  const elapsed = failures
    .map((r) => r.elapsed_ms)
    .filter((v): v is number => typeof v === "number" && Number.isFinite(v) && v > 0);
  const avgElapsedMs = elapsed.length ? elapsed.reduce((a, b) => a + b, 0) / elapsed.length : null;
  const maxElapsedMs = elapsed.length ? Math.max(...elapsed) : null;
  const parts = [`最近失败 ${failures.length} 次`];
  if (avgElapsedMs !== null) parts.push(`平均耗时 ${formatGatewayDuration(avgElapsedMs)}`);
  if (maxElapsedMs !== null) parts.push(`最慢 ${formatGatewayDuration(maxElapsedMs)}`);
  return { total: failures.length, avgElapsedMs, maxElapsedMs, summary: parts.join(" · "), rows: failures.slice(0, limit) };
}