import { useEffect, useMemo, useRef, useState } from "react";
import { BellRing, Loader2, Clock, X } from "lucide-react";
import clsx from "clsx";
import type { AlertEvent, DmesgEntry, HostMetricSample } from "../../types/backplane";
import {
  alertTypeLabel,
  formatUnixTime,
  relativeTimeLabel,
  severityLabel,
  severityTone,
  statusLabel,
  statusTone,
} from "../../utils/alerts";
import {
  computeIncidentStats,
  correlateSiblingAlerts,
  filterMetricsInWindow,
  incidentWindow,
  splitIncidentKernelLogs,
} from "../../utils/incidentTimeline";
import { DeliveryBadge } from "./EventsSection";

// ---------------------------------------------------------------------------
// F-02：告警事件详情抽屉（IncidentDrawer）。
// 展示以 triggered_at_unix 为中心、前后各 15 分钟的系统状态，
// 包括指标关键统计、兄弟告警关联、内核日志时间轴与无可靠时间戳日志分区。
// role="dialog" + aria-modal="true"，Escape 关闭，卸载/切换事件时中止在途请求。
// ---------------------------------------------------------------------------

export interface IncidentDrawerProps {
  event: AlertEvent;
  /** 告警中心全量事件（用于兄弟告警关联），可为空数组。 */
  events: AlertEvent[];
  onClose: () => void;
}

export function IncidentDrawer({ event, events, onClose }: IncidentDrawerProps) {
  const [metrics, setMetrics] = useState<HostMetricSample[]>([]);
  const [logs, setLogs] = useState<DmesgEntry[]>([]);
  const [metricsLoading, setMetricsLoading] = useState(false);
  const [logsLoading, setLogsLoading] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const closeBtnRef = useRef<HTMLButtonElement | null>(null);
  const abortRef = useRef<AbortController | null>(null);
  const requestIdRef = useRef(0);

  const win = useMemo(() => incidentWindow(event.triggered_at_unix), [event.triggered_at_unix]);

  // 打开时聚焦关闭按钮，方便键盘用户直接 Escape/Enter 操作。
  useEffect(() => {
    closeBtnRef.current?.focus();
  }, []);

  // 卸载/切换事件时中止在途请求，避免旧响应写回新事件状态。
  useEffect(() => {
    return () => {
      abortRef.current?.abort();
    };
  }, []);

  useEffect(() => {
    const requestId = ++requestIdRef.current;
    abortRef.current?.abort();
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    setMetrics([]);
    setLogs([]);
    setErrorMsg(null);
    setMetricsLoading(true);
    setLogsLoading(true);

    void fetch(
      `/api/v1/nodes/${encodeURIComponent(event.node_id)}/metrics/history?since_ts=${
        event.triggered_at_unix - 900
      }`,
      { signal: ctrl.signal }
    )
      .then((r) => (r.ok ? r.json() : Promise.reject(new Error(`HTTP ${r.status}`))))
      .then((json) => {
        if (requestId !== requestIdRef.current) return;
        setMetrics((json.history as HostMetricSample[] | undefined) ?? []);
        setMetricsLoading(false);
      })
      .catch((err) => {
        if (requestId !== requestIdRef.current) return;
        if ((err as { name?: string }).name === "AbortError") return;
        setMetricsLoading(false);
        setErrorMsg(`加载指标失败: ${String(err)}`);
      });

    void fetch(`/api/v1/nodes/${encodeURIComponent(event.node_id)}/kernel-logs`, {
      signal: ctrl.signal,
    })
      .then((r) => (r.ok ? r.json() : Promise.reject(new Error(`HTTP ${r.status}`))))
      .then((json) => {
        if (requestId !== requestIdRef.current) return;
        setLogs((json.entries as DmesgEntry[] | undefined) ?? []);
        setLogsLoading(false);
      })
      .catch((err) => {
        if (requestId !== requestIdRef.current) return;
        if ((err as { name?: string }).name === "AbortError") return;
        setLogsLoading(false);
        setErrorMsg(`加载内核日志失败: ${String(err)}`);
      });
  }, [event.node_id, event.triggered_at_unix]);

  // 事件窗口内指标关键统计。
  const stats = useMemo(() => computeIncidentStats(metrics), [metrics]);
  // 兄弟告警关联。
  const siblings = useMemo(() => correlateSiblingAlerts(events, event), [events, event]);
  // 内核日志时间轴拆分。
  const logSplit = useMemo(() => splitIncidentKernelLogs(logs, event), [logs, event]);
  const windowMetrics = useMemo(() => filterMetricsInWindow(metrics, win), [metrics, win]);

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === "Escape") {
      e.stopPropagation();
      onClose();
    }
  };

  return (
    <div
      className="fixed inset-0 z-50 flex justify-end"
      role="dialog"
      aria-modal="true"
      aria-label={`告警事件详情：${event.title}`}
      onKeyDown={handleKeyDown}
    >
      <div className="absolute inset-0 bg-black/60" aria-hidden="true" onClick={onClose} />
      <div className="relative flex h-full w-full max-w-xl flex-col border-l border-zinc-800 bg-zinc-950 shadow-2xl">
        {/* 头部 */}
        <div className="flex items-start justify-between gap-3 border-b border-zinc-800/90 p-4">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-1.5">
              <span
                className={clsx(
                  "rounded border px-1.5 py-0.5 text-xs font-semibold",
                  severityTone(event.severity)
                )}
              >
                {severityLabel(event.severity)}
              </span>
              <span
                className={clsx(
                  "rounded border px-1.5 py-0.5 text-xs",
                  statusTone(event.status)
                )}
              >
                {statusLabel(event.status)}
              </span>
              <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 text-xs text-zinc-400">
                {alertTypeLabel(event.rule_type)}
              </span>
              <DeliveryBadge event={event} />
            </div>
            <h2 className="mt-1 truncate text-sm font-semibold text-zinc-100">{event.title}</h2>
            <p className="mt-0.5 break-all text-xs text-zinc-400">
              {event.hostname || event.node_id} · {event.detail || "无详情"}
            </p>
            <p className="mt-0.5 text-xs text-zinc-500">
              触发于 {formatUnixTime(event.triggered_at_unix)}（{relativeTimeLabel(event.triggered_at_unix)}）
              {event.resolved_at_unix ? ` · 恢复于 ${formatUnixTime(event.resolved_at_unix)}` : ""}
              {event.acked_at_unix ? ` · 确认于 ${formatUnixTime(event.acked_at_unix)}` : ""}
            </p>
          </div>
          <button
            ref={closeBtnRef}
            type="button"
            onClick={onClose}
            aria-label="关闭详情"
            className="bp-btn inline-flex shrink-0 items-center justify-center rounded-lg border border-zinc-800 bg-zinc-950 p-1.5 text-zinc-400 hover:text-zinc-100"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* 正文 */}
        <div className="flex-1 space-y-4 overflow-y-auto p-4">
          {errorMsg && (
            <div className="rounded-lg border border-red-500/30 bg-red-500/10 px-3 py-3 text-xs text-red-300">
              {errorMsg}
            </div>
          )}

          {/* 事件窗口指标关键统计 */}
          <section>
            <h3 className="mb-2 flex items-center gap-1.5 text-xs font-semibold text-zinc-300">
              <Clock className="h-3.5 w-3.5" />
              前后 15 分钟关键指标
            </h3>
            {metricsLoading ? (
              <div className="flex items-center gap-2 rounded-lg border border-zinc-800 bg-zinc-900/60 px-3 py-4 text-xs text-zinc-500">
                <Loader2 className="h-4 w-4 animate-spin" />
                <span>正在加载指标...</span>
              </div>
            ) : windowMetrics.length === 0 ? (
              <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-3 py-4 text-xs text-zinc-500">
                该事件窗口内无指标采样
              </div>
            ) : (
              <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
                <StatCard label="CPU 峰值" value={`${stats.cpuMax}%`} />
                <StatCard label="CPU 均值" value={`${stats.cpuAvg}%`} />
                <StatCard label="内存峰值" value={`${stats.memMax}%`} />
                <StatCard label="内存均值" value={`${stats.memAvg}%`} />
                <StatCard label="磁盘读峰值" value={formatBytes(stats.diskReadMax)} />
                <StatCard label="磁盘写峰值" value={formatBytes(stats.diskWriteMax)} />
                <StatCard label="磁盘 IOPS 峰值" value={`${stats.iopsMax}`} />
                <StatCard label="采样点数" value={`${stats.count}`} />
              </div>
            )}
          </section>

          {/* 兄弟告警关联 */}
          {siblings.length > 0 && (
            <section>
              <h3 className="mb-2 flex items-center gap-1.5 text-xs font-semibold text-zinc-300">
                <BellRing className="h-3.5 w-3.5" />
                同节点窗口内关联告警（{siblings.length}）
              </h3>
              <div className="space-y-1.5">
                {siblings.map((ev) => (
                  <div
                    key={ev.id}
                    className="flex items-start gap-2 rounded-lg border border-zinc-800 bg-zinc-900/60 px-3 py-2 text-xs"
                  >
                    <span
                      className={clsx(
                        "mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-[11px]",
                        severityTone(ev.severity)
                      )}
                    >
                      {severityLabel(ev.severity)}
                    </span>
                    <div className="min-w-0 flex-1">
                      <div className="font-semibold text-zinc-100">{ev.title}</div>
                      <div className="text-zinc-500">
                        {formatUnixTime(ev.triggered_at_unix)} · {relativeTimeLabel(ev.triggered_at_unix)}
                      </div>
                    </div>
                  </div>
                ))}
              </div>
            </section>
          )}

          {/* 内核日志时间轴 */}
          <section>
            <h3 className="mb-2 text-xs font-semibold text-zinc-300">内核日志（前后 15 分钟）</h3>
            {logsLoading ? (
              <div className="flex items-center gap-2 rounded-lg border border-zinc-800 bg-zinc-900/60 px-3 py-4 text-xs text-zinc-500">
                <Loader2 className="h-4 w-4 animate-spin" />
                <span>正在加载内核日志...</span>
              </div>
            ) : logSplit.correlated.length === 0 ? (
              <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-3 py-4 text-xs text-zinc-500">
                该事件窗口内无可对齐的内核日志
              </div>
            ) : (
              <ul className="space-y-1.5">
                {logSplit.correlated.map(({ time, entry }) => (
                  <li key={`${time}-${entry.message}`} className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-3 py-2 text-xs">
                    <span className="mr-2 font-mono text-zinc-500 tabular-nums">
                      {formatUnixTime(time)}
                    </span>
                    <span className="break-all text-zinc-200">{entry.message}</span>
                  </li>
                ))}
              </ul>
            )}
          </section>

          {/* 无可靠时间戳日志 */}
          {logSplit.untimestamped.length > 0 && (
            <section>
              <h3 className="mb-2 text-xs font-semibold text-zinc-300">
                无可靠时间戳日志（{logSplit.untimestamped.length}）
              </h3>
              <ul className="space-y-1.5">
                {logSplit.untimestamped.map((entry, i) => (
                  <li key={`u-${i}-${entry.message}`} className="rounded-lg border border-zinc-800 bg-zinc-900/40 px-3 py-2 text-xs">
                    <span className="break-all text-zinc-400">{entry.message}</span>
                  </li>
                ))}
              </ul>
            </section>
          )}
        </div>
      </div>
    </div>
  );
}

function StatCard({ label, value }: { label: string; value: string }) {
  return (
    <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-3 py-2">
      <div className="text-[11px] text-zinc-500">{label}</div>
      <div className="mt-0.5 truncate text-sm font-semibold text-zinc-100 tabular-nums">{value}</div>
    </div>
  );
}

function formatBytes(n: number): string {
  if (n <= 0) return "0 B/s";
  const units = ["B/s", "KB/s", "KB/s", "MB/s", "MB/s"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}