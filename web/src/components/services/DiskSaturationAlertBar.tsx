/**
 * 顶部磁盘 IO 吃满告警条：命中 high/critical 阈值时醒目提示，可一键跳转性能分析页。
 * 从 NodeServicesView 拆解，行为与样式与拆解前完全一致。
 */
import clsx from "clsx";
import { AlertTriangle, Gauge } from "lucide-react";
import type { SaturatedDiskSummary } from "../../utils/perf";
import { DISK_SATURATION_LABELS } from "../../utils/perf";

interface DiskSaturationAlertBarProps {
  saturatedDiskSummaries: SaturatedDiskSummary[];
  /** 可选：一键跳转主机「性能分析」页（磁盘 IO 吃满告警条使用） */
  onOpenPerf?: () => void;
}

export function DiskSaturationAlertBar({ saturatedDiskSummaries, onOpenPerf }: DiskSaturationAlertBarProps) {
  return (
    <div className="flex flex-wrap items-start justify-between gap-3 rounded-xl border border-red-500/40 bg-red-500/10 px-3.5 py-2.5">
      <div className="min-w-0 flex-1 space-y-1">
        <div className="flex items-center gap-2 text-xs font-semibold text-red-300">
          <AlertTriangle className="h-4 w-4 shrink-0" />
          <span>
            磁盘 IO 吃满告警：{saturatedDiskSummaries.length} 个块设备高压/饱和，可能拖慢整机与关联服务
          </span>
        </div>
        <div className="space-y-0.5">
          {saturatedDiskSummaries.map((s) => {
            const levelMeta = DISK_SATURATION_LABELS[s.level];
            const util = s.disk.util_pct ?? 0;
            const awaitMs = s.disk.await_ms ?? 0;
            const inFlight = s.disk.in_flight ?? 0;
            return (
              <div key={s.disk.name} className="flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[11px] text-red-200/90">
                <span className="font-mono font-medium text-red-200">{s.disk.name}</span>
                <span
                  className={clsx(
                    "inline-block rounded border px-1 py-0.5 text-[10px] font-medium",
                    levelMeta.cls
                  )}
                >
                {levelMeta.label}
                </span>
                <span className="tabular-nums text-zinc-400">
                  util {util.toFixed(1)}% · await {awaitMs.toFixed(1)}ms · 队列 {Math.round(inFlight)}
                </span>
                {s.reasons.length > 0 && (
                  <span className="text-red-300/80">（{s.reasons.join("，")}）</span>
                )}
              </div>
            );
          })}
        </div>
      </div>
      {onOpenPerf && (
        <button
          type="button"
          onClick={onOpenPerf}
          title="跳转主机「性能分析」页查看磁盘 IO 诊断与归因"
          className="bp-btn inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-red-500/50 bg-red-500/15 px-2.5 py-1.5 text-xs font-medium text-red-200 hover:bg-red-500/25"
        >
          <Gauge className="h-3.5 w-3.5" />
          查看性能分析
        </button>
      )}
    </div>
  );
}