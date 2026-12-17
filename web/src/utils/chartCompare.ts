/**
 * 「对比上一周期」工具（F-01）。
 * 给 chart 提供 previous 等长窗口构造与当前/上一窗口 delta 计算。
 * previous 窗口的 ts 前移一个当前窗口宽度，与当前窗口逐点同相对时间对齐。
 */

export interface WindowPoint {
  ts: number;
  values: Record<string, number | undefined>;
}

/**
 * 从当前窗口 forward 构建 previous 等长窗口：previous[i].ts = current[i].ts - span，
 * span 为当前窗口首尾时间差。值取自当前窗口对应偏移点（srcIdx = i - (len-1)），
 * 越界或无效值保持 undefined，绝不 zero-fill 缺口。
 */
export function buildPreviousWindow(current: ReadonlyArray<WindowPoint>): WindowPoint[] {
  if (current.length < 2) return [];
  const span = current[current.length - 1].ts - current[0].ts;
  if (span <= 0) return [];
  const offset = current.length - 1;
  return current.map((p, i) => {
    const values: Record<string, number | undefined> = {};
    const srcIdx = i - offset;
    if (srcIdx >= 0) {
      const src = current[srcIdx];
      for (const k of Object.keys(p.values)) {
        const v = src.values[k];
        if (v !== undefined && Number.isFinite(v)) values[k] = v;
      }
    }
    return { ts: p.ts - span, values };
  });
}

/** 当前值 - previous 值；任一侧缺失返回 null。 */
export function windowDelta(
  current: WindowPoint,
  previous: WindowPoint
): Record<string, number | null> {
  const out: Record<string, number | null> = {};
  for (const k of Object.keys(current.values)) {
    const c = current.values[k];
    const p = previous.values[k];
    out[k] = c === undefined || p === undefined ? null : c - p;
  }
  return out;
}