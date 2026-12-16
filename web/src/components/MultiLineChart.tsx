import { useEffect, useMemo, useRef, useState } from "react";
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
import { bucketAveragePoints, computeYStepTicks, niceCeil } from "../utils/chartScale";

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
}

export function MultiLineChart({
  title,
  subtitle,
  series,
  data,
  formatValue,
  minY = 0,
  maxY,
  height = 220,
  showWeek = false,
}: MultiLineChartProps) {
  const boxRef = useRef<HTMLDivElement | null>(null);
  const svgRef = useRef<SVGSVGElement | null>(null);
  const [chartWidth, setChartWidth] = useState(920);
  const [hidden, setHidden] = useState<Record<string, boolean>>({});
  const [hoverIdx, setHoverIdx] = useState<number | null>(null);
  const [customRange, setCustomRange] = useState<[number, number] | null>(null);
  const [preset, setPreset] = useState<ChartRangePreset | null>(DEFAULT_CHART_PRESET);
  const [isPanning, setIsPanning] = useState(false);
  const dragPanRef = useRef<{
    startX: number;
    origStart: number;
    origEnd: number;
  } | null>(null);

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
  const totalPts = data.length;
  const latestTS = totalPts > 0 ? data[totalPts - 1].ts : 0;

  const [domainStart, domainEnd] = useMemo(
    () => computeTimeDomain(latestTS, preset, customRange, maxSpan),
    [latestTS, preset, customRange, maxSpan]
  );

  const visibleData = useMemo(() => {
    if (totalPts === 0) return [];
    // Include one boundary sample just before domainStart so lines enter cleanly from left edge.
    let firstIn = data.findIndex((p) => p.ts >= domainStart);
    if (firstIn < 0) firstIn = totalPts - 1;
    else if (firstIn > 0) firstIn -= 1;
    let lastIn = totalPts - 1;
    while (lastIn > firstIn && data[lastIn].ts > domainEnd) lastIn--;
    return data.slice(firstIn, lastIn + 1);
  }, [data, totalPts, domainStart, domainEnd]);

  // 可见窗口内采样点过多时按时间桶取平均，避免 5s 瞬时值连成锯齿
  const renderData = useMemo(
    () => bucketAveragePoints(visibleData, series.map((s) => s.key)),
    [visibleData, series]
  );

  const domainSpan = Math.max(1, domainEnd - domainStart);
  const showDateInTicks = domainSpan > 10 * 3600;
  const showSecInTicks = domainSpan <= 2 * 3600;
  const canZoomOut = totalPts > 0 && domainSpan < maxSpan;
  const canZoomIn = totalPts > 0 && domainSpan > MIN_CHART_SPAN_SEC;
  const canReset = preset !== DEFAULT_CHART_PRESET || customRange !== null;

  const activeSeries = useMemo(
    () => series.filter((s) => !hidden[s.key]),
    [series, hidden]
  );

  const applyZoom = (factor: number, anchorRatio = 0.5) => {
    if (totalPts === 0) return;
    const nextSpan = Math.round(domainSpan * factor);
    if (nextSpan >= maxSpan) {
      setCustomRange(null);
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
    setCustomRange([nextS, Math.min(latestTS, nextE)]);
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

  const chart = useMemo(() => {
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
          const v = pt.values[s.key] ?? 0;
          if (v > hi) hi = v;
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

    const lines = activeSeries.map((s) => {
      const pts = renderData.map((snap, idx) => {
        const val = snap.values[s.key] ?? 0;
        return { x: xOfTS(snap.ts), y: yOf(val), val, idx };
      });
      const d = pts.map((p, i) => `${i === 0 ? "M" : "L"} ${p.x.toFixed(1)} ${p.y.toFixed(1)}`).join(" ");
      return { ...s, pts, d };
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
  ]);

  const hoveredSnap =
    hoverIdx !== null && renderData[hoverIdx]
      ? renderData[hoverIdx]
      : renderData[renderData.length - 1] ?? null;

  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
        <div>
          <div className="flex flex-wrap items-center gap-2 text-xs font-semibold text-zinc-200">
            <span>{title}</span>
            {subtitle && <span className="font-normal text-zinc-500">· {subtitle}</span>}
          </div>
          {hoveredSnap && (
            <div className="mt-1 flex flex-wrap items-center gap-3 text-[13px] tabular-nums">
              <span className="text-zinc-500">
                {formatChartClock(hoveredSnap.ts, showDateInTicks, true)}
              </span>
              {activeSeries.map((s) => (
                <span key={s.key} className="inline-flex items-center gap-1.5 text-zinc-200">
                  <span className="h-2 w-2 rounded-full" style={{ backgroundColor: s.color }} />
                  <span className="text-zinc-400">{s.label}:</span>
                  <strong className="font-mono">{formatValue(hoveredSnap.values[s.key] ?? 0)}</strong>
                </span>
              ))}
              {hoveredSnap.extra && <span className="text-zinc-400">{hoveredSnap.extra}</span>}
            </div>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          {series.map((s) => {
            const isHidden = Boolean(hidden[s.key]);
            return (
              <button
                key={s.key}
                type="button"
                onClick={() => setHidden((prev) => ({ ...prev, [s.key]: !prev[s.key] }))}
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
              </button>
            );
          })}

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
                    setCustomRange(null);
                    setPreset(DEFAULT_CHART_PRESET);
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
                setCustomRange([drag.origStart + dt, drag.origEnd + dt]);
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
              setHoverIdx(idx >= 0 ? idx : null);
            }}
          >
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

            {hoverIdx !== null && renderData[hoverIdx] && (
              <line
                x1={chart.xOfTS(renderData[hoverIdx].ts)}
                y1={chart.padT}
                x2={chart.xOfTS(renderData[hoverIdx].ts)}
                y2={chart.H - chart.padB}
                stroke="#52525b"
                strokeWidth={1}
              />
            )}

            {chart.lines.map((line) => (
              <g key={line.key}>
                {line.pts.length > 1 && (
                  <path
                    d={line.d}
                    fill="none"
                    stroke={line.color}
                    strokeWidth={2}
                    strokeLinejoin="round"
                    strokeLinecap="round"
                  />
                )}
                {line.pts.length === 1 && (
                  <circle cx={line.pts[0].x} cy={line.pts[0].y} r={3.5} fill={line.color} />
                )}
                {hoverIdx !== null &&
                  line.pts[hoverIdx] && (
                    <circle
                      cx={line.pts[hoverIdx].x}
                      cy={line.pts[hoverIdx].y}
                      r={3.5}
                      fill={line.color}
                      stroke="#09090b"
                      strokeWidth={1.5}
                    />
                  )}
              </g>
            ))}
          </svg>
        )}
      </div>
    </section>
  );
}
