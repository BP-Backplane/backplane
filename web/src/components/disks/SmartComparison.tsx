import { useCallback, useEffect, useMemo, useState } from "react";
import clsx from "clsx";
import { Check, Eraser, RefreshCw, Save, ShieldX } from "lucide-react";
import type { DiskManagementReport, PhysicalDiskDetail } from "../../types/backplane";
import {
  clearSmartBaseline,
  compareSmartWithBaseline,
  getSmartBaseline,
  normalizeSerial,
  saveSmartBaseline,
  updateSmartBaseline,
  type SmartBaselineComparison,
  type SmartBaselineRecord,
} from "../../utils/smartBaseline";

export interface SmartComparisonProps {
  nodeId: string;
  disk: PhysicalDiskDetail;
  report?: DiskManagementReport | null;
}

export function SmartComparison({ nodeId, disk, report }: SmartComparisonProps) {
  const [baseline, setBaseline] = useState<SmartBaselineRecord | null>(null);
  const serial = normalizeSerial(disk.serial);

  useEffect(() => {
    setBaseline(serial ? getSmartBaseline(nodeId, serial) : null);
  }, [nodeId, serial]);

  const comparison: SmartBaselineComparison | null = useMemo(
    () => (baseline && serial ? compareSmartWithBaseline(disk, baseline) : null),
    [baseline, disk, serial]
  );

  const handleSave = useCallback(() => {
    if (!serial) return;
    setBaseline(saveSmartBaseline(nodeId, disk));
  }, [disk, nodeId, serial]);

  const handleUpdate = useCallback(() => {
    if (!serial) return;
    setBaseline(updateSmartBaseline(nodeId, disk));
  }, [disk, nodeId, serial]);

  const handleClear = useCallback(() => {
    if (!serial) return;
    clearSmartBaseline(nodeId, serial);
    setBaseline(null);
  }, [nodeId, serial]);

  const handleSaveAll = useCallback(() => {
    for (const d of report?.physical_disks ?? []) {
      saveSmartBaseline(nodeId, d);
    }
    setBaseline(null);
  }, [nodeId, report]);

  if (!serial) {
    return (
      <div
        className="mb-3 rounded-lg border border-zinc-700/80 bg-zinc-900/60 px-3 py-2.5 text-[13px] text-zinc-400"
        data-testid="smart-baseline-notice"
      >
        未获取到可靠磁盘序列号，不自动匹配或保存基线（避免换盘后误对比）。
      </div>
    );
  }

  return (
    <div className="mb-3 space-y-2.5 rounded-lg border border-zinc-800/80 bg-zinc-900/60 px-3 py-2.5">
      <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1.5">
        <div className="flex items-center gap-2">
          <Save className="h-3.5 w-3.5 text-sky-400" />
          <span className="text-xs font-semibold text-zinc-100">SMART 健康基线</span>
          {comparison && (
            <span className="font-mono text-xs text-zinc-500">
              基线时间 {new Date(comparison.saved_at_unix * 1000).toLocaleString([], { hour12: false })}
            </span>
          )}
        </div>
        <div className="flex items-center gap-1.5">
          {comparison ? (
            <>
              <button
                type="button"
                onClick={handleUpdate}
                className="bp-btn inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-800 px-2 py-1 text-xs text-zinc-200 hover:bg-zinc-700"
              >
                <RefreshCw className="h-3 w-3" />
                更新基线
              </button>
              <button
                type="button"
                onClick={handleClear}
                className="bp-btn inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-800 px-2 py-1 text-xs text-zinc-200 hover:bg-zinc-700"
              >
                <Eraser className="h-3 w-3" />
                清除基线
              </button>
            </>
          ) : (
            <button
              type="button"
              onClick={handleSave}
              className="bp-btn inline-flex items-center gap-1 rounded border border-emerald-500/40 bg-emerald-500/15 px-2 py-1 text-xs text-emerald-300 hover:bg-emerald-500/25"
            >
              <Save className="h-3 w-3" />
              保存基线
            </button>
          )}
          {report && report.physical_disks.length > 0 && (
            <button
              type="button"
              onClick={handleSaveAll}
              className="bp-btn inline-flex items-center gap-1 rounded border border-sky-500/40 bg-sky-500/15 px-2 py-1 text-xs text-sky-300 hover:bg-sky-500/25"
            >
              <Save className="h-3 w-3" />
              全部硬盘保存基线
            </button>
          )}
        </div>
      </div>

      {comparison && (
        <div className="flex flex-wrap gap-1.5 font-mono text-xs tabular-nums">
          <DiffBadge label="坏扇区增量" value={comparison.newBadSectors} bad={comparison.newBadSectors > 0} />
          <DiffBadge label="不可纠正增量" value={comparison.uncorrectableDelta} bad={comparison.uncorrectableDelta > 0} />
          <DiffBadge label="NVMe 媒体错误增量" value={comparison.mediaErrorsDelta} bad={comparison.mediaErrorsDelta > 0} />
          <DiffBadge
            label="温度增量"
            value={comparison.tempDeltaC}
            bad={(comparison.tempDeltaC ?? 0) >= 8}
            suffix="°C"
          />
          <DiffBadge label="健康回退" value={comparison.healthRegression ? 1 : 0} bad={comparison.healthRegression} />
          <span
            className={clsx(
              "inline-flex items-center gap-1 rounded border px-1.5 py-0.5",
              comparison.degraded
                ? "border-rose-500/40 bg-rose-500/15 text-rose-300"
                : "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
            )}
          >
            {comparison.degraded ? <ShieldX className="h-3 w-3" /> : <Check className="h-3 w-3" />}
            {comparison.degraded ? "检测到劣化" : "与基线一致"}
          </span>
        </div>
      )}
    </div>
  );
}

function DiffBadge({
  label,
  value,
  bad,
  suffix = "",
}: {
  label: string;
  value: number | null;
  bad: boolean;
  suffix?: string;
}) {
  const display = value === null ? "-" : `${value > 0 ? "+" : ""}${value}${suffix}`;
  return (
    <span
      className={clsx(
        "inline-flex items-center gap-1 rounded border px-1.5 py-0.5",
        bad ? "border-amber-500/40 bg-amber-500/15 text-amber-300" : "border-zinc-700 bg-zinc-800/70 text-zinc-400"
      )}
    >
      {label} {display}
    </span>
  );
}