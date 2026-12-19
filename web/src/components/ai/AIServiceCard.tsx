import clsx from "clsx";
import {
  Activity,
  Box,
  Check,
  Copy,
  ExternalLink,
  Flame,
  Gauge,
  RotateCw,
  ScrollText,
  Square,
  Trash2,
} from "lucide-react";
import type { AIServiceRecord, AIGatewayRequestSample } from "../../types/backplane";
import { formatGatewayDuration, summarizeGatewayFailures } from "../../utils/aiGateway";
import {
  ENGINE_META,
  ROLE_META,
  formatBytesCompact,
  formatCompactCount,
  formatCtxLen,
  formatGPUChips,
  formatGiBFromMB,
  formatUptime,
  statusPill,
} from "./aiFormat";

// ===========================================================================
// 单个 AI 服务 / 训练任务卡片（自 AIServicesView 拆出，行为与视觉 100% 不变）：
// 身份行（引擎/角色/状态徽标 + 操作按钮）、模型或训练命令、算力卡与显存、
// 实时性能遥测（含详细指标面板）与探测告警。
// ===========================================================================

// GatewayFailureSection S1 网关失败请求下钻：先过滤失败再截取展示，
// 摘要行给出总失败数与有 elapsed 的均值/最慢（缺失耗时显示 —，不计入均值）。
function GatewayFailureSection({
  svc,
  requests,
  onShowIPStats,
}: {
  svc: AIServiceRecord;
  requests: AIGatewayRequestSample[];
  onShowIPStats?: (service: AIServiceRecord, ip: string) => void;
}) {
  const s = summarizeGatewayFailures(requests, 5);
  if (s.total === 0) return null;
  return (
    <div className="mt-2 rounded-md border border-rose-500/20 bg-rose-500/5 px-2 py-1.5">
      <div className="text-[11px] font-medium text-rose-300">最近失败请求 · {s.summary}</div>
      <div className="mt-1 space-y-0.5">
        {s.rows.map((req) => (
          <div
            key={req.request_id}
            className="flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] tabular-nums text-zinc-300"
          >
            <span className="text-rose-300">{req.status}</span>
            <span className="text-zinc-400">{req.error_code?.trim() || req.status}</span>
            {req.api && <span className="max-w-[180px] truncate text-zinc-400">{req.api}</span>}
            {req.client_ip && onShowIPStats ? (
              <button
                type="button"
                onClick={() => onShowIPStats(svc, req.client_ip!)}
                className="text-sky-300 underline decoration-sky-500/40 underline-offset-2 hover:text-sky-200"
                title={`查看 ${req.client_ip} 的请求统计`}
              >
                {req.client_ip}
              </button>
            ) : req.client_ip ? (
              <span className="text-zinc-400">{req.client_ip}</span>
            ) : null}
            <span>耗时 {formatGatewayDuration(req.elapsed_ms)}</span>
            {req.ttft_ms ? <span>TTFT {formatGatewayDuration(req.ttft_ms)}</span> : null}
            {req.prefill_ms || req.decode_ms ? (
              <span>
                Prefill/Decode {formatGatewayDuration(req.prefill_ms)} / {formatGatewayDuration(req.decode_ms)}
              </span>
            ) : null}
            {req.finished_at_unix ? (
              <span className="text-zinc-500">
                {new Date(req.finished_at_unix * 1000).toLocaleTimeString([], { hour12: false })}
              </span>
            ) : null}
          </div>
        ))}
      </div>
    </div>
  );
}

function DetailMetric({
  label,
  value,
  title,
  tone = "text-zinc-200",
}: {
  label: string;
  value: string | null;
  title?: string;
  tone?: string;
}) {
  return (
    <span className="flex items-baseline gap-1" title={title}>
      <span className="shrink-0 text-zinc-500">{label}</span>
      <span className={tone}>{value ?? "—"}</span>
    </span>
  );
}

export function AIServiceCard({
  svc,
  showNodeLink,
  copiedId,
  cmdExpanded,
  onCopy,
  onToggleCmd,
  onBenchmark,
  onManageModels,
  onLogs,
  onControl,
  onDeleteManual,
  onSelectNode,
  onShowHistory,
  onShowIPStats,
  onIPClick,
}: {
  svc: AIServiceRecord;
  showNodeLink: boolean;
  copiedId: string | null;
  cmdExpanded: boolean;
  onCopy: (id: string, text: string) => void;
  onToggleCmd: () => void;
  onBenchmark: (svc: AIServiceRecord) => void;
  onManageModels: (svc: AIServiceRecord) => void;
  onLogs: (svc: AIServiceRecord) => void;
  onControl: (svc: AIServiceRecord, operation: "restart" | "stop") => void;
  onDeleteManual: (manualId: string, name: string) => void;
  onSelectNode: (nodeId: string) => void;
  onShowHistory?: (svc: AIServiceRecord) => void;
  /** S1：点击客户端 IP 下钻到 IP 统计面板（携带节点/服务/精确 IP）。 */
  onShowIPStats?: (service: AIServiceRecord, ip: string) => void;
  onIPClick?: (svc: AIServiceRecord, ip: string) => void;
}) {
  const handleIPDrill = onShowIPStats ?? onIPClick;
  const eng = ENGINE_META[svc.engine] ?? ENGINE_META.custom;
  const role = ROLE_META[svc.role] ?? ROLE_META.inference;
  const st = statusPill(svc.status);
  const gpuText = formatGPUChips(svc.gpu_vendor, svc.gpu_indices);
  const isTraining = svc.role === "training" || svc.engine === "training";
  const kvPct = svc.metrics?.kv_cache_usage_pct ?? 0;

  return (
    <div
      key={`${svc.node_id}-${svc.id}`}
      className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 transition-colors hover:border-zinc-700/90"
    >
      {/* Row 1: Identity + Status + Actions */}
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0 space-y-1.5">
          <div className="flex flex-wrap items-center gap-2">
            <span className={clsx("rounded border px-1.5 py-0.5 text-[13px] font-semibold", eng.badge)}>
              {eng.label}
            </span>
            <span className={clsx("rounded border px-1.5 py-0.5 text-xs font-medium", role.cls)}>
              {role.label}
            </span>
            <h3 className="truncate text-sm font-semibold text-zinc-100">{svc.name}</h3>
            <span className={clsx("inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[13px]", st.cls)}>
              <span className={clsx("h-1.5 w-1.5 rounded-full", st.dot)} />
              {st.label}
            </span>
            {showNodeLink && svc.hostname && svc.node_id && (
              <button
                type="button"
                onClick={() => onSelectNode(svc.node_id!)}
                className="inline-flex items-center gap-1 rounded border border-zinc-800 bg-zinc-950 px-2 py-0.5 text-[13px] text-zinc-300 hover:border-sky-500/40 hover:text-sky-300"
              >
                <span>{svc.hostname}</span>
                <ExternalLink className="h-3 w-3" />
              </button>
            )}
            <span className="rounded bg-zinc-800/90 px-1.5 py-0.5 text-xs uppercase tracking-wide text-zinc-400">
              {svc.source}
            </span>
            {svc.tensor_parallel && svc.tensor_parallel > 1 ? (
              <span className="rounded bg-zinc-800/90 px-1.5 py-0.5 font-mono text-xs text-zinc-300">
                TP={svc.tensor_parallel}
              </span>
            ) : null}
          </div>

          {/* Endpoint / Container / PID sub-line */}
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[13px] text-zinc-400 tabular-nums">
            {svc.endpoint && (
              <span className="inline-flex items-center gap-1 font-mono text-zinc-300">
                {svc.endpoint}
                <button
                  type="button"
                  onClick={() => onCopy(svc.id, svc.endpoint!)}
                  title="复制端点地址"
                  className="rounded p-0.5 text-zinc-500 hover:bg-zinc-800 hover:text-zinc-200"
                >
                  {copiedId === svc.id ? (
                    <Check className="h-3 w-3 text-emerald-400" />
                  ) : (
                    <Copy className="h-3 w-3" />
                  )}
                </button>
              </span>
            )}
            {svc.container_name && (
              <span className="font-mono text-zinc-400">容器 {svc.container_name}</span>
            )}
            {svc.systemd_unit && <span className="font-mono text-zinc-400">Unit {svc.systemd_unit}</span>}
            {svc.pid ? <span>PID {svc.pid}</span> : null}
            {svc.uptime_sec ? <span>运行 {formatUptime(svc.uptime_sec)}</span> : null}
            {svc.rss_bytes ? <span>RAM {formatBytesCompact(svc.rss_bytes)}</span> : null}
          </div>
        </div>

        {/* Action Buttons */}
        <div className="flex flex-wrap items-center gap-1.5">
          {svc.capabilities?.can_benchmark && (
            <button
              type="button"
              onClick={() => onBenchmark(svc)}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-sky-500/35 bg-sky-500/10 px-2.5 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20"
            >
              <Gauge className="h-3.5 w-3.5" />
              测速
            </button>
          )}
          {onShowHistory && (
            <button
              type="button"
              onClick={() => onShowHistory(svc)}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-violet-500/35 bg-violet-500/10 px-2.5 py-1.5 text-xs font-medium text-violet-300 hover:bg-violet-500/20"
              title="查看该服务的持久化性能历史与回归检测"
            >
              <Activity className="h-3.5 w-3.5" />
              历史
            </button>
          )}
          {svc.capabilities?.can_manage_models && (
            <button
              type="button"
              onClick={() => onManageModels(svc)}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-2.5 py-1.5 text-xs font-medium text-emerald-300 hover:bg-emerald-500/20"
            >
              <Box className="h-3.5 w-3.5" />
              模型管理
            </button>
          )}
          {svc.capabilities?.can_logs && (
            <button
              type="button"
              onClick={() => onLogs(svc)}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100"
            >
              <ScrollText className="h-3.5 w-3.5" />
              日志
            </button>
          )}
          {svc.capabilities?.can_restart && (
            <button
              type="button"
              onClick={() => onControl(svc, "restart")}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-amber-500/40 hover:text-amber-300"
            >
              <RotateCw className="h-3.5 w-3.5" />
              重启
            </button>
          )}
          {svc.capabilities?.can_stop && (
            <button
              type="button"
              onClick={() => onControl(svc, "stop")}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-rose-500/40 hover:text-rose-300"
            >
              <Square className="h-3 w-3" />
              停止
            </button>
          )}
          {svc.manual_id && (
            <button
              type="button"
              onClick={() => onDeleteManual(svc.manual_id!, svc.name)}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1.5 text-xs text-zinc-400 hover:border-rose-500/40 hover:text-rose-300"
              title="删除此自定义端点"
            >
              <Trash2 className="h-3.5 w-3.5" />
            </button>
          )}
        </div>
      </div>

      {/* Row 2: Models + GPU/VRAM + Live Inference Metrics */}
      <div className="mt-3 grid grid-cols-1 gap-3 border-t border-zinc-800/70 pt-3 lg:grid-cols-12">
        {/* Models or Training Cmd */}
        <div className="lg:col-span-5">
          {isTraining ? (
            <div>
              <div className="flex items-center justify-between gap-2 text-[13px] font-medium text-zinc-400">
                <span className="inline-flex items-center gap-1.5">
                  <Flame className="h-3 w-3 text-orange-400" />
                  <span>训练命令</span>
                </span>
                {svc.cmdline && (
                  <div className="flex items-center gap-2">
                    <button
                      type="button"
                      onClick={onToggleCmd}
                      className="text-xs text-sky-400 hover:text-sky-300"
                    >
                      {cmdExpanded ? "收起" : "展开"}
                    </button>
                    <button
                      type="button"
                      onClick={() => onCopy(`cmd:${svc.id}`, svc.cmdline!)}
                      className="inline-flex items-center gap-0.5 text-xs text-zinc-400 hover:text-zinc-200"
                      title="复制完整命令"
                    >
                      {copiedId === `cmd:${svc.id}` ? (
                        <Check className="h-3 w-3 text-emerald-400" />
                      ) : (
                        <Copy className="h-3 w-3" />
                      )}
                      复制
                    </button>
                  </div>
                )}
              </div>
              <div
                className={clsx(
                  "mt-1 overflow-y-auto whitespace-pre-wrap break-all rounded-md border border-zinc-800/80 bg-zinc-950/80 px-2.5 py-2 font-mono text-[13px] leading-relaxed text-zinc-300",
                  cmdExpanded ? "max-h-72" : "max-h-24"
                )}
              >
                {svc.cmdline || svc.image || "-"}
              </div>
            </div>
          ) : (
            <div>
              <div className="text-[13px] font-medium text-zinc-400">
                承载模型 ({svc.models?.length ?? 0})
              </div>
              {svc.models && svc.models.length > 0 ? (
                <div className="mt-1.5 flex flex-wrap gap-1.5">
                  {svc.models.map((mod) => {
                    const ctx = formatCtxLen(mod.max_model_len || svc.max_model_len);
                    return (
                      <span
                        key={mod.id}
                        className={clsx(
                          "inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 font-mono text-[13px]",
                          svc.engine === "ollama" && !mod.loaded
                            ? "border-zinc-800 bg-zinc-950 text-zinc-400"
                            : "border-sky-500/25 bg-sky-500/10 text-sky-200"
                        )}
                      >
                        {svc.engine === "ollama" && (
                          <span
                            className={clsx(
                              "h-1.5 w-1.5 rounded-full",
                              mod.loaded ? "bg-emerald-400" : "bg-zinc-600"
                            )}
                            title={mod.loaded ? "已加载至显存" : "未加载"}
                          />
                        )}
                        <span className="max-w-[260px] truncate">{mod.id}</span>
                        {ctx && <span className="text-xs text-zinc-400">{ctx}</span>}
                        {mod.quantization && (
                          <span className="text-xs text-amber-300/90">{mod.quantization}</span>
                        )}
                        {mod.vram_bytes ? (
                          <span className="text-xs text-indigo-300">
                            {formatBytesCompact(mod.vram_bytes)}
                          </span>
                        ) : null}
                      </span>
                    );
                  })}
                </div>
              ) : (
                <p className="mt-1 text-xs text-zinc-500">
                  {svc.role === "router" ? "调度路由层（后端模型由 Worker 节点承载）" : "未上报模型列表"}
                </p>
              )}
            </div>
          )}
        </div>

        {/* Bound GPU / VRAM */}
        <div className="lg:col-span-3">
          <div className="text-[13px] font-medium text-zinc-400">算力卡与显存占用</div>
          {gpuText || (svc.vram_used_mb ?? 0) > 0 ? (
            <div className="mt-1.5 space-y-1">
              <div className="flex items-center gap-2 text-xs tabular-nums">
                {gpuText && (
                  <span className="rounded border border-indigo-500/30 bg-indigo-500/10 px-1.5 py-0.5 font-mono text-[13px] text-indigo-300">
                    {gpuText}
                  </span>
                )}
                {(svc.vram_used_mb ?? 0) > 0 && (
                  <span className="font-mono font-semibold text-zinc-100">
                    {formatGiBFromMB(svc.vram_used_mb)}
                  </span>
                )}
              </div>
              {svc.gpu_processes && svc.gpu_processes.length > 0 && (
                <div className="text-xs tabular-nums text-zinc-500">
                  {svc.gpu_processes.length} 个显存进程句柄
                </div>
              )}
            </div>
          ) : (
            <p className="mt-1 text-xs text-zinc-500">无本地显存占用</p>
          )}
        </div>

        {/* Live Prometheus / Queue Metrics */}
        <div className="lg:col-span-4">
          <div className="text-[13px] font-medium text-zinc-400">实时性能遥测</div>
          {svc.metrics?.has_prometheus_metrics ? (
            <div className="mt-1.5 space-y-1.5 text-[13px] tabular-nums">
              <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-zinc-200">
                <span>
                  吞吐 <strong className="text-emerald-300">{svc.metrics.gen_toks_per_sec.toFixed(1)}</strong>{" "}
                  tok/s
                </span>
                {svc.metrics.prompt_toks_per_sec > 0 && (
                  <span className="text-zinc-400">
                    Prompt {svc.metrics.prompt_toks_per_sec.toFixed(1)}/s
                  </span>
                )}
                <span>
                  并发 <strong className="text-sky-300">{svc.metrics.requests_running}</strong>
                  {svc.metrics.requests_waiting > 0 && (
                    <span className="ml-1 text-amber-300">(排队 {svc.metrics.requests_waiting})</span>
                  )}
                </span>
              </div>

              <div>
                <div className="flex items-center justify-between text-xs text-zinc-400">
                  <span>KV Cache</span>
                  <span
                    className={clsx(
                      kvPct >= 90
                        ? "text-rose-300"
                        : kvPct >= 75
                          ? "text-amber-300"
                          : "text-zinc-300"
                    )}
                  >
                    {kvPct.toFixed(1)}%
                  </span>
                </div>
                <div className="mt-0.5 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                  <div
                    className={clsx(
                      "h-full rounded-full transition-all",
                      kvPct >= 90 ? "bg-rose-400" : kvPct >= 75 ? "bg-amber-400" : "bg-sky-400"
                    )}
                    style={{ width: `${Math.min(100, Math.max(0, kvPct))}%` }}
                  />
                </div>
              </div>

              {(svc.metrics.avg_ttft_ms || svc.metrics.avg_e2e_ms || svc.metrics.spec_accept_rate_pct) ? (
                <div className="flex flex-wrap items-center gap-x-3 text-xs text-zinc-400">
                  {svc.metrics.avg_ttft_ms ? (
                    <span>TTFT {svc.metrics.avg_ttft_ms.toFixed(0)}ms</span>
                  ) : null}
                  {svc.metrics.avg_e2e_ms ? (
                    <span>E2E {(svc.metrics.avg_e2e_ms / 1000).toFixed(2)}s</span>
                  ) : null}
                  {svc.metrics.spec_accept_rate_pct ? (
                    <span className="text-cyan-300">
                      投机接收率 {svc.metrics.spec_accept_rate_pct.toFixed(1)}%
                    </span>
                  ) : null}
                </div>
              ) : null}

              {/* 详细指标面板：TTFT / TPOT / IPT / IPL / Prefill·Decode 吞吐 / KV 卸载 / 抢占 */}
              <div className="rounded-lg border border-zinc-800/80 bg-zinc-950/60 p-2">
                <div className="mb-1.5 flex items-center gap-1.5 text-xs font-medium text-zinc-400">
                  <Gauge className="h-3 w-3 text-violet-400" />
                  <span>详细指标</span>
                </div>
                <div className="grid grid-cols-2 gap-x-3 gap-y-1 text-xs tabular-nums sm:grid-cols-3 lg:grid-cols-4">
                  <DetailMetric
                    label="TTFT"
                    title="首 token 延迟（time_to_first_token 均值）"
                    value={svc.metrics.avg_ttft_ms ? `${svc.metrics.avg_ttft_ms.toFixed(0)}ms` : null}
                  />
                  <DetailMetric
                    label="TPOT"
                    title={svc.metrics.tpot_approx ? "近似值：(E2E−TTFT)/生成 token" : "单输出 token 时间（time_per_output_token 均值）"}
                    value={svc.metrics.avg_tpot_ms ? `${svc.metrics.avg_tpot_ms.toFixed(1)}ms${svc.metrics.tpot_approx ? "≈" : ""}` : null}
                  />
                  <DetailMetric
                    label="IPT"
                    tone="text-sky-300"
                    title="Input Tokens/sec：prefill 阶段输入 token 吞吐（prompt_tokens_total 速率）"
                    value={`${svc.metrics.prompt_toks_per_sec.toFixed(1)}/s`}
                  />
                  <DetailMetric
                    label="IPL"
                    title="Input Prefill Latency：vllm:request_prefill_time_seconds 均值；引擎未暴露时显示 —"
                    value={svc.metrics.avg_prefill_ms ? `${svc.metrics.avg_prefill_ms.toFixed(1)}ms` : null}
                  />
                  <DetailMetric
                    label="Decode"
                    tone="text-emerald-300"
                    title="decoding 阶段吞吐（generation_tokens_total 速率）"
                    value={`${svc.metrics.gen_toks_per_sec.toFixed(1)}/s`}
                  />
                  <DetailMetric
                    label="排队"
                    title="平均排队等待时间（queue_time_seconds 均值）"
                    value={svc.metrics.avg_queue_time_ms ? `${svc.metrics.avg_queue_time_ms.toFixed(1)}ms` : null}
                  />
                  <DetailMetric
                    label="E2E"
                    title="端到端请求延迟均值"
                    value={svc.metrics.avg_e2e_ms ? `${(svc.metrics.avg_e2e_ms / 1000).toFixed(2)}s` : null}
                  />
                  <DetailMetric
                    label="前缀缓存"
                    tone="text-emerald-300"
                    title="前缀缓存命中率（hits/queries）"
                    value={svc.metrics.prefix_cache_hit_rate_pct ? `${svc.metrics.prefix_cache_hit_rate_pct.toFixed(1)}%` : null}
                  />
                  <DetailMetric
                    label="KV Cache"
                    value={`${kvPct.toFixed(1)}%`}
                    tone={kvPct >= 90 ? "text-rose-300" : kvPct >= 75 ? "text-amber-300" : "text-zinc-200"}
                    title="KV cache 使用率"
                  />
                  <DetailMetric
                    label="KV 卸载"
                    title="KV cache 外部卸载累计 token 数（Mooncake/LMCache/NIXL 等 connector）"
                    value={svc.metrics.kv_offload_tokens_total ? formatCompactCount(svc.metrics.kv_offload_tokens_total) : null}
                  />
                  <DetailMetric
                    label="抢占"
                    tone={svc.metrics.preemption_total ? "text-rose-300" : "text-zinc-200"}
                    title="累计抢占次数（调度器驱逐重算）"
                    value={svc.metrics.preemption_total ? formatCompactCount(svc.metrics.preemption_total) : null}
                  />
                  <DetailMetric
                    label="投机接收率"
                    tone="text-cyan-300"
                    title="投机解码接受率"
                    value={svc.metrics.spec_accept_rate_pct ? `${svc.metrics.spec_accept_rate_pct.toFixed(1)}%` : null}
                  />
                  {svc.metrics.requests_total ? (
                    <DetailMetric
                      label="请求数"
                      title="网关累计处理请求数"
                      value={formatCompactCount(svc.metrics.requests_total)}
                    />
                  ) : null}
                  {svc.metrics.requests_total ? (
                    <DetailMetric
                      label="错误率"
                      tone={(svc.metrics.error_rate_pct ?? 0) >= 5 ? "text-rose-300" : "text-zinc-200"}
                      title="网关非 2xx/3xx 请求占比"
                      value={`${(svc.metrics.error_rate_pct ?? 0).toFixed(2)}%`}
                    />
                  ) : null}
                </div>
              </div>
            </div>
          ) : svc.engine === "comfyui" && svc.metrics ? (
            <div className="mt-1.5 text-xs tabular-nums text-zinc-300">
              队列运行中 {svc.metrics.queue_running ?? 0} · 等待中 {svc.metrics.queue_pending ?? 0}
            </div>
          ) : (
            <p className="mt-1 text-xs text-zinc-500">
              {isTraining ? "通过显存与进程状态监控" : "未暴露 Prometheus /metrics"}
            </p>
          )}
        </div>
      </div>

      {svc.gateway && (
        <div className="mt-2.5 rounded-lg border border-zinc-800/80 bg-zinc-950/60 px-3 py-2 text-xs">
          <div className="flex flex-wrap items-center gap-2 text-zinc-300">
            <span className="font-medium text-zinc-400">网关监控</span>
            {svc.gateway.mode && (
              <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 font-mono text-[11px] uppercase text-sky-300">
                {svc.gateway.mode}
              </span>
            )}
            <span className="tabular-nums text-zinc-400">
              活跃请求 <strong className="text-zinc-200">{svc.gateway.active_count ?? 0}</strong>
            </span>
            {svc.gateway.backends_ready &&
              Object.entries(svc.gateway.backends_ready).map(([roleName, ready]) => (
                <span
                  key={roleName}
                  className={clsx(
                    "inline-flex items-center gap-1 rounded border px-1.5 py-0.5 font-mono text-[11px]",
                    ready
                      ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-300"
                      : "border-amber-500/30 bg-amber-500/10 text-amber-300"
                  )}
                >
                  <span className={clsx("h-1.5 w-1.5 rounded-full", ready ? "bg-emerald-400" : "bg-amber-400")} />
                  {roleName}:{ready ? "ready" : "not-ready"}
                </span>
              ))}
            {svc.gateway.client_ips && svc.gateway.client_ips.length > 0 && (
              <span className="tabular-nums text-zinc-400">
                来源 IP {svc.gateway.client_ips.length} 个（Top:{" "}
                {svc.gateway.client_ips.slice(0, 3).map((cip, idx) => (
                  <span key={`${cip.ip}-${idx}`}>
                    {idx > 0 && " · "}
                    {handleIPDrill ? (
                      <button
                        type="button"
                        onClick={() => handleIPDrill(svc, cip.ip)}
                        title={`按该 IP 过滤客户端请求统计`}
                        className="font-mono text-sky-300 underline decoration-dotted underline-offset-2 hover:text-sky-200"
                      >
                        {cip.ip}
                      </button>
                    ) : (
                      <span className="font-mono">{cip.ip}</span>
                    )}
                    {" "}
                    {cip.requests} 次{cip.errors ? `（错 ${cip.errors}）` : ""}
                  </span>
                ))}
                ）
              </span>
            )}
          </div>
          {svc.gateway.client_ips && svc.gateway.client_ips.length > 0 && onShowIPStats && (
            <div className="mt-1.5 flex flex-wrap gap-1.5">
              {svc.gateway.client_ips.slice(0, 5).map((cip) => (
                <button
                  key={cip.ip}
                  type="button"
                  onClick={() => onShowIPStats(svc, cip.ip)}
                  title={`查看 ${cip.ip} 的请求统计`}
                  className="inline-flex items-center gap-1.5 rounded border border-zinc-800 bg-zinc-900/90 px-1.5 py-0.5 font-mono text-[11px] tabular-nums text-zinc-300 hover:border-sky-500/40 hover:text-sky-200"
                >
                  <span>{cip.ip}</span>
                  <span className="text-zinc-500">{formatCompactCount(cip.requests)} 次</span>
                  {(cip.errors ?? 0) > 0 && <span className="text-rose-300">{formatCompactCount(cip.errors!)} 错</span>}
                </button>
              ))}
            </div>
          )}
          {svc.gateway.recent_requests && svc.gateway.recent_requests.length > 0 && (
            <div className="mt-1.5 flex flex-wrap items-center gap-1.5 tabular-nums">
              {svc.gateway.recent_requests.slice(0, 5).map((req, idx) => (
                <span
                  key={`${req.request_id || "req"}-${idx}`}
                  title={`${req.api || "/chat/completions"} · status=${req.status} · IP=${req.client_ip || "-"}`}
                  className={clsx(
                    "inline-flex items-center gap-1.5 rounded border px-1.5 py-0.5 font-mono text-[11px]",
                    req.status >= 400
                      ? "border-rose-500/30 bg-rose-500/10 text-rose-300"
                      : "border-zinc-800 bg-zinc-900/90 text-zinc-300"
                  )}
                >
                  <span>{req.status}</span>
                  {req.error_code && <span className="text-rose-300/90">{req.error_code}</span>}
                  {req.client_ip && handleIPDrill ? (
                    <button
                      type="button"
                      onClick={() => handleIPDrill(svc, req.client_ip!)}
                      className="text-zinc-400 underline decoration-zinc-700 underline-offset-2 hover:text-sky-300"
                      title={`查看 ${req.client_ip} 的请求统计`}
                    >
                      {req.client_ip}
                    </button>
                  ) : (
                    req.client_ip && <span className="text-zinc-400">{req.client_ip}</span>
                  )}
                  {req.ttft_ms ? <span>TTFT {req.ttft_ms.toFixed(0)}ms</span> : null}
                  {req.elapsed_ms ? <span className="text-zinc-400">{(req.elapsed_ms / 1000).toFixed(2)}s</span> : null}
                </span>
              ))}
              {(() => {
                // 展示上限（5 条）之外的失败请求仍需可见：汇总剩余失败数，避免
                // 「最近请求」截断把故障藏起来。
                const failedTotal = svc.gateway.recent_requests.filter((r) => r.status >= 400).length;
                const shownFailed = Math.min(failedTotal, 5);
                const hidden = failedTotal - shownFailed;
                if (hidden <= 0) return null;
                return (
                  <span className="rounded border border-rose-500/30 bg-rose-500/10 px-1.5 py-0.5 font-mono text-[11px] text-rose-300">
                    另有 {hidden} 条失败请求未展示
                  </span>
                );
              })()}
            </div>
          )}
          {svc.gateway.recent_requests && svc.gateway.recent_requests.length > 0 && (
            <GatewayFailureSection svc={svc} requests={svc.gateway.recent_requests} onShowIPStats={onShowIPStats} />
          )}
        </div>
      )}

      {svc.error && (
        <div className="mt-2.5 rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-1.5 text-xs text-rose-300">
          探测告警：{svc.error}
        </div>
      )}
    </div>
  );
}