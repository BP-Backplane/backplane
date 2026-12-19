import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Bell,
  BellRing,
  CalendarClock,
  ScrollText,
  Webhook,
} from "lucide-react";
import { toast } from "sonner";
import type { AlertEvent, AlertRule, AlertSilenceView, WebhookTargetView } from "../types/backplane";
import {
  EMPTY_ALERT_FILTER,
  alertTypeLabel,
  countByStatus,
  filterAlertEvents,
  firingCount,
  normalizeRuleDraft,
  rulePatchBody,
  type RuleDraftInput,
} from "../utils/alerts";
import { EventsSection, type SilencedFilterId } from "./alerts/EventsSection";
import { IncidentDrawer } from "./alerts/IncidentDrawer";
import { RuleEditModal, RulesSection } from "./alerts/RulesSection";
import { SilencesSection, type SilenceDraft, type SilencePreviewResult } from "./alerts/SilencesSection";
import { WebhookEditModal, WebhooksSection } from "./alerts/WebhooksSection";
import { useConsoleRole } from "./ConsoleAuth";

// ---------------------------------------------------------------------------
// 告警中心（T2B.1）：实时与历史告警 / 告警规则 / Webhook 通知渠道 / 维护窗口静默 四分区。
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
//   GET    /api/v1/alerts/silences
//   POST   /api/v1/alerts/silences
//   POST   /api/v1/alerts/silences/preview
//   DELETE /api/v1/alerts/silences/{id}
// ---------------------------------------------------------------------------

type TabId = "events" | "rules" | "webhooks" | "silences";

const TABS: Array<{ id: TabId; label: string; icon: typeof Bell }> = [
  { id: "events", label: "实时与历史告警", icon: BellRing },
  { id: "rules", label: "告警规则", icon: ScrollText },
  { id: "webhooks", label: "通知渠道", icon: Webhook },
  { id: "silences", label: "维护窗口 / 静默", icon: CalendarClock },
];

export interface AlertsCenterViewProps {
  /** 变化时重新拉取数据（Stage 2 App.tsx 接 WS 推送后递增） */
  refreshSignal?: number;
  /** firing 数量变化上报（用于侧栏徽标等） */
  onFiringCountChange?: (count: number) => void;
}

export function AlertsCenterView({ refreshSignal = 0, onFiringCountChange }: AlertsCenterViewProps) {
  const role = useConsoleRole();
  const [tab, setTab] = useState<TabId>("events");
  const [events, setEvents] = useState<AlertEvent[]>([]);
  const [serverFiringCount, setServerFiringCount] = useState(0);
  const [eventsLoading, setEventsLoading] = useState(false);
  const [eventsError, setEventsError] = useState<string | null>(null);
  const [filter, setFilter] = useState(EMPTY_ALERT_FILTER);
  const [ackPendingIds, setAckPendingIds] = useState<Set<string>>(new Set());
  // F-02：当前打开详情抽屉的事件（null 表示未打开）
  const [selectedEvent, setSelectedEvent] = useState<AlertEvent | null>(null);

  const [rules, setRules] = useState<AlertRule[]>([]);
  const [rulesLoading, setRulesLoading] = useState(false);
  const [ruleTogglePending, setRuleTogglePending] = useState<string | null>(null);
  const [editingRule, setEditingRule] = useState<AlertRule | null>(null);

  const [webhooks, setWebhooks] = useState<WebhookTargetView[]>([]);
  const [webhooksLoading, setWebhooksLoading] = useState(false);
  const [webhookTestPending, setWebhookTestPending] = useState<string | null>(null);
  const [editingWebhook, setEditingWebhook] = useState<WebhookTargetView | "new" | null>(null);
  const [deletingWebhookId, setDeletingWebhookId] = useState<string | null>(null);

  // F-03：维护窗口 / 静默。
  const [silences, setSilences] = useState<AlertSilenceView[]>([]);
  const [silencesLoading, setSilencesLoading] = useState(false);
  const [creatingSilence, setCreatingSilence] = useState(false);
  const [deletingSilenceId, setDeletingSilenceId] = useState<string | null>(null);
  const [silencedFilter, setSilencedFilter] = useState<SilencedFilterId>("all");
  const silencesSeqRef = useRef(0);
  const silencesAbortRef = useRef<AbortController | null>(null);

  const fetchSeqRef = useRef(0);
  // 规则 / Webhook 各自的请求序号：并发刷新时仅最新请求可写回状态，
  // 防止慢的旧响应覆盖新数据（与 fetchSeqRef 分开，避免交叉误杀）
  const rulesSeqRef = useRef(0);
  const webhooksSeqRef = useRef(0);
  // 各自的 AbortController：新请求发起时取消上一个在途请求，卸载时一并取消
  const rulesAbortRef = useRef<AbortController | null>(null);
  const webhooksAbortRef = useRef<AbortController | null>(null);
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
    const seq = ++rulesSeqRef.current;
    rulesAbortRef.current?.abort();
    const ctrl = new AbortController();
    rulesAbortRef.current = ctrl;
    setRulesLoading(true);
    try {
      const resp = await fetch("/api/v1/alerts/rules", { signal: ctrl.signal });
      const json = await resp.json();
      if (seq !== rulesSeqRef.current) return;
      if (!resp.ok) {
        toast.error(json.error || `加载规则失败 (HTTP ${resp.status})`);
        return;
      }
      setRules((json.rules as AlertRule[] | undefined) ?? []);
    } catch (err) {
      if ((err as { name?: string }).name === "AbortError") return;
      if (seq === rulesSeqRef.current) toast.error(`加载规则异常: ${String(err)}`);
    } finally {
      if (seq === rulesSeqRef.current) setRulesLoading(false);
    }
  }, []);

  const fetchWebhooks = useCallback(async () => {
    const seq = ++webhooksSeqRef.current;
    webhooksAbortRef.current?.abort();
    const ctrl = new AbortController();
    webhooksAbortRef.current = ctrl;
    setWebhooksLoading(true);
    try {
      const resp = await fetch("/api/v1/alerts/webhooks", { signal: ctrl.signal });
      const json = await resp.json();
      if (seq !== webhooksSeqRef.current) return;
      if (!resp.ok) {
        toast.error(json.error || `加载 Webhook 失败 (HTTP ${resp.status})`);
        return;
      }
      setWebhooks((json.webhooks as WebhookTargetView[] | undefined) ?? []);
    } catch (err) {
      if ((err as { name?: string }).name === "AbortError") return;
      if (seq === webhooksSeqRef.current) toast.error(`加载 Webhook 异常: ${String(err)}`);
    } finally {
      if (seq === webhooksSeqRef.current) setWebhooksLoading(false);
    }
  }, []);

  const fetchSilences = useCallback(async () => {
    const seq = ++silencesSeqRef.current;
    silencesAbortRef.current?.abort();
    const ctrl = new AbortController();
    silencesAbortRef.current = ctrl;
    setSilencesLoading(true);
    try {
      const resp = await fetch("/api/v1/alerts/silences", { signal: ctrl.signal });
      const json = await resp.json();
      if (seq !== silencesSeqRef.current) return;
      if (!resp.ok) {
        toast.error(json.error || `加载维护窗口失败 (HTTP ${resp.status})`);
        return;
      }
      setSilences((json.silences as AlertSilenceView[] | undefined) ?? []);
    } catch (err) {
      if ((err as { name?: string }).name === "AbortError") return;
      if (seq === silencesSeqRef.current) toast.error(`加载维护窗口异常: ${String(err)}`);
    } finally {
      if (seq === silencesSeqRef.current) setSilencesLoading(false);
    }
  }, []);

  // 首载 + refreshSignal 变化时重新拉取（Stage 2 WS 触发源）
  useEffect(() => {
    if (lastSignalRef.current === null) lastSignalRef.current = refreshSignal;
    if (lastSignalRef.current !== refreshSignal) {
      lastSignalRef.current = refreshSignal;
      void fetchEvents(true);
      void fetchRules();
      if (role === "admin") void fetchWebhooks();
      if (role !== "viewer") void fetchSilences();
      return;
    }
    void fetchEvents();
    void fetchRules();
    if (role === "admin") void fetchWebhooks();
    if (role !== "viewer") void fetchSilences();
  }, [refreshSignal, fetchEvents, fetchRules, fetchWebhooks, fetchSilences, role]);

  // 卸载时取消在途的规则 / Webhook / 静默请求，避免卸载后 setState 与无谓等待
  useEffect(() => {
    return () => {
      rulesAbortRef.current?.abort();
      webhooksAbortRef.current?.abort();
      silencesAbortRef.current?.abort();
    };
  }, []);

  // 上报 firing 数量（服务端值，避免与本地 state 同名遮蔽）
  useEffect(() => {
    onFiringCountChange?.(serverFiringCount);
  }, [serverFiringCount, onFiringCountChange]);

  const counts = useMemo(() => countByStatus(events), [events]);
  const filteredEvents = useMemo(() => {
    const base = filterAlertEvents(events, filter);
    if (silencedFilter === "all") return base;
    const want = silencedFilter === "silenced";
    return base.filter((e) => Boolean(e.silenced) === want);
  }, [events, filter, silencedFilter]);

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
      // 本地回退合并：min_requests=null（显式清除）归一为 undefined，
      // 与 AlertRule 类型一致。
      const patch = { ...res.rule, min_requests: res.rule.min_requests ?? undefined };
      setRules((list) => list.map((r) => (r.id === rule.id ? { ...r, ...patch } : r)));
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
        const result = wh.kind === "email" ? "SMTP 中继已接收" : `目标 HTTP ${status}`;
        toast.success(`测试发送成功：${result}，耗时 ${ms}ms`);
      } else {
        toast.warning(json.error || `目标返回 HTTP ${status}，耗时 ${ms}ms`);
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

  // == 维护窗口 / 静默 ========================================================
  const handleCreateSilence = async (draft: SilenceDraft): Promise<boolean> => {
    if (creatingSilence) return false;
    setCreatingSilence(true);
    try {
      const resp = await fetch("/api/v1/alerts/silences", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(draft),
      });
      const json = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        toast.error(json.error || `创建静默窗口失败 (HTTP ${resp.status})`);
        return false;
      }
      toast.success(`静默窗口「${draft.name}」已创建`);
      await fetchSilences();
      return true;
    } catch (err) {
      toast.error(`创建静默窗口异常: ${String(err)}`);
      return false;
    } finally {
      setCreatingSilence(false);
    }
  };

  const handlePreviewSilence = async (draft: SilenceDraft): Promise<SilencePreviewResult | null> => {
    const resp = await fetch("/api/v1/alerts/silences/preview", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(draft),
    });
    const json = await resp.json().catch(() => ({}));
    if (!resp.ok) {
      throw new Error(json.error || `预览失败 (HTTP ${resp.status})`);
    }
    return {
      nodes: (json.nodes as SilencePreviewResult["nodes"]) ?? [],
      rule_types: (json.rule_types as string[]) ?? [],
      events: (json.events as AlertEvent[]) ?? [],
    };
  };

  const handleDeleteSilence = async (s: AlertSilenceView) => {
    if (deletingSilenceId) return;
    if (!window.confirm(`确定提前结束并删除静默窗口「${s.name}」？`)) return;
    setDeletingSilenceId(s.id);
    try {
      const resp = await fetch(`/api/v1/alerts/silences/${s.id}`, { method: "DELETE" });
      const json = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        toast.error(json.error || `删除静默窗口失败 (HTTP ${resp.status})`);
        return;
      }
      toast.success(`静默窗口「${s.name}」已结束`);
      setSilences((list) => list.filter((x) => x.id !== s.id));
    } catch (err) {
      toast.error(`删除静默窗口异常: ${String(err)}`);
    } finally {
      setDeletingSilenceId(null);
    }
  };

  // 事件行快捷静默：node30=静默此节点 30 分钟；rule60=静默此规则 1 小时。
  const handleQuickSilence = async (kind: "node30" | "rule60", ev: AlertEvent) => {
    const now = Math.floor(Date.now() / 1000);
    const draft: SilenceDraft =
      kind === "node30"
        ? {
            name: `快捷静默节点 ${ev.hostname || ev.node_id} 30 分钟`,
            reason: `快捷静默：节点 ${ev.node_id}（${ev.hostname || ev.node_id}）`,
            node_ids: [ev.node_id],
            groups: [],
            rule_types: [],
            starts_at_unix: now,
            ends_at_unix: now + 1800,
          }
        : {
            name: `快捷静默规则 ${alertTypeLabel(ev.rule_type)} 1 小时`,
            reason: `快捷静默：规则 ${ev.rule_type}`,
            node_ids: [],
            groups: [],
            rule_types: [ev.rule_type],
            starts_at_unix: now,
            ends_at_unix: now + 3600,
          };
    const ok = await handleCreateSilence(draft);
    if (ok) await fetchEvents(true);
  };

  return (
    <div className="space-y-4">
      {/* Tab 头 + 全局 firing 徽标 */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/90 pb-3">
        <div className="flex flex-wrap items-center gap-1.5">
          {TABS.filter((t) => {
            if (t.id === "webhooks") return role === "admin";
            if (t.id === "silences") return role !== "viewer";
            return true;
          }).map((t) => {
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
                  <span className="rounded-full border border-rose-500/40 bg-rose-500/20 px-1.5 text-[13px] tabular-nums text-rose-300">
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
          silencedFilter={silencedFilter}
          setSilencedFilter={setSilencedFilter}
          counts={counts}
          loading={eventsLoading}
          errorMsg={eventsError}
          ackPendingIds={ackPendingIds}
          onRefresh={() => void fetchEvents(false)}
          onAck={role === "viewer" ? undefined : (e) => void handleAck(e)}
          onAckAll={role === "viewer" ? undefined : () => void handleAckAllFiring()}
          firingTotal={counts.firing}
          onOpenEvent={setSelectedEvent}
          onQuickSilence={role === "viewer" ? undefined : (kind, e) => void handleQuickSilence(kind, e)}
        />
      )}

      {tab === "rules" && (
        <RulesSection
          rules={rules}
          loading={rulesLoading}
          togglePendingId={ruleTogglePending}
          onToggle={role === "admin" ? (r) => void handleRuleToggle(r) : undefined}
          onEdit={role === "admin" ? setEditingRule : undefined}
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

      {tab === "silences" && (
        <SilencesSection
          silences={silences}
          loading={silencesLoading}
          canManage={role !== "viewer"}
          creating={creatingSilence}
          deletingId={deletingSilenceId}
          onCreate={handleCreateSilence}
          onDelete={(s) => void handleDeleteSilence(s)}
          onRefresh={() => void fetchSilences()}
          onPreview={handlePreviewSilence}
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
          onSave={handleSaveWebhook}
        />
      )}

      {selectedEvent && (
        <IncidentDrawer
          event={selectedEvent}
          events={events}
          onClose={() => setSelectedEvent(null)}
        />
      )}
    </div>
  );
}

// ===========================================================================
// 分区 1：实时与历史告警

export default AlertsCenterView;
