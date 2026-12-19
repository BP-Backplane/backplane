import { useState } from "react";
import clsx from "clsx";
import { Loader2, Pencil, RefreshCw, X } from "lucide-react";
import type { AlertRule } from "../../types/backplane";
import { CustomSelect } from "../CustomSelect";
import {
  AI_ERROR_RATE_WINDOWS,
  AI_REGRESSION_METRICS,
  AI_REGRESSION_WINDOWS,
  alertTypeLabel,
  isAIAlertType,
  ruleParamsSummary,
  severityLabel,
  severityTone,
  type RuleDraftInput,
} from "../../utils/alerts";

// ===========================================================================
// 分区 2：告警规则（RulesSection / RuleEditModal，自 AlertsCenterView 拆出，
// 行为与 Props 签名 100% 不变）
// ===========================================================================

export function RulesSection({
  rules,
  loading,
  togglePendingId,
  onToggle,
  onEdit,
  onRefresh,
}: {
  rules: AlertRule[];
  loading: boolean;
  togglePendingId: string | null;
  onToggle?: (r: AlertRule) => void;
  onEdit?: (r: AlertRule) => void;
  onRefresh: () => void;
}) {
  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-3 flex items-center justify-between border-b border-zinc-800/80 pb-3">
        <p className="text-xs text-zinc-400">
          Master 内置评估规则共 {rules.length} 条；启停即时生效，参数修改于下次评估生效
        </p>
        <button
          type="button"
          disabled={loading}
          onClick={onRefresh}
          className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
        >
          <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
          <span>刷新</span>
        </button>
      </div>

      {loading && rules.length === 0 ? (
        <div className="flex items-center justify-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-xs text-zinc-500">
          <Loader2 className="h-4 w-4 animate-spin" />
          <span>正在加载规则...</span>
        </div>
      ) : rules.length === 0 ? (
        <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-center text-xs text-zinc-500">
          暂无告警规则
        </div>
      ) : (
        <div className="space-y-1.5">
          {rules.map((rule) => (
            <div
              key={rule.id}
              className={clsx(
                "flex flex-wrap items-center gap-2.5 rounded-lg border px-3 py-2.5",
                rule.enabled
                  ? "border-zinc-800/80 bg-zinc-950/70"
                  : "border-zinc-800/50 bg-zinc-950/40 opacity-60"
              )}
            >
              {/* 启停开关 */}
              <button
                type="button"
                disabled={!onToggle || togglePendingId === rule.id}
                onClick={() => onToggle?.(rule)}
                title={rule.enabled ? "已启用" : "已禁用"}
                className={clsx(
                  "relative h-5 w-9 shrink-0 rounded-full border transition-colors disabled:opacity-50",
                  rule.enabled
                    ? "border-emerald-500/50 bg-emerald-500/30"
                    : "border-zinc-700 bg-zinc-800"
                )}
              >
                <span
                  className={clsx(
                    "absolute top-0.5 h-3.5 w-3.5 rounded-full transition-all",
                    rule.enabled ? "left-[18px] bg-emerald-300" : "left-0.5 bg-zinc-500"
                  )}
                />
                {togglePendingId === rule.id && (
                  <Loader2 className="absolute inset-0 m-auto h-3 w-3 animate-spin text-zinc-300" />
                )}
              </button>

              <span className="text-xs font-semibold text-zinc-100">{rule.name}</span>
              <span
                className={clsx(
                  "rounded border px-1.5 py-0.5 text-xs font-semibold",
                  severityTone(rule.severity)
                )}
              >
                {severityLabel(rule.severity)}
              </span>
              <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 text-xs text-zinc-400">
                {alertTypeLabel(rule.type)}
              </span>
              <span className="font-mono text-[13px] text-zinc-500">
                {ruleParamsSummary(rule)}
              </span>

              <button
                type="button"
                disabled={!onEdit}
                onClick={() => onEdit?.(rule)}
                className="bp-btn ml-auto inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[13px] text-zinc-300 hover:border-zinc-700"
              >
                <Pencil className="h-3 w-3" />
                <span>编辑参数</span>
              </button>
            </div>
          ))}
        </div>
      )}
    </section>
  );
}

export function RuleEditModal({
  rule,
  onClose,
  onSave,
}: {
  rule: AlertRule;
  onClose: () => void;
  onSave: (draft: RuleDraftInput, close: () => void) => Promise<void>;
}) {
  const isAI = isAIAlertType(rule.type);
  const [draft, setDraft] = useState<RuleDraftInput>({
    type: rule.type,
    severity: rule.severity,
    threshold: rule.threshold !== undefined ? String(rule.threshold) : "",
    duration_sec: rule.duration_sec !== undefined ? String(rule.duration_sec) : "",
    cooldown_sec: rule.cooldown_sec !== undefined ? String(rule.cooldown_sec) : "",
    window: rule.window ?? (rule.type === "ai_error_rate_high" ? "5m" : rule.type === "ai_regression" ? "1h" : ""),
    min_requests: rule.min_requests !== undefined ? String(rule.min_requests) : "",
    metric: rule.metric ?? "",
    service_id: rule.service_id ?? "",
  });
  const [saving, setSaving] = useState(false);

  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (saving) return;
    setSaving(true);
    // 校验在 alerts.ts 完成；handleSaveRule 内部处理 toast 与回滚；
    // onSave 返回 Promise，无论成败均在 finally 复位 saving（取代旧 3s 定时器）
    void onSave(draft, onClose).finally(() => setSaving(false));
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <form
        onSubmit={submit}
        className="max-h-[90vh] w-full max-w-md overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
      >
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-zinc-100">编辑规则：{rule.name}</h3>
          <button type="button" onClick={onClose} className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200">
            <X className="h-4 w-4" />
          </button>
        </div>
        <p className="mt-1 text-xs text-zinc-400">
          规则类型「{alertTypeLabel(rule.type)}」不可修改；
          {isAI
            ? "服务过滤/指标留空 = 全部，最低请求数留空 = 默认；阈值/持续/冷却留空表示不下发该字段"
            : "参数留空表示不下发该字段"}
        </p>

        <div className="mt-4 space-y-3">
          <div>
            <label className="mb-1 block text-xs text-zinc-400">触发级别</label>
            <CustomSelect
              value={draft.severity}
              onChange={(v: string) => setDraft((d) => ({ ...d, severity: v }))}
              className="w-full"
              ariaLabel="选择触发级别"
              options={[
                { value: "info", label: "提示" },
                { value: "warning", label: "警告" },
                { value: "critical", label: "严重" },
              ]}
            />
          </div>
          <div className="grid grid-cols-3 gap-2.5">
            <div>
              <label className="mb-1 block text-xs text-zinc-400">阈值</label>
              <input
                type="text"
                inputMode="decimal"
                value={draft.threshold}
                onChange={(e) => setDraft((d) => ({ ...d, threshold: e.target.value }))}
                placeholder="留空"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
            </div>
            <div>
              <label className="mb-1 block text-xs text-zinc-400">持续 (秒)</label>
              <input
                type="text"
                inputMode="numeric"
                value={draft.duration_sec}
                onChange={(e) => setDraft((d) => ({ ...d, duration_sec: e.target.value }))}
                placeholder="留空"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
            </div>
            <div>
              <label className="mb-1 block text-xs text-zinc-400">冷却 (秒)</label>
              <input
                type="text"
                inputMode="numeric"
                value={draft.cooldown_sec}
                onChange={(e) => setDraft((d) => ({ ...d, cooldown_sec: e.target.value }))}
                placeholder="留空"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
            </div>
          </div>
          {isAI && (
            <div className="grid grid-cols-2 gap-2.5">
              <div>
                <label className="mb-1 block text-xs text-zinc-400">评估窗口</label>
                <CustomSelect
                  value={draft.window}
                  onChange={(v: string) => setDraft((d) => ({ ...d, window: v }))}
                  className="w-full"
                  ariaLabel="选择评估窗口"
                  options={(rule.type === "ai_error_rate_high" ? AI_ERROR_RATE_WINDOWS : AI_REGRESSION_WINDOWS).map((w) => ({
                    value: w,
                    label: w,
                  }))}
                />
              </div>
              {rule.type === "ai_error_rate_high" && (
                <div>
                  <label className="mb-1 block text-xs text-zinc-400">最低请求数</label>
                  <input
                    type="text"
                    inputMode="numeric"
                    value={draft.min_requests}
                    onChange={(e) => setDraft((d) => ({ ...d, min_requests: e.target.value }))}
                    placeholder="留空 = 默认 20"
                    className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
                  />
                </div>
              )}
              {rule.type === "ai_regression" && (
                <div>
                  <label className="mb-1 block text-xs text-zinc-400">关注指标</label>
                  <CustomSelect
                    value={draft.metric}
                    onChange={(v: string) => setDraft((d) => ({ ...d, metric: v }))}
                    className="w-full"
                    ariaLabel="选择回归指标"
                    options={[
                      { value: "", label: "全部指标" },
                      ...AI_REGRESSION_METRICS.map((m) => ({ value: m, label: m })),
                    ]}
                  />
                </div>
              )}
              <div className="col-span-2">
                <label className="mb-1 block text-xs text-zinc-400">服务过滤（service_id，留空 = 全部服务）</label>
                <input
                  type="text"
                  value={draft.service_id}
                  onChange={(e) => setDraft((d) => ({ ...d, service_id: e.target.value }))}
                  placeholder="留空"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
                />
              </div>
            </div>
          )}
          <p className="text-[13px] text-zinc-500">
            {isAI
              ? "错误率阈值须为 (0,100]；窗口/指标须为白名单值；最低请求数留空用默认。"
              : "阈值须为 ≥0 数值；持续/冷却须为非负整数秒。"}
          </p>
        </div>

        <div className="mt-5 flex justify-end gap-2">
          <button type="button" onClick={onClose} className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800">
            取消
          </button>
          <button type="submit" disabled={saving} className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50">
            {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            保存
          </button>
        </div>
      </form>
    </div>
  );
}
