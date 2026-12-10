export type ChartRangePreset = "15m" | "1h" | "6h" | "24h" | "7d";

export const CHART_RANGE_PRESETS: Array<{ id: ChartRangePreset; label: string; sec: number }> = [
  { id: "15m", label: "15m", sec: 15 * 60 },
  { id: "1h", label: "1h", sec: 3600 },
  { id: "6h", label: "6h", sec: 6 * 3600 },
  { id: "24h", label: "24h", sec: 24 * 3600 },
];

export const HOST_METRIC_SPAN_SEC = 7 * 24 * 3600;
export const HOST_METRIC_PRESETS = [...CHART_RANGE_PRESETS, { id: "7d" as const, label: "7d", sec: HOST_METRIC_SPAN_SEC }];

export const DEFAULT_CHART_PRESET: ChartRangePreset = "15m";

export const MAX_CHART_SPAN_SEC = 24 * 3600;
export const MIN_CHART_SPAN_SEC = 60;

export function formatChartClock(ts: number, showDate: boolean, withSeconds: boolean): string {
  const d = new Date(ts * 1000);
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  const ss = String(d.getSeconds()).padStart(2, "0");
  const t = withSeconds ? `${hh}:${mm}:${ss}` : `${hh}:${mm}`;
  if (!showDate) return t;
  const mon = String(d.getMonth() + 1).padStart(2, "0");
  const day = String(d.getDate()).padStart(2, "0");
  return `${mon}-${day} ${t}`;
}

export function formatCollectedSpan(spanSec: number): string {
  if (spanSec < 60) return `已采集 ${Math.max(0, Math.round(spanSec))} 秒`;
  const mins = Math.floor(spanSec / 60);
  if (mins < 60) return `已采集 ${mins} 分钟`;
  const hrs = Math.floor(mins / 60);
  const remM = mins % 60;
  return remM > 0 ? `已采集 ${hrs} 小时 ${remM} 分` : `已采集 ${hrs} 小时`;
}

export function computeTimeDomain(
  latestTS: number,
  preset: ChartRangePreset | null,
  customRange: [number, number] | null,
  maxSpan = MAX_CHART_SPAN_SEC
): [number, number] {
  if (latestTS <= 0) return [0, 60];
  if (preset) {
    const sec = Math.min(maxSpan, HOST_METRIC_PRESETS.find((r) => r.id === preset)?.sec ?? maxSpan);
    return [latestTS - sec, latestTS];
  }
  if (customRange) {
    let [s, e] = customRange;
    if (e - s < MIN_CHART_SPAN_SEC) {
      e = s + MIN_CHART_SPAN_SEC;
    }
    const minAllowed = latestTS - maxSpan;
    if (e > latestTS) {
      s -= e - latestTS;
      e = latestTS;
    }
    if (s < minAllowed) {
      e += minAllowed - s;
      s = minAllowed;
    }
    e = Math.min(latestTS, e);
    return [s, Math.max(s + MIN_CHART_SPAN_SEC, e)];
  }
  return [latestTS - maxSpan, latestTS];
}

export function findNearestIndexByTS<T extends { ts: number }>(items: T[], targetTS: number): number {
  if (items.length <= 1) return items.length === 1 ? 0 : -1;
  let lo = 0;
  let hi = items.length - 1;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (items[mid].ts < targetTS) lo = mid + 1;
    else hi = mid;
  }
  if (lo > 0 && Math.abs(items[lo - 1].ts - targetTS) <= Math.abs(items[lo].ts - targetTS)) {
    return lo - 1;
  }
  return lo;
}
