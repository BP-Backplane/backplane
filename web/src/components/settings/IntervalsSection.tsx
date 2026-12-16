import clsx from "clsx";
import { Loader2, Radio, Save } from "lucide-react";
import type { BroadcastNodeOutcome, ProbeIntervalsConfig, RetentionConfig } from "../../types/backplane";
import { BTN_PRIMARY, BTN_SECONDARY, IntervalField, OutcomeList } from "./shared";

export function IntervalsSection({
  intervals,
  onIntervalsChange,
  retention,
  onRetentionChange,
  aiProxyEnabled,
  onAIProxyToggle,
  savingSettings,
  broadcastResults,
  onBroadcastOnly,
  onSave,
}: {
  intervals: ProbeIntervalsConfig;
  onIntervalsChange: (updater: (prev: ProbeIntervalsConfig) => ProbeIntervalsConfig) => void;
  retention: RetentionConfig;
  onRetentionChange: (updater: (prev: RetentionConfig) => RetentionConfig) => void;
  aiProxyEnabled: boolean;
  onAIProxyToggle: () => void;
  savingSettings: boolean;
  broadcastResults: BroadcastNodeOutcome[] | null;
  onBroadcastOnly: () => void;
  onSave: (broadcast: boolean) => void;
}) {
  return (
    <div className="space-y-4">
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-3">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">节点链路与采集周期</h3>
            <p className="mt-0.5 text-[13px] text-zinc-500">保存并广播后即时推送到在线 Agent</p>
          </div>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <IntervalField
              label="Agent 心跳间隔 (秒)"
              hint="2 ~ 300s，影响在线状态与瞬时监控精度"
              value={intervals.heartbeat_interval_sec}
              min={2}
              max={300}
              onChange={(v) => onIntervalsChange((p) => ({ ...p, heartbeat_interval_sec: v }))}
            />
            <IntervalField
              label="节点离线判定超时 (秒)"
              hint="6 ~ 600s，需严格大于心跳间隔"
              value={intervals.heartbeat_timeout_sec}
              min={6}
              max={600}
              onChange={(v) => onIntervalsChange((p) => ({ ...p, heartbeat_timeout_sec: v }))}
            />
            <IntervalField
              label="硬件拓扑与传感器刷新 (秒)"
              hint="5 ~ 600s，硬件/温度与拓扑重采周期"
              value={intervals.topology_interval_sec}
              min={5}
              max={600}
              onChange={(v) => onIntervalsChange((p) => ({ ...p, topology_interval_sec: v }))}
            />
          </div>
        </div>

        <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-3">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">Master 后台轮询与缓存 TTL</h3>
            <p className="mt-0.5 text-[13px] text-zinc-500">保存后即时热更新后台定时器</p>
          </div>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <IntervalField
              label="AI 服务监控采集 (秒)"
              hint="5 ~ 300s"
              value={intervals.ai_poll_interval_sec}
              min={5}
              max={300}
              onChange={(v) => onIntervalsChange((p) => ({ ...p, ai_poll_interval_sec: v }))}
            />
            <IntervalField
              label="告警规则评估周期 (秒)"
              hint="3 ~ 300s"
              value={intervals.alert_eval_interval_sec}
              min={3}
              max={300}
              onChange={(v) => onIntervalsChange((p) => ({ ...p, alert_eval_interval_sec: v }))}
            />
            <IntervalField
              label="Web 总览缓存 TTL (秒)"
              hint="2 ~ 300s"
              value={intervals.web_overview_cache_ttl_sec}
              min={2}
              max={300}
              onChange={(v) => onIntervalsChange((p) => ({ ...p, web_overview_cache_ttl_sec: v }))}
            />
            <IntervalField
              label="性能分析缓存 TTL (秒)"
              hint="5 ~ 600s"
              value={intervals.perf_cache_ttl_sec}
              min={5}
              max={600}
              onChange={(v) => onIntervalsChange((p) => ({ ...p, perf_cache_ttl_sec: v }))}
            />
          </div>
          <div className="flex flex-wrap items-center justify-between gap-3 border-t border-zinc-800/80 pt-3">
            <div className="min-w-0">
              <p className="text-xs font-medium text-zinc-200">AI 反向代理（客户端 IP 请求归因）</p>
              <p className="mt-0.5 text-[13px] text-zinc-500">
                开启后可将客户端 base_url 指向 <code className="font-mono text-zinc-400">/api/v1/ai/proxy/&#123;service_id&#125;</code>
                ，由 Master 转发并按来源 IP 计数；关闭后代理入口返回 403，直连推理服务的流量不受影响。保存后即时生效。
              </p>
            </div>
            <button
              type="button"
              role="switch"
              aria-checked={aiProxyEnabled}
              onClick={onAIProxyToggle}
              className={clsx(
                "inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-[13px] transition-colors",
                aiProxyEnabled
                  ? "border-sky-500/50 bg-sky-500/15 text-sky-300"
                  : "border-zinc-700 bg-zinc-900 text-zinc-400 hover:text-zinc-200"
              )}
            >
              <span
                className={clsx(
                  "inline-block h-2 w-2 rounded-full",
                  aiProxyEnabled ? "bg-sky-400" : "bg-zinc-600"
                )}
              />
              {aiProxyEnabled ? "已启用" : "已关闭"}
            </button>
          </div>
        </div>
      </div>

      <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-3">
        <h3 className="text-sm font-semibold text-zinc-100">历史数据与日志保留上限</h3>
        <div className="grid grid-cols-2 gap-3 sm:grid-cols-5">
          <IntervalField
            label="指标保留 (小时)"
            value={retention.metrics_hours}
            min={1}
            max={720}
            onChange={(v) => onRetentionChange((p) => ({ ...p, metrics_hours: v }))}
          />
          <IntervalField
            label="传感器保留 (小时)"
            value={retention.sensor_hours}
            min={1}
            max={720}
            onChange={(v) => onRetentionChange((p) => ({ ...p, sensor_hours: v }))}
          />
          <IntervalField
            label="内核日志行数"
            value={retention.kernel_lines}
            min={1000}
            max={1000000}
            onChange={(v) => onRetentionChange((p) => ({ ...p, kernel_lines: v }))}
          />
          <IntervalField
            label="审计事件上限"
            value={retention.audit_max_rows}
            min={100}
            max={50000}
            onChange={(v) => onRetentionChange((p) => ({ ...p, audit_max_rows: v }))}
          />
          <IntervalField
            label="告警历史上限"
            value={retention.alert_max_rows}
            min={100}
            max={50000}
            onChange={(v) => onRetentionChange((p) => ({ ...p, alert_max_rows: v }))}
          />
        </div>
      </div>

      <div className="flex flex-wrap items-center justify-end gap-2">
        <button
          type="button"
          disabled={savingSettings}
          onClick={onBroadcastOnly}
          className={BTN_SECONDARY}
        >
          <Radio className="h-3.5 w-3.5" />
          仅广播当前周期
        </button>
        <button
          type="button"
          disabled={savingSettings}
          onClick={() => onSave(false)}
          className={BTN_SECONDARY}
        >
          <Save className="h-3.5 w-3.5" />
          仅保存
        </button>
        <button
          type="button"
          disabled={savingSettings}
          onClick={() => onSave(true)}
          className={BTN_PRIMARY}
        >
          {savingSettings && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
          保存并广播至在线 Agent
        </button>
      </div>

      {broadcastResults && (
        <OutcomeList title="在线节点周期广播结果" outcomes={broadcastResults} />
      )}
    </div>
  );
}