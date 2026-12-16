import { describe, expect, it } from "vitest";
import { bucketAveragePoints, computeYStepTicks, niceCeil } from "./chartScale";

describe("chartScale", () => {
  it("niceCeil rounds up to discrete nice levels", () => {
    expect(niceCeil(0)).toBe(0);
    expect(niceCeil(-5)).toBe(0);
    expect(niceCeil(990)).toBe(1000);
    expect(niceCeil(1010)).toBe(1500);
    expect(niceCeil(1200)).toBe(1500);
    expect(niceCeil(2100)).toBe(2500);
    expect(niceCeil(5200)).toBe(6000);
    expect(niceCeil(8100)).toBe(10000);
    expect(niceCeil(0.34)).toBeCloseTo(0.4, 10);
    expect(niceCeil(1)).toBe(1);
  });

  it("niceCeil keeps the axis stable for small fluctuations around a level", () => {
    // 数据在 850~900 间波动时，量化结果始终是 1000，坐标轴不会抖动
    for (const v of [850, 860, 870, 880, 890, 900]) {
      expect(niceCeil(v)).toBe(1000);
    }
  });

  it("computeYStepTicks aligns ticks to step multiples", () => {
    expect(computeYStepTicks(0, 100, 5)).toEqual([0, 20, 40, 60, 80, 100]);
    expect(computeYStepTicks(0, 70, 5)).toEqual([0, 10, 20, 30, 40, 50, 60, 70]);
    expect(computeYStepTicks(0, 10, 2)).toEqual([0, 2, 4, 6, 8, 10]);
    expect(computeYStepTicks(35, 70, 5)).toEqual([35, 40, 45, 50, 55, 60, 65, 70]);
  });

  it("computeYStepTicks returns empty for degenerate domains", () => {
    expect(computeYStepTicks(10, 10, 5)).toEqual([]);
    expect(computeYStepTicks(0, 100, 0)).toEqual([]);
  });

  it("computeYStepTicks avoids float accumulation artifacts", () => {
    const ticks = computeYStepTicks(0, 30, 0.1);
    expect(ticks.length).toBeGreaterThan(0);
    for (const t of ticks) {
      expect(Number.isInteger(Math.round(t * 1000))).toBe(true);
    }
  });

  it("bucketAveragePoints passes through when within budget", () => {
    const pts = [
      { ts: 0, values: { a: 1 } },
      { ts: 10, values: { a: 2 } },
    ];
    expect(bucketAveragePoints(pts, ["a"], 5)).toBe(pts);
  });

  it("bucketAveragePoints averages values within each time bucket", () => {
    // 10 个 10s 间隔的采样点，限 5 点 → 每 2 点一桶
    const pts = Array.from({ length: 10 }, (_, i) => ({
      ts: i * 10,
      values: { a: i < 5 ? 10 : 30, b: undefined as number | undefined },
    }));
    const out = bucketAveragePoints(pts, ["a", "b"], 5);
    expect(out).toHaveLength(6); // bucketSec = 90/5 = 18 → 桶 0..5
    expect(out[0]).toEqual({ ts: 0, values: { a: 10, b: undefined } });
    expect(out[4]).toEqual({ ts: 72, values: { a: 30, b: undefined } });
  });

  it("bucketAveragePoints skips undefined/non-finite values per key", () => {
    const pts = [
      { ts: 0, values: { a: 4, b: 100 } },
      { ts: 10, values: { a: 8, b: undefined } },
      { ts: 20, values: { a: Number.NaN, b: 200 } },
      { ts: 30, values: { a: 12, b: 300 } },
    ];
    const out = bucketAveragePoints(pts, ["a", "b"], 2);
    // bucketSec = 30/2 = 15 → 桶0: ts 0,10；桶1: ts 20；桶2: ts 30
    expect(out[0].values.a).toBe(6); // (4+8)/2
    expect(out[0].values.b).toBe(100);
    expect(out[1].values.a).toBeUndefined(); // NaN 不计入，桶内无有效值
    expect(out[1].values.b).toBe(200);
    expect(out[2].values.a).toBe(12);
    expect(out[2].values.b).toBe(300);
  });
});