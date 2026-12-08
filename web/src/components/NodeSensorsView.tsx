import { useEffect, useMemo, useState } from "react";
import { Fan, Flame, Thermometer, Zap } from "lucide-react";
import type { NodeTopologyResponse, SensorSnapshot } from "../types/backplane";
import {
  CHART_RANGE_PRESETS,
  DEFAULT_CHART_PRESET,
  MAX_CHART_SPAN_SEC,
} from "../utils/chartTime";
import { TimeSeriesChart, type TimeSeriesPoint, type TimeSeriesSeries } from "./TimeSeriesChart";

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

  const series: TimeSeriesSeries[] = useMemo(() => {
    const latestValues = new Map<string, number>();
    for (const snap of liveHistory) {
      for (const p of snap.temps) {
        latestValues.set(p.name, p.value);
      }
    }
    return Array.from(latestValues.entries())
      .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
      .map(([name], idx) => ({
        key: name,
        label: name,
        color: SERIES_COLORS[idx % SERIES_COLORS.length],
      }));
  }, [liveHistory]);

  const chartPoints: TimeSeriesPoint[] = useMemo(
    () =>
      liveHistory.map((snap) => {
        const values: Record<string, number> = {};
        for (const p of snap.temps) {
          values[p.name] = p.value;
        }
        return { ts: snap.ts, values };
      }),
    [liveHistory]
  );

  const tempSensors = (topo.sensors ?? []).filter((s) => s.kind === "temp");
  const fanSensors = (topo.sensors ?? []).filter((s) => s.kind === "fan");
  const powerSensors = (topo.sensors ?? []).filter((s) => s.kind === "power");
  const gpuMetrics = topo.gpu_metrics ?? [];

  return (
    <div className="space-y-4">
      {/* Temperature trend line chart */}
      <TimeSeriesChart
        title="温度变化趋势"
        icon={<Thermometer className="h-4 w-4 text-amber-400" />}
        points={chartPoints}
        series={series}
        presets={CHART_RANGE_PRESETS}
        defaultPresetId={DEFAULT_CHART_PRESET}
        maxSpanSec={MAX_CHART_SPAN_SEC}
        emptyText="该节点暂无温度传感器历史曲线（等待探针上报 hwmon 或 GPU 温度）"
        formatYTick={(v) => `${v.toFixed(0)}°C`}
        formatValue={(v) => `${v.toFixed(1)}°C`}
        defaultMaxActiveSeries={6}
        resetKey={topo.node_id}
      />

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
