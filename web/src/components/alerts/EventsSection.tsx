import clsx from "clsx";
import { BellOff, Check, Loader2, Moon, RefreshCw, Search } from "lucide-react";
import type { AlertDeliveryState, AlertEvent } from "../../types/backplane";
import {
  SEVERITY_FILTERS,
  STATUS_FILTERS,
  alertTypeLabel,
  countByStatus,
  formatUnixTime,
  relativeTimeLabel,
  severityLabel,
  severityTone,
  statusLabel,
  statusTone,
  type AlertFilterState,
} from "../../utils/alerts";

// ===========================================================================
// 分区 1：实时与历史告警（EventsSection / AlertEventRow，自 AlertsCenterView 拆出，
// 行为与 Props 签名 100% 不变）
// ===========================================================================

/** 静默过滤维度：all=全部，silenced=仅已静默，unsilenced=仅未静默。 */
export type SilencedFilterId = "all" | "silenced" | "unsilenced";

export const SILENCED_FILTERS: Array<{ id: SilencedFilterId; label: string }> = [
  { id: "all", label: "全部" },
  { id: "silenced", label: "已静默" },
  { id: "unsilenced", label: "未静默" },
];

/**
 * 事件级通知投递状态徽标（发件箱 delivery_state 派生）：
 * pending 待发送 / suppressed 已静默 / delivered 已投递 / failed 投递失败。
 */
export const DELIVERY_STATE_META: Record<AlertDeliveryState, { label: string; tone: string }> = {
  pending: { label: "待发送", tone: "border-sky-500/40 bg-sky-500/10 text-sky-300" },
  suppressed: { label: "已静默", tone: "border-violet-500/40 bg-violet-500/15 text-violet-300" },
  delivered: { label: "已投递", tone: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300" },
  failed: { label: "投递失败", tone: "border-rose-500/40 bg-rose-500/10 text-rose-300" },
};

/** 事件行快捷静默：node30=静默此节点 30 分钟，rule60=静默此规则 1 小时。 */
export type QuickSilenceKind = "node30" | "rule60";

/**
 * 事件通知投递状态徽标（EventsSection 行与 IncidentDrawer 头部共用）。
 * delivery_state 缺省（无投递记录）不渲染；suppressed 且事件已带 silenced 标记时
 * 由既有「已静默」徽标承载，避免重复展示。
 */
export function DeliveryBadge({ event, className }: { event: AlertEvent; className?: string }) {
  if (!event.delivery_state) return null;
  if (event.delivery_state === "suppressed" && event.silenced) return null;
  const meta = DELIVERY_STATE_META[event.delivery_state];
  if (!meta) return null;
  return (
    <span
      className={clsx("shrink-0 rounded border px-1.5 py-0.5 text-xs", meta.tone, className)}
      title={`通知投递状态：${meta.label}`}
    >
      {meta.label}
    </span>
  );
}

export function EventsSection({
  totalEventCount,
  filteredEvents,
  filter,
  setFilter,
  silencedFilter,
  setSilencedFilter,
  counts,
  loading,
  errorMsg,
  ackPendingIds,
  onRefresh,
  onAck,
  onAckAll,
  firingTotal,
  onOpenEvent,
  onQuickSilence,
}: {
  totalEventCount: number;
  filteredEvents: AlertEvent[];
  filter: AlertFilterState;
  setFilter: React.Dispatch<React.SetStateAction<AlertFilterState>>;
  silencedFilter: SilencedFilterId;
  setSilencedFilter: React.Dispatch<React.SetStateAction<SilencedFilterId>>;
  counts: ReturnType<typeof countByStatus>;
  loading: boolean;
  errorMsg: string | null;
  ackPendingIds: Set<string>;
  onRefresh: () => void;
  onAck?: (e: AlertEvent) => void;
  onAckAll?: () => void;
  firingTotal: number;
  /** 点击事件标题打开详情抽屉（IncidentDrawer） */
  onOpenEvent?: (e: AlertEvent) => void;
  /** 快捷静默（viewer 不传） */
  onQuickSilence?: (kind: QuickSilenceKind, e: AlertEvent) => void;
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
              <span className="tabular-nums text-[13px] opacity-75">{counts[f.id]}</span>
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
          <div className="mx-1 h-4 w-px bg-zinc-800" />
          {SILENCED_FILTERS.map((f) => (
            <button
              key={f.id}
              type="button"
              onClick={() => setSilencedFilter(f.id)}
              className={clsx(
                "bp-btn inline-flex items-center gap-1 rounded-lg border px-2.5 py-1 text-xs transition-colors",
                silencedFilter === f.id
                  ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              {f.id === "silenced" && <Moon className="h-3 w-3" />}
              <span>{f.label}</span>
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
          {onAckAll && <button
            type="button"
            disabled={firingTotal === 0}
            onClick={onAckAll}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-amber-500/40 bg-amber-500/10 px-2.5 py-1.5 text-xs text-amber-300 hover:bg-amber-500/20 disabled:opacity-40"
            title="确认全部触发中告警"
          >
            <Check className="h-3.5 w-3.5" />
            <span>一键确认全部 ({firingTotal})</span>
          </button>}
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
              onAck={onAck ? () => onAck(ev) : undefined}
              onOpen={onOpenEvent ? () => onOpenEvent(ev) : undefined}
              onQuickSilence={onQuickSilence ? (kind) => onQuickSilence(kind, ev) : undefined}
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
  onOpen,
  onQuickSilence,
}: {
  event: AlertEvent;
  ackPending: boolean;
  onAck?: () => void;
  onOpen?: () => void;
  onQuickSilence?: (kind: QuickSilenceKind) => void;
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
          "mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-xs font-semibold",
          severityTone(event.severity)
        )}
      >
        {severityLabel(event.severity)}
      </span>
      <span
        className={clsx(
          "mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-xs",
          statusTone(event.status)
        )}
      >
        {statusLabel(event.status)}
      </span>
      {event.silenced && (
        <span
          className="mt-0.5 inline-flex shrink-0 items-center gap-1 rounded border border-violet-500/40 bg-violet-500/15 px-1.5 py-0.5 text-xs text-violet-300"
          title={event.silence_name ? `维护窗口静默：${event.silence_name}` : "维护窗口静默"}
        >
          <Moon className="h-3 w-3" />
          <span>已静默</span>
        </span>
      )}
      <DeliveryBadge event={event} className="mt-0.5" />
      <span className="mt-0.5 shrink-0 rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 text-xs text-zinc-400">
        {alertTypeLabel(event.rule_type)}
      </span>

      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
          {onOpen ? (
            <button
              type="button"
              onClick={onOpen}
              aria-haspopup="dialog"
              className="bp-btn text-left text-xs font-semibold text-zinc-100 hover:text-blue-300"
            >
              {event.title}
            </button>
          ) : (
            <span className="text-xs font-semibold text-zinc-100">{event.title}</span>
          )}
          <span className="text-[13px] text-zinc-500">
            {event.hostname || event.node_id}
          </span>
          <span className="text-[13px] text-zinc-500 tabular-nums" title={new Date(event.triggered_at_unix * 1000).toLocaleString()}>
            {relativeTimeLabel(event.triggered_at_unix)}（{formatUnixTime(event.triggered_at_unix)}）
          </span>
        </div>
        {event.detail && (
          <p className="mt-0.5 break-all font-mono text-[13px] leading-relaxed text-zinc-400">
            {event.detail}
          </p>
        )}
        <div className="mt-0.5 flex flex-wrap gap-x-3 text-xs text-zinc-600">
          {event.resolved_at_unix ? <span>恢复于 {formatUnixTime(event.resolved_at_unix)}</span> : null}
          {event.acked_at_unix ? <span>确认于 {formatUnixTime(event.acked_at_unix)}</span> : null}
        </div>
      </div>

      {onQuickSilence && event.status !== "resolved" && (
        <div className="flex shrink-0 flex-wrap items-center gap-1.5">
          <button
            type="button"
            onClick={() => onQuickSilence("node30")}
            title={`静默此节点（${event.hostname || event.node_id}）30 分钟`}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-violet-500/40 bg-violet-500/10 px-2 py-1 text-[13px] text-violet-300 hover:bg-violet-500/20"
          >
            <Moon className="h-3 w-3" />
            <span>静默此节点 30 分钟</span>
          </button>
          <button
            type="button"
            onClick={() => onQuickSilence("rule60")}
            title={`静默此规则（${alertTypeLabel(event.rule_type)}）1 小时`}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-violet-500/40 bg-violet-500/10 px-2 py-1 text-[13px] text-violet-300 hover:bg-violet-500/20"
          >
            <Moon className="h-3 w-3" />
            <span>静默此规则 1 小时</span>
          </button>
        </div>
      )}

      {onAck && event.status === "firing" && (
        <button
          type="button"
          disabled={ackPending}
          onClick={onAck}
          className="bp-btn inline-flex shrink-0 items-center gap-1 rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-2 py-1 text-[13px] text-emerald-300 hover:bg-emerald-500/20 disabled:opacity-50"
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
