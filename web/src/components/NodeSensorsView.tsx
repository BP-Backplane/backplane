import { useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import { Fan, Flame, RotateCcw, Thermometer, Zap, ZoomIn, ZoomOut } from "lucide-react";
import type { NodeTopologyResponse, SensorSnapshot } from "../types/backplane";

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
  // Zoom window [startIdx, endIdx] inclusive; null means full range.
  const [zoomRange, setZoomRange] = useState<[number, number] | null>(null);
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
    setLiveHistory((prev) => {
      if (base.length === 0) return prev;
      // Merge server history with any newer local snapshots
      const byTs = new Map<number, SensorSnapshot>();
      for (const s of base) byTs.set(s.ts, s);
      for (const s of prev) {
        if (!byTs.has(s.ts)) byTs.set(s.ts, s);
      }
      return Array.from(byTs.values())
        .sort((a, b) => a.ts - b.ts)
        .slice(-90);
    });
  }, [topo.node_id, topo.sensor_history]);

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
      return [...prev, { ts, temps }].slice(-90);
    });
  }, [topo.collected_at_unix, topo.sensors, topo.gpu_metrics]);

  // Reset hidden series & zoom when switching node
  useEffect(() => {
    setHiddenSeries({});
    setHoverIdx(null);
    setZoomRange(null);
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
  const [viewStart, viewEnd] = useMemo<[number, number]>(() => {
    if (totalPts <= 1) return [0, Math.max(0, totalPts - 1)];
    if (!zoomRange) return [0, totalPts - 1];
    const s = Math.max(0, Math.min(totalPts - 2, zoomRange[0]));
    const e = Math.max(s + 1, Math.min(totalPts - 1, zoomRange[1]));
    return [s, e];
  }, [totalPts, zoomRange]);

  const visibleHistory = useMemo(
    () => (totalPts === 0 ? [] : liveHistory.slice(viewStart, viewEnd + 1)),
    [liveHistory, viewStart, viewEnd]
  );

  const isZoomed = zoomRange !== null && totalPts > 2 && (viewStart > 0 || viewEnd < totalPts - 1);

  const zoomAround = (factor: number, anchorRatio = 0.5) => {
    if (totalPts <= 2) return;
    const curSpan = viewEnd - viewStart;
    const minSpan = Math.min(3, totalPts - 1);
    const nextSpan = Math.round(curSpan * factor);
    if (nextSpan >= totalPts - 1) {
      setZoomRange(null);
      return;
    }
    const clampedSpan = Math.max(minSpan, Math.min(totalPts - 1, nextSpan));
    const anchor = viewStart + curSpan * Math.max(0, Math.min(1, anchorRatio));
    let newStart = Math.round(anchor - clampedSpan * anchorRatio);
    let newEnd = newStart + clampedSpan;
    if (newStart < 0) {
      newStart = 0;
      newEnd = clampedSpan;
    }
    if (newEnd > totalPts - 1) {
      newEnd = totalPts - 1;
      newStart = Math.max(0, newEnd - clampedSpan);
    }
    setZoomRange([newStart, newEnd]);
  };

  useEffect(() => {
    const svg = svgRef.current;
    if (!svg || totalPts <= 2) return;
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
      const factor = e.deltaY < 0 ? 0.72 : 1.38;
      setZoomRange((prev) => {
        const curS = prev ? Math.max(0, Math.min(totalPts - 2, prev[0])) : 0;
        const curE = prev ? Math.max(curS + 1, Math.min(totalPts - 1, prev[1])) : totalPts - 1;
        const curSpan = curE - curS;
        const minSpan = Math.min(3, totalPts - 1);
        const nextSpan = Math.round(curSpan * factor);
        if (nextSpan >= totalPts - 1) return null;
        const clampedSpan = Math.max(minSpan, Math.min(totalPts - 1, nextSpan));
        const anchor = curS + curSpan * anchorRatio;
        let newS = Math.round(anchor - clampedSpan * anchorRatio);
        let newE = newS + clampedSpan;
        if (newS < 0) {
          newS = 0;
          newE = clampedSpan;
        }
        if (newE > totalPts - 1) {
          newE = totalPts - 1;
          newS = Math.max(0, newE - clampedSpan);
        }
        return [newS, newE];
      });
    };
    svg.addEventListener("wheel", onWheel, { passive: false });
    return () => svg.removeEventListener("wheel", onWheel);
  }, [totalPts, chartWidth, seriesNames.length]);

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

    const n = visibleHistory.length;
    const xOf = (idx: number) => (n <= 1 ? padL + innerW / 2 : padL + (idx / (n - 1)) * innerW);
    const yOf = (val: number) => padT + innerH - ((val - minV) / (maxV - minV)) * innerH;

    const lines = activeSeries.map((name) => {
      const color = SERIES_COLORS[seriesNames.indexOf(name) % SERIES_COLORS.length];
      const pts: Array<{ x: number; y: number; val: number; idx: number }> = [];
      visibleHistory.forEach((snap, idx) => {
        const found = snap.temps.find((t) => t.name === name);
        if (found) {
          pts.push({ x: xOf(idx), y: yOf(found.value), val: found.value, idx });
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

    const xTicks: Array<{ x: number; label: string }> = [];
    if (n >= 2) {
      const step = Math.max(1, Math.floor((n - 1) / 4));
      for (let i = 0; i < n; i += step) {
        xTicks.push({
          x: xOf(i),
          label: new Date(visibleHistory[i].ts * 1000).toLocaleTimeString([], {
            hour: "2-digit",
            minute: "2-digit",
            second: "2-digit",
            hour12: false,
          }),
        });
      }
    } else if (n === 1) {
      xTicks.push({
        x: xOf(0),
        label: new Date(visibleHistory[0].ts * 1000).toLocaleTimeString([], {
          hour: "2-digit",
          minute: "2-digit",
          second: "2-digit",
          hour12: false,
        }),
      });
    }

    return { W, H, padL, padR, padT, padB, innerW, innerH, lines, yTicks, xTicks, xOf };
  }, [visibleHistory, activeSeries, seriesNames, chartWidth]);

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
                {new Date(hoveredSnap.ts * 1000).toLocaleTimeString([], { hour12: false })}
              </span>
            )}
            <div className="inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 p-0.5">
              <button
                type="button"
                disabled={totalPts <= 2 || viewEnd - viewStart <= 3}
                onClick={() => zoomAround(0.65)}
                title="放大时间轴"
                className="bp-btn rounded p-1 text-zinc-300 hover:bg-zinc-800 disabled:opacity-35"
              >
                <ZoomIn className="h-3.5 w-3.5" />
              </button>
              <button
                type="button"
                disabled={!isZoomed}
                onClick={() => zoomAround(1.5)}
                title="缩小时间轴"
                className="bp-btn rounded p-1 text-zinc-300 hover:bg-zinc-800 disabled:opacity-35"
              >
                <ZoomOut className="h-3.5 w-3.5" />
              </button>
              <button
                type="button"
                disabled={!isZoomed}
                onClick={() => setZoomRange(null)}
                title="重置缩放"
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
                  isZoomed ? (isPanning ? "cursor-grabbing" : "cursor-grab") : "cursor-crosshair"
                )}
                onMouseLeave={() => {
                  setHoverIdx(null);
                  dragPanRef.current = null;
                  setIsPanning(false);
                }}
                onPointerDown={(e) => {
                  if (!isZoomed || e.button !== 0) return;
                  e.currentTarget.setPointerCapture(e.pointerId);
                  dragPanRef.current = {
                    startX: e.clientX,
                    origStart: viewStart,
                    origEnd: viewEnd,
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
                    const dx = e.clientX - drag.startX;
                    if (Math.abs(dx) > 3) drag.moved = true;
                    const span = drag.origEnd - drag.origStart;
                    const pxPerPt = Math.max(1, chart.innerW / Math.max(1, span));
                    const shift = Math.round(-dx / pxPerPt);
                    let nextS = drag.origStart + shift;
                    let nextE = drag.origEnd + shift;
                    if (nextS < 0) {
                      nextS = 0;
                      nextE = span;
                    }
                    if (nextE > totalPts - 1) {
                      nextE = totalPts - 1;
                      nextS = Math.max(0, nextE - span);
                    }
                    setZoomRange([nextS, nextE]);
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
                  const idx =
                    visibleHistory.length <= 1
                      ? 0
                      : Math.round(((clamped - chart.padL) / chart.innerW) * (visibleHistory.length - 1));
                  setHoverIdx(idx);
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
                    textAnchor="middle"
                    className="fill-zinc-500 text-[11px] tabular-nums"
                  >
                    {t.label}
                  </text>
                ))}

                {/* Hover vertical guide */}
                {hoverIdx !== null && visibleHistory[hoverIdx] && (
                  <line
                    x1={chart.xOf(hoverIdx)}
                    y1={chart.padT}
                    x2={chart.xOf(hoverIdx)}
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
