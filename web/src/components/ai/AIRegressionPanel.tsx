import { useCallback, useState } from "react";
import clsx from "clsx";
import { AlertTriangle, ArrowRight, Loader2, TrendingDown } from "lucide-react";
import { isAbortError } from "../../utils/api";
import { usePolling } from "../../utils/usePolling";
import type { AIRegressionFinding, AIRegressionsResponse } from "../../types/backplane";
import {
  AI_REGRESSION_WINDOWS,
  aiCoverageTone,
  aiRegressionMetricLabel,
  aiRegressionSeverity,
  aiRegressionsInsufficient,
  buildAiRegressionsQuery,
  sortAiRegressionFindings,
  splitAiServiceKey,
  summarizeAiRegressionFindings,
} from "../../utils/aiRegression";

// ===========================================================================
// F-05 回归检测面板：当前窗口 vs 前一等长窗口的确定性回归结论。
// 显式区分：加载中 / 无权限(403) / 服务不可用(5xx 等) / 数据不足 / 健康 / 回归；
// 403 与 5xx 绝不显示「未发现回归」。覆盖不足/无数据时显式提示 insufficient_data。
// 点击服务名跳转（onSelectService）到该服务的历史图表。
// ===========================================================================

export function AIRegressionPanel({
  nodeId,
  serviceId,
  onSelectService,
}: {
  nodeId?: string;
  serviceId?: string;
  onSelectService?: (finding: AIRegressionFinding) => void;
}) {
  const [windowId, setWindowId] = useState("1h");
  const [resp, setResp] = useState<AIRegressionsResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [fetchState, setFetchState] = useState<"ok" | "forbidden" | "error">("ok");

  // serviceId 可为 (node_id, service_id) 键：选中服务自带节点优先于当前视图节点。
  const sel = splitAiServiceKey(serviceId ?? "");
  const queryNodeId = sel.nodeId || nodeId;
  const queryServiceId = sel.serviceId;

  const fetchRegressions = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const url = buildAiRegressionsQuery({ nodeId: queryNodeId, serviceId: queryServiceId, window: windowId });
        const res = await fetch(url, { signal });
        if (res.status === 403) {
          setResp(null);
          setFetchState("forbidden");
          return;
        }
        if (!res.ok) {
          setResp(null);
          setFetchState("error");
          return;
        }
        setResp((await res.json()) as AIRegressionsResponse);
        setFetchState("ok");
      } catch (err) {
        if (isAbortError(err)) return;
        setResp(null);
        setFetchState("error");
      } finally {
        setLoading(false);
      }
    },
    [queryNodeId, queryServiceId, windowId]
  );

  usePolling((signal) => fetchRegressions(signal), { intervalMs: 60_000, deps: [fetchRegressions] });

  const findings = resp ? sortAiRegressionFindings(resp.findings) : [];
  const summary = summarizeAiRegressionFindings(findings);

  return (
    <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/50 p-4">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-1.5 text-xs font-semibold text-zinc-300">
          <TrendingDown className="h-3.5 w-3.5 text-rose-400" />
          回归检测（对比上一等长窗口）
          {loading && <Loader2 className="h-3 w-3 animate-spin text-zinc-500" />}
        </div>
        <div className="flex items-center gap-1">
          {AI_REGRESSION_WINDOWS.map((w) => (
            <button
              key={w.id}
              type="button"
              onClick={() => setWindowId(w.id)}
              className={clsx(
                "rounded-md border px-2 py-0.5 text-[11px] font-medium transition-colors",
                windowId === w.id
                  ? "border-rose-400/60 bg-rose-500/15 text-rose-200"
                  : "border-zinc-800 bg-zinc-900 text-zinc-400 hover:border-zinc-700"
              )}
            >
              {w.label}
            </button>
          ))}
        </div>
      </div>

      {loading && !resp ? (
        <p className="text-xs text-zinc-500">正在加载回归检测…</p>
      ) : fetchState === "forbidden" ? (
        <p className="text-xs text-rose-300">无权限查看回归检测（403），请检查 API 令牌/会话权限。</p>
      ) : fetchState === "error" ? (
        <p className="text-xs text-rose-300">回归检测服务暂不可用，请稍后重试。</p>
      ) : aiRegressionsInsufficient(resp) ? (
        <p className="text-xs text-zinc-500">
          {resp?.message ?? "样本覆盖或流量不足，暂无法判定回归（需要更多采样）"}
        </p>
      ) : findings.length === 0 ? (
        <p className="text-xs text-emerald-300/80">未发现回归：当前窗口与上一窗口指标持平。</p>
      ) : (
        <>
          <div className="mb-2 flex flex-wrap items-center gap-2 text-[11px]">
            {summary.critical > 0 && (
              <span className="rounded-full border border-rose-500/40 bg-rose-500/15 px-2 py-0.5 text-rose-300">
                严重 {summary.critical}
              </span>
            )}
            {summary.warn > 0 && (
              <span className="rounded-full border border-amber-500/40 bg-amber-500/15 px-2 py-0.5 text-amber-300">
                警告 {summary.warn}
              </span>
            )}
            {summary.info > 0 && (
              <span className="rounded-full border border-zinc-700 bg-zinc-800/60 px-2 py-0.5 text-zinc-400">
                信息 {summary.info}
              </span>
            )}
          </div>
          <ul className="space-y-1.5">
            {findings.map((f, i) => {
              const sev = aiRegressionSeverity(f.severity);
              return (
                <li
                  key={`${f.service_id}-${f.metric}-${i}`}
                  className="flex flex-wrap items-center gap-2 rounded-lg border border-zinc-800/70 bg-zinc-950/40 px-2.5 py-1.5 text-xs"
                >
                  <span className={clsx("rounded-full border px-1.5 py-0.5 text-[10px] font-medium", sev.cls)}>
                    {sev.label}
                  </span>
                  <span className="font-medium text-zinc-300">{aiRegressionMetricLabel(f.metric)}</span>
                  {onSelectService ? (
                    <button
                      type="button"
                      onClick={() => onSelectService(f)}
                      className="inline-flex items-center gap-0.5 font-mono text-[11px] text-sky-300 hover:text-sky-200 hover:underline"
                      title="查看该服务历史"
                    >
                      {f.service_name || f.service_id}
                      <ArrowRight className="h-3 w-3" />
                    </button>
                  ) : (
                    <span className="font-mono text-[11px] text-zinc-400">{f.service_name || f.service_id}</span>
                  )}
                  <span className="tabular-nums text-zinc-400">
                    {f.current.toFixed(1)} vs {f.baseline.toFixed(1)}
                    <span className={clsx("ml-1", f.change_pct > 0 ? "text-rose-300" : "text-emerald-300")}>
                      ({f.change_pct > 0 ? "+" : ""}
                      {f.change_pct.toFixed(0)}%)
                    </span>
                  </span>
                  <span className={clsx("tabular-nums text-[10px]", aiCoverageTone(f.current_coverage_pct))}>
                    覆盖 {f.current_coverage_pct.toFixed(0)}%
                  </span>
                  <span className="text-zinc-500">{f.message}</span>
                </li>
              );
            })}
          </ul>
        </>
      )}
    </div>
  );
}

export function AIRegressionBanner({ count }: { count: number }) {
  if (count <= 0) return null;
  return (
    <div className="flex items-center gap-1.5 rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1 text-[11px] text-rose-300">
      <AlertTriangle className="h-3 w-3" />
      {count} 条回归告警
    </div>
  );
}