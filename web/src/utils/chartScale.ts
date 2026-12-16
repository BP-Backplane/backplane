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

/**
 * 按时间桶对采样点取平均后降采样：可见窗口内点数超过 maxPoints 时，
 * 将窗口均分为若干桶，每桶内各序列取算术平均，避免 5s 瞬时采样
 * 在宽时间窗口下连成锯齿状折线。桶时间戳取桶起点。
 */
export function bucketAveragePoints<
  T extends { ts: number; values: Record<string, number | undefined> },
>(
  points: T[],
  keys: string[],
  maxPoints = CHART_MAX_RENDER_POINTS
): Array<Omit<T, "values" | "ts"> & { ts: number; values: Record<string, number | undefined> }> {
  if (points.length <= maxPoints || points.length < 2) return points;
  const firstTS = points[0].ts;
  const lastTS = points[points.length - 1].ts;
  const bucketSec = Math.max(1, (lastTS - firstTS) / maxPoints);
  const lastBucket = Math.floor((lastTS - firstTS) / bucketSec);
  const buckets: Array<{ first: T; ts: number; sums: Record<string, number>; counts: Record<string, number> }> = [];
  for (const p of points) {
    const bi = Math.max(0, Math.min(lastBucket, Math.floor((p.ts - firstTS) / bucketSec)));
    let b = buckets[bi];
    if (!b) buckets[bi] = b = { first: p, ts: firstTS + bi * bucketSec, sums: {}, counts: {} };
    for (const k of keys) {
      const v = p.values[k];
      if (v !== undefined && Number.isFinite(v)) {
        b.sums[k] = (b.sums[k] ?? 0) + v;
        b.counts[k] = (b.counts[k] ?? 0) + 1;
      }
    }
  }
  return buckets
    .filter((b): b is NonNullable<typeof b> => Boolean(b))
    .map((b) => {
      const values: Record<string, number | undefined> = {};
      for (const k of keys) values[k] = b.counts[k] ? b.sums[k] / b.counts[k] : undefined;
      const { values: _dropped, ts: _ts, ...rest } = b.first;
      return { ...rest, ts: b.ts, values };
    });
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