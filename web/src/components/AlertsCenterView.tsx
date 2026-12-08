import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Bell,
  BellOff,
  BellRing,
  Check,
  Loader2,
  Pencil,
  Plus,
  RefreshCw,
  ScrollText,
  Search,
  Send,
  Trash2,
  Webhook,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type {
  AlertEvent,
  AlertRule,
  WebhookKind,
  WebhookTargetView,
} from "../types/backplane";
import { CustomSelect } from "./CustomSelect";
import {
  EMPTY_ALERT_FILTER,
  SEVERITY_FILTERS,
  STATUS_FILTERS,
  alertTypeLabel,
  buildWebhookBody,
  type AlertFilterState,
  countByStatus,
  filterAlertEvents,
  firingCount,
  formatUnixTime,
  normalizeRuleDraft,
  relativeTimeLabel,
  ruleParamsSummary,
  rulePatchBody,
  severityLabel,
  severityTone,
  statusLabel,
  statusTone,
  webhookKindLabel,
  WEBHOOK_KINDS,
  type RuleDraftInput,
} from "../utils/alerts";

// ---------------------------------------------------------------------------
// 告警中心（T2B.1）：实时与历史告警 / 告警规则 / Webhook 通知渠道 三分区。
//
// 后端冻结 HTTP 契约（1:1，snake_case）：
//   GET    /api/v1/alerts/history[?status=firing|resolved|acked]
//   POST   /api/v1/alerts/history/{id}/ack
//   GET    /api/v1/alerts/rules
//   PUT    /api/v1/alerts/rules/{id}
//   GET    /api/v1/alerts/webhooks
//   PUT    /api/v1/alerts/webhooks
//   DELETE /api/v1/alerts/webhooks/{id}
//   POST   /api/v1/alerts/webhooks/{id}/test
// ---------------------------------------------------------------------------

type TabId = "events" | "rules" | "webhooks";

const TABS: Array<{ id: TabId; label: string; icon: typeof Bell }> = [
  { id: "events", label: "实时与历史告警", icon: BellRing },
  { id: "rules", label: "告警规则", icon: ScrollText },
  { id: "webhooks", label: "Webhook 通知渠道", icon: Webhook },
];

export interface AlertsCenterViewProps {
  /** 变化时重新拉取数据（Stage 2 App.tsx 接 WS 推送后递增） */
  refreshSignal?: number;
  /** firing 数量变化上报（用于侧栏徽标等） */
  onFiringCountChange?: (count: number) => void;
}

export function AlertsCenterView({ refreshSignal = 0, onFiringCountChange }: AlertsCenterViewProps) {
  const [tab, setTab] = useState<TabId>("events");
  const [events, setEvents] = useState<AlertEvent[]>([]);
  const [serverFiringCount, setServerFiringCount] = useState(0);
  const [eventsLoading, setEventsLoading] = useState(false);
  const [eventsError, setEventsError] = useState<string | null>(null);
  const [filter, setFilter] = useState(EMPTY_ALERT_FILTER);
  const [ackPendingIds, setAckPendingIds] = useState<Set<string>>(new Set());

  const [rules, setRules] = useState<AlertRule[]>([]);
  const [rulesLoading, setRulesLoading] = useState(false);
  const [ruleTogglePending, setRuleTogglePending] = useState<string | null>(null);
  const [editingRule, setEditingRule] = useState<AlertRule | null>(null);

  const [webhooks, setWebhooks] = useState<WebhookTargetView[]>([]);
  const [webhooksLoading, setWebhooksLoading] = useState(false);
  const [webhookTestPending, setWebhookTestPending] = useState<string | null>(null);
  const [editingWebhook, setEditingWebhook] = useState<WebhookTargetView | "new" | null>(null);
  const [deletingWebhookId, setDeletingWebhookId] = useState<string | null>(null);

  const fetchSeqRef = useRef(0);
  const lastSignalRef = useRef<number | null>(null);
  // 一键确认进行中：防止重入
  const ackAllInFlightRef = useRef(false);

  const fetchEvents = useCallback(
    async (silent = false) => {
      const seq = ++fetchSeqRef.current;
      if (!silent) setEventsLoading(true);
      try {
        const resp = await fetch("/api/v1/alerts/history");
        const json = await resp.json();
        if (seq !== fetchSeqRef.current) return;
        if (!resp.ok) {
          setEventsError(json.error || `加载告警失败 (HTTP ${resp.status})`);
          return;
        }
        const list = (json.events as AlertEvent[] | undefined) ?? [];
        const fc = typeof json.firing_count === "number" ? json.firing_count : firingCount(list);
        setEvents(list);
        setServerFiringCount(fc);
        setEventsError(null);
      } catch (err) {
        if (seq === fetchSeqRef.current) setEventsError(String(err));
      } finally {
        if (seq === fetchSeqRef.current) setEventsLoading(false);
      }
    },
    []
  );

  const fetchRules = useCallback(async () => {
    setRulesLoading(true);
    try {
      const resp = await fetch("/api/v1/alerts/rules");
      const json = await resp.json();
      if (!resp.ok) {
        toast.error(json.error || `加载规则失败 (HTTP ${resp.status})`);
        return;
      }
      setRules((json.rules as AlertRule[] | undefined) ?? []);
    } catch (err) {
      toast.error(`加载规则异常: ${String(err)}`);
    } finally {
      setRulesLoading(false);
    }
  }, []);

  const fetchWebhooks = useCallback(async () => {
    setWebhooksLoading(true);
    try {
      const resp = await fetch("/api/v1/alerts/webhooks");
      const json = await resp.json();
      if (!resp.ok) {
        toast.error(json.error || `加载 Webhook 失败 (HTTP ${resp.status})`);
        return;
      }
      setWebhooks((json.webhooks as WebhookTargetView[] | undefined) ?? []);
    } catch (err) {
      toast.error(`加载 Webhook 异常: ${String(err)}`);
    } finally {
      setWebhooksLoading(false);
    }
  }, []);

  // 首载 + refreshSignal 变化时重新拉取（Stage 2 WS 触发源）
  useEffect(() => {
    if (lastSignalRef.current === null) lastSignalRef.current = refreshSignal;
    if (lastSignalRef.current !== refreshSignal) {
      lastSignalRef.current = refreshSignal;
      void fetchEvents(true);
      void fetchRules();
      void fetchWebhooks();
      return;
    }
    void fetchEvents();
    void fetchRules();
    void fetchWebhooks();
  }, [refreshSignal, fetchEvents, fetchRules, fetchWebhooks]);

  // 上报 firing 数量（服务端值，避免与本地 state 同名遮蔽）
  useEffect(() => {
    onFiringCountChange?.(serverFiringCount);
  }, [serverFiringCount, onFiringCountChange]);

  const counts = useMemo(() => countByStatus(events), [events]);
  const filteredEvents = useMemo(() => filterAlertEvents(events, filter), [events, filter]);

  // == 一键确认 ================================================================
  // skipOptimistic：一键确认批量场景跳过乐观快照，避免旧快照互相覆盖；
  // 结束后由 handleAckAllFiring 统一 refetch 对齐服务端状态
  const handleAck = async (event: AlertEvent, skipOptimistic = false) => {
    if (ackPendingIds.has(event.id)) return;
    setAckPendingIds((prev) => new Set(prev).add(event.id));
    const prevEvents = skipOptimistic ? null : events;
    const prevFiring = skipOptimistic ? null : serverFiringCount;
    const now = Math.floor(Date.now() / 1000);
    if (!skipOptimistic) {
      // 乐观更新：立即置为 acked 并扣减 firing_count
      setEvents((list) =>
        list.map((e) => (e.id === event.id ? { ...e, status: "acked", acked_at_unix: now } : e))
      );
      setServerFiringCount((c) => Math.max(0, c - 1));
    }
    try {
      const resp = await fetch(`/api/v1/alerts/history/${event.id}/ack`, { method: "POST" });
      const json = await resp.json();
      if (!resp.ok) {
        // 回滚乐观更新
        if (prevEvents) setEvents(prevEvents);
        if (prevFiring !== null) setServerFiringCount(prevFiring);
        toast.error(json.error || `确认失败 (HTTP ${resp.status})`);
        return;
      }
      // 用后端回传的最新 event 对齐本地状态
      const serverEvent = json.event as AlertEvent | undefined;
      if (serverEvent) {
        setEvents((list) => list.map((e) => (e.id === serverEvent.id ? serverEvent : e)));
      }
      toast.success(`已确认告警「${event.title}」`);
    } catch (err) {
      if (prevEvents) setEvents(prevEvents);
      if (prevFiring !== null) setServerFiringCount(prevFiring);
      toast.error(`确认请求异常: ${String(err)}`);
    } finally {
      setAckPendingIds((prev) => {
        const next = new Set(prev);
        next.delete(event.id);
        return next;
      });
    }
  };

  const handleAckAllFiring = async () => {
    if (ackAllInFlightRef.current) return;
    const firing = events.filter((e) => e.status === "firing");
    if (firing.length === 0) return;
    ackAllInFlightRef.current = true;
    try {
      // 串行逐条提交（不做乐观快照），全部完成后统一 refetch
      for (const e of firing) {
        await handleAck(e, true);
      }
    } finally {
      ackAllInFlightRef.current = false;
    }
    await fetchEvents(true);
  };

  // == 规则启停 ==============================================================
  const handleRuleToggle = async (rule: AlertRule) => {
    if (ruleTogglePending) return;
    setRuleTogglePending(rule.id);
    try {
      const resp = await fetch(`/api/v1/alerts/rules/${rule.id}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ enabled: !rule.enabled }),
      });
      const json = await resp.json();
      if (!resp.ok) {
        toast.error(json.error || `更新规则失败 (HTTP ${resp.status})`);
        return;
      }
      const updated = json.rule as AlertRule | undefined;
      if (updated) {
        setRules((list) => list.map((r) => (r.id === updated.id ? updated : r)));
      } else {
        setRules((list) => list.map((r) => (r.id === rule.id ? { ...r, enabled: !rule.enabled } : r)));
      }
      toast.success(`规则「${rule.name}」已${rule.enabled ? "禁用" : "启用"}`);
    } catch (err) {
      toast.error(`更新规则异常: ${String(err)}`);
    } finally {
      setRuleTogglePending(null);
    }
  };

  const handleSaveRule = async (
    rule: AlertRule,
    draft: RuleDraftInput,
    onClose: () => void
  ): Promise<void> => {
    const res = normalizeRuleDraft(draft);
    if (!res.ok) {
      toast.error(res.errors[0] ?? "规则参数非法");
      return;
    }
    const resp = await fetch(`/api/v1/alerts/rules/${rule.id}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(rulePatchBody(res.rule)),
    });
    const json = await resp.json();
    if (!resp.ok) {
      toast.error(json.error || `保存规则失败 (HTTP ${resp.status})`);
      return;
    }
    const updated = json.rule as AlertRule | undefined;
    if (updated) {
      setRules((list) => list.map((r) => (r.id === updated.id ? updated : r)));
    } else {
      setRules((list) =>
        list.map((r) => (r.id === rule.id ? { ...r, ...res.rule } : r))
      );
    }
    toast.success(`规则「${rule.name}」已保存`);
    onClose();
  };

  // == Webhook 删除 / 测试 =====================================================
  const handleDeleteWebhook = async (wh: WebhookTargetView) => {
    if (!window.confirm(`确定删除 Webhook「${wh.name}」？该操作不可恢复。`)) return;
    setDeletingWebhookId(wh.id);
    try {
      const resp = await fetch(`/api/v1/alerts/webhooks/${wh.id}`, { method: "DELETE" });
      const json = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        toast.error(json.error || `删除失败 (HTTP ${resp.status})`);
        return;
      }
      setWebhooks((list) => list.filter((w) => w.id !== wh.id));
      toast.success(`已删除 Webhook「${wh.name}」`);
    } catch (err) {
      toast.error(`删除异常: ${String(err)}`);
    } finally {
      setDeletingWebhookId(null);
    }
  };

  const handleTestWebhook = async (wh: WebhookTargetView) => {
    if (webhookTestPending) return;
    setWebhookTestPending(wh.id);
    try {
      const resp = await fetch(`/api/v1/alerts/webhooks/${wh.id}/test`, { method: "POST" });
      const json = await resp.json();
      if (!resp.ok) {
        toast.error(json.error || `测试失败 (HTTP ${resp.status})`);
        return;
      }
      const status = typeof json.status_code === "number" ? json.status_code : -1;
      const ms = typeof json.elapsed_ms === "number" ? Math.round(json.elapsed_ms) : -1;
      if (json.ok && status >= 200 && status < 300) {
        toast.success(`测试发送成功：目标 HTTP ${status}，耗时 ${ms}ms`);
      } else {
        toast.warning(`测试发送完成但目标返回 HTTP ${status}，耗时 ${ms}ms`);
      }
    } catch (err) {
      toast.error(`测试请求异常: ${String(err)}`);
    } finally {
      setWebhookTestPending(null);
    }
  };

  const handleSaveWebhook = async (draftBody: Record<string, unknown>, onClose: () => void) => {
    const resp = await fetch("/api/v1/alerts/webhooks", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(draftBody),
    });
    const json = await resp.json();
    if (!resp.ok) {
      toast.error(json.error || `保存 Webhook 失败 (HTTP ${resp.status})`);
      return;
    }
    const saved = json.webhook as WebhookTargetView | undefined;
    if (saved) {
      setWebhooks((list) => {
        const idx = list.findIndex((w) => w.id === saved.id);
        if (idx >= 0) {
          const next = [...list];
          next[idx] = saved;
          return next;
        }
        return [...list, saved];
      });
    } else {
      void fetchWebhooks();
    }
    toast.success("Webhook 已保存");
    onClose();
  };

  return (
    <div className="space-y-4">
      {/* Tab 头 + 全局 firing 徽标 */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/90 pb-3">
        <div className="flex flex-wrap items-center gap-1.5">
          {TABS.map((t) => {
            const Icon = t.icon;
            const active = tab === t.id;
            return (
              <button
                key={t.id}
                type="button"
                onClick={() => setTab(t.id)}
                className={clsx(
                  "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs transition-colors",
                  active
                    ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                    : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                )}
              >
                <Icon className="h-3.5 w-3.5" />
                <span>{t.label}</span>
                {t.id === "events" && serverFiringCount > 0 && (
                  <span className="rounded-full border border-rose-500/40 bg-rose-500/20 px-1.5 text-[11px] tabular-nums text-rose-300">
                    {serverFiringCount}
                  </span>
                )}
              </button>
            );
          })}
        </div>
        <div className="flex items-center gap-2 text-xs text-zinc-400">
          {serverFiringCount > 0 ? (
            <span className="inline-flex items-center gap-1.5 rounded-md border border-rose-500/40 bg-rose-500/10 px-2 py-1 text-rose-300">
              <BellRing className="h-3.5 w-3.5 animate-pulse" />
              <span className="tabular-nums">触发中 {serverFiringCount}</span>
            </span>
          ) : (
            <span className="inline-flex items-center gap-1.5 rounded-md border border-emerald-500/35 bg-emerald-500/10 px-2 py-1 text-emerald-300">
              <Bell className="h-3.5 w-3.5" />
              <span>当前无触发中告警</span>
            </span>
          )}
        </div>
      </div>

      {tab === "events" && (
        <EventsSection
          totalEventCount={events.length}
          filteredEvents={filteredEvents}
          filter={filter}
          setFilter={setFilter}
          counts={counts}
          loading={eventsLoading}
          errorMsg={eventsError}
          ackPendingIds={ackPendingIds}
          onRefresh={() => void fetchEvents(false)}
          onAck={(e) => void handleAck(e)}
          onAckAll={() => void handleAckAllFiring()}
          firingTotal={counts.firing}
        />
      )}

      {tab === "rules" && (
        <RulesSection
          rules={rules}
          loading={rulesLoading}
          togglePendingId={ruleTogglePending}
          onToggle={(r) => void handleRuleToggle(r)}
          onEdit={(r) => setEditingRule(r)}
          onRefresh={() => void fetchRules()}
        />
      )}

      {tab === "webhooks" && (
        <WebhooksSection
          webhooks={webhooks}
          loading={webhooksLoading}
          testPendingId={webhookTestPending}
          deletingId={deletingWebhookId}
          onAdd={() => setEditingWebhook("new")}
          onEdit={(w) => setEditingWebhook(w)}
          onTest={(w) => void handleTestWebhook(w)}
          onDelete={(w) => void handleDeleteWebhook(w)}
          onRefresh={() => void fetchWebhooks()}
        />
      )}

      {editingRule && (
        <RuleEditModal
          rule={editingRule}
          onClose={() => setEditingRule(null)}
          onSave={(draft, close) => handleSaveRule(editingRule, draft, close)}
        />
      )}

      {editingWebhook && (
        <WebhookEditModal
          existing={editingWebhook === "new" ? null : editingWebhook}
          onClose={() => setEditingWebhook(null)}
          onSave={(body, close) => void handleSaveWebhook(body, close)}
        />
      )}
    </div>
  );
}

// ===========================================================================
// 分区 1：实时与历史告警
// ===========================================================================

function EventsSection({
  totalEventCount,
  filteredEvents,
  filter,
  setFilter,
  counts,
  loading,
  errorMsg,
  ackPendingIds,
  onRefresh,
  onAck,
  onAckAll,
  firingTotal,
}: {
  totalEventCount: number;
  filteredEvents: AlertEvent[];
  filter: AlertFilterState;
  setFilter: React.Dispatch<React.SetStateAction<AlertFilterState>>;
  counts: ReturnType<typeof countByStatus>;
  loading: boolean;
  errorMsg: string | null;
  ackPendingIds: Set<string>;
  onRefresh: () => void;
  onAck: (e: AlertEvent) => void;
  onAckAll: () => void;
  firingTotal: number;
}) {
  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      {/* 筛选控制栏 */}
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-3">
        <div className="flex flex-wrap items-center gap-1.5">
          {STATUS_FILTERS.map((f) => (
            <button
              key={f.id}
              type="button"
              onClick={() => setFilter((prev) => ({ ...prev, status: f.id }))}
              className={clsx(
                "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs transition-colors",
                filter.status === f.id
                  ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              <span>{f.label}</span>
              <span className="tabular-nums text-[11px] opacity-75">{counts[f.id]}</span>
            </button>
          ))}
          <div className="mx-1 h-4 w-px bg-zinc-800" />
          {SEVERITY_FILTERS.map((f) => (
            <button
              key={f.id}
              type="button"
              onClick={() => setFilter((prev) => ({ ...prev, severity: f.id }))}
              className={clsx(
                "bp-btn rounded-lg border px-2.5 py-1 text-xs transition-colors",
                filter.severity === f.id
                  ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              {f.label}
            </button>
          ))}
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div className="relative">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
            <input
              type="text"
              value={filter.keyword}
              onChange={(e) => setFilter((prev) => ({ ...prev, keyword: e.target.value }))}
              placeholder="搜索标题 / 详情 / 主机 / 节点..."
              className="w-52 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
            />
          </div>
          <button
            type="button"
            disabled={firingTotal === 0}
            onClick={onAckAll}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-amber-500/40 bg-amber-500/10 px-2.5 py-1.5 text-xs text-amber-300 hover:bg-amber-500/20 disabled:opacity-40"
            title="确认全部触发中告警"
          >
            <Check className="h-3.5 w-3.5" />
            <span>一键确认全部 ({firingTotal})</span>
          </button>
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
      </div>

      {/* 事件列表 */}
      {errorMsg ? (
        <div className="rounded-lg border border-red-500/30 bg-red-500/10 px-4 py-6 text-center text-xs text-red-300">
          {errorMsg}
        </div>
      ) : loading && filteredEvents.length === 0 ? (
        <div className="flex items-center justify-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-xs text-zinc-500">
          <Loader2 className="h-4 w-4 animate-spin" />
          <span>正在加载告警事件...</span>
        </div>
      ) : filteredEvents.length === 0 ? (
        <div className="flex items-center justify-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-xs text-zinc-500">
          <BellOff className="h-4 w-4" />
          <span>
            {totalEventCount === 0 ? "暂无告警事件" : "当前筛选条件下无匹配告警"}
          </span>
        </div>
      ) : (
        <div className="space-y-1.5">
          {filteredEvents.map((ev) => (
            <AlertEventRow
              key={ev.id}
              event={ev}
              ackPending={ackPendingIds.has(ev.id)}
              onAck={() => onAck(ev)}
            />
          ))}
        </div>
      )}
    </section>
  );
}

function AlertEventRow({
  event,
  ackPending,
  onAck,
}: {
  event: AlertEvent;
  ackPending: boolean;
  onAck: () => void;
}) {
  return (
    <div
      className={clsx(
        "flex flex-wrap items-start gap-2.5 rounded-lg border px-3 py-2.5 transition-colors",
        event.status === "firing"
          ? "border-rose-500/25 bg-rose-500/5"
          : event.status === "acked"
            ? "border-amber-500/20 bg-amber-500/5"
            : "border-zinc-800/80 bg-zinc-950/70"
      )}
    >
      <span
        className={clsx(
          "mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-[10px] font-semibold",
          severityTone(event.severity)
        )}
      >
        {severityLabel(event.severity)}
      </span>
      <span
        className={clsx(
          "mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-[10px]",
          statusTone(event.status)
        )}
      >
        {statusLabel(event.status)}
      </span>
      <span className="mt-0.5 shrink-0 rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 text-[10px] text-zinc-400">
        {alertTypeLabel(event.rule_type)}
      </span>

      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
          <span className="text-xs font-semibold text-zinc-100">{event.title}</span>
          <span className="text-[11px] text-zinc-500">
            {event.hostname || event.node_id}
          </span>
          <span className="text-[11px] text-zinc-500 tabular-nums" title={new Date(event.triggered_at_unix * 1000).toLocaleString()}>
            {relativeTimeLabel(event.triggered_at_unix)}（{formatUnixTime(event.triggered_at_unix)}）
          </span>
        </div>
        {event.detail && (
          <p className="mt-0.5 break-all font-mono text-[11px] leading-relaxed text-zinc-400">
            {event.detail}
          </p>
        )}
        <div className="mt-0.5 flex flex-wrap gap-x-3 text-[10px] text-zinc-600">
          {event.resolved_at_unix ? <span>恢复于 {formatUnixTime(event.resolved_at_unix)}</span> : null}
          {event.acked_at_unix ? <span>确认于 {formatUnixTime(event.acked_at_unix)}</span> : null}
        </div>
      </div>

      {event.status === "firing" && (
        <button
          type="button"
          disabled={ackPending}
          onClick={onAck}
          className="bp-btn inline-flex shrink-0 items-center gap-1 rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-2 py-1 text-[11px] text-emerald-300 hover:bg-emerald-500/20 disabled:opacity-50"
        >
          {ackPending ? <Loader2 className="h-3 w-3 animate-spin" /> : <Check className="h-3 w-3" />}
          <span>确认</span>
        </button>
      )}
    </div>
  );
}

// ===========================================================================
// 分区 2：告警规则
// ===========================================================================

function RulesSection({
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
  onToggle: (r: AlertRule) => void;
  onEdit: (r: AlertRule) => void;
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
                disabled={togglePendingId === rule.id}
                onClick={() => onToggle(rule)}
                title={rule.enabled ? "点击禁用" : "点击启用"}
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
                  "rounded border px-1.5 py-0.5 text-[10px] font-semibold",
                  severityTone(rule.severity)
                )}
              >
                {severityLabel(rule.severity)}
              </span>
              <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 text-[10px] text-zinc-400">
                {alertTypeLabel(rule.type)}
              </span>
              <span className="font-mono text-[11px] text-zinc-500">
                {ruleParamsSummary(rule)}
              </span>

              <button
                type="button"
                onClick={() => onEdit(rule)}
                className="bp-btn ml-auto inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[11px] text-zinc-300 hover:border-zinc-700"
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

function RuleEditModal({
  rule,
  onClose,
  onSave,
}: {
  rule: AlertRule;
  onClose: () => void;
  onSave: (draft: RuleDraftInput, close: () => void) => Promise<void>;
}) {
  const [draft, setDraft] = useState<RuleDraftInput>({
    severity: rule.severity,
    threshold: rule.threshold !== undefined ? String(rule.threshold) : "",
    duration_sec: rule.duration_sec !== undefined ? String(rule.duration_sec) : "",
    cooldown_sec: rule.cooldown_sec !== undefined ? String(rule.cooldown_sec) : "",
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
          规则类型「{alertTypeLabel(rule.type)}」不可修改；参数留空表示不下发该字段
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
          <p className="text-[11px] text-zinc-500">
            阈值须为 ≥0 数值；持续/冷却须为非负整数秒。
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

// ===========================================================================
// 分区 3：Webhook 通知渠道
// ===========================================================================

function WebhooksSection({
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
          凭据（secret / signing_secret）加密仅存 Master，界面只展示配置状态，绝不回显明文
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
            <span>新增 Webhook</span>
          </button>
        </div>
      </div>

      {loading && webhooks.length === 0 ? (
        <div className="flex items-center justify-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-xs text-zinc-500">
          <Loader2 className="h-4 w-4 animate-spin" />
          <span>正在加载 Webhook...</span>
        </div>
      ) : webhooks.length === 0 ? (
        <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-center text-xs text-zinc-500">
          尚未配置 Webhook 通知渠道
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
              <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-zinc-500" title={wh.url}>
                {wh.url}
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

function WebhookEditModal({
  existing,
  onClose,
  onSave,
}: {
  existing: WebhookTargetView | null;
  onClose: () => void;
  onSave: (body: Record<string, unknown>, close: () => void) => void;
}) {
  const [name, setName] = useState(existing?.name ?? "");
  const [kind, setKind] = useState<WebhookKind>(existing?.kind ?? "generic");
  const [url, setUrl] = useState(existing?.url ?? "");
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
    onSave(res.body, () => {
      setSaving(false);
      onClose();
    });
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <form
        onSubmit={(e) => void submit(e)}
        className="max-h-[90vh] w-full max-w-md overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
      >
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-zinc-100">
            {existing ? `编辑 Webhook：${existing.name}` : "新增 Webhook 通知渠道"}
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
            <label className="mb-1 block text-xs text-zinc-400">Webhook URL（http/https）</label>
            <input
              type="text"
              value={url}
              onChange={(e) => setUrl(e.target.value)}
              placeholder="https://open.feishu.cn/open-apis/bot/v2/hook/..."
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

export default AlertsCenterView;
