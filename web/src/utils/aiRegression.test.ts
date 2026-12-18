import { describe, expect, it } from "vitest";
import {
  AI_HISTORY_RANGES,
  AI_REGRESSION_WINDOWS,
  aiCoverageTone,
  aiHistoryPointsToSeries,
  aiRegressionMetricLabel,
  aiRegressionSeverity,
  aiRegressionsInsufficient,
  buildAiHistoryQuery,
  buildAiRegressionsQuery,
  sortAiRegressionFindings,
  summarizeAiRegressionFindings,
} from "./aiRegression";
import type { AIHistoryPoint, AIRegressionFinding } from "../types/backplane";

describe("aiRegression query builders", () => {
  it("builds history query with all params", () => {
    const q = buildAiHistoryQuery({ nodeId: "n1", serviceId: "docker:vllm", range: "6h", stepSec: 300 });
    expect(q).toBe("/api/v1/ai/history?node_id=n1&service_id=docker%3Avllm&range=6h&step=300");
  });

  it("omits empty params in history query", () => {
    expect(buildAiHistoryQuery({ range: "30d" })).toBe("/api/v1/ai/history?range=30d");
  });

  it("builds regressions query with previous baseline", () => {
    const q = buildAiRegressionsQuery({ nodeId: "n1", window: "1h" });
    expect(q).toBe("/api/v1/ai/regressions?node_id=n1&window=1h&baseline=previous");
  });

  it("exposes range options", () => {
    expect(AI_REGRESSION_WINDOWS.map((w) => w.id)).toEqual(["30m", "1h", "6h", "24h", "7d"]);
    expect(AI_HISTORY_RANGES.map((r) => r.id)).toContain("30d");
  });
});

function finding(partial: Partial<AIRegressionFinding>): AIRegressionFinding {
  return {
    service_id: "n1|docker:vllm",
    metric: "ttft",
    severity: "warn",
    current: 200,
    baseline: 100,
    change_pct: 100,
    message: "x",
    current_coverage_pct: 100,
    baseline_coverage_pct: 100,
    ...partial,
  };
}

describe("aiRegression findings", () => {
  it("sorts by severity then magnitude", () => {
    const sorted = sortAiRegressionFindings([
      finding({ severity: "info", change_pct: 5 }),
      finding({ severity: "warn", change_pct: -40 }),
      finding({ severity: "critical", change_pct: 90 }),
      finding({ severity: "warn", change_pct: 80 }),
    ]);
    expect(sorted.map((f) => f.severity)).toEqual(["critical", "warn", "warn", "info"]);
    expect(sorted[1].change_pct).toBe(80);
  });

  it("summarizes by severity", () => {
    const s = summarizeAiRegressionFindings([
      finding({ severity: "critical" }),
      finding({ severity: "warn" }),
      finding({ severity: "warn" }),
      finding({ severity: "info" }),
    ]);
    expect(s).toEqual({ critical: 1, warn: 2, info: 1, total: 4 });
  });

  it("maps labels and severities", () => {
    expect(aiRegressionMetricLabel("cache_hit")).toBe("前缀缓存命中");
    expect(aiRegressionMetricLabel("unknown_metric")).toBe("unknown_metric");
    expect(aiRegressionSeverity("critical").label).toBe("严重");
    expect(aiRegressionSeverity("bogus").label).toBe("信息");
  });

  it("tones coverage", () => {
    expect(aiCoverageTone(30)).toBe("text-rose-300");
    expect(aiCoverageTone(60)).toBe("text-amber-300");
    expect(aiCoverageTone(95)).toBe("text-emerald-300");
  });

  it("detects insufficient data", () => {
    expect(aiRegressionsInsufficient(null)).toBe(false);
    expect(aiRegressionsInsufficient({ window: "1h", baseline: "previous", generated_unix: 0, findings: [] })).toBe(true);
    expect(
      aiRegressionsInsufficient({
        window: "1h",
        baseline: "previous",
        generated_unix: 0,
        insufficient_data: true,
        findings: [],
      })
    ).toBe(true);
    expect(
      aiRegressionsInsufficient({
        window: "1h",
        baseline: "previous",
        generated_unix: 0,
        findings: [finding({})],
      })
    ).toBe(false);
  });
});

describe("aiHistoryPointsToSeries", () => {
  it("maps points to chart series values", () => {
    const points: AIHistoryPoint[] = [
      {
        timestamp_unix: 1000,
        sample_count: 4,
        valid_samples: 4,
        coverage_pct: 100,
        avg_ttft_ms: 50,
        max_ttft_ms: 80,
        gen_toks_per_sec: 12.5,
      },
      { timestamp_unix: 1300, sample_count: 0, valid_samples: 0, coverage_pct: 0, gap: true },
    ];
    const series = aiHistoryPointsToSeries(points);
    expect(series).toHaveLength(2);
    expect(series[0].ts).toBe(1000);
    expect(series[0].values.ttft).toBe(50);
    expect(series[0].values.ttft_max).toBe(80);
    expect(series[0].values.gen_toks).toBe(12.5);
    expect(series[1].values.gen_toks).toBe(0);
    expect(series[1].values.coverage).toBe(0);
  });
});