import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  AlertTriangle,
  ArrowDownToLine,
  Copy,
  Layers,
  Pause,
  Play,
  RefreshCw,
  Search,
  Terminal,
} from "lucide-react";
import { toast } from "sonner";
import { isAbortError } from "../utils/api";
import { usePolling } from "../utils/usePolling";
import type { DmesgEntry, NodeRecord, NodeTopologyResponse } from "../types/backplane";
import { copyTextToClipboard } from "../utils/thermal";
import {
  KERNEL_LOG_RETENTION_CAP,
  LEVEL_FILTERS,
  countByLevel,
  detectKernelLogFamily,
  levelBadgeText,
  levelBadgeTone,
  matchesLevelFilter,
  needsKernelLogResync,
  platformOriginLabel,
  resolveEntrySourceFamily,
  sourceBadgeText,
  type LevelFilterId,
} from "../utils/kernelLogs";

interface NodeKernelLogsViewProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
}


export function NodeKernelLogsView({ node, topo }: NodeKernelLogsViewProps) {
  const [entries, setEntries] = useState<DmesgEntry[]>([]);
  const [loading, setLoading] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const [levelFilter, setLevelFilter] = useState<LevelFilterId>("all");
  const [keyword, setKeyword] = useState("");
  const [liveRefresh, setLiveRefresh] = useState(false);
  const [autoScroll, setAutoScroll] = useState(true);
  const [renderLimit, setRenderLimit] = useState(800);
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const entriesCountRef = useRef(0);
  const inFlightRef = useRef(false);
  const requestSeqRef = useRef(0);
  const retentionCapRef = useRef(KERNEL_LOG_RETENTION_CAP);

  useEffect(() => {
    entriesCountRef.current = entries.length;
  }, [entries.length]);

  // 保留上限是 Master 全局配置（settings.retention.kernel_lines，默认 100000）。
  // 挂载时尽力拉取一次，让停滞检测在非默认（如更小）上限下同样生效；失败则沿用默认值。
  useEffect(() => {
    let cancelled = false;
    fetch("/api/v1/system/settings")
      .then((r) => (r.ok ? r.json() : null))
      .then((json) => {
        const cap = Number(
          (json as { retention?: { kernel_lines?: number } } | null)?.retention?.kernel_lines
        );
        if (!cancelled && Number.isFinite(cap) && cap > 0) {
          retentionCapRef.current = cap;
        }
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, []);

  const fetchLogs = useCallback(
    async (silent = false, signal?: AbortSignal) => {
      if (silent && inFlightRef.current) {
        return;
      }
      const seq = ++requestSeqRef.current;
      inFlightRef.current = true;
      if (!silent) setLoading(true);
      try {
        // On silent live ticks, skip re-downloading the entire Master archive and fetch only delta lines.
        let hasStored = entriesCountRef.current > 0;
        let sinceIdx = entriesCountRef.current;
        if (!silent) {
          const histResp = await fetch(`/api/v1/nodes/${node.id}/kernel-logs`, { signal });
          if (seq !== requestSeqRef.current) return;
          if (histResp.ok) {
            const histJson = await histResp.json();
            if (seq !== requestSeqRef.current) return;
            const stored = (histJson.entries as DmesgEntry[] | undefined) ?? [];
            if (stored.length > 0) {
              hasStored = true;
              sinceIdx = stored.length;
              entriesCountRef.current = stored.length;
              setEntries(stored);
              setErrorMsg(null);
            } else {
              sinceIdx = 0;
            }
          }
        }
        if (node.status !== "online") {
          if (!hasStored) {
            setErrorMsg("节点当前离线，且暂无已存储的内核日志");
          }
          return;
        }
        const postDmesg = (since: number) =>
          fetch(`/api/v1/nodes/${node.id}/command`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
              action: "dmesg_logs",
              params: { limit: 0, since_idx: since },
            }),
            signal,
          });
        const resp = await postDmesg(sinceIdx);
        if (seq !== requestSeqRef.current) return;
        const json = await resp.json();
        if (seq !== requestSeqRef.current) return;
        if (!resp.ok || !json.ok) {
          if (!hasStored) {
            setErrorMsg(json.error || `读取内核日志失败 (HTTP ${resp.status})`);
          } else if (!silent) {
            toast.warning(json.error || "实时刷新内核日志失败，当前展示已存储日志");
          }
          return;
        }
        setErrorMsg(null);
        const list = (json.data?.entries as DmesgEntry[] | undefined) ?? [];
        const isIncremental = Boolean(json.data?.incremental);
        if (isIncremental) {
          if (list.length > 0) {
            setEntries((prev) => {
              const next = [...prev, ...list];
              entriesCountRef.current = next.length;
              return next;
            });
          } else if (
            needsKernelLogResync({
              sinceIdx,
              total: Number(json.data?.total),
              retentionCap: retentionCapRef.current,
            })
          ) {
            // Master 归档已达保留上限（或游标已越过归档总量）：增量窗口
            // merged[since_idx:] 恒为空，实时刷新会静默停滞。做一次有界全量
            // 重同步（since_idx=0 → Master 返回按上限截断的完整归档），整体
            // 替换 entries，让新日志继续出现、过期条目随之消失。
            const resyncResp = await postDmesg(0);
            if (seq !== requestSeqRef.current) return;
            const resyncJson = await resyncResp.json();
            if (seq !== requestSeqRef.current) return;
            if (resyncResp.ok && resyncJson.ok) {
              const resyncList = (resyncJson.data?.entries as DmesgEntry[] | undefined) ?? [];
              entriesCountRef.current = resyncList.length;
              setEntries(resyncList);
            }
          }
        } else {
          entriesCountRef.current = list.length;
          setEntries(list);
        }
      } catch (err) {
        if (seq === requestSeqRef.current && !silent && !isAbortError(err)) {
          setErrorMsg(String(err));
        }
      } finally {
        if (seq === requestSeqRef.current) {
          inFlightRef.current = false;
          if (!silent) setLoading(false);
        }
      }
    },
    [node.id, node.status]
  );

  useEffect(() => {
    entriesCountRef.current = 0;
    inFlightRef.current = false;
    setEntries([]);
    setErrorMsg(null);
    setRenderLimit(800);
    fetchLogs();
  }, [fetchLogs]);

  // 实时刷新：usePolling 管理周期执行 / hidden 暂停 / 请求取消（离线时静默跳过）
  usePolling((signal) => fetchLogs(true, signal), {
    intervalMs: 3000,
    enabled: liveRefresh && node.status === "online",
    deps: [fetchLogs],
  });

  // Resolve the platform family from the node's reported OS, falling back to
  // entry sources when the OS string is unrecognized.
  const osFamily = useMemo(() => detectKernelLogFamily(node.host.os), [node.host.os]);
  const defaultSourceFamily = osFamily === "unknown" ? "linux" : osFamily;
  const entrySourceFamilies = useMemo(() => {
    const seen = new Set<string>();
    for (const e of entries) {
      seen.add(resolveEntrySourceFamily(e, defaultSourceFamily));
    }
    return seen;
  }, [entries, defaultSourceFamily]);
  const mixedSource = entrySourceFamilies.size > 1;

  const counts = useMemo(() => countByLevel(entries), [entries]);

  const filtered = useMemo(() => {
    const q = keyword.trim().toLowerCase();
    return entries.filter((e) => {
      if (!matchesLevelFilter(e.level, levelFilter)) return false;
      if (!q) return true;
      return (
        e.message.toLowerCase().includes(q) ||
        (e.time ?? "").toLowerCase().includes(q) ||
        (e.facility ?? "").toLowerCase().includes(q)
      );
    });
  }, [entries, levelFilter, keyword]);

  useEffect(() => {
    if (!autoScroll || !scrollRef.current) return;
    scrollRef.current.scrollTop = scrollRef.current.scrollHeight;
  }, [filtered, autoScroll]);

  const renderedEntries = useMemo(() => {
    if (filtered.length <= renderLimit) return filtered;
    return filtered.slice(filtered.length - renderLimit);
  }, [filtered, renderLimit]);

  const handleLogScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const nearBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 28;
    if (!nearBottom && autoScroll) {
      setAutoScroll(false);
    }
  };

  const handleCopy = async () => {
    const text = filtered
      .map((e) => {
        const src = e.source ? `[${sourceBadgeText(e) || e.source}] ` : "";
        return `${src}[${e.level}] ${e.time ? `[${e.time}] ` : ""}${e.message}`;
      })
      .join("\n");
    const ok = await copyTextToClipboard(text);
    if (ok) toast.success(`已复制 ${filtered.length} 条内核日志`);
    else toast.error("复制失败");
  };

  const kernelAlerts = topo.kernel_alerts ?? [];

  return (
    <div className="space-y-4">
      {kernelAlerts.length > 0 && (
        <section className="rounded-xl border border-amber-500/35 bg-amber-500/10 p-3.5">
          <div className="mb-2 flex items-center gap-2 text-xs font-semibold text-amber-300">
            <AlertTriangle className="h-4 w-4" />
            <span>硬件 / GPU 内核异常告警 ({kernelAlerts.length})</span>
          </div>
          <div className="max-h-36 space-y-1 overflow-y-auto font-mono text-[13px] text-amber-200/90">
            {kernelAlerts.map((line, i) => (
              <div key={i} className="border-b border-amber-500/15 py-0.5 last:border-b-0">
                {line}
              </div>
            ))}
          </div>
        </section>
      )}

      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        {/* Platform origin banner */}
        <div className="mb-3 flex flex-wrap items-center gap-x-3 gap-y-1.5 border-b border-zinc-800/80 pb-2.5 text-xs">
          <span className="inline-flex items-center gap-1.5 rounded-md border border-zinc-700 bg-zinc-950 px-2 py-0.5 font-semibold text-zinc-200">
            <Layers className="h-3.5 w-3.5 text-zinc-400" />
            <span>
              {node.host.os_pretty || node.host.os || "未知平台"}
            </span>
          </span>
          <span className="text-zinc-400">
            {platformOriginLabel(defaultSourceFamily)}
          </span>
          {mixedSource && (
            <span className="rounded border border-blue-500/35 bg-blue-500/10 px-1.5 py-0.5 text-[13px] text-blue-300">
              存储日志含多来源混合条目，行内以来源徽标区分
            </span>
          )}
          {!mixedSource && defaultSourceFamily === "linux" && (
            <span className="text-[13px] text-zinc-500">
              日志来源：dmesg 或 journalctl -k（取决于 Agent 可用性）
            </span>
          )}
        </div>

        {/* Controls bar */}
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-3">
          <div className="flex flex-wrap items-center gap-1.5">
            {LEVEL_FILTERS.map((f) => (
              <button
                key={f.id}
                type="button"
                onClick={() => setLevelFilter(f.id)}
                className={clsx(
                  "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs transition-colors",
                  levelFilter === f.id
                    ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                    : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                )}
              >
                <span>{f.label}</span>
                <span className="tabular-nums text-[13px] opacity-75">{counts[f.id]}</span>
              </button>
            ))}
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <div className="relative">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
              <input
                type="text"
                value={keyword}
                onChange={(e) => setKeyword(e.target.value)}
                placeholder="搜索内核日志..."
                className="w-44 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none sm:w-56"
              />
            </div>

            <button
              type="button"
              onClick={() => setLiveRefresh((v) => !v)}
              className={clsx(
                "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs",
                liveRefresh
                  ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
                  : "border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-zinc-700"
              )}
              title="每 3 秒自动拉取最新内核日志"
            >
              {liveRefresh ? <Pause className="h-3.5 w-3.5" /> : <Play className="h-3.5 w-3.5" />}
              <span>实时刷新</span>
            </button>

            <button
              type="button"
              onClick={() => setAutoScroll((v) => !v)}
              className={clsx(
                "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs",
                autoScroll
                  ? "border-sky-500/40 bg-sky-500/15 text-sky-300"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:border-zinc-700"
              )}
              title="收到新日志时自动滚动到底部"
            >
              <ArrowDownToLine className="h-3.5 w-3.5" />
              <span>自动滚动</span>
            </button>

            <button
              type="button"
              disabled={loading || node.status !== "online"}
              onClick={() => fetchLogs(false)}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            >
              <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
              <span>刷新</span>
            </button>

            <button
              type="button"
              disabled={filtered.length === 0}
              onClick={handleCopy}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            >
              <Copy className="h-3.5 w-3.5" />
              <span>复制</span>
            </button>
          </div>
        </div>

        {/* Log output box */}
        {errorMsg ? (
          <div className="rounded-lg border border-red-500/30 bg-red-500/10 px-4 py-6 text-center text-xs text-red-300">
            {errorMsg}
          </div>
        ) : (
          <div
            ref={scrollRef}
            onScroll={handleLogScroll}
            className="h-[58vh] min-h-[360px] overflow-y-auto rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-xs"
          >
            {loading && entries.length === 0 ? (
              <div className="flex h-full items-center justify-center gap-2 text-zinc-500">
                <Terminal className="h-4 w-4 animate-pulse" />
                <span>正在读取内核日志...</span>
              </div>
            ) : renderedEntries.length === 0 ? (
              <div className="flex h-full items-center justify-center text-zinc-500">
                暂无匹配的内核日志记录
              </div>
            ) : (
              <div className="space-y-1">
                {filtered.length > renderedEntries.length && (
                  <div className="mb-2 flex flex-wrap items-center justify-between gap-2 rounded border border-zinc-800 bg-zinc-900/70 px-2.5 py-1.5 text-[13px] text-zinc-400">
                    <span>
                      已持久化存储完整日志（当前匹配 {filtered.length} 条，展示最新 {renderedEntries.length} 条）
                    </span>
                    <div className="flex items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() => setRenderLimit((v) => v + 2000)}
                        className="bp-btn rounded border border-zinc-700 bg-zinc-950 px-2 py-0.5 text-zinc-200 hover:border-zinc-600"
                      >
                        加载更早 (+2000)
                      </button>
                      <button
                        type="button"
                        onClick={() => setRenderLimit(filtered.length)}
                        className="bp-btn rounded border border-blue-500/40 bg-blue-500/15 px-2 py-0.5 text-blue-200 hover:bg-blue-500/25"
                      >
                        展开全部 ({filtered.length})
                      </button>
                    </div>
                  </div>
                )}
                {renderedEntries.map((entry, idx) => {
                  const srcBadge = sourceBadgeText(entry);
                  return (
                    <div
                      key={idx}
                      className="flex items-start gap-2 rounded px-1.5 py-0.5 leading-relaxed hover:bg-zinc-900/80"
                    >
                      <span
                        className={clsx(
                          "mt-0.5 w-14 shrink-0 rounded border px-1 py-0.2 text-center text-xs font-semibold uppercase",
                          levelBadgeTone(entry.level)
                        )}
                        title={`原始级别: ${entry.level || "(缺省)"}`}
                      >
                        {levelBadgeText(entry.level)}
                      </span>
                      {srcBadge && (
                        <span
                          className="mt-0.5 hidden shrink-0 rounded border border-zinc-800 bg-zinc-900 px-1 py-0.2 text-xs text-zinc-500 lg:inline-block"
                          title="日志来源"
                        >
                          {srcBadge}
                        </span>
                      )}
                      {entry.time && (
                        <span className="shrink-0 text-[13px] text-zinc-500 tabular-nums">
                          {entry.time}
                        </span>
                      )}
                      <span className="min-w-0 break-all text-zinc-200">{entry.message}</span>
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        )}
      </section>
    </div>
  );
}
