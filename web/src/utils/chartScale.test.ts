import { describe, expect, it } from "vitest";
import {
  bucketAggregatePoints,
  bucketAveragePoints,
  computeWindowSeriesStats,
  computeYStepTicks,
  formatBucketLabel,
  niceCeil,
  resolveBucketSec,
  splitSegmentsAtGaps,
} from "./chartScale";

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

  describe("splitSegmentsAtGaps", () => {
    const at = (ts: number, value: number | null | undefined) => ({ ts, value });

    it("returns empty for empty input", () => {
      expect(splitSegmentsAtGaps([])).toEqual([]);
    });

    it("keeps one segment for a single point", () => {
      expect(splitSegmentsAtGaps([at(0, 5)])).toEqual([[{ ts: 0, value: 5 }]]);
    });

    it("keeps one segment for regular sampling", () => {
      const pts = [0, 5, 10, 15, 20].map((t) => at(t, t));
      expect(splitSegmentsAtGaps(pts)).toHaveLength(1);
    });

    it("splits on gap larger than 3x median dt", () => {
      // 5s 采样，中间插入 25s 缺口（> 3*5s 阈值 15s）
      const pts = [0, 5, 10, 35, 40, 45].map((t) => at(t, 1));
      const segs = splitSegmentsAtGaps(pts);
      expect(segs.map((s) => s.map((p) => p.ts))).toEqual([[0, 5, 10], [35, 40, 45]]);
    });

    it("keeps a gap within 3x median dt", () => {
      const pts = [0, 5, 13, 18].map((t) => at(t, 1));
      expect(splitSegmentsAtGaps(pts)).toHaveLength(1);
    });

    it("splits at invalid values", () => {
      const pts = [at(0, 1), at(5, 2), at(10, null), at(15, 4), at(20, Number.NaN), at(25, 6)];
      const segs = splitSegmentsAtGaps(pts);
      expect(segs.map((s) => s.map((p) => p.ts))).toEqual([[0, 5], [15], [25]]);
    });

    it("splits on multiple gaps", () => {
      const pts = [0, 5, 10, 30, 35, 60, 65].map((t) => at(t, 1));
      const segs = splitSegmentsAtGaps(pts);
      expect(segs.map((s) => s.map((p) => p.ts))).toEqual([[0, 5, 10], [30, 35], [60, 65]]);
    });

    it("uses median dt, tolerating occasional jitter", () => {
      // 中位 5s，偶发 12s 抖动不触发断线；40s 缺口触发
      const pts = [0, 5, 12, 17, 22, 27, 67].map((t) => at(t, 1));
      const segs = splitSegmentsAtGaps(pts);
      expect(segs.map((s) => s.map((p) => p.ts))).toEqual([[0, 5, 12, 17, 22, 27], [67]]);
    });

    it("does not split on time when median dt is zero", () => {
      const pts = [at(0, 1), at(0, 2), at(0, 3)];
      expect(splitSegmentsAtGaps(pts)).toEqual([pts]);
    });

    it("respects custom gapFactor", () => {
      const pts = [0, 5, 10, 18, 23].map((t) => at(t, 1));
      // 中位 5s，factor 1.2 → 阈值 6s：5→10 正常，10→18 断开，18→23 正常
      expect(splitSegmentsAtGaps(pts, 1.2)).toHaveLength(2);
    });

    it("honors gapBefore as a forced break within the time threshold", () => {
      // 中位 60s、阈值 180s：无标记时不断线；gapBefore 强制断开
      const withFlag = [{ ts: 0, value: 1 }, { ts: 60, value: 2, gapBefore: true }];
      expect(splitSegmentsAtGaps(withFlag).map((s) => s.map((p) => p.ts))).toEqual([[0], [60]]);
      const withoutFlag = [{ ts: 0, value: 1 }, { ts: 60, value: 2 }];
      expect(splitSegmentsAtGaps(withoutFlag).map((s) => s.map((p) => p.ts))).toEqual([[0, 60]]);
    });

    it("gapBefore on an invalid point still closes the previous segment", () => {
      const pts = [
        { ts: 0, value: 1 },
        { ts: 10, value: 2 },
        { ts: 20, value: null, gapBefore: true },
        { ts: 30, value: 4 },
      ];
      const segs = splitSegmentsAtGaps(pts);
      expect(segs.map((s) => s.map((p) => p.ts))).toEqual([[0, 10], [30]]);
    });
  });

  describe("bucketAggregatePoints / max & avg", () => {
    it("computes both avgValues and maxValues per bucket and switches primary values by aggMode", () => {
      // 两个 60s 桶：[0..59] 有 0, 0, 120 -> avg=40, max=120；[60..119] 有 10, 20 -> avg=15, max=20
      const pts = [
        { ts: 0, values: { a: 0 } },
        { ts: 20, values: { a: 0 } },
        { ts: 40, values: { a: 120 } },
        { ts: 60, values: { a: 10 } },
        { ts: 90, values: { a: 20 } },
      ];
      const both = bucketAggregatePoints(pts, ["a"], { bucketSec: 60, aggMode: "both" });
      expect(both.bucketSec).toBe(60);
      expect(both.points).toHaveLength(2);
      expect(both.points[0].values.a).toBeCloseTo(40);
      expect(both.points[0].avgValues?.a).toBeCloseTo(40);
      expect(both.points[0].maxValues?.a).toBe(120);
      expect(both.points[1].values.a).toBeCloseTo(15);
      expect(both.points[1].maxValues?.a).toBe(20);

      const maxOnly = bucketAggregatePoints(pts, ["a"], { bucketSec: 60, aggMode: "max" });
      expect(maxOnly.points[0].values.a).toBe(120);
      expect(maxOnly.points[1].values.a).toBe(20);
    });

    it("resolves auto bucket granularity for bursty both/max modes even below 480 points", () => {
      // 30 分钟 5s 采样共 360 个点（<= 480）
      const pts = Array.from({ length: 360 }, (_, i) => ({ ts: i * 5 }));
      expect(resolveBucketSec("auto", pts, 1800, "avg")).toBe(0);
      expect(resolveBucketSec("auto", pts, 1800, "both")).toBe(30);
      expect(resolveBucketSec("auto", pts, 1800, "max")).toBe(30);
      expect(resolveBucketSec(300, pts, 1800, "avg")).toBe(300);
      expect(resolveBucketSec("raw", pts, 1800, "both")).toBe(0);
    });

    it("formats bucket labels and computes window series stats preserving true peak", () => {
      expect(formatBucketLabel(0)).toBe("原始");
      expect(formatBucketLabel(30)).toBe("30s");
      expect(formatBucketLabel(300)).toBe("5m");
      expect(formatBucketLabel(3600)).toBe("1h");

      const stats = computeWindowSeriesStats(
        [
          { values: { a: 40 }, avgValues: { a: 40 }, maxValues: { a: 120 } },
          { values: { a: 20 }, avgValues: { a: 20 }, maxValues: { a: 30 } },
        ],
        ["a"]
      );
      expect(stats.a).toEqual({ avg: 30, max: 120 });
    });
  });

  describe("bucketAggregatePoints / 断线边界保留", () => {
    it("splits a bucket around an intra-bucket time outage (gapBefore)", () => {
      // 5s 采样，单个 60s 桶内 10s→50s 出现 40s 离线缺口（> 3×5s 中位阈值）
      const pts = [0, 5, 10, 50, 55].map((t) => ({ ts: t, values: { a: t } }));
      const agg = bucketAggregatePoints(pts, ["a"], { bucketSec: 60, aggMode: "both" });
      expect(agg.points).toHaveLength(2);
      // 首个子桶沿用桶起始时间，无断线标记
      expect(agg.points[0].ts).toBe(0);
      expect(agg.points[0].gapBefore).toBeUndefined();
      expect(agg.points[0].values.a).toBe(5); // (0+5+10)/3
      expect(agg.points[0].maxValues?.a).toBe(10);
      // 缺口后的子桶：ts 取首个采样时间并标记 gapBefore
      expect(agg.points[1].ts).toBe(50);
      expect(agg.points[1].gapBefore).toBe(true);
      expect(agg.points[1].values.a).toBe(52.5); // (50+55)/2
      expect(agg.points[1].maxValues?.a).toBe(55);

      // 聚合后 splitSegmentsAtGaps 依 gapBefore 断开，绝不桥接缺口
      const segs = splitSegmentsAtGaps(
        agg.points.map((p) => ({ ts: p.ts, value: p.values.a, gapBefore: p.gapBefore }))
      );
      expect(segs.map((s) => s.map((p) => p.ts))).toEqual([[0], [50]]);
    });

    it("both/max mode preserves the same outage split for maxD", () => {
      const pts = [0, 5, 10, 50, 55].map((t) => ({ ts: t, values: { a: t } }));
      const agg = bucketAggregatePoints(pts, ["a"], { bucketSec: 300, aggMode: "both" });
      expect(agg.points).toHaveLength(2);
      const maxSegs = splitSegmentsAtGaps(
        agg.points.map((p) => ({ ts: p.ts, value: p.maxValues?.a, gapBefore: p.gapBefore }))
      );
      expect(maxSegs.map((s) => s.map((p) => p.value))).toEqual([[10], [55]]);
    });

    it("keeps a cross-bucket outage visible via gapBefore on the next bucket point", () => {
      // 缺口跨越多个空桶：聚合后相邻点间隔=桶宽，单靠时间阈值会桥接，需 gapBefore 兜底
      const pts = [0, 5, 1000, 1005].map((t) => ({ ts: t, values: { a: t } }));
      const agg = bucketAggregatePoints(pts, ["a"], { bucketSec: 60 });
      expect(agg.points).toHaveLength(2);
      expect(agg.points[1].gapBefore).toBe(true);
      const segs = splitSegmentsAtGaps(
        agg.points.map((p) => ({ ts: p.ts, value: p.values.a, gapBefore: p.gapBefore }))
      );
      expect(segs).toHaveLength(2);
    });

    it("merges a contiguous bucket without gaps into a single point", () => {
      const pts = [0, 10, 20, 30, 40].map((t) => ({ ts: t, values: { a: t } }));
      const agg = bucketAggregatePoints(pts, ["a"], { bucketSec: 60 });
      expect(agg.points).toHaveLength(1);
      expect(agg.points[0].ts).toBe(0);
      expect(agg.points[0].values.a).toBe(20);
      expect(agg.points[0].gapBefore).toBeUndefined();
      expect(agg.points[0].gapBeforeKeys).toBeUndefined();
      expect(splitSegmentsAtGaps(agg.points.map((p) => ({ ts: p.ts, value: p.values.a })))).toHaveLength(1);
    });

    it("marks per-series null/NaN interruption inside a bucket via gapBeforeKeys", () => {
      // 桶 [120..239]：a 有效(120)→无效(150)→有效(180) 打断；b 全程有效
      const pts = [
        { ts: 0, values: { a: 1, b: 10 } },
        { ts: 60, values: { a: 2, b: 20 } },
        { ts: 120, values: { a: 3, b: 30 } },
        { ts: 150, values: { a: undefined, b: 35 } },
        { ts: 180, values: { a: 4, b: 40 } },
      ];
      const agg = bucketAggregatePoints(pts, ["a", "b"], { bucketSec: 120 });
      // 桶0：ts{0,60}；桶1：ts{120,150,180}（a 在桶内被打断）
      expect(agg.points).toHaveLength(2);
      expect(agg.points[0].gapBeforeKeys).toBeUndefined();
      expect(agg.points[1].gapBeforeKeys).toEqual({ a: true });
      expect(agg.points[1].values.a).toBe(3.5); // (3+4)/2，无效值不计入
      expect(agg.points[1].values.b).toBe(35); // (30+35+40)/3

      // 按序列接入 splitSegmentsAtGaps：a 在含打断的桶前断开，b 不受影响
      const segsA = splitSegmentsAtGaps(
        agg.points.map((p) => ({ ts: p.ts, value: p.values.a, gapBefore: p.gapBefore || Boolean(p.gapBeforeKeys?.a) }))
      );
      expect(segsA.map((s) => s.map((p) => p.ts))).toEqual([[0], [120]]);
      const segsB = splitSegmentsAtGaps(
        agg.points.map((p) => ({ ts: p.ts, value: p.values.b, gapBefore: p.gapBefore || Boolean(p.gapBeforeKeys?.b) }))
      );
      expect(segsB).toHaveLength(1);
    });

    it("does not mark gapBeforeKeys when the invalid run is only at the bucket edge", () => {
      // 桶 [0..59]：a 有效(0)→无效(10)（桶尾无恢复）不构成打断
      const pts = [
        { ts: 0, values: { a: 1 } },
        { ts: 10, values: { a: undefined } },
        { ts: 60, values: { a: 5 } },
      ];
      const agg = bucketAggregatePoints(pts, ["a"], { bucketSec: 60 });
      expect(agg.points).toHaveLength(2);
      expect(agg.points[0].gapBeforeKeys).toBeUndefined();
      expect(agg.points[0].values.a).toBe(1);
    });

    it("bucketAveragePoints strips gap fields and stays backwards compatible", () => {
      const pts = [0, 5, 10, 50, 55].map((t) => ({ ts: t, values: { a: t } }));
      // maxPoints=2 → bucketSec=27.5：桶0 ts{0,5,10}、桶1 ts{50}、桶2 ts{55}
      const out = bucketAveragePoints(pts, ["a"], 2);
      expect(out).toHaveLength(3);
      expect(out[0]).toEqual({ ts: 0, values: { a: 5 } });
      expect(out[1]).toEqual({ ts: 27.5, values: { a: 50 } });
      expect(out[2]).toEqual({ ts: 55, values: { a: 55 } });
    });
  });
});