import { memo, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import { Download, RotateCcw, ZoomIn, ZoomOut } from "lucide-react";
import {
  MIN_CHART_SPAN_SEC,
  findNearestIndexByTS,
  formatChartClock,
} from "../utils/chartTime";
import {
  bucketAggregatePoints,
  computeWindowSeriesStats,
  computeYStepTicks,
  formatBucketLabel,
  niceCeil,
  resolveBucketSec,
  splitSegmentsAtGaps,
  type AggregatedPoint,
  type ChartAggMode,
  type ChartBucketGranularity,
} from "../utils/chartScale";
import {
  setChartSyncPaused,
  setChartSyncRange,
  setChartSyncTs,
  useChartSync,
  useChartSyncPaused,
  useChartSyncRange,
} from "../utils/chartSync";
import { buildPreviousWindow, type WindowPoint } from "../utils/chartCompare";

export interface TimeSeriesPreset {
  id: string;
  label: string;
  sec: number;
}

export interface TimeSeriesPoint {
  ts: number;
  values: Record<string, number | undefined>;
}

export interface TimeSeriesSeries {
  key: string;
  label: string;
  color: string;
}

export interface TimeSeriesChartProps {
  title: string;
  icon?: React.ReactNode;
  points: TimeSeriesPoint[];
  series: TimeSeriesSeries[];
  presets: TimeSeriesPreset[];
  defaultPresetId: string;
  maxSpanSec: number;
  minSpanSec?: number;
  emptyText: string;
  formatYTick: (v: number) => string;
  formatValue: (v: number) => string;
  yMinFixed?: number;
  yMaxFixed?: number;
  yStep?: number;
  defaultMaxActiveSeries?: number;
  height?: number;
  resetKey?: string;
  /** 相同 group 的图表共享悬停时间戳（联动十字线），默认不启用。 */
  syncGroup?: string;
  /** 默认聚合方式（avg 均值 / max 峰值 / both 均+峰），默认 avg。 */
  defaultAggMode?: ChartAggMode;
  /** 默认时间桶粒度，默认 auto。 */
  defaultGranularity?: ChartBucketGranularity;
  /** 暂停/恢复：暂停时冻结当前视窗数据，新采样不移动视窗，直到恢复。 */
  paused?: boolean;
  /** 是否显示「对比上一周期」切换按钮（通常配合暂停使用）。 */
  enableCompareToggle?: boolean;
}

interface ChartPointGeometry {
  idx: number;
  x: number;
  y: number;
  valid: boolean;
}

interface ChartLineGeometry {
  key: string;
  label: string;
  color: string;
  /** 断线分段后的完整 path d；可能包含多个子路径 */
  d: string;
  /** 双显模式（均+峰）下峰值包络虚线 path d */
  maxD?: string;
  /** 对比上一周期：previous 窗口等宽虚线 path d（previous 前移一个窗口宽度） */
  cmpD?: string;
  pts: ChartPointGeometry[];
  /** 整条序列只有一个有效点时的圆点位置 */
  single: { x: number; y: number } | null;
}

interface ChartGeometry {
  W: number;
  H: number;
  padL: number;
  padR: number;
  padT: number;
  padB: number;
  innerW: number;
  innerH: number;
  lines: ChartLineGeometry[];
  yTicks: Array<{ v: number; y: number }>;
  xTicks: Array<{ x: number; label: string }>;
  xOfTS: (ts: number) => number;
  minV: number;
  maxV: number;
}

function computeDomain(
  latestTS: number,
  presetId: string | null,
  presets: TimeSeriesPreset[],
  customRange: [number, number] | null,
  minSpanSec: number,
  maxSpanSec: number
): [number, number] {
  if (latestTS <= 0) return [0, minSpanSec];
  if (presetId) {
    const sec = presets.find((r) => r.id === presetId)?.sec ?? maxSpanSec;
    return [latestTS - sec, latestTS];
  }
  if (customRange) {
    let [s, e] = customRange;
    if (e - s < minSpanSec) {
      e = s + minSpanSec;
    }
    const minAllowed = latestTS - maxSpanSec;
    if (e > latestTS) {
      s -= e - latestTS;
      e = latestTS;
    }
    if (s < minAllowed) {
      e += minAllowed - s;
      s = minAllowed;
    }
    e = Math.min(latestTS, e);
    return [s, Math.max(s + minSpanSec, e)];
  }
  return [latestTS - maxSpanSec, latestTS];
}

/** 静态层：网格、坐标轴刻度与折线。memo 保证悬停引起的重渲染不重建路径。 */
const StaticLayer = memo(function StaticLayer({
  chart,
  formatYTick,
}: {
  chart: ChartGeometry;
  formatYTick: (v: number) => string;
}) {
  return (
    <>
      {/* Horizontal grid lines */}
      {chart.yTicks.map((t, i) => (
        <g key={i}>
          <line
            x1={chart.padL}
            y1={t.y}
            x2={chart.W - chart.padR}
            y2={t.y}
            stroke="#27272a"
            strokeDasharray="3 3"
          />
          <text
            x={chart.padL - 8}
            y={t.y + 4}
            textAnchor="end"
            className="fill-zinc-500 text-[11px] tabular-nums"
          >
            {formatYTick(t.v)}
          </text>
        </g>
      ))}

      {/* X-axis timestamps */}
      {chart.xTicks.map((t, i) => (
        <text
          key={i}
          x={t.x}
          y={chart.H - 6}
          textAnchor={i === 0 ? "start" : i === chart.xTicks.length - 1 ? "end" : "middle"}
          className="fill-zinc-500 text-[11px] tabular-nums"
        >
          {t.label}
        </text>
      ))}

      {/* Series polylines & dots */}
      {chart.lines.map((line) => (
        <g key={line.key}>
          {line.cmpD && (
            <path
              d={line.cmpD}
              fill="none"
              stroke={line.color}
              strokeWidth={1.25}
              strokeDasharray="5 3"
              strokeOpacity={0.45}
              strokeLinejoin="round"
              strokeLinecap="round"
            />
          )}
          {line.maxD && (
            <path
              d={line.maxD}
              fill="none"
              stroke={line.color}
              strokeWidth={1.25}
              strokeDasharray="4 3"
              strokeOpacity={0.55}
              strokeLinejoin="round"
              strokeLinecap="round"
            />
          )}
          {line.single ? (
            <circle cx={line.single.x} cy={line.single.y} r={3.5} fill={line.color} />
          ) : (
            <path
              d={line.d}
              fill="none"
              stroke={line.color}
              strokeWidth={2}
              strokeLinejoin="round"
              strokeLinecap="round"
            />
          )}
        </g>
      ))}
    </>
  );
});

/** 悬停层：垂直/水平十字线、Y 值气泡与命中点，元素少，随鼠标移动单独重渲染。 */
function HoverOverlay({
  chart,
  hoverTS,
  hoverIdx,
  cursorY,
  formatYTick,
}: {
  chart: ChartGeometry;
  hoverTS: number | null;
  hoverIdx: number | null;
  /** 光标 Y（像素）；null 表示不显示水平十字准线 */
  cursorY: number | null;
  formatYTick: (v: number) => string;
}) {
  const crosshair = (() => {
    if (cursorY === null) return null;
    const yPx = Math.max(chart.padT, Math.min(chart.H - chart.padB, cursorY));
    const val = chart.maxV - ((yPx - chart.padT) / chart.innerH) * (chart.maxV - chart.minV);
    return (
      <g>
        <line
          x1={chart.padL}
          y1={yPx}
          x2={chart.W - chart.padR}
          y2={yPx}
          stroke="#3f3f46"
          strokeWidth={1}
          strokeDasharray="2 3"
        />
        <rect x={2} y={yPx - 9} width={chart.padL - 6} height={18} rx={4} fill="#27272a" />
        <text x={chart.padL - 10} y={yPx + 4} textAnchor="end" className="fill-zinc-200 text-[11px] tabular-nums">
          {formatYTick(val)}
        </text>
      </g>
    );
  })();
  if (hoverTS === null || hoverIdx === null) return crosshair;
  const x = chart.xOfTS(hoverTS);
  return (
    <g>
      {crosshair}
      <line x1={x} y1={chart.padT} x2={x} y2={chart.H - chart.padB} stroke="#52525b" strokeWidth={1} />
      {chart.lines.map((line) => {
        const p = line.pts[hoverIdx];
        if (!p || !p.valid) return null;
        return (
          <circle
            key={line.key}
            cx={p.x}
            cy={p.y}
            r={4}
            fill={line.color}
            stroke="#09090b"
            strokeWidth={1.5}
          />
        );
      })}
    </g>
  );
}

/** 跟随光标的悬浮 tooltip：完整时间戳 + 各序列当前值（含桶均值/峰值），自动避让右边缘。 */
const HoverTooltip = memo(function HoverTooltip({
  snap,
  cursorPos,
  chartWidth,
  showDate,
  series,
  formatValue,
  aggMode,
  bucketSec,
  compareOn,
  prevSnap,
}: {
  snap: AggregatedPoint<TimeSeriesPoint> | null;
  cursorPos: { x: number; y: number } | null;
  chartWidth: number;
  showDate: boolean;
  series: TimeSeriesSeries[];
  formatValue: (v: number) => string;
  aggMode: ChartAggMode;
  bucketSec: number;
  compareOn: boolean;
  prevSnap: WindowPoint | null;
}) {
  if (!snap || !cursorPos) return null;
  const bucketed = bucketSec > 0 && Boolean(snap.maxValues);
  return (
    <div
      className="pointer-events-none absolute z-10 w-max min-w-44 rounded-lg border border-zinc-700/80 bg-zinc-950/95 px-2.5 py-2 text-xs tabular-nums shadow-xl"
      style={{
        left: Math.min(cursorPos.x + 14, Math.max(8, chartWidth - 220)),
        top: Math.max(8, cursorPos.y - 12),
      }}
    >
      <div className="mb-1 flex items-center justify-between gap-2 font-mono text-[11px] text-zinc-400">
        <span>{formatChartClock(snap.ts, showDate, true)}</span>
        {bucketed && (
          <span className="rounded bg-zinc-800/80 px-1 py-px text-[10px] text-zinc-300">
            {formatBucketLabel(bucketSec)} 桶
          </span>
        )}
      </div>
      <div className="space-y-0.5">
        {series.map((s) => {
          const val = snap.values[s.key];
          if (val === undefined) return null;
          const avgVal = snap.avgValues?.[s.key];
          const maxVal = snap.maxValues?.[s.key];
          return (
            <div key={s.key} className="flex items-center justify-between gap-3">
              <span className="inline-flex items-center gap-1.5 text-zinc-400">
                <span className="inline-block h-2 w-2 rounded-full" style={{ backgroundColor: s.color }} />
                {s.label}
              </span>
              <span className="font-mono font-semibold text-zinc-100">
                {bucketed && avgVal !== undefined && maxVal !== undefined ? (
                  aggMode === "max" ? (
                    <>
                      <span>峰 {formatValue(maxVal)}</span>
                      <span className="ml-1.5 font-normal text-zinc-400">均 {formatValue(avgVal)}</span>
                    </>
                  ) : (
                    <>
                      <span>均 {formatValue(avgVal)}</span>
                      <span className="ml-1.5 font-normal text-amber-300/90">峰 {formatValue(maxVal)}</span>
                    </>
                  )
                ) : (
                  formatValue(val)
                )}
              </span>
            </div>
          );
        })}
        {compareOn && prevSnap && (
          <div className="mt-1 space-y-0.5 border-t border-zinc-800/80 pt-1">
            {series.map((s) => {
              const cur = snap.values[s.key];
              const prev = prevSnap.values[s.key];
              if (cur === undefined || prev === undefined) return null;
              const d = cur - prev;
              return (
                <div key={s.key} className="flex items-center justify-between gap-3">
                  <span className="text-zinc-500">Δ {s.label}</span>
                  <span
                    className={clsx(
                      "font-mono text-[11px]",
                      d >= 0 ? "text-rose-300" : "text-emerald-300"
                    )}
                  >
                    {d >= 0 ? "+" : ""}
                    {formatValue(d)}
                  </span>
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
});

function TimeSeriesChartBase({
  title,
  icon,
  points,
  series,
  presets,
  defaultPresetId,
  maxSpanSec,
  minSpanSec = MIN_CHART_SPAN_SEC,
  emptyText,
  formatYTick,
  formatValue,
  yMinFixed,
  yMaxFixed,
  yStep = 5,
  defaultMaxActiveSeries,
  height = 256,
  resetKey,
  syncGroup,
  defaultAggMode = "avg",
  defaultGranularity = "auto",
  paused = false,
  enableCompareToggle = false,
}: TimeSeriesChartProps) {
  const [hiddenSeries, setHiddenSeries] = useState<Record<string, boolean>>({});
  const [hoverIdx, setHoverIdx] = useState<number | null>(null);
  const chartBoxRef = useRef<HTMLDivElement | null>(null);
  const svgRef = useRef<SVGSVGElement | null>(null);
  const [chartWidth, setChartWidth] = useState(640);
  const [zoomRange, setZoomRange] = useState<[number, number] | null>(null);
  const [preset, setPreset] = useState<string | null>(defaultPresetId);
  const [aggMode, setAggMode] = useState<ChartAggMode>(defaultAggMode);
  const [granularity, setGranularity] = useState<ChartBucketGranularity>(defaultGranularity);
  const dragPanRef = useRef<{
    startX: number;
    origStart: number;
    origEnd: number;
    moved: boolean;
  } | null>(null);
  const [isPanning, setIsPanning] = useState(false);
  // 光标在图表容器内的像素坐标，用于悬浮 tooltip 与十字准线定位。
  const [cursorPos, setCursorPos] = useState<{ x: number; y: number } | null>(null);
  const [pausedInternal, setPausedInternal] = useState(false);
  const [compareOn, setCompareOn] = useState(false);
  const frozenPointsRef = useRef<TimeSeriesPoint[] | null>(null);
  // 联动缩放范围与暂停标志（同组联动）。
  const syncRange = useChartSyncRange(syncGroup);
  const syncPaused = useChartSyncPaused(syncGroup);
  const isPaused = paused || pausedInternal || syncPaused;

  useEffect(() => {
    const el = chartBoxRef.current;
    if (!el || typeof ResizeObserver === "undefined") return;
    const update = () => {
      const w = Math.round(el.clientWidth);
      if (w > 200) setChartWidth(w);
    };
    update();
    const ro = new ResizeObserver(update);
    ro.observe(el);
    return () => ro.disconnect();
  }, [points.length]);

  useEffect(() => {
    setHiddenSeries({});
    setHoverIdx(null);
    setZoomRange(null);
    setPreset(defaultPresetId);
    if (syncGroup) {
      setChartSyncRange(syncGroup, null);
      setChartSyncTs(syncGroup, null);
    }
  }, [resetKey, defaultPresetId, syncGroup]);

  // 同组缩放联动：读取同组发布的缩放范围并应用（null 表示恢复默认 preset）。
  useEffect(() => {
    if (!syncGroup) return;
    setZoomRange(syncRange);
    setPreset(syncRange === null ? defaultPresetId : null);
  }, [syncGroup, syncRange, defaultPresetId]);

  // 暂停快照隔离：暂停时冻结当前 points；恢复后清空快照，跟随最新 live 数据。
  useEffect(() => {
    if (isPaused) {
      if (frozenPointsRef.current === null) frozenPointsRef.current = points;
    } else {
      frozenPointsRef.current = null;
    }
  }, [isPaused, points]);
  const displayPoints = isPaused && frozenPointsRef.current !== null ? frozenPointsRef.current : points;

  const publishZoomRange = (range: [number, number] | null) => {
    setZoomRange(range);
    if (syncGroup) setChartSyncRange(syncGroup, range);
  };

  const togglePause = () => {
    const next = !isPaused;
    setPausedInternal(next);
    if (syncGroup) setChartSyncPaused(syncGroup, next);
  };

  const activeSeries = useMemo(() => {
    const hasManual = Object.keys(hiddenSeries).length > 0;
    return series.filter((s, idx) => {
      if (hasManual) return !hiddenSeries[s.key];
      if (defaultMaxActiveSeries && idx >= defaultMaxActiveSeries) return false;
      return true;
    });
  }, [series, hiddenSeries, defaultMaxActiveSeries]);

  const toggleSeries = (key: string) => {
    setHiddenSeries((prev) => {
      const hasManual = Object.keys(prev).length > 0;
      const next: Record<string, boolean> = hasManual ? { ...prev } : {};
      if (!hasManual && defaultMaxActiveSeries) {
        series.forEach((s, idx) => {
          if (idx >= defaultMaxActiveSeries) next[s.key] = true;
        });
      }
      const willHide = !next[key];
      // 至少保留一条可见序列，否则图表无意义
      if (willHide && series.filter((s) => !next[s.key]).length <= 1) return prev;
      next[key] = willHide;
      return next;
    });
  };

  const totalPts = displayPoints.length;
  const latestTS = totalPts > 0 ? displayPoints[totalPts - 1].ts : 0;

  const [domainStart, domainEnd] = useMemo(
    () => computeDomain(latestTS, preset, presets, zoomRange, minSpanSec, maxSpanSec),
    [latestTS, preset, presets, zoomRange, minSpanSec, maxSpanSec]
  );

  const visiblePoints = useMemo(() => {
    if (totalPts === 0) return [];
    let firstIn = displayPoints.findIndex((p) => p.ts >= domainStart);
    if (firstIn < 0) firstIn = totalPts - 1;
    else if (firstIn > 0) firstIn -= 1;
    let lastIn = totalPts - 1;
    while (lastIn > firstIn && displayPoints[lastIn].ts > domainEnd) lastIn--;
    return displayPoints.slice(firstIn, lastIn + 1);
  }, [displayPoints, totalPts, domainStart, domainEnd]);

  const domainSpan = Math.max(1, domainEnd - domainStart);

  // 按粒度与聚合模式分桶（同时产出 avgValues 与 maxValues，便于间歇突发曲线对比均/峰）
  const { points: renderPoints, bucketSec } = useMemo(() => {
    const keys = series.map((s) => s.key);
    const sec = resolveBucketSec(granularity, visiblePoints, domainSpan, aggMode);
    return bucketAggregatePoints(visiblePoints, keys, { bucketSec: sec, aggMode });
  }, [visiblePoints, series, granularity, domainSpan, aggMode]);

  const windowStats = useMemo(
    () => computeWindowSeriesStats(renderPoints, series.map((s) => s.key)),
    [renderPoints, series]
  );

  // 对比上一周期：previous 等长窗口（ts 前移一个窗口宽度，与当前逐点同相对时间对齐）。
  const comparePoints = useMemo(
    () => (compareOn ? buildPreviousWindow(displayPoints) : []),
    [compareOn, displayPoints]
  );

  const showDateInTicks = domainSpan > 10 * 3600;
  const showSecInTicks = domainSpan <= 2 * 3600;
  const canZoomOut = totalPts > 0 && domainSpan < maxSpanSec;
  const canReset = preset !== defaultPresetId || zoomRange !== null;
  const largestPresetId = presets[presets.length - 1]?.id ?? defaultPresetId;

  // 联动悬停：读取同组图表发布的悬停时间戳，高亮本图最近采样点
  const syncTS = useChartSync(syncGroup);
  useEffect(() => {
    if (!syncGroup || renderPoints.length === 0) return;
    if (syncTS === null) {
      setHoverIdx(null);
      return;
    }
    const idx = findNearestIndexByTS(renderPoints, syncTS);
    if (idx >= 0) setHoverIdx(idx);
  }, [syncGroup, syncTS, renderPoints]);

  const zoomAround = (factor: number, anchorRatio = 0.5) => {
    if (totalPts === 0) return;
    const nextSpan = Math.round(domainSpan * factor);
    if (nextSpan >= maxSpanSec) {
      publishZoomRange(null);
      setPreset(largestPresetId);
      return;
    }
    const clampedSpan = Math.max(minSpanSec, nextSpan);
    const anchor = domainStart + domainSpan * Math.max(0, Math.min(1, anchorRatio));
    let newStart = Math.round(anchor - clampedSpan * anchorRatio);
    let newEnd = newStart + clampedSpan;
    const minAllowed = latestTS - maxSpanSec;
    if (newEnd > latestTS) {
      newStart -= newEnd - latestTS;
      newEnd = latestTS;
    }
    if (newStart < minAllowed) {
      newEnd += minAllowed - newStart;
      newStart = minAllowed;
    }
    setPreset(null);
    publishZoomRange([newStart, Math.min(latestTS, newEnd)]);
  };

  useEffect(() => {
    const svg = svgRef.current;
    if (!svg || totalPts === 0) return;
    const onWheel = (e: WheelEvent) => {
      e.preventDefault();
      const ctm = svg.getScreenCTM();
      let relX = chartWidth / 2;
      if (ctm) {
        const pt = svg.createSVGPoint();
        pt.x = e.clientX;
        pt.y = e.clientY;
        relX = pt.matrixTransform(ctm.inverse()).x;
      }
      const padL = 48;
      const innerW = Math.max(1, chartWidth - padL - 20);
      const anchorRatio = Math.max(0, Math.min(1, (relX - padL) / innerW));
      zoomAround(e.deltaY < 0 ? 0.65 : 1.5, anchorRatio);
    };
    svg.addEventListener("wheel", onWheel, { passive: false });
    return () => svg.removeEventListener("wheel", onWheel);
  });

  const chart: ChartGeometry = useMemo(() => {
    const W = chartWidth;
    const H = height;
    const padL = 48;
    const padR = 20;
    const padT = 16;
    const padB = 28;
    const innerW = Math.max(1, W - padL - padR);
    const innerH = Math.max(1, H - padT - padB);

    let minV = Infinity;
    let maxV = -Infinity;
    for (const snap of renderPoints) {
      for (const s of activeSeries) {
        const val = snap.values[s.key];
        if (val !== undefined && Number.isFinite(val)) {
          if (val < minV) minV = val;
          if (val > maxV) maxV = val;
        }
        if (aggMode === "both") {
          const mx = snap.maxValues?.[s.key];
          if (mx !== undefined && Number.isFinite(mx)) {
            if (mx < minV) minV = mx;
            if (mx > maxV) maxV = mx;
          }
        }
      }
    }

    if (yMinFixed !== undefined && yMaxFixed !== undefined) {
      minV = yMinFixed;
      maxV = yMaxFixed;
    } else if (!Number.isFinite(minV) || !Number.isFinite(maxV)) {
      minV = yMinFixed ?? 0;
      maxV = yMaxFixed ?? 100;
    } else {
      minV = yMinFixed !== undefined ? yMinFixed : Math.max(0, Math.floor((minV - yStep * 0.8) / yStep) * yStep);
      // Y 轴上限量化到整洁档位（niceCeil）：数据在档位内小幅波动时坐标轴保持不变，
      // 避免每次采样刷新都按比例重缩放导致折线整体上下抖动。
      maxV = yMaxFixed !== undefined ? yMaxFixed : niceCeil(maxV);
      if (maxV <= minV) maxV = minV + Math.max(10, yStep * 2);
    }

    const xOfTS = (ts: number) => {
      const clampedTS = Math.max(domainStart, Math.min(domainEnd, ts));
      return padL + ((clampedTS - domainStart) / domainSpan) * innerW;
    };
    const yOf = (val: number) => {
      const clamped = Math.max(minV, Math.min(maxV, val));
      return padT + innerH - ((clamped - minV) / (maxV - minV)) * innerH;
    };

    // 断线处理：相邻点间隔 > 3x 中位采样间隔或值为 null/NaN 时断开，不跨越离线缺口连线
    const lines: ChartLineGeometry[] = activeSeries.map((s) => {
      const pts: ChartPointGeometry[] = renderPoints.map((snap, idx) => {
        const val = snap.values[s.key];
        const valid = val !== undefined && Number.isFinite(val);
        return { idx, x: xOfTS(snap.ts), y: valid ? yOf(val as number) : 0, valid };
      });
      const segs = splitSegmentsAtGaps(
        renderPoints.map((snap, idx) => ({
          ts: snap.ts,
          value: snap.values[s.key],
          idx,
          gapBefore: snap.gapBefore || Boolean(snap.gapBeforeKeys?.[s.key]),
        }))
      );
      const d = segs
        .map((seg) =>
          seg
            .map((p, i) => `${i === 0 ? "M" : "L"} ${xOfTS(p.ts).toFixed(1)} ${yOf(p.value as number).toFixed(1)}`)
            .join(" ")
        )
        .join(" ");
      const single =
        segs.length === 1 && segs[0].length === 1
          ? { x: xOfTS(segs[0][0].ts), y: yOf(segs[0][0].value as number) }
          : null;
      let maxD: string | undefined;
      if (aggMode === "both" && bucketSec > 0) {
        const maxSegs = splitSegmentsAtGaps(
          renderPoints.map((snap, idx) => ({
            ts: snap.ts,
            value: snap.maxValues?.[s.key],
            idx,
            gapBefore: snap.gapBefore || Boolean(snap.gapBeforeKeys?.[s.key]),
          }))
        );
        const rawMaxD = maxSegs
          .map((seg) =>
            seg
              .map((p, i) => `${i === 0 ? "M" : "L"} ${xOfTS(p.ts).toFixed(1)} ${yOf(p.value as number).toFixed(1)}`)
              .join(" ")
          )
          .join(" ");
        if (rawMaxD) maxD = rawMaxD;
      }
      let cmpD: string | undefined;
      if (comparePoints.length > 0) {
        const cmpSegs = splitSegmentsAtGaps(
          comparePoints.map((cp, idx) => ({
            ts: cp.ts,
            value: cp.values[s.key],
            idx,
          }))
        );
        const rawCmpD = cmpSegs
          .map((seg) =>
            seg
              .map((p, i) => `${i === 0 ? "M" : "L"} ${xOfTS(p.ts).toFixed(1)} ${yOf(p.value as number).toFixed(1)}`)
              .join(" ")
          )
          .join(" ");
        if (rawCmpD) cmpD = rawCmpD;
      }
      return { key: s.key, label: s.label, color: s.color, d, maxD, cmpD, pts, single };
    });

    // 刻度对齐到 yStep 整数倍：域边界变化时刻度值保持整齐，网格线不随数据漂移
    const yTicks = computeYStepTicks(minV, maxV, yStep).map((v) => ({ v, y: yOf(v) }));

    const xTicks = Array.from({ length: 5 }, (_, i) => {
      const ts = Math.round(domainStart + (domainSpan * i) / 4);
      return {
        x: xOfTS(ts),
        label: formatChartClock(ts, showDateInTicks, showSecInTicks),
      };
    });

    return { W, H, padL, padR, padT, padB, innerW, innerH, lines, yTicks, xTicks, xOfTS, minV, maxV };
  }, [
    renderPoints,
    activeSeries,
    chartWidth,
    height,
    domainStart,
    domainEnd,
    domainSpan,
    showDateInTicks,
    showSecInTicks,
    yMinFixed,
    yMaxFixed,
    yStep,
    aggMode,
    bucketSec,
    comparePoints,
  ]);

  const hoveredSnap = hoverIdx !== null && renderPoints[hoverIdx] ? renderPoints[hoverIdx] : null;
  const hoverTS = hoverIdx !== null ? renderPoints[hoverIdx]?.ts ?? null : null;
  const hoverPrevSnap = useMemo(() => {
    if (!hoveredSnap) return null;
    const i = findNearestIndexByTS(displayPoints, hoveredSnap.ts);
    return i >= 0 ? comparePoints[i] ?? null : null;
  }, [hoveredSnap, displayPoints, comparePoints]);
  const defaultPresetLabel = presets.find((p) => p.id === defaultPresetId)?.label ?? defaultPresetId;

  const exportCsv = () => {
    if (visiblePoints.length === 0) return;
    const keys = activeSeries.map((s) => s.key);
    const header = ["time", ...keys].join(",");
    const rows = visiblePoints.map((p) =>
      [new Date(p.ts * 1000).toISOString(), ...keys.map((k) => (p.values[k] ?? ""))].join(",")
    );
    const blob = new Blob([[header, ...rows].join("\n")], { type: "text/csv;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `${title.replace(/[^\w\u4e00-\u9fff]+/g, "_")}_${Math.round(domainStart)}-${Math.round(domainEnd)}.csv`;
    a.click();
    URL.revokeObjectURL(url);
  };

  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 pb-2.5">
        <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
          {icon}
          <span>{title}</span>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {hoveredSnap && (
            <span className="text-xs text-zinc-300 tabular-nums">
              {formatChartClock(hoveredSnap.ts, showDateInTicks, true)}
            </span>
          )}
          <button
            type="button"
            onClick={togglePause}
            title={isPaused ? "恢复实时刷新" : "暂停实时刷新（冻结当前视窗）"}
            className={clsx(
              "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-0.5 text-xs transition-colors",
              isPaused
                ? "border-amber-500/40 bg-amber-500/10 text-amber-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
            )}
          >
            {isPaused ? "恢复" : "暂停"}
          </button>
          {enableCompareToggle && (
            <button
              type="button"
              onClick={() => setCompareOn((v) => !v)}
              title="叠加上一周期等长窗口（虚线）并显示差值"
              className={clsx(
                "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-0.5 text-xs transition-colors",
                compareOn
                  ? "border-sky-500/40 bg-sky-500/10 text-sky-300"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              对比上一周期
            </button>
          )}
          {isPaused && (
            <span className="inline-flex items-center gap-1 rounded-md border border-amber-500/40 bg-amber-500/10 px-2 py-0.5 text-[11px] text-amber-300">
              已暂停
              <button
                type="button"
                onClick={togglePause}
                className="rounded bg-amber-500/20 px-1.5 py-px text-[11px] text-amber-200 hover:bg-amber-500/30"
              >
                恢复
              </button>
            </span>
          )}
          <div className="inline-flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5" title="时间桶聚合：均值 / 峰值 / 均+峰（虚线为峰值包络）">
            {(
              [
                { id: "avg", label: "均值" },
                { id: "max", label: "峰值" },
                { id: "both", label: "均+峰" },
              ] as const
            ).map((m) => (
              <button
                key={m.id}
                type="button"
                onClick={() => setAggMode(m.id)}
                className={clsx(
                  "rounded px-1.5 py-0.5 text-xs transition-colors",
                  aggMode === m.id
                    ? "bg-amber-500/20 text-amber-200"
                    : "text-zinc-400 hover:text-zinc-200"
                )}
              >
                {m.label}
              </button>
            ))}
          </div>
          <div className="inline-flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5" title="采样聚合粒度">
            {(
              [
                { id: "auto", label: bucketSec > 0 && granularity === "auto" ? `自动·${formatBucketLabel(bucketSec)}` : "自动" },
                { id: 60, label: "1m" },
                { id: 300, label: "5m" },
                { id: 900, label: "15m" },
                { id: "raw", label: "原始" },
              ] as const
            ).map((g) => (
              <button
                key={String(g.id)}
                type="button"
                onClick={() => setGranularity(g.id)}
                className={clsx(
                  "rounded px-1.5 py-0.5 text-xs transition-colors",
                  granularity === g.id
                    ? "bg-zinc-800 text-zinc-100"
                    : "text-zinc-400 hover:text-zinc-200"
                )}
              >
                {g.label}
              </button>
            ))}
          </div>
          <div className="inline-flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5">
            {presets.map((r) => (
              <button
                key={r.id}
                type="button"
                onClick={() => {
                  setPreset(r.id);
                  setZoomRange(null);
                }}
                className={clsx(
                  "rounded px-1.5 py-0.5 text-[13px] transition-colors",
                  preset === r.id
                    ? "bg-blue-500/20 text-blue-200"
                    : "text-zinc-400 hover:text-zinc-200"
                )}
              >
                {r.label}
              </button>
            ))}
          </div>
          <div className="inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 p-0.5">
            <button
              type="button"
              disabled={totalPts === 0 || domainSpan <= minSpanSec}
              onClick={() => zoomAround(0.65)}
              title="放大时间轴"
              className="bp-btn rounded p-1 text-zinc-300 hover:bg-zinc-800 disabled:opacity-35"
            >
              <ZoomIn className="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              disabled={!canZoomOut}
              onClick={() => zoomAround(1.5)}
              title="缩小时间轴"
              className="bp-btn rounded p-1 text-zinc-300 hover:bg-zinc-800 disabled:opacity-35"
            >
              <ZoomOut className="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              disabled={!canReset}
              onClick={() => {
                publishZoomRange(null);
                setPreset(defaultPresetId);
                if (syncGroup) setChartSyncTs(syncGroup, null);
              }}
              title={`重置为近 ${defaultPresetLabel}（或双击图表）`}
              className="bp-btn rounded p-1 text-zinc-300 hover:bg-zinc-800 disabled:opacity-35"
            >
              <RotateCcw className="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              disabled={visiblePoints.length === 0}
              onClick={exportCsv}
              title="导出当前视窗数据为 CSV"
              className="bp-btn rounded p-1 text-zinc-300 hover:bg-zinc-800 disabled:opacity-35"
            >
              <Download className="h-3.5 w-3.5" />
            </button>
          </div>
        </div>
      </div>

      {points.length === 0 || series.length === 0 ? (
        <div className="py-12 text-center text-xs text-zinc-500">{emptyText}</div>
      ) : (
        <>
          <div ref={chartBoxRef} className="relative">
            <svg
              ref={svgRef}
              viewBox={`0 0 ${chart.W} ${chart.H}`}
              style={{ height: `${height}px` }}
              className={clsx(
                "w-full select-none",
                canZoomOut ? (isPanning ? "cursor-grabbing" : "cursor-grab") : "cursor-crosshair"
              )}
              onMouseLeave={() => {
                setHoverIdx(null);
                setCursorPos(null);
                if (syncGroup) setChartSyncTs(syncGroup, null);
                dragPanRef.current = null;
                setIsPanning(false);
              }}
              onPointerDown={(e) => {
                if (!canZoomOut || e.button !== 0) return;
                e.currentTarget.setPointerCapture(e.pointerId);
                dragPanRef.current = {
                  startX: e.clientX,
                  origStart: domainStart,
                  origEnd: domainEnd,
                  moved: false,
                };
                setIsPanning(true);
              }}
              onPointerUp={() => {
                dragPanRef.current = null;
                setIsPanning(false);
              }}
              onPointerCancel={() => {
                dragPanRef.current = null;
                setIsPanning(false);
              }}
              onMouseMove={(e) => {
                if (renderPoints.length === 0) return;
                const drag = dragPanRef.current;
                if (drag) {
                  setPreset(null);
                  const dx = e.clientX - drag.startX;
                  if (Math.abs(dx) > 3) drag.moved = true;
                  const span = drag.origEnd - drag.origStart;
                  const dt = Math.round((-dx / Math.max(1, chart.innerW)) * span);
                  setZoomRange([drag.origStart + dt, drag.origEnd + dt]);
                  return;
                }
                const svg = e.currentTarget;
                const ctm = svg.getScreenCTM();
                let relX: number;
                if (ctm) {
                  const pt = svg.createSVGPoint();
                  pt.x = e.clientX;
                  pt.y = e.clientY;
                  relX = pt.matrixTransform(ctm.inverse()).x;
                } else {
                  const rect = svg.getBoundingClientRect();
                  relX = ((e.clientX - rect.left) / rect.width) * chart.W;
                }
                const clamped = Math.max(chart.padL, Math.min(chart.W - chart.padR, relX));
                const targetTS = domainStart + ((clamped - chart.padL) / chart.innerW) * domainSpan;
                const idx = findNearestIndexByTS(renderPoints, targetTS);
                const rect = e.currentTarget.getBoundingClientRect();
                setCursorPos({ x: e.clientX - rect.left, y: e.clientY - rect.top });
                if (idx < 0) return;
                setHoverIdx(idx);
                if (syncGroup) setChartSyncTs(syncGroup, renderPoints[idx].ts);
              }}
              onDoubleClick={() => {
                setZoomRange(null);
                setPreset(defaultPresetId);
              }}
            >
              <StaticLayer chart={chart} formatYTick={formatYTick} />
              <HoverOverlay
                chart={chart}
                hoverTS={hoverTS}
                hoverIdx={hoverIdx}
                cursorY={cursorPos && !isPanning ? cursorPos.y : null}
                formatYTick={formatYTick}
              />
            </svg>

            {/* 跟随光标的悬浮 tooltip（Grafana 风格） */}
            <HoverTooltip
              snap={isPanning ? null : hoveredSnap}
              cursorPos={cursorPos}
              chartWidth={chartWidth}
              showDate={showDateInTicks}
              series={activeSeries}
              formatValue={formatValue}
              aggMode={aggMode}
              bucketSec={bucketSec}
              compareOn={compareOn}
              prevSnap={hoverPrevSnap}
            />
          </div>

          {/* Interactive series toggles */}
          <div className="mt-3 flex flex-wrap gap-1.5">
            {series.map((s) => {
              const active = activeSeries.some((a) => a.key === s.key);
              const st = windowStats[s.key];
              return (
                <button
                  key={s.key}
                  type="button"
                  onClick={() => toggleSeries(s.key)}
                  className={clsx(
                    "bp-btn inline-flex items-center gap-1.5 rounded-md border px-2 py-1 text-[13px] transition-colors",
                    active
                      ? "border-zinc-700 bg-zinc-800/80 text-zinc-200"
                      : "border-zinc-800/80 bg-zinc-950/50 text-zinc-500 hover:text-zinc-300"
                  )}
                >
                  <span
                    className="inline-block h-2 w-2 rounded-full"
                    style={{ backgroundColor: active ? s.color : "#52525b" }}
                  />
                  <span>{s.label}</span>
                  {active && st && (
                    <span className="ml-0.5 font-mono text-[11px] text-zinc-400 tabular-nums">
                      均 {formatValue(st.avg)} · 峰 {formatValue(st.max)}
                    </span>
                  )}
                </button>
              );
            })}
          </div>
        </>
      )}
    </section>
  );
}

export const TimeSeriesChart = memo(TimeSeriesChartBase);