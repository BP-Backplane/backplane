import clsx from "clsx";
import type { GPUDynamicMetric } from "../types/backplane";

interface MetricRow {
  label: string;
  value: string;
  valueClassName?: string;
}

/**
 * Renders per-metric rows for GPU telemetry so each indicator occupies its own line.
 */
export function GpuMetricsInspectorCard({
  metric,
  showInterconnectSummary = false,
  className,
}: {
  metric: GPUDynamicMetric;
  showInterconnectSummary?: boolean;
  className?: string;
}) {
  const rows: MetricRow[] = [
    { label: "算力占用", value: `${metric.util_gpu_pct}%` },
    { label: "显存占用", value: `${metric.mem_used_mb} / ${metric.mem_total_mb} MiB` },
    { label: "温度", value: `${metric.temp_c}°C` },
    { label: "当前功耗", value: `${metric.power_w}W` },
  ];

  if (metric.power_limit_w > 0) {
    rows.push({ label: "功耗上限", value: `${metric.power_limit_w}W` });
  }

  rows.push(
    {
      label: "ECC 可纠正错误",
      value: String(metric.ecc_corrected),
      valueClassName: metric.ecc_corrected > 0 ? "text-amber-300" : "text-emerald-400",
    },
    {
      label: "ECC 不可纠正错误",
      value: String(metric.ecc_uncorrected),
      valueClassName: metric.ecc_uncorrected > 0 ? "text-rose-400" : "text-emerald-400",
    }
  );

  return (
    <div
      className={clsx(
        "space-y-1.5 rounded-lg border border-zinc-800 bg-zinc-950/70 p-2.5 text-xs tabular-nums",
        className
      )}
    >
      {rows.map((row) => (
        <div key={row.label} className="flex items-center justify-between gap-3">
          <span className="shrink-0 text-zinc-400">{row.label}</span>
          <span className={clsx("text-right font-mono", row.valueClassName ?? "text-zinc-100")}>
            {row.value}
          </span>
        </div>
      ))}

      {showInterconnectSummary && metric.interconnect && (
        <div className="space-y-1.5 border-t border-zinc-800/70 pt-1.5">
          <div className="flex items-center justify-between gap-3">
            <span className="shrink-0 text-zinc-400">{metric.interconnect.protocol} 活跃链路</span>
            <span className="text-right font-mono text-emerald-300">
              {metric.interconnect.active_links}/{metric.interconnect.total_links}
            </span>
          </div>
          {(metric.interconnect.bandwidth_uni_gbs ?? 0) > 0 && (
            <div className="flex items-center justify-between gap-3">
              <span className="shrink-0 text-zinc-400">{metric.interconnect.protocol} 单向带宽</span>
              <span className="text-right font-mono text-emerald-300">
                {metric.interconnect.bandwidth_uni_gbs} GB/s
              </span>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
