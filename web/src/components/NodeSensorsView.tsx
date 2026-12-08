import { useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import { Fan, Flame, RotateCcw, Thermometer, Zap, ZoomIn, ZoomOut } from "lucide-react";
import type { NodeTopologyResponse, SensorSnapshot } from "../types/backplane";
import {
  CHART_RANGE_PRESETS,
  DEFAULT_CHART_PRESET,
  MAX_CHART_SPAN_SEC,
  MIN_CHART_SPAN_SEC,
  computeTimeDomain,
  findNearestIndexByTS,
  formatChartClock,
  type ChartRangePreset,
} from "../utils/chartTime";

interface NodeSensorsViewProps {
  topo: NodeTopologyResponse;
}

const SERIES_COLORS = [
  "#38bdf8", // sky
  "#f59e0b", // amber
  "#10b981", // emerald
  "#fb7185", // rose
  "#a855f7", // purple
  "#22d3ee", // cyan
  "#fb923c", // orange
  "#84cc16", // lime
];

export function NodeSensorsView({ topo }: NodeSensorsViewProps) {
  const [liveHistory, setLiveHistory] = useState<SensorSnapshot[]>(() => topo.sensor_history ?? []);
  const [hiddenSeries, setHiddenSeries] = useState<Record<string, boolean>>({});
  const [hoverIdx, setHoverIdx] = useState<number | null>(null);
  const chartBoxRef = useRef<HTMLDivElement | null>(null);
  const svgRef = useRef<SVGSVGElement | null>(null);
  const [chartWidth, setChartWidth] = useState(960);
  // Time-domain [startTS, endTS] when zoomed/panned manually; null means follow preset.
  const [zoomRange, setZoomRange] = useState<[number, number] | null>(null);
  const [preset, setPreset] = useState<ChartRangePreset | null>(DEFAULT_CHART_PRESET);
  const dragPanRef = useRef<{
    startX: number;
    origStart: number;
    origEnd: number;
    moved: boolean;
  } | null>(null);
  const [isPanning, setIsPanning] = useState(false);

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
  }, [liveHistory.length]);

  useEffect(() => {
    const base = topo.sensor_history ?? [];
    const cutoff = Math.floor(Date.now() / 1000) - 24 * 3600;
    setLiveHistory((prev) => {
      if (base.length === 0) return prev;
      const byTs = new Map<number, SensorSnapshot>();
      for (const s of prev) {
        if (s.ts >= cutoff) byTs.set(s.ts, s);
      }
      for (const s of base) {
        if (s.ts >= cutoff) byTs.set(s.ts, s);
      }
      return Array.from(byTs.values())
        .sort((a, b) => a.ts - b.ts)
        .slice(-900);
    });
  }, [topo.node_id, topo.sensor_history]);

  // Hydrate full 24h downsampled temperature history once per selected node
  useEffect(() => {
    let cancelled = false;
    fetch(`/api/v1/nodes/${topo.node_id}/topology?history=24h`)
      .then((res) => (res.ok ? res.json() : null))
      .then((data) => {
        if (cancelled || !data || !Array.isArray(data.sensor_history)) return;
        const hist24 = data.sensor_history as SensorSnapshot[];
        const cutoff = Math.floor(Date.now() / 1000) - 24 * 3600;
        setLiveHistory((prev) => {
          const byTs = new Map<number, SensorSnapshot>();
          for (const s of hist24) {
            if (s.ts >= cutoff) byTs.set(s.ts, s);
          }
          for (const s of prev) {
            if (s.ts >= cutoff) byTs.set(s.ts, s);
          }
          return Array.from(byTs.values())
            .sort((a, b) => a.ts - b.ts)
            .slice(-900);
        });
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [topo.node_id]);

  useEffect(() => {
    setLiveHistory((prev) => {
      const temps: Array<{ name: string; value: number }> = [];
      const seen = new Set<string>();
      for (const s of topo.sensors ?? []) {
        if (s.kind !== "temp" || s.value <= -40 || s.value >= 200 || seen.has(s.name)) continue;
        seen.add(s.name);
        temps.push({ name: s.name, value: s.value });
      }
      for (const g of topo.gpu_metrics ?? []) {
        if (g.temp_c <= 0 || g.temp_c >= 200) continue;
        const label = `GPU#${g.index} ${g.name}`;
        if (seen.has(label)) continue;
        seen.add(label);
        temps.push({ name: label, value: g.temp_c });
      }
      if (temps.length === 0) return prev;
      const ts = topo.collected_at_unix || Math.floor(Date.now() / 1000);
      const last = prev[prev.length - 1];
      if (last && last.ts >= ts) return prev;
      const cutoff = ts - 24 * 3600;
      return [...prev.filter((p) => p.ts >= cutoff), { ts, temps }].slice(-900);
    });
  }, [topo.collected_at_unix, topo.sensors, topo.gpu_metrics]);

  // Reset hidden series & zoom when switching node
  useEffect(() => {
    setHiddenSeries({});
    setHoverIdx(null);
    setZoomRange(null);
    setPreset(DEFAULT_CHART_PRESET);
  }, [topo.node_id]);

  const seriesNames = useMemo(() => {
    const latestValues = new Map<string, number>();
    for (const snap of liveHistory) {
      for (const p of snap.temps) {
        latestValues.set(p.name, p.value);
      }
    }
    return Array.from(latestValues.entries())
      .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
      .map(([name]) => name);
  }, [liveHistory]);

  // Show up to 6 hottest series by default if user hasn't toggled any manually
  const activeSeries = useMemo(() => {
    const hasManual = Object.keys(hiddenSeries).length > 0;
    return seriesNames.filter((name, idx) => {
      if (hasManual) return !hiddenSeries[name];
      return idx < 6;
    });
  }, [seriesNames, hiddenSeries]);

  const toggleSeries = (name: string) => {
    setHiddenSeries((prev) => {
      const hasManual = Object.keys(prev).length > 0;
      const next: Record<string, boolean> = hasManual ? { ...prev } : {};
      if (!hasManual) {
        seriesNames.forEach((n, idx) => {
          if (idx >= 6) next[n] = true;
        });
      }
      next[name] = !next[name];
      return next;
    });
  };

  const totalPts = liveHistory.length;
  const latestTS = totalPts > 0 ? liveHistory[totalPts - 1].ts : 0;

  const [domainStart, domainEnd] = useMemo(
    () => computeTimeDomain(latestTS, preset, zoomRange),
    [latestTS, preset, zoomRange]
  );

  const visibleHistory = useMemo(() => {
    if (totalPts === 0) return [];
    let firstIn = liveHistory.findIndex((p) => p.ts >= domainStart);
    if (firstIn < 0) firstIn = totalPts - 1;
    else if (firstIn > 0) firstIn -= 1;
    let lastIn = totalPts - 1;
    while (lastIn > firstIn && liveHistory[lastIn].ts > domainEnd) lastIn--;
    return liveHistory.slice(firstIn, lastIn + 1);
  }, [liveHistory, totalPts, domainStart, domainEnd]);

  const domainSpan = Math.max(1, domainEnd - domainStart);
  const showDateInTicks = domainSpan > 10 * 3600;
  const showSecInTicks = domainSpan <= 2 * 3600;
  const canZoomOut = totalPts > 0 && domainSpan < MAX_CHART_SPAN_SEC;
  const canReset = preset !== DEFAULT_CHART_PRESET || zoomRange !== null;

  const zoomAround = (factor: number, anchorRatio = 0.5) => {
    if (totalPts === 0) return;
    const nextSpan = Math.round(domainSpan * factor);
    if (nextSpan >= MAX_CHART_SPAN_SEC) {
      setZoomRange(null);
      setPreset("24h");
      return;
    }
    const clampedSpan = Math.max(MIN_CHART_SPAN_SEC, nextSpan);
    const anchor = domainStart + domainSpan * Math.max(0, Math.min(1, anchorRatio));
    let newStart = Math.round(anchor - clampedSpan * anchorRatio);
    let newEnd = newStart + clampedSpan;
    const minAllowed = latestTS - MAX_CHART_SPAN_SEC;
    if (newEnd > latestTS) {
      newStart -= newEnd - latestTS;
      newEnd = latestTS;
    }
    if (newStart < minAllowed) {
      newEnd += minAllowed - newStart;
      newStart = minAllowed;
    }
    setPreset(null);
    setZoomRange([newStart, Math.min(latestTS, newEnd)]);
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
      const padL = 44;
      const innerW = Math.max(1, chartWidth - padL - 20);
      const anchorRatio = Math.max(0, Math.min(1, (relX - padL) / innerW));
      zoomAround(e.deltaY < 0 ? 0.65 : 1.5, anchorRatio);
    };
    svg.addEventListener("wheel", onWheel, { passive: false });
    return () => svg.removeEventListener("wheel", onWheel);
  });

  const chart = useMemo(() => {
    const W = chartWidth;
    const H = 256;
    const padL = 44;
    const padR = 20;
    const padT = 16;
    const padB = 28;
    const innerW = W - padL - padR;
    const innerH = H - padT - padB;

    let minV = Infinity;
    let maxV = -Infinity;
    for (const snap of visibleHistory) {
      for (const p of snap.temps) {
        if (!activeSeries.includes(p.name)) continue;
        if (p.value < minV) minV = p.value;
        if (p.value > maxV) maxV = p.value;
      }
    }
    if (!Number.isFinite(minV) || !Number.isFinite(maxV)) {
      minV = 20;
      maxV = 80;
    } else {
      minV = Math.max(0, Math.floor((minV - 4) / 5) * 5);
      maxV = Math.ceil((maxV + 4) / 5) * 5;
      if (maxV <= minV) maxV = minV + 10;
    }

    const xOfTS = (ts: number) => {
      const clampedTS = Math.max(domainStart, Math.min(domainEnd, ts));
      return padL + ((clampedTS - domainStart) / domainSpan) * innerW;
    };
    const yOf = (val: number) => padT + innerH - ((val - minV) / (maxV - minV)) * innerH;

    const lines = activeSeries.map((name) => {
      const color = SERIES_COLORS[seriesNames.indexOf(name) % SERIES_COLORS.length];
      const pts: Array<{ x: number; y: number; val: number; idx: number }> = [];
      visibleHistory.forEach((snap, idx) => {
        const found = snap.temps.find((t) => t.name === name);
        if (found) {
          pts.push({ x: xOfTS(snap.ts), y: yOf(found.value), val: found.value, idx });
        }
      });
      const d = pts
        .map((p, i) => `${i === 0 ? "M" : "L"} ${p.x.toFixed(1)} ${p.y.toFixed(1)}`)
        .join(" ");
      return { name, color, pts, d };
    });

    const yTicks = [0, 0.25, 0.5, 0.75, 1].map((t) => {
      const v = minV + (maxV - minV) * t;
      return { v, y: yOf(v) };
    });

    const xTicks = Array.from({ length: 5 }, (_, i) => {
      const ts = Math.round(domainStart + (domainSpan * i) / 4);
      return {
        x: xOfTS(ts),
        label: formatChartClock(ts, showDateInTicks, showSecInTicks),
      };
    });

    return { W, H, padL, padR, padT, padB, innerW, innerH, lines, yTicks, xTicks, xOfTS };
  }, [
    visibleHistory,
    activeSeries,
    seriesNames,
    chartWidth,
    domainStart,
    domainEnd,
    domainSpan,
    showDateInTicks,
    showSecInTicks,
  ]);

  const tempSensors = (topo.sensors ?? []).filter((s) => s.kind === "temp");
  const fanSensors = (topo.sensors ?? []).filter((s) => s.kind === "fan");
  const powerSensors = (topo.sensors ?? []).filter((s) => s.kind === "power");
  const gpuMetrics = topo.gpu_metrics ?? [];

  const hoveredSnap = hoverIdx !== null && visibleHistory[hoverIdx] ? visibleHistory[hoverIdx] : null;

  return (
    <div className="space-y-4">
      {/* Temperature trend line chart */}
      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 pb-2.5">
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
            <Thermometer className="h-4 w-4 text-amber-400" />
            <span>温度变化趋势</span>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            {hoveredSnap && (
              <span className="text-xs text-zinc-300 tabular-nums">
                {formatChartClock(hoveredSnap.ts, showDateInTicks, true)}
              </span>
            )}
            <div className="inline-flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5">
              {CHART_RANGE_PRESETS.map((r) => (
                <button
                  key={r.id}
                  type="button"
                  onClick={() => {
                    setPreset(r.id);
                    setZoomRange(null);
                  }}
                  className={clsx(
                    "rounded px-1.5 py-0.5 text-[11px] transition-colors",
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
                disabled={totalPts === 0 || domainSpan <= MIN_CHART_SPAN_SEC}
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
                  setZoomRange(null);
                  setPreset(DEFAULT_CHART_PRESET);
                }}
                title="重置为近 15 分钟"
                className="bp-btn rounded p-1 text-zinc-300 hover:bg-zinc-800 disabled:opacity-35"
              >
                <RotateCcw className="h-3.5 w-3.5" />
              </button>
            </div>
          </div>
        </div>

        {liveHistory.length === 0 || seriesNames.length === 0 ? (
          <div className="py-12 text-center text-xs text-zinc-500">
            该节点暂无温度传感器历史曲线（等待探针上报 hwmon 或 GPU 温度）
          </div>
        ) : (
          <>
            <div ref={chartBoxRef} className="relative">
              <svg
                ref={svgRef}
                viewBox={`0 0 ${chart.W} ${chart.H}`}
                className={clsx(
                  "h-64 w-full select-none",
                  canZoomOut ? (isPanning ? "cursor-grabbing" : "cursor-grab") : "cursor-crosshair"
                )}
                onMouseLeave={() => {
                  setHoverIdx(null);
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
                  if (visibleHistory.length === 0) return;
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
                  const idx = findNearestIndexByTS(visibleHistory, targetTS);
                  setHoverIdx(idx >= 0 ? idx : null);
                }}
              >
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
                      {t.v.toFixed(0)}°C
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

                {/* Hover vertical guide */}
                {hoverIdx !== null && visibleHistory[hoverIdx] && (
                  <line
                    x1={chart.xOfTS(visibleHistory[hoverIdx].ts)}
                    y1={chart.padT}
                    x2={chart.xOfTS(visibleHistory[hoverIdx].ts)}
                    y2={chart.H - chart.padB}
                    stroke="#52525b"
                    strokeWidth={1}
                  />
                )}

                {/* Series polylines & dots */}
                {chart.lines.map((line) => (
                  <g key={line.name}>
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
                      line.pts
                        .filter((p) => p.idx === hoverIdx)
                        .map((p) => (
                          <circle
                            key={p.idx}
                            cx={p.x}
                            cy={p.y}
                            r={4}
                            fill={line.color}
                            stroke="#09090b"
                            strokeWidth={1.5}
                          />
                        ))}
                  </g>
                ))}
              </svg>

              {/* Hover tooltip */}
              {hoveredSnap && (
                <div className="mt-2 flex flex-wrap gap-3 rounded-lg border border-zinc-800 bg-zinc-950/90 px-3 py-2 text-xs tabular-nums">
                  {activeSeries.map((name) => {
                    const pt = hoveredSnap.temps.find((t) => t.name === name);
                    if (!pt) return null;
                    const color = SERIES_COLORS[seriesNames.indexOf(name) % SERIES_COLORS.length];
                    return (
                      <span key={name} className="inline-flex items-center gap-1.5 text-zinc-200">
                        <span className="inline-block h-2 w-2 rounded-full" style={{ backgroundColor: color }} />
                        <span className="text-zinc-400">{name}:</span>
                        <span className="font-mono font-semibold">{pt.value.toFixed(1)}°C</span>
                      </span>
                    );
                  })}
                </div>
              )}
            </div>

            {/* Interactive series toggles */}
            <div className="mt-3 flex flex-wrap gap-1.5">
              {seriesNames.map((name) => {
                const active = activeSeries.includes(name);
                const color = SERIES_COLORS[seriesNames.indexOf(name) % SERIES_COLORS.length];
                return (
                  <button
                    key={name}
                    type="button"
                    onClick={() => toggleSeries(name)}
                    className={clsx(
                      "bp-btn inline-flex items-center gap-1.5 rounded-md border px-2 py-1 text-[11px] transition-colors",
                      active
                        ? "border-zinc-700 bg-zinc-800/80 text-zinc-200"
                        : "border-zinc-800/80 bg-zinc-950/50 text-zinc-500 hover:text-zinc-300"
                    )}
                  >
                    <span
                      className="inline-block h-2 w-2 rounded-full"
                      style={{ backgroundColor: active ? color : "#52525b" }}
                    />
                    <span>{name}</span>
                  </button>
                );
              })}
            </div>
          </>
        )}
      </section>

      {/* Current sensor readings */}
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-3">
        <SensorGroupCard
          title={`温度传感器 (${tempSensors.length})`}
          icon={<Thermometer className="h-4 w-4 text-amber-400" />}
          emptyText="未上报 hwmon 温度传感器"
          items={tempSensors.map((s) => ({ name: s.name, value: `${s.value.toFixed(1)} ${s.unit}` }))}
        />

        <SensorGroupCard
          title={`风扇转速 (${fanSensors.length})`}
          icon={<Fan className="h-4 w-4 text-sky-400" />}
          emptyText="未检测到本地或带外风扇传感器"
          items={fanSensors.map((s) => ({
            name: s.name,
            value: `${Math.round(s.value)} ${s.unit}`,
            source: s.source,
          }))}
        />

        <SensorGroupCard
          title={`功耗与加速卡 (${powerSensors.length + gpuMetrics.length})`}
          icon={<Zap className="h-4 w-4 text-emerald-400" />}
          emptyText="未上报独立功耗传感器"
          items={[
            ...powerSensors.map((s) => ({
              name: s.name,
              value: `${s.value.toFixed(1)} ${s.unit}`,
              source: s.source,
            })),
            ...gpuMetrics.map((g) => ({
              name: `GPU#${g.index} ${g.name}`,
              value: `${g.temp_c.toFixed(0)}°C · ${g.power_w.toFixed(0)}/${g.power_limit_w.toFixed(0)}W`,
            })),
          ]}
        />
      </div>

      {gpuMetrics.length > 0 && (
        <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
          <div className="mb-3 flex items-center gap-2 border-b border-zinc-800/80 pb-2 text-sm font-semibold text-zinc-100">
            <Flame className="h-4 w-4 text-rose-400" />
            <span>GPU / 加速卡热力与算力实时指标</span>
          </div>
          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
            {gpuMetrics.map((g) => (
              <div key={g.bdf} className="rounded-lg border border-zinc-800 bg-zinc-950/60 p-3 text-xs tabular-nums">
                <div className="flex items-center justify-between gap-2">
                  <span className="font-semibold text-zinc-200">
                    #{g.index} {g.name}
                  </span>
                  <span className="font-mono text-[11px] text-zinc-500">{g.bdf}</span>
                </div>
                <div className="mt-2 grid grid-cols-2 gap-1 text-[11px] text-zinc-400">
                  <span>温度：{g.temp_c.toFixed(0)}°C</span>
                  <span>功耗：{g.power_w.toFixed(0)}W</span>
                  <span>算力：{g.util_gpu_pct.toFixed(0)}%</span>
                  <span>
                    显存：{g.mem_used_mb}/{g.mem_total_mb}M
                  </span>
                </div>
              </div>
            ))}
          </div>
        </section>
      )}
    </div>
  );
}

function SensorGroupCard({
  title,
  icon,
  items,
  emptyText,
}: {
  title: string;
  icon: React.ReactNode;
  items: Array<{ name: string; value: string; source?: string }>;
  emptyText: string;
}) {
  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-2.5 flex items-center gap-2 border-b border-zinc-800/80 pb-2 text-xs font-semibold text-zinc-200">
        {icon}
        <span>{title}</span>
      </div>
      {items.length === 0 ? (
        <div className="py-6 text-center text-xs text-zinc-500">{emptyText}</div>
      ) : (
        <div className="max-h-64 space-y-1 overflow-y-auto text-xs tabular-nums">
          {items.map((item, idx) => (
            <div key={idx} className="flex items-center justify-between gap-2 border-b border-zinc-800/40 py-1.5">
              <span className="flex min-w-0 items-center gap-1.5">
                <span className="truncate text-zinc-400">{item.name}</span>
                {item.source && item.source !== "hwmon" && (
                  <span className="shrink-0 rounded bg-zinc-800 px-1 py-0.2 text-[10px] uppercase text-zinc-400">
                    {item.source}
                  </span>
                )}
              </span>
              <span className="shrink-0 font-mono text-zinc-200">{item.value}</span>
            </div>
          ))}
        </div>
      )}
    </section>
  );
}
