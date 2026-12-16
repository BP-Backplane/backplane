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