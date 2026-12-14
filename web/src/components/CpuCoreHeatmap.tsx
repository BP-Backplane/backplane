import { useMemo, useState } from "react";
import clsx from "clsx";
import { AlertTriangle, Cpu } from "lucide-react";
import type { CoreCPUStat, SoftirqCoreStat } from "../types/backplane";
import { heatToColor } from "../utils/thermal";
import {
  CORE_HEATMAP_MODES,
  CPU_ANOMALY_LABELS,
  CPU_SLICE_KEYS,
  coreModePct,
  cpuAnomalyLabel,
  formatCpuSlices,
  formatSoftirqRate,
  formatTimeSlicePct,
  type CoreHeatmapMode,
} from "../utils/perf";

/**
 * CpuCoreHeatmap：整机 CPU 8 维堆叠条 + 每核热力格子图。
 * 支持按模式高亮（综合 Busy / IO-Wait / SoftIRQ / Steal）；
 * 未锁定核心时详情面板跟随悬停（hoveredCore），点击锁定后（selectedCoreId）
 * 悬停其他格子不再覆盖已锁定核心的详情展示。
 */
interface CpuCoreHeatmapProps {
  aggregate: CoreCPUStat | null;
  perCore: CoreCPUStat[];
  softirqByCore?: Record<string, SoftirqCoreStat>;
}

export function CpuCoreHeatmap({ aggregate, perCore, softirqByCore }: CpuCoreHeatmapProps) {
  const safePerCore = Array.isArray(perCore) ? perCore : [];
  const [mode, setMode] = useState<CoreHeatmapMode>("busy");
  // "cpu" 表示整机组件行（aggregate）
  const [selectedCoreId, setSelectedCoreId] = useState<string | null>(null);
  const [hoveredCoreId, setHoveredCoreId] = useState<string | null>(null);

  const selectedCore = useMemo(
    () => safePerCore.find((c) => c.core_id === selectedCoreId) ?? null,
    [safePerCore, selectedCoreId]
  );
  // 详情面板展示优先级：已锁定核心 > 悬停核心；锁定后悬停其他格子不覆盖
  const hoveredCore = useMemo(
    () => safePerCore.find((c) => c.core_id === hoveredCoreId) ?? null,
    [safePerCore, hoveredCoreId]
  );
  const detailCore = selectedCore ?? hoveredCore;

  if (safePerCore.length === 0 && !aggregate) {
    return (
      <div className="py-10 text-center text-xs text-zinc-500">
        未采集到每核 CPU 时间片数据
      </div>
    );
  }

  const modeMeta = CORE_HEATMAP_MODES.find((m) => m.id === mode) ?? CORE_HEATMAP_MODES[0];
  // 热力标尺：异常类模式阈值更低（软中断/IO 占比通常远高于 steal）
  const scaleMax = mode === "busy" ? 100 : mode === "iowait" ? 60 : 40;
  const totalSoftirqRate = safePerCore.reduce(
    (sum, c) => sum + (softirqByCore?.[c.core_id]?.total_per_sec ?? 0),
    0
  );

  return (
    <div className="space-y-3.5">
      {/* 8 维图例 */}
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-zinc-400">
        {CPU_SLICE_KEYS.map((s) => (
          <span key={s.key} className="inline-flex items-center gap-1">
            <span className="h-2 w-2 rounded-sm" style={{ backgroundColor: s.color }} />
            {s.label}
            {aggregate ? (
              <span className="tabular-nums text-zinc-300">{formatTimeSlicePct(aggregate[s.key] as number)}</span>
            ) : null}
          </span>
        ))}
      </div>

      {/* 整机组件 8 维堆叠条 */}
      {aggregate && (
        <div>
          <div className="mb-1 flex items-center justify-between text-[13px] text-zinc-400">
            <span className="inline-flex items-center gap-1.5">
              <Cpu className="h-3 w-3 text-sky-400" />
              <span>{safePerCore.length > 0 ? `整机 CPU（${safePerCore.length} 核）` : "整机 CPU"}</span>
            </span>
            <span className="tabular-nums text-zinc-300">
              Busy {formatTimeSlicePct(aggregate.busy_pct)} · IO-Wait {formatTimeSlicePct(aggregate.iowait_pct)}
              {aggregate.steal_pct > 0 ? ` · Steal ${formatTimeSlicePct(aggregate.steal_pct)}` : ""}
            </span>
          </div>
          <div className="flex h-3.5 w-full overflow-hidden rounded-md border border-zinc-800 bg-zinc-950">
            {CPU_SLICE_KEYS.map((s) => {
              const v = Math.max(0, aggregate[s.key] as number);
              if (v <= 0) return null;
              return (
                <div
                  key={s.key}
                  className="h-full"
                  style={{ width: `${Math.min(100, v)}%`, backgroundColor: s.color }}
                  title={`${s.label} ${formatTimeSlicePct(v)}`}
                />
              );
            })}
          </div>
        </div>
      )}

      {safePerCore.length === 0 ? (
        <div className="rounded-lg border border-zinc-800/80 bg-zinc-950/60 px-3 py-3 text-center text-[13px] text-zinc-500">
          当前平台未提供每核细分时间片采样，以上为整机 CPU 实时分布
        </div>
      ) : (
        <>
      {/* 模式切换 + 每核热力格子 */}
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-1.5">
          {CORE_HEATMAP_MODES.map((m) => (
            <button
              key={m.id}
              type="button"
              onClick={() => setMode(m.id)}
              className={clsx(
                "rounded-lg border px-2.5 py-1 text-[13px] font-medium transition-colors",
                mode === m.id
                  ? "border-sky-500/50 bg-sky-500/15 text-sky-200"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              {m.label}
            </button>
          ))}
        </div>
        <span className="text-xs tabular-nums text-zinc-500">
          色阶 0 → {scaleMax}% · 悬停预览 · 点击锁定核心详情
        </span>
      </div>

      <div className="grid grid-cols-[repeat(auto-fill,minmax(64px,1fr))] gap-1.5">
        {safePerCore.map((c) => {
          const pct = coreModePct(c, mode);
          const anomalous = (c.anomalies?.length ?? 0) > 0;
          const selected = c.core_id === selectedCoreId;
          return (
            <button
              key={c.core_id}
              type="button"
              onClick={() => setSelectedCoreId(selected ? null : c.core_id)}
              onMouseEnter={() => setHoveredCoreId(c.core_id)}
              onMouseLeave={() => setHoveredCoreId(null)}
              title={
                `${c.core_id} · ${modeMeta.label} ${formatTimeSlicePct(pct)}` +
                (anomalous ? `\n异常：${c.anomalies!.map(cpuAnomalyLabel).join("、")}` : "")
              }
              className={clsx(
                "group relative flex flex-col items-center rounded-md border px-1.5 py-1.5 transition-colors",
                selected
                  ? "border-sky-400/70 bg-sky-500/10"
                  : anomalous
                    ? "border-amber-500/40 bg-zinc-950 hover:border-amber-400/60"
                    : "border-zinc-800 bg-zinc-950 hover:border-zinc-600"
              )}
            >
              <div
                className="h-7 w-full rounded-sm"
                style={{ backgroundColor: heatToColor(Math.min(1, pct / scaleMax)) }}
              />
              <div className="mt-1 w-full text-center font-mono text-xs leading-tight text-zinc-300">
                {c.core_id.replace(/^cpu/, "")}
              </div>
              <div className="text-xs tabular-nums text-zinc-400">{pct.toFixed(0)}%</div>
              {anomalous && (
                <AlertTriangle className="absolute -right-1 -top-1 h-3 w-3 text-amber-400 drop-shadow" />
              )}
            </button>
          );
        })}
      </div>
        </>
      )}

      {/* 核心详情：8 维占比 + softirqs 速率 + 异常原因（锁定时悬停不覆盖） */}
      {detailCore && (
        <div
          className={clsx(
            "rounded-lg border bg-zinc-950/70 p-3",
            selectedCore ? "border-sky-500/40" : "border-zinc-800"
          )}
        >
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="inline-flex items-center gap-1.5 text-xs font-semibold text-zinc-100">
              {detailCore.core_id} 详情
              {!selectedCore && (
                <span className="rounded border border-zinc-700 bg-zinc-900 px-1 py-0.2 text-xs font-normal text-zinc-400">
                  悬停预览 · 点击锁定
                </span>
              )}
              {selectedCore && (
                <button
                  type="button"
                  onClick={() => setSelectedCoreId(null)}
                  className="rounded border border-sky-500/40 bg-sky-500/10 px-1 py-0.2 text-xs font-normal text-sky-300 hover:bg-sky-500/20"
                  title="取消锁定"
                >
                  已锁定 · 点击解锁
                </button>
              )}
            </span>
            <span className="font-mono text-[13px] tabular-nums text-zinc-400">
              {formatCpuSlices(detailCore)}
            </span>
          </div>

          {(detailCore.anomalies?.length ?? 0) > 0 && (
            <div className="mt-2 flex flex-wrap gap-1.5">
              {detailCore.anomalies!.map((a) => (
                <span
                  key={a}
                  className="rounded border border-amber-500/35 bg-amber-500/10 px-1.5 py-0.5 text-[13px] text-amber-300"
                >
                  {CPU_ANOMALY_LABELS[a] ?? a}
                </span>
              ))}
            </div>
          )}

          <div className="mt-2.5 grid grid-cols-2 gap-x-4 gap-y-1 text-[13px] sm:grid-cols-4">
            {CPU_SLICE_KEYS.map((s) => {
              const v = detailCore[s.key] as number;
              return (
                <div key={s.key} className="flex items-center justify-between gap-2">
                  <span className="inline-flex items-center gap-1.5 text-zinc-400">
                    <span className="h-2 w-2 rounded-sm" style={{ backgroundColor: s.color }} />
                    {s.label}
                  </span>
                  <span className={clsx("tabular-nums", v > 0 ? "text-zinc-200" : "text-zinc-600")}>
                    {formatTimeSlicePct(v)}
                  </span>
                </div>
              );
            })}
          </div>

          {softirqByCore && softirqByCore[detailCore.core_id] ? (
            <SoftirqRateRow stat={softirqByCore[detailCore.core_id]} />
          ) : (
            <div className="mt-2 text-[13px] text-zinc-500">
              该核 /proc/softirqs 速率未采集
            </div>
          )}
        </div>
      )}

      {safePerCore.length > 0 && (
        <div className="text-right text-xs tabular-nums text-zinc-500">
          全部核心 SoftIRQ 合计 {formatSoftirqRate(totalSoftirqRate)}
        </div>
      )}
    </div>
  );
}

function SoftirqRateRow({ stat }: { stat: SoftirqCoreStat }) {
  const items: Array<{ label: string; v: number; hot?: boolean }> = [
    { label: "NET_RX", v: stat.net_rx_per_sec, hot: (stat.net_rx_per_sec ?? 0) > 5000 },
    { label: "NET_TX", v: stat.net_tx_per_sec },
    { label: "BLOCK", v: stat.block_per_sec, hot: (stat.block_per_sec ?? 0) > 2000 },
    { label: "TIMER", v: stat.timer_per_sec },
  ];
  return (
    <div className="mt-2.5 border-t border-zinc-800/70 pt-2">
      <div className="mb-1 text-[13px] text-zinc-400">
        /proc/softirqs 速率（{formatSoftirqRate(stat.total_per_sec)} 总计）
      </div>
      <div className="grid grid-cols-2 gap-x-4 gap-y-1 text-[13px] sm:grid-cols-4">
        {items.map((it) => (
          <div key={it.label} className="flex items-center justify-between gap-2">
            <span className="text-zinc-400">{it.label}</span>
            <span className={clsx("tabular-nums", it.hot ? "text-amber-300" : "text-zinc-200")}>
              {formatSoftirqRate(it.v)}
            </span>
          </div>
        ))}
      </div>
    </div>
  );
}
