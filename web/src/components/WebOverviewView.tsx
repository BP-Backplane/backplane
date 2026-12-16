import { useCallback, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Activity,
  AlertTriangle,
  CheckCircle2,
  Gauge,
  Globe,
  Layers,
  Link2,
  RefreshCw,
  Search,
  Server,
  Target,
  Zap,
} from "lucide-react";
import type { WebOverviewResponse, WebOverviewService } from "../types/backplane";
import { isAbortError } from "../utils/api";
import { SkeletonBlock, SkeletonStatCard, TableSkeleton } from "./Skeleton";
import { formatCollectedAt, webSvcStatusBadge, webSvcStatusSourceBadge } from "../utils/webservices";
import { usePolling } from "../utils/usePolling";
import {
  WEB_OVERVIEW_KIND_FILTERS,
  WEB_OVERVIEW_STATUS_FILTERS,
  filterWebOverviewNodes,
  filterWebOverviewServices,
  formatOverviewQps,
  formatOverviewRss,
  normalizeWebOverviewResponse,
  sortWebOverviewServices,
  webOverviewKindMeta,
  webOverviewNodeBadge,
  type WebOverviewKindFilter,
  type WebOverviewStatusFilter,
} from "../utils/weboverview";

interface WebOverviewViewProps {
  /** 点击节点行/服务行「查看详情」：跳转节点 webservices tab */
  onOpenNodeWebServices?: (nodeId: string) => void;
}

export function WebOverviewView({ onOpenNodeWebServices }: WebOverviewViewProps) {
  const [data, setData] = useState<WebOverviewResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const fetchSeqRef = useRef(0);

  // 筛选状态
  const [kindFilter, setKindFilter] = useState<WebOverviewKindFilter>("all");
  const [statusFilter, setStatusFilter] = useState<WebOverviewStatusFilter>("all");
  const [keyword, setKeyword] = useState("");

  // 接口 404 / 未就绪时静默降级为空态，不弹 toast 不报错
  const fetchData = useCallback(async (force: boolean, signal?: AbortSignal) => {
    const seq = ++fetchSeqRef.current;
    if (force) setRefreshing(true);
    else setLoading(true);
    try {
      const url = force ? "/api/v1/webservices/overview?refresh=1" : "/api/v1/webservices/overview";
      const resp = await fetch(url, { signal });
      if (seq !== fetchSeqRef.current) return;
      if (!resp.ok) {
        setError(`加载 Web 服务总览失败 (HTTP ${resp.status})`);
        setData(null);
        return;
      }
      const json = await resp.json();
      if (seq !== fetchSeqRef.current) return;
      setData(normalizeWebOverviewResponse(json as Partial<WebOverviewResponse>));
      setError(null);
    } catch (err) {
      if (seq === fetchSeqRef.current && !isAbortError(err)) setError(String(err));
    } finally {
      if (seq === fetchSeqRef.current) {
        setLoading(false);
        setRefreshing(false);
      }
    }
  }, []);

  // 挂载时拉取 + usePolling 周期轮询（hidden 期间跳过，回到前台过期则补跑；卸载时取消 in-flight 请求）
  usePolling((signal) => fetchData(false, signal), { intervalMs: 30_000 });

  const summary = data?.summary;
  const nodes = data?.nodes ?? [];
  const services = data?.services ?? [];

  // 服务清单：筛选 + 异常优先排序
  const visibleServices = useMemo(() => {
    const filtered = filterWebOverviewServices(services, {
      kind: kindFilter,
      status: statusFilter,
      keyword,
    });
    return sortWebOverviewServices(filtered);
  }, [services, kindFilter, statusFilter, keyword]);

  // 节点健康矩阵：跟随服务关键词联动筛选
  const visibleNodes = useMemo(() => filterWebOverviewNodes(nodes, services, keyword), [nodes, services, keyword]);

  const openNode = useCallback(
    (nodeId: string) => {
      if (!nodeId || !onOpenNodeWebServices) return;
      onOpenNodeWebServices(nodeId);
    },
    [onOpenNodeWebServices]
  );

  return (
    <div className="flex flex-col gap-4">
      {/* 头部：标题 + 采集时间 + 强制刷新 */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-center gap-2.5">
          <Globe className="h-5 w-5 text-sky-400" strokeWidth={1.8} />
          <div>
            <h2 className="text-base font-semibold text-zinc-100">Web 服务总览</h2>
            <p className="text-xs text-zinc-500">
              集群级 Web 服务健康与吞吐 · 更新于 {formatCollectedAt(data?.collected_at_unix)}
            </p>
          </div>
        </div>
        <button
          type="button"
          disabled={refreshing || loading}
          onClick={() => void fetchData(true)}
          className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-200 hover:border-zinc-700 disabled:opacity-50"
        >
          <RefreshCw className={clsx("h-3.5 w-3.5", refreshing && "animate-spin")} />
          {refreshing ? "强制刷新中..." : "强制刷新"}
        </button>
      </div>

      {/* 错误提示（仅非空数据加载失败时友好提示；空态不报错） */}
      {error && data === null && !loading && (
        <div className="rounded-xl border border-amber-500/25 bg-amber-500/[0.06] px-4 py-3 text-sm text-amber-300">
          {error} — 接口可能未就绪，稍后将自动重试。
        </div>
      )}

      {/* KPI 卡片 */}
      {loading && data === null ? (
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-5">
          {Array.from({ length: 5 }, (_, i) => (
            <SkeletonStatCard key={i} />
          ))}
        </div>
      ) : (
        summary && (
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-5">
          <KpiCard
            icon={<Server className="h-4 w-4 text-sky-400" />}
            label="节点在线"
            value={`${summary.online_nodes}/${summary.total_nodes}`}
            sub="有 Web 服务采集能力的节点"
            badge={
              summary.online_nodes < summary.total_nodes
                ? { text: `${summary.total_nodes - summary.online_nodes} 离线`, tone: "rose" }
                : undefined
            }
          />
          <KpiCard
            icon={<Target className="h-4 w-4 text-violet-400" />}
            label="已配置目标"
            value={String(summary.configured_targets)}
            sub="Web 服务监控目标数（不含凭据）"
          />
          <KpiCard
            icon={<CheckCircle2 className="h-4 w-4 text-emerald-400" />}
            label="服务健康"
            value={`${summary.healthy_services}/${summary.total_services}`}
            sub={summary.unhealthy_services > 0 ? `${summary.unhealthy_services} 个异常服务` : "全部健康"}
            badge={
              summary.unhealthy_services > 0
                ? { text: `${summary.unhealthy_services} 异常`, tone: "rose" }
                : summary.total_services > 0
                  ? { text: "健康", tone: "emerald" }
                  : undefined
            }
          />
          <KpiCard
            icon={<Zap className="h-4 w-4 text-amber-400" />}
            label="总 QPS"
            value={formatOverviewQps(summary.total_qps)}
            sub="全部健康服务请求速率之和"
          />
          <KpiCard
            icon={<Link2 className="h-4 w-4 text-indigo-400" />}
            label="活跃连接"
            value={summary.total_active_conns.toLocaleString("en-US")}
            sub="Web 服务活跃连接总数"
          />
        </div>
      )
      )}

      {/* 加载骨架：矩阵/服务清单占位，与真实布局同尺寸避免跳动 */}
      {loading && data === null && (
        <>
          <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/50">
            <div className="flex items-center justify-between border-b border-zinc-800/70 px-4 py-2.5">
              <SkeletonBlock className="h-4 w-28" />
              <SkeletonBlock className="h-3.5 w-14" />
            </div>
            <div className="grid grid-cols-1 gap-2 p-3 md:grid-cols-2 xl:grid-cols-3">
              {Array.from({ length: 6 }, (_, i) => (
                <div key={i} className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-3 py-2.5">
                  <div className="flex items-center justify-between gap-2">
                    <SkeletonBlock className="h-4 w-1/2" />
                    <SkeletonBlock className="h-5 w-12 rounded-full" />
                  </div>
                  <SkeletonBlock className="mt-2 h-3.5 w-2/3" />
                </div>
              ))}
            </div>
          </div>
          <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/50">
            <div className="flex items-center justify-between border-b border-zinc-800/70 px-4 py-2.5">
              <SkeletonBlock className="h-4 w-24" />
              <SkeletonBlock className="h-7 w-40 rounded-lg" />
            </div>
            <TableSkeleton rows={6} cols={8} />
          </div>
        </>
      )}

      {/* 空态：无节点/无服务 */}
      {!loading && data !== null && nodes.length === 0 && services.length === 0 && (
        <div className="flex flex-col items-center gap-2 rounded-xl border border-zinc-800/90 bg-zinc-900/50 px-4 py-12 text-center">
          <Globe className="h-8 w-8 text-zinc-600" strokeWidth={1.5} />
          <div className="text-sm font-medium text-zinc-300">暂无 Web 服务数据</div>
          <div className="max-w-md text-xs text-zinc-500">
            节点尚未上报 Web 服务监控数据。请确认 Agent 在线且已配置 Web 服务目标。
          </div>
        </div>
      )}

      {/* 节点健康矩阵 */}
      {visibleNodes.length > 0 && (
        <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/50">
          <div className="flex items-center justify-between border-b border-zinc-800/70 px-4 py-2.5">
            <span className="inline-flex items-center gap-1.5 text-sm font-medium text-zinc-200">
              <Layers className="h-4 w-4 text-sky-400" />
              节点健康矩阵
            </span>
            <span className="text-[13px] tabular-nums text-zinc-500">{visibleNodes.length} 个节点</span>
          </div>
          <div className="grid grid-cols-1 gap-2 p-3 md:grid-cols-2 xl:grid-cols-3">
            {visibleNodes.map((n) => {
              const badge = webOverviewNodeBadge(n.status);
              const isBad = n.status !== "online" || Boolean(n.error);
              return (
                <button
                  key={n.node_id}
                  type="button"
                  onClick={() => openNode(n.node_id)}
                  title="查看节点 Web 服务详情"
                  className={clsx(
                    "bp-btn group flex w-full flex-col gap-1.5 rounded-lg border px-3 py-2.5 text-left transition-colors",
                    isBad
                      ? "border-red-500/30 bg-red-500/[0.05] hover:border-red-500/50"
                      : "border-zinc-800 bg-zinc-900/60 hover:border-zinc-700"
                  )}
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="inline-flex min-w-0 items-center gap-1.5">
                      <span
                        className={clsx(
                          "h-1.5 w-1.5 shrink-0 rounded-full",
                          n.status === "online" ? "bg-emerald-400" : n.status === "offline" ? "bg-red-400" : "bg-amber-400"
                        )}
                      />
                      <span className="truncate text-sm font-medium text-zinc-200 group-hover:text-white">
                        {n.hostname || n.node_id}
                      </span>
                    </span>
                    <span className={clsx("shrink-0 rounded-full border px-1.5 py-0.5 text-xs font-medium", badge.cls)}>
                      {badge.label}
                    </span>
                  </div>
                  <div className="flex items-center gap-3 text-[13px] tabular-nums text-zinc-400">
                    <span>
                      服务 {n.healthy_count}/{n.service_count}
                    </span>
                    <span>更新于 {formatCollectedAt(n.collected_at_unix)}</span>
                  </div>
                  {/* error 已后端脱敏，可直接展示 */}
                  {n.error && (
                    <div className="flex items-start gap-1 text-[13px] text-red-300">
                      <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
                      <span className="line-clamp-2">{n.error}</span>
                    </div>
                  )}
                </button>
              );
            })}
          </div>
        </div>
      )}

      {/* 服务清单 */}
      {data !== null && services.length > 0 && (
        <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/50">
          <div className="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/70 px-4 py-2.5">
            <span className="inline-flex items-center gap-1.5 text-sm font-medium text-zinc-200">
              <Activity className="h-4 w-4 text-emerald-400" />
              服务清单
              <span className="text-[13px] tabular-nums text-zinc-500">
                {visibleServices.length}/{services.length}
              </span>
            </span>
            <div className="flex flex-wrap items-center gap-2">
              {/* 关键词搜索 */}
              <label className="relative">
                <Search className="pointer-events-none absolute left-2 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
                <input
                  type="text"
                  value={keyword}
                  onChange={(e) => setKeyword(e.target.value)}
                  placeholder="搜索节点/服务..."
                  className="h-7 w-44 rounded-lg border border-zinc-800 bg-zinc-900 pl-7 pr-2 text-xs text-zinc-200 placeholder:text-zinc-600 focus:border-zinc-700 focus:outline-none"
                />
              </label>
              {/* status 筛选 */}
              <div className="flex items-center gap-1">
                {WEB_OVERVIEW_STATUS_FILTERS.map((f) => (
                  <button
                    key={f.id}
                    type="button"
                    onClick={() => setStatusFilter(f.id)}
                    className={clsx(
                      "bp-btn rounded-full border px-2 py-0.5 text-[13px] font-medium transition-colors",
                      statusFilter === f.id
                        ? "border-sky-500/50 bg-sky-500/15 text-sky-200"
                        : "border-zinc-800 text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
                    )}
                  >
                    {f.label}
                  </button>
                ))}
              </div>
            </div>
          </div>
          {/* kind 筛选 */}
          <div className="flex flex-wrap items-center gap-1 border-b border-zinc-800/50 px-4 py-2">
            {WEB_OVERVIEW_KIND_FILTERS.map((f) => (
              <button
                key={f.id}
                type="button"
                onClick={() => setKindFilter(f.id)}
                className={clsx(
                  "bp-btn rounded-full border px-2.5 py-0.5 text-[13px] font-medium transition-colors",
                  kindFilter === f.id
                    ? "border-emerald-500/50 bg-emerald-500/15 text-emerald-200"
                    : "border-zinc-800 text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
                )}
              >
                {f.label}
              </button>
            ))}
          </div>

          {visibleServices.length === 0 ? (
            <div className="px-4 py-8 text-center text-xs text-zinc-500">无匹配服务</div>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full min-w-[720px] text-left text-xs">
                <thead>
                  <tr className="border-b border-zinc-800/60 text-[13px] text-zinc-500">
                    <th className="px-4 py-2 font-medium">节点</th>
                    <th className="px-3 py-2 font-medium">服务</th>
                    <th className="px-3 py-2 font-medium">类型</th>
                    <th className="px-3 py-2 font-medium">状态</th>
                    <th className="px-3 py-2 text-right font-medium">QPS</th>
                    <th className="px-3 py-2 text-right font-medium">连接</th>
                    <th className="px-3 py-2 text-right font-medium">RSS</th>
                    <th className="px-4 py-2 text-right font-medium">操作</th>
                  </tr>
                </thead>
                <tbody>
                  {visibleServices.map((s) => (
                    <ServiceRow key={`${s.node_id}:${s.id}`} svc={s} onOpen={openNode} />
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

function ServiceRow({ svc, onOpen }: { svc: WebOverviewService; onOpen: (nodeId: string) => void }) {
  const status = webSvcStatusBadge(svc.status);
  const kind = webOverviewKindMeta(svc.kind);
  const source = webSvcStatusSourceBadge(svc.status_source);
  const isUnhealthy = svc.status !== "healthy";
  return (
    <tr
      className={clsx(
        "border-b border-zinc-800/40 transition-colors hover:bg-white/[0.03]",
        svc.status === "down" && "bg-red-500/[0.04]",
        svc.status === "degraded" && "bg-amber-500/[0.03]"
      )}
    >
      <td className="px-4 py-2.5">
        <button
          type="button"
          onClick={() => onOpen(svc.node_id)}
          className={clsx("bp-btn truncate text-left font-medium", isUnhealthy ? "text-zinc-200 hover:text-sky-300" : "text-zinc-300 hover:text-sky-300")}
          title={svc.node_id}
        >
          {svc.hostname || svc.node_id}
        </button>
      </td>
      <td className="max-w-[200px] px-3 py-2.5">
        <div className="truncate font-medium text-zinc-200" title={svc.name}>
          {svc.name}
        </div>
        <div className="mt-0.5 flex items-center gap-1">
          <span className={clsx("rounded border px-1 py-px text-xs", source.cls)}>{source.label}</span>
        </div>
      </td>
      <td className="px-3 py-2.5">
        <span className={clsx("inline-flex rounded-full border px-2 py-0.5 text-[13px] font-medium", kind.cls)}>
          {kind.label}
        </span>
      </td>
      <td className="px-3 py-2.5">
        <span className={clsx("inline-flex rounded-full border px-2 py-0.5 text-[13px] font-medium", status.cls)}>
          {status.label}
        </span>
      </td>
      <td className="px-3 py-2.5 text-right tabular-nums text-zinc-300">
        {svc.status === "healthy" ? formatOverviewQps(svc.requests_per_sec) : "-"}
      </td>
      <td className="px-3 py-2.5 text-right tabular-nums text-zinc-300">
        {svc.status === "healthy" ? svc.active_conns : "-"}
      </td>
      <td className="px-3 py-2.5 text-right tabular-nums text-zinc-300">
        {svc.rss_bytes > 0 ? formatOverviewRss(svc.rss_bytes) : "-"}
      </td>
      <td className="px-4 py-2.5 text-right">
        <button
          type="button"
          onClick={() => onOpen(svc.node_id)}
          className="bp-btn inline-flex items-center gap-1 rounded-md border border-zinc-800 px-2 py-1 text-[13px] font-medium text-zinc-300 hover:border-sky-500/50 hover:text-sky-300"
        >
          <Gauge className="h-3 w-3" />
          查看详情
        </button>
      </td>
    </tr>
  );
}

function KpiCard({
  icon,
  label,
  value,
  sub,
  badge,
}: {
  icon: React.ReactNode;
  label: string;
  value: string;
  sub: string;
  badge?: { text: string; tone: "emerald" | "rose" };
}) {
  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-3.5">
      <div className="flex items-center justify-between gap-2">
        <span className="inline-flex items-center gap-1.5 text-xs text-zinc-400">
          {icon}
          {label}
        </span>
        {badge && (
          <span
            className={clsx(
              "rounded-full px-1.5 py-0.5 text-xs font-medium",
              badge.tone === "emerald" ? "bg-emerald-500/15 text-emerald-300" : "bg-rose-500/15 text-rose-300"
            )}
          >
            {badge.text}
          </span>
        )}
      </div>
      <div className="mt-2 text-xl font-semibold tracking-tight text-zinc-100 tabular-nums">{value}</div>
      <div className="mt-1.5 truncate text-[13px] tabular-nums text-zinc-400">{sub}</div>
    </div>
  );
}