import { describe, expect, it } from "vitest";
import { formatGatewayDuration, isFailedGatewayRequest, summarizeGatewayFailures } from "./aiGateway";
import type { AIGatewayRequestSample } from "../types/backplane";

function req(partial: Partial<AIGatewayRequestSample> & { request_id: string }): AIGatewayRequestSample {
  return { status: 200, ...partial };
}

describe("isFailedGatewayRequest", () => {
  it("status >= 400 is failed", () => {
    expect(isFailedGatewayRequest(req({ request_id: "a", status: 503 }))).toBe(true);
    expect(isFailedGatewayRequest(req({ request_id: "b", status: 400 }))).toBe(true);
    expect(isFailedGatewayRequest(req({ request_id: "c", status: 399 }))).toBe(false);
  });
  it("nonempty error_code is failed even with 2xx status", () => {
    expect(isFailedGatewayRequest(req({ request_id: "d", status: 200, error_code: "backend_unavailable" }))).toBe(true);
    expect(isFailedGatewayRequest(req({ request_id: "e", status: 200, error_code: "  " }))).toBe(false);
    expect(isFailedGatewayRequest(req({ request_id: "f", status: 200 }))).toBe(false);
  });
});

describe("formatGatewayDuration", () => {
  it("missing durations show —", () => {
    expect(formatGatewayDuration(undefined)).toBe("—");
    expect(formatGatewayDuration(0)).toBe("—");
  });
  it("sub-second shows integer ms, >=1s shows seconds", () => {
    expect(formatGatewayDuration(420)).toBe("420ms");
    expect(formatGatewayDuration(999)).toBe("999ms");
    expect(formatGatewayDuration(1240)).toBe("1.24s");
    expect(formatGatewayDuration(3820)).toBe("3.82s");
  });
});

describe("summarizeGatewayFailures", () => {
  const sample: AIGatewayRequestSample[] = [
    req({ request_id: "1", status: 200, elapsed_ms: 100 }),
    req({ request_id: "2", status: 503, error_code: "backend_unavailable", elapsed_ms: 420, client_ip: "10.0.0.8" }),
    req({ request_id: "3", status: 504, elapsed_ms: 3820, client_ip: "10.0.0.9" }),
    req({ request_id: "4", status: 200, error_code: "decode_timeout", elapsed_ms: 1240 }),
    req({ request_id: "5", status: 500 }), // 无 elapsed_ms
  ];

  it("filters failures before limiting and summarizes complete array", () => {
    const s = summarizeGatewayFailures(sample, 3);
    expect(s.total).toBe(4); // 2,3,4,5
    expect(s.rows).toHaveLength(3); // 截取后
    expect(s.rows.map((r) => r.request_id)).toEqual(["2", "3", "4"]);
    // 均值只统计有 elapsed 的失败：(420+3820+1240)/3 = 1826.67ms → 1.83s
    expect(s.avgElapsedMs).toBeCloseTo((420 + 3820 + 1240) / 3, 6);
    expect(s.maxElapsedMs).toBe(3820);
    expect(s.summary).toBe("最近失败 4 次 · 平均耗时 1.83s · 最慢 3.82s");
  });

  it("omits missing duration segments", () => {
    const s = summarizeGatewayFailures([req({ request_id: "x", status: 500 })], 5);
    expect(s.total).toBe(1);
    expect(s.avgElapsedMs).toBeNull();
    expect(s.maxElapsedMs).toBeNull();
    expect(s.summary).toBe("最近失败 1 次");
  });

  it("empty/undefined input yields zero summary", () => {
    expect(summarizeGatewayFailures(undefined).total).toBe(0);
    expect(summarizeGatewayFailures([]).summary).toBe("最近失败 0 次");
  });
});