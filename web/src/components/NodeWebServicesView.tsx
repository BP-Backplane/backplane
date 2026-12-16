import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  AlertTriangle,
  Globe,
  KeyRound,
  Loader2,
  Pause,
  Play,
  Plus,
  RefreshCw,
  Search,
  Settings2,
  Trash2,
  X,
} from "lucide-react";
import { toast } from "sonner";
import { isAbortError } from "../utils/api";
import { usePolling } from "../utils/usePolling";
import type {
  NodeRecord,
  NodeTopologyResponse,
  PortBinding,
  WebSvcDiscovery,
  WebSvcKind,
  WebSvcMetric,
  WebSvcTargetConfig,
  WebSvcTargetView,
} from "../types/backplane";
import { CustomSelect } from "./CustomSelect";
import { SkeletonBlock } from "./Skeleton";
import {
  buildWebSvcTargetPayload,
  commonWebSvcMetrics,
  coreWebSvcMetrics,
  emptyWebSvcTargetForm,
  filterWebSvcRowsByKind,
  formatCollectedAt,
  mergeWebSvcRows,
  webSvcRowsStatusSummary,
  webSvcStatusBadge,
  webSvcStatusSourceBadge,
  webSvcTargetViewToForm,
  webservicesUnavailableHint,
  WEBSVC_KIND_FILTERS,
  WEBSVC_KIND_LABELS,
  validateWebSvcTargetForm,
  type WebSvcKindFilter,
  type WebSvcTargetFormInput,
} from "../utils/webservices";

interface NodeWebServicesViewProps {
  node: NodeRecord;
  topo?: NodeTopologyResponse;
}

interface WebservicesData {
  discoveries: WebSvcDiscovery[];
  metrics: WebSvcMetric[];
  collected_at_unix: number;
}

const POLL_INTERVAL_MS = 10_000;

function metricToneCls(tone?: "warn" | "bad"): string | undefined {
  if (tone === "bad") return "text-red-300";
  if (tone === "warn") return "text-amber-300";
  return undefined;
}

export function NodeWebServicesView({ node, topo }: NodeWebServicesViewProps) {
  const [data, setData] = useState<WebservicesData | null>(null);
  const [targets, setTargets] = useState<WebSvcTargetView[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [autoPoll, setAutoPoll] = useState(false);
  const [kindFilter, setKindFilter] = useState<WebSvcKindFilter>("all");
  const [search, setSearch] = useState("");
  const [targetsOpen, setTargetsOpen] = useState(false);
  const inFlightRef = useRef(false);
  const online = node.status === "online";

  const fetchMetrics = useCallback(
    async (quiet = false, signal?: AbortSignal) => {
      if (quiet && inFlightRef.current) return;
      if (!online) {
        setError("主机当前离线，无法采集 Web 服务指标（展示最近一次数据）");
        return;
      }
      inFlightRef.current = true;
      if (!quiet) setLoading(true);
      setError(null);
      try {
        const res = await fetch(`/api/v1/nodes/${encodeURIComponent(node.id)}/webservices-metrics`, { signal });
        const payload = await res.json().catch(() => null);
        if (!res.ok || !payload) {
          setError(`采集 Web 服务指标失败 (HTTP ${res.status})`);
          return;
        }
        setData({
          discoveries: Array.isArray(payload.discoveries) ? (payload.discoveries as WebSvcDiscovery[]) : [],
          metrics: Array.isArray(payload.metrics) ? (payload.metrics as WebSvcMetric[]) : [],
          collected_at_unix: typeof payload.collected_at_unix === "number" ? payload.collected_at_unix : 0,
        });
      } catch (err) {
        if (!isAbortError(err)) setError(`请求 Web 服务指标异常: ${String(err)}`);
      } finally {
        inFlightRef.current = false;
        if (!quiet) setLoading(false);
      }
    },
    [node.id, online]
  );

  const fetchTargets = useCallback(async () => {
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(node.id)}/webservices-targets`);
      const payload = await res.json().catch(() => null);
      if (!res.ok || !payload) return;
      setTargets(Array.isArray(payload.targets) ? (payload.targets as WebSvcTargetView[]) : []);
    } catch {
      // 目标列表加载失败不阻断主视图
    }
  }, [node.id]);

  useEffect(() => {
    setData(null);
    setAutoPoll(false);
    setKindFilter("all");
    void fetchMetrics(false);
    void fetchTargets();
  }, [fetchMetrics, fetchTargets]);

  // 自动轮询：usePolling 管理周期执行 / hidden 暂停 / 请求取消
  usePolling((signal) => fetchMetrics(true, signal), {
    intervalMs: POLL_INTERVAL_MS,
    enabled: autoPoll && online,
    deps: [fetchMetrics],
  });

  const rows = useMemo(() => mergeWebSvcRows(data?.discoveries ?? [], data?.metrics ?? []), [data]);

  const filteredRows = useMemo(() => {
    const kw = search.trim().toLowerCase();
    return filterWebSvcRowsByKind(rows, kindFilter).filter((r) => {
      if (!kw) return true;
      return (
        r.name.toLowerCase().includes(kw) ||
        (r.discovery?.unit_name ?? "").toLowerCase().includes(kw) ||
        r.kind.toLowerCase().includes(kw)
      );
    });
  }, [rows, kindFilter, search]);

  const summary = useMemo(() => webSvcRowsStatusSummary(filteredRows), [filteredRows]);

  const deleteTarget = useCallback(
    async (targetId: string, name: string) => {
      if (!window.confirm(`确认删除目标「${name}」？相关凭据将一并清除。`)) return;
      try {
        const res = await fetch(
          `/api/v1/nodes/${encodeURIComponent(node.id)}/webservices-targets/${encodeURIComponent(targetId)}`,
          { method: "DELETE" }
        );
        const payload = await res.json().catch(() => null);
        if (!res.ok || !payload?.ok) {
          toast.error(payload?.error || `删除目标失败 (HTTP ${res.status})`);
          return;
        }
        toast.success(`已删除目标「${name}」`);
        void fetchTargets();
        void fetchMetrics(true);
      } catch (err) {
        toast.error(`删除目标异常: ${String(err)}`);
      }
    },
    [node.id, fetchTargets, fetchMetrics]
  );

  const kindCounts = useMemo(() => {
    const counts = new Map<WebSvcKindFilter, number>();
    counts.set("all", rows.length);
    for (const f of WEBSVC_KIND_FILTERS) {
      if (f.id === "all") continue;
      counts.set(f.id, rows.filter((r) => r.kind === f.id).length);
    }
    return counts;
  }, [rows]);

  return (
    <div className="space-y-4">
      {/* 顶部操作栏：过滤 + 定时轮询 + 手动刷新 + 目标配置 */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-3.5 py-2.5">
        <div className="flex flex-wrap items-center gap-1.5">
          {WEBSVC_KIND_FILTERS.map((f) => (
            <button
              key={f.id}
              type="button"
              onClick={() => setKindFilter(f.id)}
              className={clsx(
                "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs",
                kindFilter === f.id
                  ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              <span>{f.label}</span>
              <span className="tabular-nums text-[13px] opacity-75">{kindCounts.get(f.id) ?? 0}</span>
            </button>
          ))}
          <div className="relative ml-1">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
            <input
              type="text"
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              placeholder="搜索实例 / 单元..."
              className="w-48 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
            />
          </div>
        </div>

        <div className="flex items-center gap-2">
          {data && (
            <span className="rounded-full border border-zinc-800 bg-zinc-900 px-2 py-0.5 text-[13px] tabular-nums text-zinc-400">
              {formatCollectedAt(data.collected_at_unix)}
            </span>
          )}
          <button
            type="button"
            onClick={() => setAutoPoll((v) => !v)}
            disabled={!online}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs disabled:opacity-40",
              autoPoll
                ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-zinc-700"
            )}
            title={`每 ${POLL_INTERVAL_MS / 1000} 秒自动轮询 Web 服务指标`}
          >
            {autoPoll ? <Pause className="h-3.5 w-3.5" /> : <Play className="h-3.5 w-3.5" />}
            <span>定时轮询</span>
          </button>
          <button
            type="button"
            disabled={loading || !online}
            onClick={() => void fetchMetrics(false)}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            <span>{loading ? "采集中..." : "刷新"}</span>
          </button>
          <button
            type="button"
            onClick={() => setTargetsOpen(true)}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/35 bg-sky-500/10 px-2.5 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20"
          >
            <Settings2 className="h-3.5 w-3.5" />
            <span>目标与凭据</span>
            {targets.length > 0 && (
              <span className="rounded bg-sky-500/20 px-1.5 text-xs tabular-nums text-sky-200">
                {targets.length}
              </span>
            )}
          </button>
        </div>
      </div>

      {error && (
        <div className="flex items-center gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-300">
          <AlertTriangle className="h-4 w-4 shrink-0" />
          <span>{error}</span>
        </div>
      )}

      {/* 状态汇总条 */}
      {rows.length > 0 && (
        <div className="flex flex-wrap items-center gap-2 text-[13px] tabular-nums text-zinc-400">
          <span className="inline-flex items-center gap-1">
            <Globe className="h-3.5 w-3.5 text-sky-400" />
            共发现 {rows.length} 个 Web 服务实例
          </span>
          <span className="text-emerald-300">健康 {summary.healthy}</span>
          <span className="text-amber-300">降级 {summary.degraded}</span>
          <span className="text-red-300">停止 {summary.down}</span>
          <span className="text-sky-300">待配置 {summary.partial}</span>
        </div>
      )}

      {/* 实例卡片列表 */}
      {loading && !data ? (
        <div className="grid grid-cols-1 gap-3 xl:grid-cols-2">
          {Array.from({ length: 4 }, (_, i) => (
            <div key={i} className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 p-3.5">
              <div className="flex items-center justify-between gap-2">
                <SkeletonBlock className="h-4 w-1/3" />
                <SkeletonBlock className="h-5 w-16 rounded-full" />
              </div>
              <SkeletonBlock className="mt-2.5 h-3.5 w-3/5" />
              <div className="mt-3 grid grid-cols-3 gap-2">
                <SkeletonBlock className="h-10" />
                <SkeletonBlock className="h-10" />
                <SkeletonBlock className="h-10" />
              </div>
            </div>
          ))}
        </div>
      ) : filteredRows.length === 0 ? (
        <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 py-12 text-center">
          <Globe className="mx-auto h-6 w-6 text-zinc-600" />
          <p className="mt-2 text-xs text-zinc-500">
            {rows.length === 0
              ? "未自动发现 Web 服务实例（Nginx / Apache / PHP-FPM / MySQL / Tomcat）"
              : "没有匹配当前过滤条件的实例"}
          </p>
          {rows.length === 0 && (
            <p className="mt-1 text-[13px] text-zinc-600">
              可通过右上角「目标与凭据」手动添加监控目标并启用深度探测
            </p>
          )}
        </div>
      ) : (
        <div className="grid grid-cols-1 gap-3 xl:grid-cols-2">
          {filteredRows.map((row) => (
            <WebSvcInstanceCard
              key={row.id}
              row={row}
              online={online}
              listeningPorts={topo?.listening_ports ?? []}
            />
          ))}
        </div>
      )}

      {targetsOpen && (
        <TargetsModal
          node={node}
          targets={targets}
          onClose={() => setTargetsOpen(false)}
          onChanged={() => {
            void fetchTargets();
            void fetchMetrics(true);
          }}
          onDelete={deleteTarget}
        />
      )}
    </div>
  );
}

// ----------------------------------------------------------------------------
// 单个实例卡片
// ----------------------------------------------------------------------------

function WebSvcInstanceCard({
  row,
  online,
  listeningPorts,
}: {
  row: ReturnType<typeof mergeWebSvcRows>[number];
  online: boolean;
  listeningPorts: PortBinding[];
}) {
  const statusBadge = webSvcStatusBadge(row.status);
  const metric = row.metric;
  const unavailableHint = metric ? webservicesUnavailableHint(metric.unavailable_reason) : null;
  const hasRealSource = !!metric && metric.status_source !== "unavailable" && metric.status_source !== "process_probe";

  const portsFromTopo = useMemo(() => {
    const pids = new Set(row.discovery?.pids ?? []);
    const portSet = new Set(row.discovery?.listen_ports ?? []);
    // pid 命中优先；pid 集合为空（discovery 缺 pid 字段）时回退按 listen_ports 匹配，
    // 两类命中结果取并集，避免 discovery 无 pid 时端口信息被完全忽略
    const byPid = pids.size > 0 ? listeningPorts.filter((p) => p.pid && pids.has(p.pid)) : [];
    const byPort = listeningPorts.filter((p) => portSet.has(p.port));
    const extra = [...byPid, ...byPort].map((p) => `${p.proto === "udp" ? "UDP" : "TCP"}:${p.port}`);
    return Array.from(new Set([...(row.discovery?.listen_ports ?? []), ...extra]));
  }, [row.discovery, listeningPorts]);

  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      {/* 卡片头：名称 + 类型 + 状态 + 来源徽标 */}
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-2">
          <span className="rounded border border-violet-500/35 bg-violet-500/15 px-1.5 py-0.5 text-xs font-medium text-violet-300">
            {WEBSVC_KIND_LABELS[row.kind]}
          </span>
          <span className="truncate text-sm font-medium text-zinc-100" title={row.name}>
            {row.name}
          </span>
          <span className={clsx("rounded border px-1.5 py-0.5 text-[13px] font-medium", statusBadge.cls)}>
            {statusBadge.label}
          </span>
          {metric && (
            <span
              className={clsx(
                "rounded border px-1.5 py-0.5 text-xs font-medium",
                webSvcStatusSourceBadge(metric.status_source).cls
              )}
              title="指标采集来源"
            >
              {webSvcStatusSourceBadge(metric.status_source).label}
            </span>
          )}
          {!metric && (
            <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 text-xs text-sky-300">
              仅发现
            </span>
          )}
        </div>
        {metric?.collected_at_unix ? (
          <span className="shrink-0 text-[13px] tabular-nums text-zinc-500">
            {formatCollectedAt(metric.collected_at_unix)}
          </span>
        ) : null}
      </div>

      {/* 发现详情行：unit / pids / 端口 / 配置文件 */}
      {row.discovery && (
        <div className="mt-2 flex flex-wrap gap-x-3 gap-y-1 text-[13px] tabular-nums text-zinc-400">
          {row.discovery.unit_name && (
            <span className="font-mono text-zinc-300">{row.discovery.unit_name}</span>
          )}
          {(row.discovery.pids?.length ?? 0) > 0 && <span>PID {row.discovery.pids!.join(", ")}</span>}
          {portsFromTopo.length > 0 && <span>端口 {portsFromTopo.join(", ")}</span>}
          {row.discovery.config_path && (
            <span className="max-w-[260px] truncate font-mono" title={row.discovery.config_path}>
              配置 {row.discovery.config_path}
            </span>
          )}
          {!row.discovery.has_credentials && !hasRealSource && online && (
            <span className="text-amber-400/80">未配置深度探测凭据</span>
          )}
        </div>
      )}

      {/* 不可用原因友好引导条 */}
      {unavailableHint && (
        <div className="mt-2.5 flex items-start gap-2 rounded-lg border border-amber-500/30 bg-amber-500/10 px-2.5 py-2 text-[13px] leading-relaxed text-amber-300">
          <KeyRound className="mt-0.5 h-3.5 w-3.5 shrink-0" />
          <span>{unavailableHint}</span>
        </div>
      )}

      {/* 分类型差异化核心指标 + 统一附带指标 */}
      {metric ? (
        <div className="mt-3 space-y-2">
          <div className="grid grid-cols-3 gap-2">
            {coreWebSvcMetrics(metric).map((m) => (
              <div key={m.key} className="rounded-lg border border-zinc-800/80 bg-zinc-950/70 px-2.5 py-2">
                <div className="truncate text-xs text-zinc-500" title={m.label}>
                  {m.label}
                </div>
                <div
                  className={clsx(
                    "mt-0.5 truncate text-xs font-semibold tabular-nums text-zinc-100",
                    metricToneCls(m.tone)
                  )}
                  title={m.value}
                >
                  {m.value}
                </div>
                {typeof m.pct === "number" && (
                  <div className="mt-1 h-1 w-full overflow-hidden rounded-full bg-zinc-800">
                    <div
                      className={clsx(
                        "h-full rounded-full",
                        m.tone === "bad" ? "bg-red-400" : m.tone === "warn" ? "bg-amber-400" : "bg-sky-400"
                      )}
                      style={{ width: `${Math.min(100, Math.max(0, m.pct))}%` }}
                    />
                  </div>
                )}
              </div>
            ))}
          </div>
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 border-t border-zinc-800/70 pt-2 text-[13px] tabular-nums text-zinc-400">
            {commonWebSvcMetrics(metric).map((m) => (
              <span key={m.key} title={m.label}>
                <span className="text-zinc-500">{m.label}</span> <span className="text-zinc-300">{m.value}</span>
              </span>
            ))}
          </div>
        </div>
      ) : (
        <div className="mt-3 rounded-lg border border-dashed border-zinc-800 bg-zinc-950/40 px-3 py-2.5 text-[13px] leading-relaxed text-zinc-500">
          已自动发现进程与监听端口，但尚无运行指标。配置状态端点 / socket 路径（MySQL 等可填只读账号）
          后即可获得连接数、请求速率等深度指标。
        </div>
      )}

      {/* 原始探测输出（可折叠展示前 6 行） */}
      {metric?.raw_details && Object.keys(metric.raw_details).length > 0 && (
        <details className="mt-2 group">
          <summary className="cursor-pointer select-none text-[13px] text-zinc-500 hover:text-zinc-300">
            原始探测输出
          </summary>
          <pre className="mt-1.5 max-h-40 overflow-auto rounded-lg border border-zinc-800 bg-zinc-950 p-2.5 font-mono text-[13px] leading-relaxed text-zinc-400">
            {Object.entries(metric.raw_details)
              .slice(0, 6)
              .map(([k, v]) => `${k}: ${v}`)
              .join("\n")}
          </pre>
        </details>
      )}
    </div>
  );
}

// ----------------------------------------------------------------------------
// 目标与凭据配置弹窗
// ----------------------------------------------------------------------------

function TargetsModal({
  node,
  targets,
  onClose,
  onChanged,
  onDelete,
}: {
  node: NodeRecord;
  targets: WebSvcTargetView[];
  onClose: () => void;
  onChanged: () => void;
  onDelete: (targetId: string, name: string) => void;
}) {
  const [form, setForm] = useState<WebSvcTargetFormInput | null>(null);
  const [saving, setSaving] = useState(false);

  const saveTarget = async () => {
    if (!form) return;
    const validationError = validateWebSvcTargetForm(form);
    if (validationError) {
      toast.error(validationError);
      return;
    }
    setSaving(true);
    try {
      const payload = buildWebSvcTargetPayload(node.id, form);
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(node.id)}/webservices-targets`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload satisfies WebSvcTargetConfig),
      });
      const data = await res.json().catch(() => null);
      if (!res.ok || !data?.ok) {
        toast.error(data?.error || `保存目标失败 (HTTP ${res.status})`);
        return;
      }
      toast.success(form.id ? `已更新目标「${payload.name}」` : `已添加目标「${payload.name}」`);
      setForm(null);
      onChanged();
    } catch (err) {
      toast.error(`保存目标异常: ${String(err)}`);
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="flex max-h-[90vh] w-full max-w-3xl flex-col rounded-2xl border border-zinc-800 bg-[#141418] shadow-2xl">
        <div className="flex shrink-0 items-center justify-between border-b border-zinc-800 px-5 py-4">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">Web 服务目标与凭据</h3>
            <p className="mt-0.5 text-[13px] text-zinc-400">
              密码仅写不回显（留空不覆盖已存密码），建议使用只读账号 / 状态页访问白名单
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="min-h-0 flex-1 space-y-4 overflow-y-auto px-5 py-4">
          {/* 已配置目标列表 */}
          {targets.length > 0 ? (
            <div className="space-y-2">
              {targets.map((t) => (
                <div
                  key={t.id}
                  className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-zinc-800 bg-zinc-950/70 px-3 py-2"
                >
                  <div className="min-w-0">
                    <div className="flex items-center gap-2">
                      <span className="rounded border border-violet-500/35 bg-violet-500/15 px-1.5 py-0.5 text-xs font-medium text-violet-300">
                        {WEBSVC_KIND_LABELS[t.kind]}
                      </span>
                      <span className="truncate font-mono text-xs font-medium text-zinc-100">{t.name}</span>
                      {t.enabled ? (
                        <span className="rounded bg-emerald-500/15 px-1.5 text-xs text-emerald-300">已启用</span>
                      ) : (
                        <span className="rounded bg-zinc-800 px-1.5 text-xs text-zinc-400">已停用</span>
                      )}
                      {t.has_password && (
                        <span className="rounded bg-sky-500/10 px-1.5 text-xs text-sky-300">密码已存</span>
                      )}
                    </div>
                    <div className="mt-0.5 flex flex-wrap gap-x-3 text-[13px] tabular-nums text-zinc-400">
                      {t.status_url && <span className="font-mono">{t.status_url}</span>}
                      {t.socket_path && <span className="font-mono">socket {t.socket_path}</span>}
                      {t.host && (
                        <span className="font-mono">
                          {t.host}
                          {t.port ? `:${t.port}` : ""}
                        </span>
                      )}
                      {t.username && <span>账号 {t.username}</span>}
                      {t.api_key && (
                        <span className="rounded bg-sky-500/10 px-1.5 text-xs text-sky-300">API Key 已配置</span>
                      )}
                    </div>
                  </div>
                  <div className="flex items-center gap-1.5">
                    <button
                      type="button"
                      onClick={() => setForm(webSvcTargetViewToForm(t))}
                      className="rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1 text-[13px] text-zinc-300 hover:border-zinc-700"
                    >
                      编辑
                    </button>
                    <button
                      type="button"
                      onClick={() => onDelete(t.id, t.name)}
                      className="rounded-md border border-zinc-800 bg-zinc-900 p-1 text-zinc-400 hover:border-rose-500/40 hover:text-rose-300"
                      title="删除目标"
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                    </button>
                  </div>
                </div>
              ))}
            </div>
          ) : (
            <div className="rounded-lg border border-dashed border-zinc-800 bg-zinc-950/40 py-6 text-center text-[13px] text-zinc-500">
              尚未配置自定义目标。自动发现的实例默认只做进程/端口探测，
              添加目标后可启用状态页 / socket / 数据库账号深度监控。
            </div>
          )}

          {/* 新增 / 编辑表单 */}
          {form && <TargetForm form={form} setForm={setForm} onCancel={() => setForm(null)} />}
        </div>

        <div className="flex shrink-0 items-center justify-between border-t border-zinc-800 px-5 py-3">
          <button
            type="button"
            onClick={() =>
              setForm({ ...emptyWebSvcTargetForm(), name: "", kind: "nginx" })
            }
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/35 bg-sky-500/10 px-3 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20"
          >
            <Plus className="h-3.5 w-3.5" />
            {form ? "取消当前编辑" : "添加目标"}
          </button>
          <div className="flex gap-2">
            <button
              type="button"
              onClick={onClose}
              className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
            >
              关闭
            </button>
            <button
              type="button"
              disabled={!form || saving}
              onClick={() => void saveTarget()}
              className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-40"
            >
              {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              保存目标
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}

function TargetForm({
  form,
  setForm,
  onCancel,
}: {
  form: WebSvcTargetFormInput;
  setForm: (next: WebSvcTargetFormInput) => void;
  onCancel: () => void;
}) {
  const inputCls =
    "w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 placeholder:text-zinc-500 outline-none focus:border-sky-500/50";
  const labelCls = "mb-1 block text-xs text-zinc-400";
  const set = (patch: Partial<WebSvcTargetFormInput>) => setForm({ ...form, ...patch });

  const isDb = form.kind === "mysql";
  const useSocket = form.kind === "php-fpm";

  return (
    <div className="space-y-3 rounded-xl border border-sky-500/25 bg-sky-500/[0.04] p-3.5">
      <div className="flex items-center justify-between">
        <h4 className="text-xs font-semibold text-zinc-100">
          {form.id ? "编辑目标" : "添加目标"}
        </h4>
        <button
          type="button"
          onClick={onCancel}
          className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
        >
          <X className="h-3.5 w-3.5" />
        </button>
      </div>

      <div className="grid grid-cols-2 gap-2.5 sm:grid-cols-3">
        <div>
          <label className={labelCls}>服务类型</label>
          <CustomSelect
            value={form.kind}
            onChange={(v) => set({ kind: v as WebSvcKind })}
            className="w-full"
            ariaLabel="选择服务类型"
            options={WEBSVC_KIND_FILTERS.filter((f) => f.id !== "all").map((f) => ({
              value: f.id,
              label: f.label,
            }))}
          />
        </div>
        <div>
          <label className={labelCls}>目标名称 *</label>
          <input
            type="text"
            value={form.name}
            onChange={(e) => set({ name: e.target.value })}
            placeholder="例如 生产站 nginx"
            className={inputCls}
          />
        </div>
        <div className="flex items-end pb-1.5">
          <label className="inline-flex cursor-pointer items-center gap-2 text-xs text-zinc-300">
            <input
              type="checkbox"
              checked={form.enabled}
              onChange={(e) => set({ enabled: e.target.checked })}
              className="h-3.5 w-3.5 accent-sky-500"
            />
            启用深度探测
          </label>
        </div>
      </div>

      <div>
        <label className={labelCls}>状态端点 URL（HTTP 探测，如 stub_status / mod_status / JMX）</label>
        <input
          type="text"
          value={form.status_url}
          onChange={(e) => set({ status_url: e.target.value })}
          placeholder={
            form.kind === "nginx"
              ? "http://127.0.0.1:80/nginx_status"
              : form.kind === "apache"
                ? "http://127.0.0.1/server-status?auto"
                : form.kind === "tomcat"
                  ? "http://127.0.0.1:8080/manager/status"
                  : "http://127.0.0.1/status"
          }
          className={clsx(inputCls, "font-mono")}
        />
      </div>

      {useSocket && (
        <div>
          <label className={labelCls}>Status Socket 路径（php-fpm pm.status_path 经 unix socket）</label>
          <input
            type="text"
            value={form.socket_path}
            onChange={(e) => set({ socket_path: e.target.value })}
            placeholder="/run/php/php-fpm.sock"
            className={clsx(inputCls, "font-mono")}
          />
        </div>
      )}

      <div className="grid grid-cols-2 gap-2.5 sm:grid-cols-3">
        <div className={useSocket ? "" : "sm:col-span-2"}>
          <label className={labelCls}>{isDb ? "数据库主机" : "主机（可选）"}</label>
          <input
            type="text"
            value={form.host}
            onChange={(e) => set({ host: e.target.value })}
            placeholder={isDb ? "127.0.0.1" : "10.0.0.10"}
            className={clsx(inputCls, "font-mono")}
          />
        </div>
        <div>
          <label className={labelCls}>端口</label>
          <input
            type="text"
            inputMode="numeric"
            value={form.port}
            onChange={(e) => set({ port: e.target.value })}
            placeholder={isDb ? "3306" : "8080"}
            className={clsx(inputCls, "font-mono")}
          />
        </div>
      </div>

      {(isDb || form.username.trim()) && (
        <div className="grid grid-cols-2 gap-2.5">
          <div>
            <label className={labelCls}>{isDb ? "只读账号（推荐 monitor 用户）" : "用户名"}</label>
            <input
              type="text"
              autoComplete="off"
              value={form.username}
              onChange={(e) => set({ username: e.target.value })}
              placeholder={isDb ? "bp_monitor" : "admin"}
              className={clsx(inputCls, "font-mono")}
            />
          </div>
          <div>
            <label className={labelCls}>
              密码{form.id ? "（留空不覆盖已存密码）" : ""}
            </label>
            <input
              type="password"
              autoComplete="new-password"
              value={form.password}
              onChange={(e) => set({ password: e.target.value })}
              placeholder="永不回显明文"
              className={inputCls}
            />
          </div>
        </div>
      )}

      {isDb && (
        <div>
          <label className={labelCls}>API Key（可选，云数据库托管端点）</label>
          <input
            type="text"
            autoComplete="off"
            value={form.api_key}
            onChange={(e) => set({ api_key: e.target.value })}
            placeholder="留空表示使用账号密码认证"
            className={clsx(inputCls, "font-mono")}
          />
        </div>
      )}
    </div>
  );
}