import { Activity, X } from "lucide-react";
import type { AIIPStatsResponse, ManualAIEndpoint } from "../../types/backplane";
import { formatCompactCount } from "./aiFormat";

// ===========================================================================
// 服务列表页底部辅助面板（自 AIServicesView 拆出，行为与视觉 100% 不变）：
// 客户端 IP 请求量表格（Master AI 反向代理计数）与已注册自定义端点管理。
// ===========================================================================

export function AIPStatsPanel({
  ipStats,
  ipStatsLoading,
}: {
  ipStats: AIIPStatsResponse | null;
  ipStatsLoading: boolean;
}) {
  return (
    <>
      {/* 客户端 IP 请求量（Master AI 反向代理计数） */}
      {ipStats && ipStats.stats.length > 0 && (
        <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 p-4">
          <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
            <span className="inline-flex items-center gap-1.5 text-xs font-semibold text-zinc-300">
              <Activity className="h-3.5 w-3.5 text-sky-400" />
              客户端 IP 请求量 ({ipStats.total_ips} 个 IP · 共 {formatCompactCount(ipStats.total_requests)} 次)
            </span>
            {ipStats.proxy_base && ipStats.proxy_enabled !== false ? (
              <span className="text-xs text-zinc-500">
                代理入口：<code className="font-mono text-zinc-400">{ipStats.proxy_base}</code>
              </span>
            ) : null}
          </div>
          <div className="overflow-x-auto">
            <table className="w-full text-left text-xs tabular-nums">
              <thead>
                <tr className="border-b border-zinc-800 text-zinc-500">
                  <th className="pb-1.5 pr-3 font-medium">客户端 IP</th>
                  <th className="pb-1.5 pr-3 text-right font-medium">请求数</th>
                  <th className="pb-1.5 text-right font-medium">最近请求</th>
                </tr>
              </thead>
              <tbody>
                {ipStats.stats.slice(0, 20).map((row) => (
                  <tr key={row.ip} className="border-b border-zinc-800/50 last:border-0">
                    <td className="py-1.5 pr-3 font-mono text-zinc-200">{row.ip}</td>
                    <td className="py-1.5 pr-3 text-right text-zinc-200">{formatCompactCount(row.requests)}</td>
                    <td className="py-1.5 text-right text-zinc-400">
                      {row.last_seen_unix
                        ? new Date(row.last_seen_unix * 1000).toLocaleString([], { hour12: false })
                        : "-"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {ipStats.stats.length > 20 ? (
            <p className="mt-2 text-xs text-zinc-500">仅展示请求量 Top 20（共 {ipStats.stats.length} 个 IP）</p>
          ) : null}
          {ipStatsLoading ? <p className="mt-1 text-xs text-zinc-600">刷新中...</p> : null}
        </div>
      )}
      {ipStats && ipStats.proxy_enabled === false && (
        <p className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 px-3 py-2 text-xs text-zinc-500">
          AI 反向代理已在系统设置中关闭，不再记录客户端 IP 请求量；如需按 IP 归因，请到「系统设置 → AI 反向代理」开启。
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