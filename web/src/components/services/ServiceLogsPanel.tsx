/**
 * 服务详情与日志面板（Sub-tab 1 右列）：journald/log show/EventLog 日志展示、过滤、实时刷新与复制。
 * 行为与样式与拆解前完全一致，仅做结构内聚。
 */
import { useEffect, useRef } from "react";
import clsx from "clsx";
import {
  ArrowDownToLine,
  Copy,
  Pause,
  Play,
  RefreshCw,
  Search,
  Terminal,
  X,
} from "lucide-react";
import type { ServiceLogEntry, ServiceUnit } from "../../types/backplane";
import type { ServiceManagerKind } from "../../utils/serviceManager";
import {
  logLevelBadgeTone,
  logSourceHint,
  serviceDisplayTitle,
} from "../../utils/serviceManager";
import { formatBytes } from "../../utils/thermal";
import {
  formatCPUTime,
  formatRate,
  LOG_LEVEL_FILTERS,
  type LogLevelFilter,
} from "./formatters";

interface ServiceLogsPanelProps {
  managerKind: ServiceManagerKind;
  selectedUnit: string;
  selectedServiceObj: ServiceUnit | null;
  logEntries: ServiceLogEntry[];
  filteredLogs: ServiceLogEntry[];
  logsLoading: boolean;
  logsError: string | null;
  logLines: 100 | 200 | 500;
  setLogLines: (n: 100 | 200 | 500) => void;
  logLevel: LogLevelFilter;
  setLogLevel: (f: LogLevelFilter) => void;
  logSearch: string;
  setLogSearch: (v: string) => void;
  logLiveRefresh: boolean;
  setLogLiveRefresh: (updater: (prev: boolean) => boolean) => void;
  logAutoScroll: boolean;
  setLogAutoScroll: (updater: (prev: boolean) => boolean) => void;
  fetchServiceLogs: (unit: string, quiet?: boolean) => Promise<void>;
  copySelectedLogs: () => Promise<void>;
  onClose: () => void;
}

export function ServiceLogsPanel({
  managerKind,
  selectedUnit,
  selectedServiceObj,
  logEntries,
  filteredLogs,
  logsLoading,
  logsError,
  logLines,
  setLogLines,
  logLevel,
  setLogLevel,
  logSearch,
  setLogSearch,
  logLiveRefresh,
  setLogLiveRefresh,
  logAutoScroll,
  setLogAutoScroll,
  fetchServiceLogs,
  copySelectedLogs,
  onClose,
}: ServiceLogsPanelProps) {
  const logContainerRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (!logAutoScroll || !logContainerRef.current) return;
    logContainerRef.current.scrollTop = logContainerRef.current.scrollHeight;
  }, [filteredLogs, logAutoScroll]);

  return (
    <section className="lg:col-span-5 flex flex-col rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-3 flex items-start justify-between gap-2 border-b border-zinc-800/80 pb-3">
        <div className="min-w-0">
          <div className="flex items-center gap-2">
            <Terminal className="h-4 w-4 shrink-0 text-sky-400" />
            <h3 className="truncate font-mono text-sm font-semibold text-zinc-100">
              {selectedServiceObj
                ? serviceDisplayTitle(managerKind, selectedServiceObj).primary
                : selectedUnit}
            </h3>
          </div>
          {selectedServiceObj &&
            serviceDisplayTitle(managerKind, selectedServiceObj).secondary && (
              <div className="mt-0.5 truncate font-mono text-[11px] text-zinc-400">
                {serviceDisplayTitle(managerKind, selectedServiceObj).secondary}
              </div>
            )}
          <div className="mt-1 text-[10px] text-zinc-500">{logSourceHint(managerKind)}</div>
          {selectedServiceObj && (
            <div className="mt-1.5 flex flex-wrap gap-x-3 gap-y-1 text-[11px] text-zinc-400 tabular-nums">
              <span>CPU 累计：{formatCPUTime(selectedServiceObj.cpu_usage_nsec)}</span>
              <span>内存：{selectedServiceObj.memory_bytes ? formatBytes(selectedServiceObj.memory_bytes) : "-"}</span>
              <span>
                磁盘 IO：R {formatRate(selectedServiceObj.disk_read_bps)} / W {formatRate(selectedServiceObj.disk_write_bps)}
              </span>
              <span>
                网络：↓ {formatRate(selectedServiceObj.net_rx_bps)} / ↑ {formatRate(selectedServiceObj.net_tx_bps)}
              </span>
              <span>重启次数：{selectedServiceObj.restarts ?? 0}</span>
            </div>
          )}
        </div>
        <button
          type="button"
          onClick={onClose}
          className="rounded-lg border border-zinc-800 bg-zinc-950 p-1 text-zinc-400 hover:text-zinc-200"
          title="关闭日志面板"
        >
          <X className="h-3.5 w-3.5" />
        </button>
      </div>

      <div className="mb-2.5 space-y-2">
        <div className="flex flex-wrap items-center gap-1">
          {LOG_LEVEL_FILTERS.map((f) => (
            <button
              key={f.id}
              type="button"
              onClick={() => setLogLevel(f.id)}
              className={clsx(
                "bp-btn rounded border px-2 py-0.5 text-[11px]",
                logLevel === f.id
                  ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              {f.label}
            </button>
          ))}
          <select
            value={logLines}
            onChange={(e) => setLogLines(Number(e.target.value) as 100 | 200 | 500)}
            className="ml-auto rounded border border-zinc-800 bg-zinc-950 px-2 py-0.5 text-[11px] text-zinc-300 focus:border-blue-500 focus:outline-none"
            title="拉取日志行数"
          >
            <option value={100}>100 行</option>
            <option value={200}>200 行</option>
            <option value={500}>500 行</option>
          </select>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          <div className="relative min-w-[140px] flex-1">
            <Search className="pointer-events-none absolute left-2 top-1/2 h-3 w-3 -translate-y-1/2 text-zinc-500" />
            <input
              type="text"
              value={logSearch}
              onChange={(e) => setLogSearch(e.target.value)}
              placeholder="过滤服务日志..."
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 py-1 pl-7 pr-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
            />
          </div>

          <button
            type="button"
            onClick={() => setLogLiveRefresh((v) => !v)}
            className={clsx(
              "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[11px]",
              logLiveRefresh
                ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-zinc-700"
            )}
            title="每 3 秒实时刷新该服务日志"
          >
            {logLiveRefresh ? <Pause className="h-3 w-3" /> : <Play className="h-3 w-3" />}
            <span>实时刷新</span>
          </button>

          <button
            type="button"
            onClick={() => setLogAutoScroll((v) => !v)}
            className={clsx(
              "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[11px]",
              logAutoScroll
                ? "border-sky-500/40 bg-sky-500/15 text-sky-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:border-zinc-700"
            )}
            title="新日志到达时自动滚动到底部"
          >
            <ArrowDownToLine className="h-3 w-3" />
            <span>自动滚动</span>
          </button>

          <button
            type="button"
            disabled={logsLoading}
            onClick={() => fetchServiceLogs(selectedUnit, false)}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[11px] text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            title="手动刷新日志"
          >
            <RefreshCw className={clsx("h-3 w-3", logsLoading && "animate-spin")} />
          </button>

          <button
            type="button"
            disabled={filteredLogs.length === 0}
            onClick={copySelectedLogs}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[11px] text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            title="复制当前日志"
          >
            <Copy className="h-3 w-3" />
          </button>
        </div>
      </div>

      {logsError && (
        <div className="mb-2 rounded-lg border border-red-500/35 bg-red-500/10 px-2.5 py-1.5 text-[11px] text-red-300">
          {logsError}
        </div>
      )}

      <div
        ref={logContainerRef}
        className="h-[510px] overflow-y-auto rounded-lg border border-zinc-800/90 bg-zinc-950/95 p-2 font-mono text-[11px]"
      >
        {logsLoading && logEntries.length === 0 ? (
          <div className="py-12 text-center text-zinc-500">
            {managerKind === "scm"
              ? "正在拉取 Windows EventLog 日志..."
              : managerKind === "launchd"
                ? "正在拉取 log show 日志..."
                : "正在拉取 journalctl 日志..."}
          </div>
        ) : filteredLogs.length === 0 ? (
          <div className="py-12 text-center text-zinc-500">暂无匹配的服务日志</div>
        ) : (
          <div className="space-y-1">
            {filteredLogs.map((entry, idx) => (
              <div
                key={idx}
                className="flex items-start gap-1.5 rounded px-1.5 py-0.5 hover:bg-zinc-900/75"
              >
                <span
                  className={clsx(
                    "mt-0.5 shrink-0 rounded border px-1 py-0.2 text-center text-[10px] uppercase",
                    entry.level.length > 6 ? "min-w-[52px]" : "w-12",
                    logLevelBadgeTone(entry.level)
                  )}
                >
                  {entry.level}
                </span>
                {entry.time && (
                  <span className="shrink-0 text-zinc-500 tabular-nums">{entry.time}</span>
                )}
                <span className="min-w-0 flex-1 break-all text-zinc-200">
                  {entry.message}
                </span>
              </div>
            ))}
          </div>
        )}
      </div>
    </section>
  );
}