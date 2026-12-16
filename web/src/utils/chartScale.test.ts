import { describe, expect, it } from "vitest";
import { computeYStepTicks, niceCeil } from "./chartScale";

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
});