import { memo, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import { RotateCcw, ZoomIn, ZoomOut } from "lucide-react";
import {
  CHART_RANGE_PRESETS,
  DEFAULT_CHART_PRESET,
  MAX_CHART_SPAN_SEC,
  HOST_METRIC_PRESETS,
  HOST_METRIC_SPAN_SEC,
  MIN_CHART_SPAN_SEC,
  computeTimeDomain,
  findNearestIndexByTS,
  formatChartClock,
  type ChartRangePreset,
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
import { setChartSyncTs, setChartSyncPaused, setChartSyncRange, useChartSync, useChartSyncPaused, useChartSyncRange } from "../utils/chartSync";
import { buildPreviousWindow, type WindowPoint } from "../utils/chartCompare";

export interface ChartSeriesSpec {
  key: string;
  label: string;
  color: string;
}

export interface ChartDataPoint {
  ts: number;
  values: Record<string, number>;
  extra?: string;
}

interface MultiLineChartProps {
  title: string;
  subtitle?: string;
  series: ChartSeriesSpec[];
  data: ChartDataPoint[];
  formatValue: (v: number) => string;
  minY?: number;
  maxY?: number;
  height?: number;
  showWeek?: boolean;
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
  /** 断线分段后的完整 path d；可能为多个子路径拼接 */
  d: string;
  /** 双显模式（均+峰）下峰值包络虚线 path d */
  maxD?: string;
  /** 对比上一周期：previous 窗口等宽虚线 path d */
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
  yTicks: Array<{ y: number; v: number }>;
  xTicks: Array<{ x: number; label: string }>;
  lines: ChartLineGeometry[];
  xOfTS: (ts: number) => number;
}

/** 静态层：网格、坐标轴刻度与折线。仅在 chart 几何（数据/宽度/域）变化时重渲染，
 * 悬停触发的父组件重渲染会被 memo 跳过，不重建路径。 */
const StaticLayer = memo(function StaticLayer({
  chart,
  formatValue,
}: {
  chart: ChartGeometry;
  formatValue: (v: number) => string;
}) {
  return (
    <>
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
            className="fill-zinc-500 text-[10px] tabular-nums"
          >
            {formatValue(t.v)}
          </text>
        </g>
      ))}

      {chart.xTicks.map((t, i) => (
        <text
          key={i}
          x={t.x}
          y={chart.H - 6}
          textAnchor={i === 0 ? "start" : i === chart.xTicks.length - 1 ? "end" : "middle"}
          className="fill-zinc-500 text-[10px] tabular-nums"
        >
          {t.label}
        </text>
      ))}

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

/** 悬停层：十字线与命中点，元素少，随鼠标移动单独重渲染。 */
function HoverOverlay({
  chart,
  hoverTS,
  hoverIdx,
}: {
  chart: ChartGeometry;
  hoverTS: number | null;
  hoverIdx: number | null;
}) {
  if (hoverTS === null || hoverIdx === null) return null;
  const x = chart.xOfTS(hoverTS);
  return (
    <g>
      <line x1={x} y1={chart.padT} x2={x} y2={chart.H - chart.padB} stroke="#52525b" strokeWidth={1} />
      {chart.lines.map((line) => {
        const p = line.pts[hoverIdx];
        if (!p || !p.valid) return null;
        return (
          <circle
            key={line.key}
            cx={p.x}
            cy={p.y}
            r={3.5}
            fill={line.color}
            stroke="#09090b"
            strokeWidth={1.5}
          />
        );
      })}
    </g>
  );
}

/** 头部悬停读数行（含桶均值/峰值）。 */
const HoverReadout = memo(function HoverReadout({
  snap,
  series,
  showDate,
  formatValue,
  aggMode,
  bucketSec,
  compareOn,
  prevSnap,
}: {
  snap: AggregatedPoint<{ ts: number; values: Record<string, number | undefined>; extra?: string }> | null;
  series: ChartSeriesSpec[];
  showDate: boolean;
  formatValue: (v: number) => string;
  aggMode: ChartAggMode;
  bucketSec: number;
  compareOn: boolean;
  prevSnap: WindowPoint | null;
}) {
  if (!snap) return null;
  const bucketed = bucketSec > 0 && Boolean(snap.maxValues);
  return (
    <div className="mt-1 flex flex-wrap items-center gap-3 text-[13px] tabular-nums">
      <span className="text-zinc-500">{formatChartClock(snap.ts, showDate, true)}</span>
      {bucketed && (
        <span className="rounded bg-zinc-800/80 px-1 py-px text-[11px] text-zinc-300">
          {formatBucketLabel(bucketSec)} 桶
        </span>
      )}
      {series.map((s) => {
        const avgVal = snap.avgValues?.[s.key];
        const maxVal = snap.maxValues?.[s.key];
        const prevVal = compareOn && prevSnap ? prevSnap.values[s.key] : undefined;
        const curVal = snap.values[s.key];
        const delta = curVal !== undefined && prevVal !== undefined ? curVal - prevVal : null;
        return (
          <span key={s.key} className="inline-flex items-center gap-1.5 text-zinc-200">
            <span className="h-2 w-2 rounded-full" style={{ backgroundColor: s.color }} />
            <span className="text-zinc-400">{s.label}:</span>
            {bucketed && avgVal !== undefined && maxVal !== undefined ? (
              aggMode === "max" ? (
                <strong className="font-mono">
                  峰 {formatValue(maxVal)}
                  <span className="ml-1 font-normal text-zinc-400">(均 {formatValue(avgVal)})</span>
                </strong>
              ) : (
                <strong className="font-mono">
                  均 {formatValue(avgVal)}
                  <span className="ml-1 font-normal text-amber-300/90">(峰 {formatValue(maxVal)})</span>
                </strong>
              )
            ) : (
              <strong className="font-mono">{formatValue(snap.values[s.key] ?? 0)}</strong>
            )}
            {delta !== null && (
              <span className={clsx("font-mono text-[11px]", delta >= 0 ? "text-rose-300" : "text-emerald-300")}>
                Δ {delta >= 0 ? "+" : ""}
                {formatValue(delta)}
              </span>
            )}
          </span>
        );
      })}
      {snap.extra && <span className="text-zinc-400">{snap.extra}</span>}
    </div>
  );
});

function MultiLineChartBase({
  title,
  subtitle,
  series,
  data,
  formatValue,
  minY = 0,
  maxY,
  height = 220,
  showWeek = false,
  syncGroup,
  defaultAggMode = "avg",
  defaultGranularity = "auto",
  paused = false,
  enableCompareToggle = false,
}: MultiLineChartProps) {
  const boxRef = useRef<HTMLDivElement | null>(null);
  const svgRef = useRef<SVGSVGElement | null>(null);
  const [chartWidth, setChartWidth] = useState(920);
  const [hidden, setHidden] = useState<Record<string, boolean>>({});
  const [hoverIdx, setHoverIdx] = useState<number | null>(null);
  const [customRange, setCustomRange] = useState<[number, number] | null>(null);
  const [preset, setPreset] = useState<ChartRangePreset | null>(DEFAULT_CHART_PRESET);
  const [aggMode, setAggMode] = useState<ChartAggMode>(defaultAggMode);
  const [granularity, setGranularity] = useState<ChartBucketGranularity>(defaultGranularity);
  const [isPanning, setIsPanning] = useState(false);
  const dragPanRef = useRef<{
    startX: number;
    origStart: number;
    origEnd: number;
  } | null>(null);
  const [pausedInternal, setPausedInternal] = useState(false);
  const [compareOn, setCompareOn] = useState(false);
  const frozenDataRef = useRef<ChartDataPoint[] | null>(null);
  const syncRange = useChartSyncRange(syncGroup);
  const syncPaused = useChartSyncPaused(syncGroup);
  const isPaused = paused || pausedInternal || syncPaused;

  useEffect(() => {
    if (!syncGroup) return;
    setCustomRange(syncRange);
    setPreset(syncRange === null ? DEFAULT_CHART_PRESET : null);
  }, [syncGroup, syncRange]);

  useEffect(() => {
    if (isPaused) {
      if (frozenDataRef.current === null) frozenDataRef.current = data;
    } else {
      frozenDataRef.current = null;
    }
  }, [isPaused, data]);
  const displayData = isPaused && frozenDataRef.current !== null ? frozenDataRef.current : data;

  const publishCustomRange = (range: [number, number] | null) => {
    setCustomRange(range);
    if (syncGroup) setChartSyncRange(syncGroup, range);
  };

  const togglePause = () => {
    const next = !isPaused;
    setPausedInternal(next);
    if (syncGroup) setChartSyncPaused(syncGroup, next);
  };

  useEffect(() => {
    const el = boxRef.current;
    if (!el || typeof ResizeObserver === "undefined") return;
    const update = () => {
      const w = Math.round(el.clientWidth);
      if (w > 220) setChartWidth(w);
    };
    update();
    const ro = new ResizeObserver(update);
    ro.observe(el);
    return () => ro.disconnect();
  }, [data.length]);

  const maxSpan = showWeek ? HOST_METRIC_SPAN_SEC : MAX_CHART_SPAN_SEC;
  const totalPts = displayData.length;
  const latestTS = totalPts > 0 ? displayData[totalPts - 1].ts : 0;

  const [domainStart, domainEnd] = useMemo(
    () => computeTimeDomain(latestTS, preset, customRange, maxSpan),
    [latestTS, preset, customRange, maxSpan]
  );

  const visibleData = useMemo(() => {
    if (totalPts === 0) return [];
    // Include one boundary sample just before domainStart so lines enter cleanly from left edge.
    let firstIn = displayData.findIndex((p) => p.ts >= domainStart);
    if (firstIn < 0) firstIn = totalPts - 1;
    else if (firstIn > 0) firstIn -= 1;
    let lastIn = totalPts - 1;
    while (lastIn > firstIn && displayData[lastIn].ts > domainEnd) lastIn--;
    return displayData.slice(firstIn, lastIn + 1);
  }, [displayData, totalPts, domainStart, domainEnd]);

  const domainSpan = Math.max(1, domainEnd - domainStart);

  // 按粒度与聚合模式分桶（同时产出 avgValues 与 maxValues，便于对比均值/峰值）
  const { points: renderData, bucketSec } = useMemo(() => {
    const keys = series.map((s) => s.key);
    const sec = resolveBucketSec(granularity, visibleData, domainSpan, aggMode);
    return bucketAggregatePoints(visibleData, keys, { bucketSec: sec, aggMode });
  }, [visibleData, series, granularity, domainSpan, aggMode]);

  const windowStats = useMemo(
    () => computeWindowSeriesStats(renderData, series.map((s) => s.key)),
    [renderData, series]
  );

  // 对比上一周期：previous 等长窗口（ts 前移一个窗口宽度，与当前逐点同相对时间对齐）。
  const comparePoints = useMemo(
    () => (compareOn ? buildPreviousWindow(displayData) : []),
    [compareOn, displayData]
  );

  const showDateInTicks = domainSpan > 10 * 3600;
  const showSecInTicks = domainSpan <= 2 * 3600;
  const canZoomOut = totalPts > 0 && domainSpan < maxSpan;
  const canZoomIn = totalPts > 0 && domainSpan > MIN_CHART_SPAN_SEC;
  const canReset = preset !== DEFAULT_CHART_PRESET || customRange !== null;

  const activeSeries = useMemo(
    () => series.filter((s) => !hidden[s.key]),
    [series, hidden]
  );

  // 联动悬停：读取同组图表发布的悬停时间戳，高亮本图最近采样点
  const syncTS = useChartSync(syncGroup);
  useEffect(() => {
    if (!syncGroup || renderData.length === 0) return;
    if (syncTS === null) {
      setHoverIdx(null);
      return;
    }
    const idx = findNearestIndexByTS(renderData, syncTS);
    if (idx >= 0) setHoverIdx(idx);
  }, [syncGroup, syncTS, renderData]);

  const applyZoom = (factor: number, anchorRatio = 0.5) => {
    if (totalPts === 0) return;
    const nextSpan = Math.round(domainSpan * factor);
    if (nextSpan >= maxSpan) {
      publishCustomRange(null);
      setPreset(showWeek ? "7d" : "24h");
      return;
    }
    const clampedSpan = Math.max(MIN_CHART_SPAN_SEC, nextSpan);
    const anchor = domainStart + domainSpan * Math.max(0, Math.min(1, anchorRatio));
    let nextS = Math.round(anchor - clampedSpan * anchorRatio);
    let nextE = nextS + clampedSpan;
    const minAllowed = latestTS - maxSpan;
    if (nextE > latestTS) {
      nextS -= nextE - latestTS;
      nextE = latestTS;
    }
    if (nextS < minAllowed) {
      nextE += minAllowed - nextS;
      nextS = minAllowed;
    }
    setPreset(null);
    publishCustomRange([nextS, Math.min(latestTS, nextE)]);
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
      const padL = 64;
      const innerW = Math.max(1, chartWidth - padL - 18);
      const plotRel = Math.max(0, Math.min(1, (relX - padL) / innerW));
      applyZoom(e.deltaY < 0 ? 0.65 : 1.5, plotRel);
    };
    svg.addEventListener("wheel", onWheel, { passive: false });
    return () => svg.removeEventListener("wheel", onWheel);
  });

  const chart: ChartGeometry = useMemo(() => {
    const W = Math.max(360, chartWidth);
    const H = height;
    const padL = 64;
    const padR = 18;
    const padT = 14;
    const padB = 26;
    const innerW = W - padL - padR;
    const innerH = H - padT - padB;

    let hi = maxY ?? 0;
    if (maxY === undefined) {
      for (const pt of renderData) {
        for (const s of activeSeries) {
          const v = pt.values[s.key];
          if (v !== undefined && Number.isFinite(v) && v > hi) hi = v;
          if (aggMode === "both") {
            const mx = pt.maxValues?.[s.key];
            if (mx !== undefined && Number.isFinite(mx) && mx > hi) hi = mx;
          }
        }
      }
      if (hi <= minY) hi = minY + 1024;
      // 量化到离散档位，避免每次采样刷新都按比例重缩放导致折线上下抖动
      else hi = niceCeil(hi * 1.15);
    }
    const lo = minY;
    const spanY = Math.max(1e-6, hi - lo);

    const xOfTS = (ts: number) => {
      const clampedTS = Math.max(domainStart, Math.min(domainEnd, ts));
      return padL + ((clampedTS - domainStart) / domainSpan) * innerW;
    };
    const yOf = (v: number) => {
      const ratio = Math.max(0, Math.min(1, (v - lo) / spanY));
      return padT + innerH - ratio * innerH;
    };

    const yTicks = computeYStepTicks(lo, hi, niceCeil(spanY / 4)).map((val) => ({
      y: yOf(val),
      v: val,
    }));

    const xTicks = Array.from({ length: 5 }, (_, i) => {
      const ts = Math.round(domainStart + (domainSpan * i) / 4);
      return {
        x: xOfTS(ts),
        label: formatChartClock(ts, showDateInTicks, showSecInTicks),
      };
    });

    // 断线处理：相邻点间隔 > 3x 中位采样间隔或值为 null/NaN 时断开，不跨越离线缺口连线
    const lines: ChartLineGeometry[] = activeSeries.map((s) => {
      const pts: ChartPointGeometry[] = renderData.map((snap, idx) => {
        const v = snap.values[s.key];
        const valid = v !== undefined && Number.isFinite(v);
        return { idx, x: xOfTS(snap.ts), y: valid ? yOf(v as number) : 0, valid };
      });
      const segs = splitSegmentsAtGaps(
        renderData.map((snap, idx) => ({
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
          renderData.map((snap, idx) => ({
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

    return { W, H, padL, padR, padT, padB, innerW, innerH, yTicks, xTicks, lines, xOfTS };
  }, [
    renderData,
    activeSeries,
    chartWidth,
    height,
    minY,
    maxY,
    domainStart,
    domainEnd,
    domainSpan,
    showDateInTicks,
    showSecInTicks,
    aggMode,
    bucketSec,
    comparePoints,
  ]);

  const hoveredSnap =
    hoverIdx !== null && renderData[hoverIdx]
      ? renderData[hoverIdx]
      : renderData[renderData.length - 1] ?? null;
  const hoverTS = hoverIdx !== null ? renderData[hoverIdx]?.ts ?? null : null;
  const hoverPrevSnap = useMemo(() => {
    if (!hoveredSnap) return null;
    const i = findNearestIndexByTS(displayData, hoveredSnap.ts);
    return i >= 0 ? comparePoints[i] ?? null : null;
  }, [hoveredSnap, displayData, comparePoints]);

  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
        <div>
          <div className="flex flex-wrap items-center gap-2 text-xs font-semibold text-zinc-200">
            <span>{title}</span>
            {subtitle && <span className="font-normal text-zinc-500">· {subtitle}</span>}
          </div>
          <HoverReadout
            snap={hoveredSnap}
            series={activeSeries}
            showDate={showDateInTicks}
            formatValue={formatValue}
            aggMode={aggMode}
            bucketSec={bucketSec}
            compareOn={compareOn}
            prevSnap={hoverPrevSnap}
          />
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          {series.map((s) => {
            const isHidden = Boolean(hidden[s.key]);
            const st = windowStats[s.key];
            return (
              <button
                key={s.key}
                type="button"
                onClick={() => {
                  setHidden((prev) => {
                    const willHide = !prev[s.key];
                    // 至少保留一条可见序列，否则图表无意义
                    if (willHide && activeSeries.length <= 1) return prev;
                    return { ...prev, [s.key]: willHide };
                  });
                }}
                className={clsx(
                  "bp-btn inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 text-[13px]",
                  isHidden
                    ? "border-zinc-800 bg-zinc-950 text-zinc-500"
                    : "border-zinc-700 bg-zinc-950 text-zinc-200"
                )}
              >
                <span
                  className="h-2 w-2 rounded-full"
                  style={{ backgroundColor: isHidden ? "#52525b" : s.color }}
                />
                <span>{s.label}</span>
                {!isHidden && st && (
                  <span className="font-mono text-[11px] text-zinc-400 tabular-nums">
                    均 {formatValue(st.avg)} · 峰 {formatValue(st.max)}
                  </span>
                )}
              </button>
            );
          })}

          <div className="inline-flex items-center rounded border border-zinc-800 bg-zinc-950 p-0.5" title="时间桶聚合：均值 / 峰值 / 均+峰（虚线为峰值包络）">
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

          <div className="inline-flex items-center rounded border border-zinc-800 bg-zinc-950 p-0.5" title="采样聚合粒度">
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

          <button
            type="button"
            onClick={togglePause}
            title={isPaused ? "恢复实时刷新" : "暂停实时刷新（冻结当前视窗）"}
            className={clsx(
              "bp-btn inline-flex items-center gap-1 rounded border px-2 py-0.5 text-xs transition-colors",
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
                "bp-btn inline-flex items-center gap-1 rounded border px-2 py-0.5 text-xs transition-colors",
                compareOn
                  ? "border-sky-500/40 bg-sky-500/10 text-sky-300"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              对比上一周期
            </button>
          )}
          {isPaused && (
            <span className="inline-flex items-center gap-1 rounded border border-amber-500/40 bg-amber-500/10 px-2 py-0.5 text-[11px] text-amber-300">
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

          <div className="ml-1 inline-flex items-center rounded border border-zinc-800 bg-zinc-950 p-0.5">
            {(showWeek ? HOST_METRIC_PRESETS : CHART_RANGE_PRESETS).map((r) => (
              <button
                key={r.id}
                type="button"
                onClick={() => {
                  setPreset(r.id);
                  setCustomRange(null);
                }}
                className={clsx(
                  "rounded px-1.5 py-0.5 text-xs transition-colors",
                  preset === r.id
                    ? "bg-blue-500/20 text-blue-200"
                    : "text-zinc-400 hover:text-zinc-200"
                )}
              >
                {r.label}
              </button>
            ))}
          </div>

          {totalPts > 0 && (
            <div className="ml-1 inline-flex items-center gap-1">
              <button
                type="button"
                disabled={!canZoomIn}
                onClick={() => applyZoom(0.65, 0.5)}
                title="放大时间范围"
                className="bp-btn rounded border border-zinc-800 bg-zinc-950 p-1 text-zinc-400 hover:text-zinc-200 disabled:opacity-35"
              >
                <ZoomIn className="h-3 w-3" />
              </button>
              <button
                type="button"
                disabled={!canZoomOut}
                onClick={() => applyZoom(1.5, 0.5)}
                title="缩小时间范围"
                className="bp-btn rounded border border-zinc-800 bg-zinc-950 p-1 text-zinc-400 hover:text-zinc-200 disabled:opacity-35"
              >
                <ZoomOut className="h-3 w-3" />
              </button>
              {canReset && (
                <button
                  type="button"
                  onClick={() => {
                    publishCustomRange(null);
                    setPreset(DEFAULT_CHART_PRESET);
                    if (syncGroup) setChartSyncTs(syncGroup, null);
                  }}
                  title="重置为近 15 分钟"
                  className="bp-btn rounded border border-zinc-800 bg-zinc-950 p-1 text-zinc-400 hover:text-zinc-200"
                >
                  <RotateCcw className="h-3 w-3" />
                </button>
              )}
            </div>
          )}
        </div>
      </div>

      <div ref={boxRef} className="w-full">
        {data.length < 2 ? (
          <div className="flex h-[150px] items-center justify-center rounded-lg border border-dashed border-zinc-800 bg-zinc-950/60 text-xs text-zinc-500">
            正在收集采样点（每 5 秒自动采样，即将绘制实时折线图）...
          </div>
        ) : (
          <svg
            ref={svgRef}
            viewBox={`0 0 ${chart.W} ${chart.H}`}
            className={clsx(
              "w-full select-none",
              isPanning ? "cursor-grabbing" : canZoomOut ? "cursor-grab" : "cursor-crosshair"
            )}
            style={{ height: `${height}px` }}
            onMouseLeave={() => {
              setHoverIdx(null);
              if (syncGroup) setChartSyncTs(syncGroup, null);
              dragPanRef.current = null;
              setIsPanning(false);
            }}
            onPointerDown={(e) => {
              if (!canZoomOut || e.button !== 0) return;
              dragPanRef.current = {
                startX: e.clientX,
                origStart: domainStart,
                origEnd: domainEnd,
              };
              setIsPanning(true);
            }}
            onPointerUp={() => {
              dragPanRef.current = null;
              setIsPanning(false);
            }}
            onMouseMove={(e) => {
              if (renderData.length === 0) return;
              const drag = dragPanRef.current;
              if (drag) {
                setPreset(null);
                const dx = e.clientX - drag.startX;
                const span = drag.origEnd - drag.origStart;
                const dt = Math.round((-dx / Math.max(1, chart.innerW)) * span);
                publishCustomRange([drag.origStart + dt, drag.origEnd + dt]);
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
              const idx = findNearestIndexByTS(renderData, targetTS);
              if (idx < 0) return;
              setHoverIdx(idx);
              if (syncGroup) setChartSyncTs(syncGroup, renderData[idx].ts);
            }}
          >
            <StaticLayer chart={chart} formatValue={formatValue} />
            <HoverOverlay chart={chart} hoverTS={hoverTS} hoverIdx={hoverIdx} />
          </svg>
        )}
      </div>
    </section>
  );
}

export const MultiLineChart = memo(MultiLineChartBase);