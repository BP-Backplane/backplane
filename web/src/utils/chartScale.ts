const NICE_FACTORS = [1, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10];

/**
 * 向上取整到“美观”刻度值（1 / 1.5 / 2 / 2.5 / 3 / 4 / 5 / 6 / 8 / 10 × 10^k）。
 * 用于把自适应 Y 轴上限量化到离散档位：只有数据跨越档位时坐标轴才变化，
 * 避免每次采样刷新都按比例重缩放导致折线整体上下抖动。
 */
export function niceCeil(v: number): number {
  if (!Number.isFinite(v) || v <= 0) return 0;
  const exp = Math.floor(Math.log10(v));
  const base = 10 ** exp;
  const frac = v / base;
  for (const f of NICE_FACTORS) {
    if (frac <= f + 1e-9) return f * base;
  }
  return 10 * base;
}

export const CHART_MAX_RENDER_POINTS = 480;

export type ChartAggMode = "avg" | "max" | "both";
export type ChartBucketGranularity = "auto" | "raw" | 30 | 60 | 300 | 900;

const AUTO_BUCKET_STEPS_SEC = [15, 30, 60, 120, 300, 900, 1800, 3600];

/** 将粒度秒数格式化为简短标签（如 30s / 1m / 5m / 1h）。 */
export function formatBucketLabel(bucketSec: number): string {
  if (!Number.isFinite(bucketSec) || bucketSec <= 0) return "原始";
  if (bucketSec < 60) return `${Math.round(bucketSec)}s`;
  if (bucketSec < 3600) return `${Math.round(bucketSec / 60)}m`;
  return `${Math.round(bucketSec / 3600)}h`;
}

/**
 * 解析当前视图应使用的聚合时间桶宽度（秒）；0 表示不聚合（保留原始采样点）。
 * - 显式数值粒度（30s/1m/5m/15m）直接生效；
 * - "raw" 仅在点数超过 maxPoints 时兜底降采样；
 * - "auto" 在点数过多或开启峰值/双显模式时自动对齐到整洁时间桶，使间歇脉冲的均值与峰值清晰可比。
 */
export function resolveBucketSec(
  granularity: ChartBucketGranularity,
  points: ReadonlyArray<{ ts: number }>,
  domainSpanSec: number,
  aggMode: ChartAggMode,
  maxPoints = CHART_MAX_RENDER_POINTS
): number {
  if (points.length < 2) return 0;
  const span = Math.max(1, points[points.length - 1].ts - points[0].ts);
  if (granularity === "raw") {
    return points.length > maxPoints ? Math.max(1, Math.ceil(span / maxPoints)) : 0;
  }
  if (typeof granularity === "number") {
    return Math.max(1, granularity);
  }
  // auto 模式：点数过多时必须降采样；开启峰值/双显时也按约 90 桶分桶，避免 5s 单点均值=峰值
  if (points.length <= maxPoints && aggMode === "avg") return 0;
  const targetBuckets = points.length > maxPoints ? Math.min(maxPoints, 160) : 90;
  const rawStep = Math.max(1, Math.max(span, domainSpanSec) / targetBuckets);
  const snapped =
    AUTO_BUCKET_STEPS_SEC.find((s) => s >= rawStep) ??
    Math.ceil(rawStep / 3600) * 3600;
  const avgDt = span / (points.length - 1);
  if (points.length <= maxPoints) {
    // 开启均值/峰值对比时，确保桶宽至少覆盖 ~2 个采样点，否则单点桶内均值恒等于峰值
    if (snapped < avgDt * 2) {
      const nextStep = AUTO_BUCKET_STEPS_SEC.find((s) => s >= avgDt * 2);
      return nextStep ?? 0;
    }
  }
  return snapped;
}

export type AggregatedPoint<T extends { ts: number; values: Record<string, number | undefined> }> =
  Omit<T, "values" | "ts"> & {
    ts: number;
    values: Record<string, number | undefined>;
    avgValues?: Record<string, number | undefined>;
    maxValues?: Record<string, number | undefined>;
    /** 聚合后该点起始处存在原始断线边界（桶内原始时间缺口，或跨桶缺口落在此点），折线应在此前断开 */
    gapBefore?: boolean;
    /** 逐序列的桶内无效值（null/undefined/NaN）打断标记：该序列在此点前需断开 */
    gapBeforeKeys?: Record<string, boolean>;
  };

/**
 * 按时间桶聚合采样点，同时计算每桶各序列的算术平均（avgValues）与最大值（maxValues）。
 * - aggMode === "max" 时主序列 values 取桶内最大值；
 * - 其他模式主序列 values 取桶内平均值（与旧行为一致）。
 *
 * 断线边界保留：桶内原始采样间隔超过 gapFactor 倍中位原始间隔（默认 3 倍）时，
 * 该桶按缺口拆分为多个子桶（后续子桶 ts 取其首个采样时间并标记 gapBefore），
 * 避免粗粒度聚合把离线缺口抹平；桶内某序列出现 有效→无效→有效 的打断时标记
 * gapBeforeKeys[key]，供 splitSegmentsAtGaps 在对应序列上断开折线。
 */
export function bucketAggregatePoints<
  T extends { ts: number; values: Record<string, number | undefined> },
>(
  points: T[],
  keys: string[],
  options: {
    maxPoints?: number;
    bucketSec?: number;
    aggMode?: ChartAggMode;
    gapFactor?: number;
  } = {}
): { points: Array<AggregatedPoint<T>>; bucketSec: number } {
  const maxPoints = options.maxPoints ?? CHART_MAX_RENDER_POINTS;
  const aggMode = options.aggMode ?? "avg";
  if (points.length < 2) return { points, bucketSec: 0 };

  const firstTS = points[0].ts;
  const lastTS = points[points.length - 1].ts;
  const span = Math.max(1, lastTS - firstTS);
  const explicitSec = options.bucketSec ?? 0;
  const bucketSec =
    explicitSec > 0
      ? explicitSec
      : points.length > maxPoints
        ? Math.max(1, span / maxPoints)
        : 0;
  if (bucketSec <= 0) return { points, bucketSec: 0 };

  // 原始采样中位间隔 → 缺口阈值：原始间隔超过该值的相邻采样视为离线缺口
  const gapFactor = options.gapFactor ?? 3;
  const rawDts: number[] = [];
  for (let i = 1; i < points.length; i++) rawDts.push(points[i].ts - points[i - 1].ts);
  const sortedRaw = [...rawDts].sort((a, b) => a - b);
  const medianRawDt =
    sortedRaw.length === 0
      ? 0
      : sortedRaw.length % 2 === 1
        ? sortedRaw[(sortedRaw.length - 1) / 2]
        : (sortedRaw[sortedRaw.length / 2 - 1] + sortedRaw[sortedRaw.length / 2]) / 2;
  const rawGapSec = medianRawDt > 0 ? medianRawDt * gapFactor : Infinity;

  const alignedFirst = Math.floor(firstTS / bucketSec) * bucketSec;
  const lastBucket = Math.max(0, Math.floor((lastTS - alignedFirst) / bucketSec));

  interface BucketRun {
    first: T;
    ts: number;
    sums: Record<string, number>;
    counts: Record<string, number>;
    maxs: Record<string, number>;
    gapBefore: boolean;
  }
  // 每个时间桶内的子桶（run）列表：桶内原始缺口处拆分
  const bucketRuns: Array<BucketRun[]> = [];
  // 每桶每序列的 有效/无效 状态：检测桶内 有效→无效→有效 打断
  const keyState: Array<{
    seenValid: Record<string, boolean>;
    inGap: Record<string, boolean>;
    afterGap: Record<string, boolean>;
  }> = [];

  let prev: T | null = null;
  for (const p of points) {
    const bi = Math.max(0, Math.min(lastBucket, Math.floor((p.ts - alignedFirst) / bucketSec)));
    let runs = bucketRuns[bi];
    if (!runs) bucketRuns[bi] = runs = [];
    let run = runs[runs.length - 1];
    const gapBefore = prev !== null && p.ts - prev.ts > rawGapSec;
    if (!run || gapBefore) {
      run = {
        first: p,
        // 桶内首个子桶沿用桶起始时间（向后兼容）；缺口后的子桶用其首个采样时间，保证断点在 x 轴上可见
        ts: runs.length === 0 ? alignedFirst + bi * bucketSec : p.ts,
        sums: {},
        counts: {},
        maxs: {},
        gapBefore,
      };
      runs.push(run);
    }
    let ks = keyState[bi];
    if (!ks) keyState[bi] = ks = { seenValid: {}, inGap: {}, afterGap: {} };
    for (const k of keys) {
      const v = p.values[k];
      if (v !== undefined && Number.isFinite(v)) {
        run.sums[k] = (run.sums[k] ?? 0) + v;
        run.counts[k] = (run.counts[k] ?? 0) + 1;
        run.maxs[k] = run.maxs[k] === undefined ? v : Math.max(run.maxs[k], v);
        if (ks.inGap[k]) ks.afterGap[k] = true;
        ks.seenValid[k] = true;
      } else if (ks.seenValid[k]) {
        ks.inGap[k] = true;
      }
    }
    prev = p;
  }

  const out: Array<AggregatedPoint<T>> = [];
  for (let bi = 0; bi <= lastBucket; bi++) {
    const runs = bucketRuns[bi];
    if (!runs) continue;
    const ks = keyState[bi];
    let gapBeforeKeys: Record<string, boolean> | undefined;
    if (ks) {
      for (const k of keys) {
        if (ks.seenValid[k] && ks.inGap[k] && ks.afterGap[k]) {
          gapBeforeKeys = { ...gapBeforeKeys, [k]: true };
        }
      }
    }
    for (const run of runs) {
      const avgValues: Record<string, number | undefined> = {};
      const maxValues: Record<string, number | undefined> = {};
      const values: Record<string, number | undefined> = {};
      for (const k of keys) {
        if (run.counts[k]) {
          const avg = run.sums[k] / run.counts[k];
          const mx = run.maxs[k];
          avgValues[k] = avg;
          maxValues[k] = mx;
          values[k] = aggMode === "max" ? mx : avg;
        } else {
          avgValues[k] = undefined;
          maxValues[k] = undefined;
          values[k] = undefined;
        }
      }
      const { values: _dropped, ts: _ts, ...rest } = run.first;
      out.push({
        ...rest,
        ts: run.ts,
        values,
        avgValues,
        maxValues,
        ...(run.gapBefore ? { gapBefore: true } : {}),
        ...(gapBeforeKeys ? { gapBeforeKeys } : {}),
      });
    }
  }

  return { points: out, bucketSec };
}

/**
 * 按时间桶对采样点取平均后降采样（向后兼容包装）。
 */
export function bucketAveragePoints<
  T extends { ts: number; values: Record<string, number | undefined> },
>(
  points: T[],
  keys: string[],
  maxPoints = CHART_MAX_RENDER_POINTS
): Array<Omit<T, "values" | "ts"> & { ts: number; values: Record<string, number | undefined> }> {
  const res = bucketAggregatePoints(points, keys, { maxPoints, aggMode: "avg" });
  if (res.bucketSec === 0) return points;
  return res.points.map(
    ({ avgValues: _avg, maxValues: _max, gapBefore: _gap, gapBeforeKeys: _gapKeys, ...rest }) => rest
  ) as Array<Omit<T, "values" | "ts"> & { ts: number; values: Record<string, number | undefined> }>;
}

/** 计算可见窗口内各序列的整体均值与峰值（基于底层点或已聚合点）。 */
export function computeWindowSeriesStats(
  points: ReadonlyArray<{
    values: Record<string, number | undefined>;
    avgValues?: Record<string, number | undefined>;
    maxValues?: Record<string, number | undefined>;
  }>,
  keys: string[]
): Record<string, { avg: number; max: number } | undefined> {
  const out: Record<string, { avg: number; max: number } | undefined> = {};
  for (const k of keys) {
    let sum = 0;
    let count = 0;
    let peak = -Infinity;
    for (const p of points) {
      const avgSrc = p.avgValues?.[k] ?? p.values[k];
      if (avgSrc !== undefined && Number.isFinite(avgSrc)) {
        sum += avgSrc;
        count += 1;
      }
      const maxSrc = p.maxValues?.[k] ?? p.values[k];
      if (maxSrc !== undefined && Number.isFinite(maxSrc) && maxSrc > peak) {
        peak = maxSrc;
      }
    }
    if (count > 0 && Number.isFinite(peak)) {
      out[k] = { avg: sum / count, max: peak };
    }
  }
  return out;
}

export interface SegPoint {
  ts: number;
  value: number | null | undefined;
  /** 聚合点携带的原始断线边界：为 true 时在此点前强制断开（即使时间间隔未超阈值） */
  gapBefore?: boolean;
}

/**
 * 将采样点按“断线规则”切分为若干连续线段：
 * - 值为 null / undefined / NaN 的点视为无效，前后断开；
 * - 相邻两点间隔超过 gapFactor 倍中位采样间隔（默认 3 倍）时断开（如离线缺口）；
 * - 点携带 gapBefore === true 时（聚合保留了原始断线边界）在此点前强制断开。
 * 中位间隔为 0（全部同 ts）时不做时间断线，仅按无效值与 gapBefore 断开。
 * 返回线段数组，每个线段内至少 1 个点，按原顺序排列。
 */
export function splitSegmentsAtGaps<T extends SegPoint>(points: T[], gapFactor = 3): T[][] {
  if (points.length === 0) return [];
  const diffs: number[] = [];
  for (let i = 1; i < points.length; i++) diffs.push(points[i].ts - points[i - 1].ts);
  const sorted = [...diffs].sort((a, b) => a - b);
  const median =
    sorted.length === 0
      ? 0
      : sorted.length % 2 === 1
        ? sorted[(sorted.length - 1) / 2]
        : (sorted[sorted.length / 2 - 1] + sorted[sorted.length / 2]) / 2;
  const threshold = median > 0 ? median * gapFactor : Infinity;

  const segments: T[][] = [];
  let cur: T[] = [];
  for (const p of points) {
    if (cur.length > 0 && p.gapBefore) {
      segments.push(cur);
      cur = [];
    }
    if (p.value === null || p.value === undefined || !Number.isFinite(p.value)) {
      if (cur.length > 0) segments.push(cur);
      cur = [];
      continue;
    }
    if (cur.length > 0 && p.ts - cur[cur.length - 1].ts > threshold) {
      segments.push(cur);
      cur = [];
    }
    cur.push(p);
  }
  if (cur.length > 0) segments.push(cur);
  return segments;
}

/**
 * 生成对齐到 baseStep 整数倍的 Y 轴刻度值；刻度条数过多时按 2 倍放大步长，
 * 控制在约 3–7 条，避免网格线随数据范围变化而漂移。
 */
export function computeYStepTicks(minV: number, maxV: number, baseStep: number): number[] {
  const span = maxV - minV;
  if (!(span > 0) || !(baseStep > 0)) return [];
  let step = baseStep;
  while (span / step > 7) step *= 2;
  const ticks: number[] = [];
  const start = Math.ceil(minV / step - 1e-9) * step;
  for (let v = start; v <= maxV + 1e-9; v += step) {
    // 消除浮点累加误差，保证刻度标签整洁
    ticks.push(Number(v.toPrecision(12)));
  }
  return ticks;
}