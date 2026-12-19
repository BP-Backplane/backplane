import { Activity, X } from "lucide-react";
import type { AIIPStatSource, AIIPStatsResponse, AIIPStatsWindow, ManualAIEndpoint } from "../../types/backplane";
import { formatCompactCount } from "./aiFormat";

// ===========================================================================
// 服务列表页底部辅助面板（自 AIServicesView 拆出）：客户端 IP 请求量表格
// （S2：来源区分 proxy/gateway + 滚动窗口 + 精确 IP 过滤）与已注册自定义端点管理。
// 合并计数为「观察数」：同一请求经过代理与网关可产生两条观察，不保证是唯一推理请求。
// ===========================================================================

export interface AIIPStatsFilter {
  source: "" | AIIPStatSource;
  window: AIIPStatsWindow;
  ip: string;
  /** S1：下钻时携带的来源节点（缺省回退视图节点）。 */
  nodeId?: string;
  /** S1：下钻时携带的服务精确过滤。 */
  serviceId?: string;
}

export const AI_IP_STATS_DEFAULT_FILTER: AIIPStatsFilter = { source: "", window: "all", ip: "" };

const SOURCE_OPTIONS: Array<{ value: "" | AIIPStatSource; label: string }> = [
  { value: "", label: "全部来源" },
  { value: "proxy", label: "反向代理" },
  { value: "gateway", label: "网关上报" },
];

const WINDOW_OPTIONS: Array<{ value: AIIPStatsWindow; label: string }> = [
  { value: "30m", label: "30 分钟" },
  { value: "1h", label: "1 小时" },
  { value: "24h", label: "24 小时" },
  { value: "7d", label: "7 天" },
  { value: "all", label: "累计" },
];

function SourceBadge({ source }: { source?: AIIPStatSource }) {
  if (source === "proxy") {
    return <span className="rounded bg-sky-500/15 px-1.5 py-0.5 text-[11px] text-sky-300">反向代理</span>;
  }
  if (source === "gateway") {
    return <span className="rounded bg-emerald-500/15 px-1.5 py-0.5 text-[11px] text-emerald-300">网关上报</span>;
  }
  return <span className="rounded bg-zinc-700/40 px-1.5 py-0.5 text-[11px] text-zinc-400">合并</span>;
}

export function AIPStatsPanel({
  ipStats,
  ipStatsLoading,
  filter = AI_IP_STATS_DEFAULT_FILTER,
  onFilterChange,
  onClearFilters,
}: {
  ipStats: AIIPStatsResponse | null;
  ipStatsLoading: boolean;
  filter?: AIIPStatsFilter;
  onFilterChange?: (next: AIIPStatsFilter) => void;
  onClearFilters?: () => void;
}) {
  if (!ipStats) return null;
  const stats = ipStats.stats;
  const hasErrors = stats.some((r) => (r.errors ?? 0) > 0);
  const hasTokens = stats.some((r) => (r.prompt_tokens ?? 0) > 0 || (r.completion_tokens ?? 0) > 0);
  const hasApprox = stats.some((r) => r.approximate);
  const filtersActive =
    filter.source !== "" || filter.window !== "all" || filter.ip.trim() !== "" || !!filter.nodeId || !!filter.serviceId;
  return (
    <>
      {/* 客户端 IP 请求量（Master AI 反向代理计数 + 网关上报归因） */}
      <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 p-4" data-testid="ip-stats-panel">
        <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
          <span className="inline-flex items-center gap-1.5 text-xs font-semibold text-zinc-300">
            <Activity className="h-3.5 w-3.5 text-sky-400" />
            客户端 IP 请求量 ({ipStats.total_ips} 个 IP · 共 {formatCompactCount(ipStats.total_requests)} 次观察)
          </span>
          {ipStats.proxy_base && ipStats.proxy_enabled !== false ? (
            <span className="text-xs text-zinc-500">
              代理入口：<code className="font-mono text-zinc-400">{ipStats.proxy_base}</code>
            </span>
          ) : null}
        </div>

        {/* S2 过滤器：来源 / 时间窗口 / 精确 IP */}
        {onFilterChange ? (
          <div className="mb-2.5 flex flex-wrap items-center gap-2 text-xs" data-testid="ip-stats-filters">
            <label className="flex items-center gap-1 text-zinc-500">
              来源
              <select
                aria-label="来源过滤"
                className="rounded border border-zinc-800 bg-zinc-950 px-1.5 py-1 text-zinc-300"
                value={filter.source}
                onChange={(e) => onFilterChange({ ...filter, source: e.target.value as AIIPStatsFilter["source"] })}
              >
                {SOURCE_OPTIONS.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </select>
            </label>
            <label className="flex items-center gap-1 text-zinc-500">
              时间
              <select
                aria-label="时间窗口"
                className="rounded border border-zinc-800 bg-zinc-950 px-1.5 py-1 text-zinc-300"
                value={filter.window}
                onChange={(e) => onFilterChange({ ...filter, window: e.target.value as AIIPStatsWindow })}
              >
                {WINDOW_OPTIONS.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </select>
            </label>
            <label className="flex items-center gap-1 text-zinc-500">
              IP
              <input
                aria-label="精确 IP 过滤"
                className="w-32 rounded border border-zinc-800 bg-zinc-950 px-1.5 py-1 font-mono text-zinc-300"
                placeholder="精确 IP"
                value={filter.ip}
                onChange={(e) => onFilterChange({ ...filter, ip: e.target.value })}
              />
            </label>
            {ipStats.service_id || ipStats.node_id ? (
              <span className="text-zinc-600">
                {ipStats.node_id ? `节点 ${ipStats.node_id}` : ""}
                {ipStats.node_id && ipStats.service_id ? " · " : ""}
                {ipStats.service_id ? `服务 ${ipStats.service_id}` : ""}
              </span>
            ) : null}
            {filtersActive && onClearFilters ? (
              <button
                type="button"
                onClick={onClearFilters}
                className="inline-flex items-center gap-1 rounded border border-zinc-800 px-2 py-1 text-zinc-400 hover:text-zinc-200"
                data-testid="ip-stats-clear-filters"
              >
                <X className="h-3 w-3" />
                清除过滤
              </button>
            ) : null}
          </div>
        ) : null}

        {stats.length > 0 ? (
          <div className="overflow-x-auto">
            <table className="w-full text-left text-xs tabular-nums">
              <thead>
                <tr className="border-b border-zinc-800 text-zinc-500">
                  <th className="pb-1.5 pr-3 font-medium">客户端 IP</th>
                  <th className="pb-1.5 pr-3 font-medium">来源</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">请求数</th>
                  {hasErrors ? <th className="pb-1.5 pr-3 text-right font-medium">错误</th> : null}
                  {hasTokens ? <th className="pb-1.5 pr-3 text-right font-medium">Tokens (入/出)</th> : null}
                  <th className="pb-1.5 text-right font-medium">最近请求</th>
                </tr>
              </thead>
              <tbody>
                {stats.slice(0, 20).map((row) => (
                  <tr key={`${row.source ?? "combined"}:${row.ip}`} className="border-b border-zinc-800/50 last:border-0">
                    <td className="py-1.5 pr-3 font-mono text-zinc-200">{row.ip}</td>
                    <td className="py-1.5 pr-3">
                      <SourceBadge source={row.source} />
                    </td>
                    <td className="py-1.5 pr-3 text-right text-zinc-200">
                      {formatCompactCount(row.requests)}
                      {row.approximate ? <span className="ml-1 text-zinc-500" title="估算计数">~</span> : null}
                    </td>
                    {hasErrors ? <td className="py-1.5 pr-3 text-right text-zinc-400">{formatCompactCount(row.errors)}</td> : null}
                    {hasTokens ? (
                      <td className="py-1.5 pr-3 text-right text-zinc-400">
                        {formatCompactCount(row.prompt_tokens)} / {formatCompactCount(row.completion_tokens)}
                      </td>
                    ) : null}
                    <td className="py-1.5 text-right text-zinc-400">
                      {row.last_seen_unix ? new Date(row.last_seen_unix * 1000).toLocaleString([], { hour12: false }) : "-"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <p className="text-xs text-zinc-500">当前过滤条件下暂无客户端 IP 观察记录。</p>
        )}
        {stats.length > 20 ? <p className="mt-2 text-xs text-zinc-500">仅展示请求量 Top 20（共 {stats.length} 行）</p> : null}
        {hasApprox ? (
          <p className="mt-1 text-xs text-amber-400/80">部分计数为估算值（旧版 Agent 网关快照高水位或导入历史，标记 ~）。</p>
        ) : null}
        {ipStats.partial ? (
          <p className="mt-1 text-xs text-amber-400/80">窗口历史不完整：早期记录无分钟/小时桶覆盖（旧文件导入或历史已裁剪），窗口计数偏低。</p>
        ) : null}
        {ipStatsLoading ? <p className="mt-1 text-xs text-zinc-600">刷新中...</p> : null}
      </div>
      {ipStats.proxy_enabled === false && (
        <p className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 px-3 py-2 text-xs text-zinc-500">
          AI 反向代理已在系统设置中关闭：不再记录新的代理观察，网关上报统计与历史统计仍然可用。如需按 IP
          代理归因，请到「系统设置 → AI 反向代理」开启。
        </p>
      )}
    </>
  );
}

export function AIManualEndpointsPanel({
  manualEndpoints,
  onDelete,
}: {
  manualEndpoints: ManualAIEndpoint[];
  onDelete: (manualId: string, name: string) => void;
}) {
  if (manualEndpoints.length === 0) return null;
  return (
    // Registered Manual Endpoints summary (if any aren't matched or for management)
    <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 p-4">
      <div className="mb-2.5 flex items-center justify-between">
        <span className="text-xs font-semibold text-zinc-300">
          已注册自定义端点 ({manualEndpoints.length})
        </span>
      </div>
      <div className="flex flex-wrap gap-2">
        {manualEndpoints.map((ep) => (
          <div
            key={ep.id}
            className="inline-flex items-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs"
          >
            <span className="font-medium text-zinc-200">{ep.name}</span>
            <span className="font-mono text-[13px] text-zinc-400">{ep.url}</span>
            {ep.has_key && (
              <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-xs text-amber-300">
                API Key
              </span>
            )}
            <button
              type="button"
              onClick={() => onDelete(ep.id, ep.name)}
              className="text-zinc-500 hover:text-rose-400"
              title="删除自定义端点"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        ))}
      </div>
    </div>
  );
}