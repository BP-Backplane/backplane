import { useState } from "react";
import clsx from "clsx";
import { Loader2, Pencil, Plus, RefreshCw, Send, Trash2, X } from "lucide-react";
import { toast } from "sonner";
import type { WebhookKind, WebhookTargetView } from "../../types/backplane";
import { CustomSelect } from "../CustomSelect";
import {
  WEBHOOK_KINDS,
  buildWebhookBody,
  webhookKindLabel,
} from "../../utils/alerts";

// ===========================================================================
// 分区 3：Webhook 通知渠道（WebhooksSection / WebhookEditModal，自 AlertsCenterView
// 拆出，行为与 Props 签名 100% 不变）
// ===========================================================================

// ===========================================================================
// 分区 3：Webhook 通知渠道
// ===========================================================================

export function WebhooksSection({
  webhooks,
  loading,
  testPendingId,
  deletingId,
  onAdd,
  onEdit,
  onTest,
  onDelete,
  onRefresh,
}: {
  webhooks: WebhookTargetView[];
  loading: boolean;
  testPendingId: string | null;
  deletingId: string | null;
  onAdd: () => void;
  onEdit: (w: WebhookTargetView) => void;
  onTest: (w: WebhookTargetView) => void;
  onDelete: (w: WebhookTargetView) => void;
  onRefresh: () => void;
}) {
  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-3 flex items-center justify-between border-b border-zinc-800/80 pb-3">
        <p className="text-xs text-zinc-400">
          通知可订阅告警触发与恢复。SMTP 中继在 Master 上配置。
        </p>
        <div className="flex items-center gap-2">
          <button
            type="button"
            disabled={loading}
            onClick={onRefresh}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            <span>刷新</span>
          </button>
          <button
            type="button"
            onClick={onAdd}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-2.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500"
          >
            <Plus className="h-3.5 w-3.5" />
            <span>新增通知渠道</span>
          </button>
        </div>
      </div>

      {loading && webhooks.length === 0 ? (
        <div className="flex items-center justify-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-xs text-zinc-500">
          <Loader2 className="h-4 w-4 animate-spin" />
          <span>正在加载通知渠道...</span>
        </div>
      ) : webhooks.length === 0 ? (
        <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-center text-xs text-zinc-500">
          尚未配置通知渠道
        </div>
      ) : (
        <div className="space-y-1.5">
          {webhooks.map((wh) => (
            <div
              key={wh.id}
              className={clsx(
                "flex flex-wrap items-center gap-2.5 rounded-lg border px-3 py-2.5",
                wh.enabled ? "border-zinc-800/80 bg-zinc-950/70" : "border-zinc-800/50 bg-zinc-950/40 opacity-60"
              )}
            >
              <span
                className={clsx(
                  "shrink-0 rounded border px-1.5 py-0.5 text-[10px] font-semibold",
                  wh.kind === "generic"
                    ? "border-zinc-700 bg-zinc-800/60 text-zinc-300"
                    : "border-sky-500/35 bg-sky-500/10 text-sky-300"
                )}
              >
                {webhookKindLabel(wh.kind)}
              </span>
              <span className="text-xs font-semibold text-zinc-100">{wh.name}</span>
              <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-zinc-500" title={wh.email || wh.url}>
                {wh.email || wh.url}
              </span>

              <div className="flex shrink-0 items-center gap-1.5 text-[10px]">
                <span
                  className={clsx(
                    "rounded border px-1.5 py-0.5",
                    wh.has_secret
                      ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-300"
                      : "border-zinc-700 bg-zinc-900 text-zinc-500"
                  )}
                >
                  secret {wh.has_secret ? "已配置" : "未配置"}
                </span>
                <span
                  className={clsx(
                    "rounded border px-1.5 py-0.5",
                    wh.has_signing_secret
                      ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-300"
                      : "border-zinc-700 bg-zinc-900 text-zinc-500"
                  )}
                >
                  签名 {wh.has_signing_secret ? "已配置" : "未配置"}
                </span>
                {wh.events && wh.events.length > 0 && (
                  <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 text-zinc-500">
                    事件 {wh.events.join("/")}
                  </span>
                )}
              </div>

              <div className="flex shrink-0 items-center gap-1.5">
                <button
                  type="button"
                  disabled={testPendingId === wh.id}
                  onClick={() => onTest(wh)}
                  title="发送测试消息"
                  className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[11px] text-zinc-300 hover:border-zinc-700 disabled:opacity-50"
                >
                  {testPendingId === wh.id ? <Loader2 className="h-3 w-3 animate-spin" /> : <Send className="h-3 w-3" />}
                  <span>测试</span>
                </button>
                <button
                  type="button"
                  onClick={() => onEdit(wh)}
                  title="编辑"
                  className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[11px] text-zinc-300 hover:border-zinc-700"
                >
                  <Pencil className="h-3 w-3" />
                </button>
                <button
                  type="button"
                  disabled={deletingId === wh.id}
                  onClick={() => onDelete(wh)}
                  title="删除"
                  className="bp-btn inline-flex items-center gap-1 rounded-lg border border-rose-500/35 bg-rose-500/10 px-2 py-1 text-[11px] text-rose-300 hover:bg-rose-500/20 disabled:opacity-50"
                >
                  {deletingId === wh.id ? <Loader2 className="h-3 w-3 animate-spin" /> : <Trash2 className="h-3 w-3" />}
                </button>
              </div>
            </div>
          ))}
        </div>
      )}
    </section>
  );
}

const WEBHOOK_EVENT_OPTIONS = [
  { value: "firing", label: "firing（触发）" },
  { value: "resolved", label: "resolved（恢复）" },
];

export function WebhookEditModal({
  existing,
  onClose,
  onSave,
}: {
  existing: WebhookTargetView | null;
  onClose: () => void;
  onSave: (body: Record<string, unknown>, close: () => void) => Promise<void>;
}) {
  const [name, setName] = useState(existing?.name ?? "");
  const [kind, setKind] = useState<WebhookKind>(existing?.kind ?? "generic");
  const [url, setUrl] = useState(existing?.url ?? "");
  const [email, setEmail] = useState(existing?.email ?? "");
  const [enabled, setEnabled] = useState(existing?.enabled ?? true);
  const [events, setEvents] = useState<string[]>(existing?.events ?? ["firing", "resolved"]);
  const [secret, setSecret] = useState("");
  const [signingSecret, setSigningSecret] = useState("");
  const [saving, setSaving] = useState(false);

  const toggleEvent = (ev: string) => {
    setEvents((prev) => (prev.includes(ev) ? prev.filter((e) => e !== ev) : [...prev, ev]));
  };

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    const res = buildWebhookBody({
      name,
      kind,
      url,
      email,
      enabled,
      events,
      secret,
      signing_secret: signingSecret,
      has_secret: existing?.has_secret ?? false,
      has_signing_secret: existing?.has_signing_secret ?? false,
    });
    if (!res.ok) {
      toast.error(res.error);
      return;
    }
    setSaving(true);
    try {
      await onSave(res.body, onClose);
    } catch (error) {
      toast.error(String(error));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <form
        onSubmit={(e) => void submit(e)}
        className="max-h-[90vh] w-full max-w-md overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
      >
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-zinc-100">
            {existing ? `编辑通知渠道：${existing.name}` : "新增通知渠道"}
          </h3>
          <button type="button" onClick={onClose} className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200">
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="mt-4 space-y-3">
          <div className="grid grid-cols-2 gap-2.5">
            <div>
              <label className="mb-1 block text-xs text-zinc-400">渠道名称</label>
              <input
                type="text"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="例如 值班飞书群"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
            </div>
            <div>
              <label className="mb-1 block text-xs text-zinc-400">渠道类型</label>
              <CustomSelect
                value={kind}
                onChange={(v: string) => setKind(v as WebhookKind)}
                className="w-full"
                ariaLabel="选择渠道类型"
                options={WEBHOOK_KINDS.map((k) => ({ value: k, label: webhookKindLabel(k) }))}
              />
            </div>
          </div>

          <div>
            <label htmlFor="alert-destination" className="mb-1 block text-xs text-zinc-400">
              {kind === "email" ? "收件邮箱" : "Webhook URL（http/https）"}
            </label>
            <input
              id="alert-destination"
              type={kind === "email" ? "email" : "url"}
              value={kind === "email" ? email : url}
              onChange={(e) => kind === "email" ? setEmail(e.target.value) : setUrl(e.target.value)}
              placeholder={kind === "email" ? "ops@example.com" : "https://example.com/webhook"}
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
          </div>

          <div>
            <label className="mb-1 block text-xs text-zinc-400">订阅事件</label>
            <div className="flex items-center gap-3">
              {WEBHOOK_EVENT_OPTIONS.map((opt) => (
                <label key={opt.value} className="inline-flex cursor-pointer items-center gap-1.5 text-xs text-zinc-300">
                  <input
                    type="checkbox"
                    checked={events.includes(opt.value)}
                    onChange={() => toggleEvent(opt.value)}
                    className="h-3.5 w-3.5 accent-sky-500"
                  />
                  {opt.label}
                </label>
              ))}
              <label className="ml-auto inline-flex cursor-pointer items-center gap-1.5 text-xs text-zinc-300">
                <input
                  type="checkbox"
                  checked={enabled}
                  onChange={(e) => setEnabled(e.target.checked)}
                  className="h-3.5 w-3.5 accent-emerald-500"
                />
                启用
              </label>
            </div>
          </div>

          {kind !== "email" && (
            <>
              <div>
                <label className="mb-1 block text-xs text-zinc-400">
                  secret {existing?.has_secret ? "（已配置，留空不覆盖）" : "（可选）"}
                </label>
                <input
                  type="password"
                  value={secret}
                  onChange={(e) => setSecret(e.target.value)}
                  placeholder={existing?.has_secret ? "留空保持现有 secret 不变" : "留空表示无需 secret"}
                  autoComplete="new-password"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
                />
              </div>
              <div>
                <label className="mb-1 block text-xs text-zinc-400">
                  signing_secret {existing?.has_signing_secret ? "（已配置，留空不覆盖）" : "（可选，用于签名校验）"}
                </label>
                <input
                  type="password"
                  value={signingSecret}
                  onChange={(e) => setSigningSecret(e.target.value)}
                  placeholder={existing?.has_signing_secret ? "留空保持现有签名密钥不变" : "留空表示无签名"}
                  autoComplete="new-password"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
                />
              </div>
            </>
          )}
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
