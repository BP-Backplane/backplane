import { useMemo, useState } from "react";
import clsx from "clsx";
import { CalendarClock, Loader2, Plus, RefreshCw, Repeat, Search, Trash2 } from "lucide-react";
import type {
  AlertEvent,
  AlertSilencePreviewNode,
  AlertSilenceState,
  AlertSilenceView,
  AlertType,
} from "../../types/backplane";
import { ALERT_TYPES, alertTypeLabel, formatUnixTime, relativeTimeLabel } from "../../utils/alerts";

// ===========================================================================
// 维护窗口 / 静默（F-03 / WP-03）：创建（含预览、每周重复排程）、列表
// （生效中/未开始/已结束）与提前结束（删除）。
//
// 后端 HTTP 契约（snake_case，与 internal/master/server_alerts.go 对齐）：
//   GET    /api/v1/alerts/silences
//   POST   /api/v1/alerts/silences
//   POST   /api/v1/alerts/silences/preview
//   DELETE /api/v1/alerts/silences/{id}
//
// 周期排程（recur="weekly"）：starts_at_unix 为首次 occurrence（按所选时区与
// 星期/时刻计算），窗口时长 = ends_at_unix - starts_at_unix，后端按周展开。
// ===========================================================================

/** 创建/预览表单归一化后的提交体（unix 秒）。 */
export interface SilenceDraft {
  name: string;
  reason: string;
  node_ids: string[];
  groups: string[];
  rule_types: AlertType[];
  starts_at_unix: number;
  ends_at_unix: number;
  /** 每周重复排程（recurOn 时携带）； recur 恒为 "weekly"。 */
  recur?: string;
  recur_weekday?: string;
  recur_hour?: number;
  recur_minute?: number;
  recur_timezone?: string;
}

/** 预览响应（POST /api/v1/alerts/silences/preview）。 */
export interface SilencePreviewResult {
  nodes: AlertSilencePreviewNode[];
  rule_types: string[];
  events: AlertEvent[];
}

const STATE_META: Record<AlertSilenceState, { label: string; tone: string }> = {
  active: { label: "生效中", tone: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300" },
  scheduled: { label: "未开始", tone: "border-sky-500/35 bg-sky-500/10 text-sky-300" },
  expired: { label: "已结束", tone: "border-zinc-700 bg-zinc-800/60 text-zinc-400" },
};

/** JS getUTCDay（0=周日）→ 后端 recur_weekday 字符串。 */
export const WEEKDAY_VALUES = ["sun", "mon", "tue", "wed", "thu", "fri", "sat"] as const;
export const WEEKDAY_LABELS = ["周日", "周一", "周二", "周三", "周四", "周五", "周六"];

/** 时区候选：常用 IANA 时区 + 浏览器本地时区。 */
export function timezoneOptions(): string[] {
  const local = Intl.DateTimeFormat().resolvedOptions().timeZone;
  const list = ["Asia/Shanghai", "UTC", "Asia/Tokyo", "Asia/Singapore", "Europe/London", "America/New_York"];
  if (local && !list.includes(local)) list.unshift(local);
  return Array.from(new Set(list));
}

/** unix 秒 -> datetime-local 输入值（本地时区）。 */
export function unixToLocalInput(unix: number): string {
  if (!unix) return "";
  const d = new Date(unix * 1000);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** datetime-local 输入值 -> unix 秒；无效返回 0。 */
export function localInputToUnix(value: string): number {
  const t = Date.parse(value);
  return Number.isFinite(t) ? Math.floor(t / 1000) : 0;
}

/** 分号分隔输入 -> 去空去重数组。 */
export function parseScopeList(raw: string): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  for (const part of raw.split(/[,，;；\s]+/)) {
    const s = part.trim();
    if (!s || seen.has(s)) continue;
    seen.add(s);
    out.push(s);
  }
  return out;
}

/** tz 时区在 unix 时刻的 UTC 偏移（秒，本地 = UTC + offset）。 */
export function zonedOffsetSeconds(tz: string, unix: number): number {
  const parts: Record<string, string> = {};
  for (const p of new Intl.DateTimeFormat("en-US", {
    timeZone: tz,
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false,
  }).formatToParts(new Date(unix * 1000))) {
    parts[p.type] = p.value;
  }
  const asUtc = Date.UTC(+parts.year, +parts.month - 1, +parts.day, +parts.hour % 24, +parts.minute, +parts.second);
  return Math.round((asUtc - unix * 1000) / 1000);
}

/** 把 tz 时区的墙钟时间（y-m-d hh:mi）换算为 unix 秒；偏移迭代 3 次收敛（覆盖 DST）。 */
export function wallToUnix(tz: string, y: number, m: number, d: number, hh: number, mi: number): number {
  const wallUtc = Date.UTC(y, m - 1, d, hh, mi, 0);
  let t = Math.floor(wallUtc / 1000);
  for (let i = 0; i < 3; i++) {
    t = Math.floor((wallUtc - zonedOffsetSeconds(tz, t) * 1000) / 1000);
  }
  return t;
}

/**
 * 计算 anchorUnix 之后（含相等）最近的「tz 时区 weekday 星期 hh:mi」时刻。
 * weekday 为 JS getUTCDay 语义（0=周日..6=周六）。
 */
export function nextZonedWeekdayOccurrence(
  tz: string,
  anchorUnix: number,
  weekday: number,
  hour: number,
  minute: number
): number {
  const ap: Record<string, string> = {};
  for (const p of new Intl.DateTimeFormat("en-US", {
    timeZone: tz,
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
  }).formatToParts(new Date(anchorUnix * 1000))) {
    ap[p.type] = p.value;
  }
  const y = +ap.year;
  const m = +ap.month;
  const d = +ap.day;
  for (let dayOff = 0; dayOff <= 7; dayOff++) {
    const wd = new Date(Date.UTC(y, m - 1, d + dayOff)).getUTCDay();
    if (wd !== weekday) continue;
    const t = wallToUnix(tz, y, m, d + dayOff, hour, minute);
    if (t >= anchorUnix) return t;
  }
  return wallToUnix(tz, y, m, d + 7, hour, minute);
}

/** "HH:MM" 解析；无效返回 null。 */
export function parseTimeString(raw: string): { hour: number; minute: number } | null {
  const m = /^(\d{1,2}):(\d{2})$/.exec(raw.trim());
  if (!m) return null;
  const hour = Number(m[1]);
  const minute = Number(m[2]);
  if (hour > 23 || minute > 59) return null;
  return { hour, minute };
}

/** 周期窗口的摘要文本（列表行展示）。 */
export function recurSummary(s: AlertSilenceView): string {
  if (s.recur !== "weekly") return "";
  const wd = (WEEKDAY_VALUES as readonly string[]).indexOf(s.recur_weekday ?? "");
  const wdLabel = wd >= 0 ? WEEKDAY_LABELS[wd] : s.recur_weekday ?? "?";
  const hh = String(s.recur_hour ?? 0).padStart(2, "0");
  const mi = String(s.recur_minute ?? 0).padStart(2, "0");
  return `每周重复：${wdLabel} ${hh}:${mi}（${s.recur_timezone || "UTC"}）`;
}

function scopeSummary(s: AlertSilenceView): string {
  const parts: string[] = [];
  if (s.node_ids?.length) parts.push(`节点: ${s.node_ids.join(", ")}`);
  if (s.groups?.length) parts.push(`分组: ${s.groups.join(", ")}`);
  if (s.rule_types?.length) parts.push(`规则: ${s.rule_types.map(alertTypeLabel).join(", ")}`);
  return parts.length ? parts.join("；") : "（未配置范围）";
}

export function SilencesSection({
  silences,
  loading,
  canManage,
  creating,
  deletingId,
  onCreate,
  onDelete,
  onRefresh,
  onPreview,
}: {
  silences: AlertSilenceView[];
  loading: boolean;
  /** viewer 只读：隐藏创建表单与删除按钮。 */
  canManage: boolean;
  creating: boolean;
  deletingId: string | null;
  onCreate: (draft: SilenceDraft) => Promise<boolean>;
  onDelete: (s: AlertSilenceView) => void;
  onRefresh: () => void;
  onPreview: (draft: SilenceDraft) => Promise<SilencePreviewResult | null>;
}) {
  const [name, setName] = useState("");
  const [reason, setReason] = useState("");
  const [nodeIdsRaw, setNodeIdsRaw] = useState("");
  const [groupsRaw, setGroupsRaw] = useState("");
  const [ruleTypes, setRuleTypes] = useState<AlertType[]>([]);
  // 默认窗口：现在开始 → 2 小时后。
  const [startInput, setStartInput] = useState(() => unixToLocalInput(Math.floor(Date.now() / 1000)));
  const [endInput, setEndInput] = useState(() => unixToLocalInput(Math.floor(Date.now() / 1000) + 7200));
  // WP-03：每周重复排程（默认关闭；开启后隐藏起止时间选择，改由星期/时刻/时区/时长计算首次 occurrence）。
  const [recurOn, setRecurOn] = useState(false);
  const [recurWeekday, setRecurWeekday] = useState(1); // JS getUTCDay：1=周一
  const [recurTime, setRecurTime] = useState("02:00");
  const [recurTz, setRecurTz] = useState(() => timezoneOptions()[0]);
  const [recurDurationH, setRecurDurationH] = useState(2);
  const [preview, setPreview] = useState<SilencePreviewResult | null>(null);
  const [previewing, setPreviewing] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  const tzOptions = useMemo(() => timezoneOptions(), []);

  const draft = useMemo<SilenceDraft>(() => {
    const base: SilenceDraft = {
      name: name.trim(),
      reason: reason.trim(),
      node_ids: parseScopeList(nodeIdsRaw),
      groups: parseScopeList(groupsRaw),
      rule_types: ruleTypes,
      starts_at_unix: 0,
      ends_at_unix: 0,
    };
    if (recurOn) {
      const parsed = parseTimeString(recurTime);
      const nowUnix = Math.floor(Date.now() / 1000);
      const starts = parsed
        ? nextZonedWeekdayOccurrence(recurTz, nowUnix, recurWeekday, parsed.hour, parsed.minute)
        : 0;
      const durationSec = Math.max(0, Math.round(recurDurationH * 3600));
      return {
        ...base,
        starts_at_unix: starts,
        ends_at_unix: starts > 0 ? starts + durationSec : 0,
        recur: "weekly",
        recur_weekday: WEEKDAY_VALUES[recurWeekday],
        recur_hour: parsed?.hour ?? 0,
        recur_minute: parsed?.minute ?? 0,
        recur_timezone: recurTz,
      };
    }
    return { ...base, starts_at_unix: localInputToUnix(startInput), ends_at_unix: localInputToUnix(endInput) };
  }, [name, reason, nodeIdsRaw, groupsRaw, ruleTypes, startInput, endInput, recurOn, recurWeekday, recurTime, recurTz, recurDurationH]);

  const draftValid =
    draft.name !== "" &&
    draft.reason !== "" &&
    (draft.node_ids.length > 0 || draft.groups.length > 0 || draft.rule_types.length > 0) &&
    draft.starts_at_unix > 0 &&
    draft.ends_at_unix > draft.starts_at_unix &&
    (!recurOn || (parseTimeString(recurTime) !== null && recurDurationH > 0));

  const toggleRuleType = (t: AlertType) => {
    setRuleTypes((prev) => (prev.includes(t) ? prev.filter((x) => x !== t) : [...prev, t]));
  };

  const handlePreview = async () => {
    if (previewing) return;
    setPreviewing(true);
    setFormError(null);
    try {
      const result = await onPreview(draft);
      setPreview(result);
    } catch (err) {
      setFormError(String(err));
    } finally {
      setPreviewing(false);
    }
  };

  const handleCreate = async () => {
    if (!draftValid || creating) return;
    setFormError(null);
    const ok = await onCreate(draft);
    if (ok) resetForm();
  };

  const resetForm = () => {
    setName("");
    setReason("");
    setNodeIdsRaw("");
    setGroupsRaw("");
    setRuleTypes([]);
    setPreview(null);
  };

  return (
    <section className="space-y-4">
      {canManage && (
        <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
          <div className="mb-3 flex items-center justify-between">
            <h3 className="inline-flex items-center gap-1.5 text-xs font-semibold text-zinc-200">
              <CalendarClock className="h-3.5 w-3.5 text-blue-300" />
              新建维护窗口 / 静默
            </h3>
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

          <div className="grid gap-3 sm:grid-cols-2">
            <label className="block text-xs text-zinc-400">
              名称 *
              <input
                type="text"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="例如：r730 内存升级"
                className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-blue-500 focus:outline-none"
              />
            </label>
            <label className="block text-xs text-zinc-400">
              原因 *
              <input
                type="text"
                value={reason}
                onChange={(e) => setReason(e.target.value)}
                placeholder="例如：机房割接，通知静默 2 小时"
                className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-blue-500 focus:outline-none"
              />
            </label>
            <label className="block text-xs text-zinc-400">
              节点 ID（逗号/空格分隔，留空 = 全部节点）
              <input
                type="text"
                value={nodeIdsRaw}
                onChange={(e) => setNodeIdsRaw(e.target.value)}
                placeholder="n1, n2"
                className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-blue-500 focus:outline-none"
              />
            </label>
            <label className="block text-xs text-zinc-400">
              分组（逗号/空格分隔，留空 = 全部分组）
              <input
                type="text"
                value={groupsRaw}
                onChange={(e) => setGroupsRaw(e.target.value)}
                placeholder="rack-a"
                className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-blue-500 focus:outline-none"
              />
            </label>
          </div>

          <div className="mt-3">
            <label className="inline-flex items-center gap-2 text-xs text-zinc-300">
              <input
                type="checkbox"
                checked={recurOn}
                onChange={(e) => setRecurOn(e.target.checked)}
                className="h-3.5 w-3.5 rounded border-zinc-700 bg-zinc-950"
              />
              <Repeat className="h-3.5 w-3.5 text-blue-300" />
              <span>每周重复维护窗口</span>
            </label>
            {recurOn && (
              <div className="mt-2 grid gap-3 sm:grid-cols-4">
                <label className="block text-xs text-zinc-400">
                  星期
                  <select
                    value={recurWeekday}
                    onChange={(e) => setRecurWeekday(Number(e.target.value))}
                    className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                  >
                    {WEEKDAY_LABELS.map((label, i) => (
                      <option key={label} value={i}>
                        {label}
                      </option>
                    ))}
                  </select>
                </label>
                <label className="block text-xs text-zinc-400">
                  时刻（所选时区）
                  <input
                    type="time"
                    value={recurTime}
                    onChange={(e) => setRecurTime(e.target.value)}
                    className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                  />
                </label>
                <label className="block text-xs text-zinc-400">
                  时区
                  <select
                    value={recurTz}
                    onChange={(e) => setRecurTz(e.target.value)}
                    className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                  >
                    {tzOptions.map((tz) => (
                      <option key={tz} value={tz}>
                        {tz}
                      </option>
                    ))}
                  </select>
                </label>
                <label className="block text-xs text-zinc-400">
                  每次时长（小时）
                  <input
                    type="number"
                    min={1}
                    max={168}
                    value={recurDurationH}
                    onChange={(e) => setRecurDurationH(Number(e.target.value))}
                    className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                  />
                </label>
              </div>
            )}
          </div>

          {!recurOn && (
            <div className="grid gap-3 sm:grid-cols-2">
              <label className="block text-xs text-zinc-400">
                开始时间
                <input
                  type="datetime-local"
                  value={startInput}
                  onChange={(e) => setStartInput(e.target.value)}
                  className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                />
              </label>
              <label className="block text-xs text-zinc-400">
                结束时间
                <input
                  type="datetime-local"
                  value={endInput}
                  onChange={(e) => setEndInput(e.target.value)}
                  className="mt-1 w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                />
              </label>
            </div>
          )}

          <div className="mt-3">
            <div className="mb-1 text-xs text-zinc-400">规则类型（留空 = 全部启用规则）</div>
            <div className="flex flex-wrap gap-1.5">
              {ALERT_TYPES.map((t) => (
                <button
                  key={t}
                  type="button"
                  onClick={() => toggleRuleType(t)}
                  className={clsx(
                    "bp-btn rounded-lg border px-2 py-1 text-[13px] transition-colors",
                    ruleTypes.includes(t)
                      ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                      : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                  )}
                >
                  {alertTypeLabel(t)}
                </button>
              ))}
            </div>
          </div>

          {formError && (
            <div className="mt-3 rounded-lg border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-300">
              {formError}
            </div>
          )}

          <div className="mt-3 flex flex-wrap items-center gap-2">
            <button
              type="button"
              disabled={!draftValid || previewing}
              onClick={() => void handlePreview()}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-200 hover:border-zinc-600 disabled:opacity-40"
            >
              {previewing ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Search className="h-3.5 w-3.5" />}
              <span>预览影响范围</span>
            </button>
            <button
              type="button"
              disabled={!draftValid || creating}
              onClick={handleCreate}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-blue-500/40 bg-blue-500/10 px-3 py-1.5 text-xs text-blue-200 hover:bg-blue-500/20 disabled:opacity-40"
            >
              {creating ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Plus className="h-3.5 w-3.5" />}
              <span>创建静默窗口</span>
            </button>
            {!draftValid && (name || reason || nodeIdsRaw || groupsRaw || ruleTypes.length > 0) && (
              <span className="text-xs text-zinc-500">需填写名称、原因，并至少指定一个范围（节点/分组/规则类型），结束时间晚于开始时间</span>
            )}
          </div>

          {preview && (
            <div className="mt-3 rounded-lg border border-zinc-800 bg-zinc-950 p-3 text-xs">
              <div className="mb-1.5 font-semibold text-zinc-300">预览结果</div>
              <div className="text-zinc-400">
                命中节点 {preview.nodes.length} 个
                {preview.nodes.length > 0 && (
                  <span className="text-zinc-500">
                    （{preview.nodes.map((n) => n.hostname || n.node_id).join("、")}）
                  </span>
                )}
              </div>
              <div className="mt-0.5 text-zinc-400">
                受影响规则类型：{preview.rule_types.length ? preview.rule_types.map(alertTypeLabel).join("、") : "（无）"}
              </div>
              <div className="mt-0.5 text-zinc-400">当前触发中事件：{preview.events.length} 条</div>
              {preview.events.length > 0 && (
                <ul className="mt-1.5 space-y-1">
                  {preview.events.map((e) => (
                    <li key={e.id} className="flex flex-wrap items-center gap-2 text-zinc-500">
                      <span className="rounded border border-rose-500/30 bg-rose-500/10 px-1.5 py-0.5 text-rose-300">
                        {alertTypeLabel(e.rule_type)}
                      </span>
                      <span>{e.hostname || e.node_id}</span>
                      <span className="min-w-0 flex-1 truncate">{e.title}</span>
                      <span className="tabular-nums">{relativeTimeLabel(e.triggered_at_unix)}</span>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          )}
        </div>
      )}

      {/* 静默列表 */}
      <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        {loading && silences.length === 0 ? (
          <div className="flex items-center justify-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-xs text-zinc-500">
            <Loader2 className="h-4 w-4 animate-spin" />
            <span>正在加载维护窗口...</span>
          </div>
        ) : silences.length === 0 ? (
          <div className="flex items-center justify-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-xs text-zinc-500">
            <CalendarClock className="h-4 w-4" />
            <span>暂无维护窗口 / 静默记录</span>
          </div>
        ) : (
          <div className="space-y-1.5">
            {silences.map((s) => {
              const meta = STATE_META[s.state] ?? STATE_META.expired;
              const deleting = deletingId === s.id;
              return (
                <div
                  key={s.id}
                  className="flex flex-wrap items-start gap-2.5 rounded-lg border border-zinc-800/80 bg-zinc-950/70 px-3 py-2.5"
                >
                  <span className={clsx("mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-xs font-semibold", meta.tone)}>
                    {meta.label}
                  </span>
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                      <span className="text-xs font-semibold text-zinc-100">{s.name}</span>
                      <span className="text-[13px] text-zinc-500">{s.reason}</span>
                    </div>
                    <div className="mt-0.5 text-xs text-zinc-500">{scopeSummary(s)}</div>
                    <div className="mt-0.5 text-[13px] tabular-nums text-zinc-600">
                      {formatUnixTime(s.starts_at_unix)} ~ {formatUnixTime(s.ends_at_unix)}
                      {s.created_by ? `（创建人：${s.created_by}）` : ""}
                    </div>
                    {recurSummary(s) && (
                      <div className="mt-0.5 inline-flex items-center gap-1 text-xs text-blue-300/80">
                        <Repeat className="h-3 w-3" />
                        <span>{recurSummary(s)}</span>
                      </div>
                    )}
                  </div>
                  {canManage && (
                    <button
                      type="button"
                      disabled={deleting}
                      onClick={() => onDelete(s)}
                      title="提前结束并删除该静默窗口"
                      className="bp-btn inline-flex shrink-0 items-center gap-1 rounded-lg border border-rose-500/40 bg-rose-500/10 px-2 py-1 text-[13px] text-rose-300 hover:bg-rose-500/20 disabled:opacity-50"
                    >
                      {deleting ? <Loader2 className="h-3 w-3 animate-spin" /> : <Trash2 className="h-3 w-3" />}
                      <span>提前结束</span>
                    </button>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>
    </section>
  );
}
