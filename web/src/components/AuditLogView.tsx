import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  RefreshCw,
  ScrollText,
  Search,
  ShieldCheck,
} from "lucide-react";
import type { AuditEvent, AuditListResponse, NodeRecord } from "../types/backplane";
import { CustomSelect } from "./CustomSelect";
import { SkeletonBlock } from "./Skeleton";
import {
  ALL_CATEGORY_FILTERS,
  STATUS_FILTERS,
  auditRelativeTimeLabel,
  auditStatusTone,
  auditStatusLabel,
  authMethodLabel,
  authMethodTone,
  buildAuditQuery,
  categoryLabel,
  categoryTone,
  formatAuditTime,
  orderedDetailEntries,
  type AuditQueryFilter,
  type CategoryFilterId,
  type StatusFilterId,
} from "../utils/audit";

// ---------------------------------------------------------------------------
// 操作审计（T7）：Master 侧全部写操作的审计流水查询页。
//
// 后端冻结 HTTP 契约（1:1，snake_case，internal/master/audit_store.go）：
//   GET /api/v1/audit?category=...&node_id=...&status=...&actor=...&credential_id=...&since_ts=...&until_ts=...&q=...&limit=...&offset=...
//   响应 AuditListResponse：{ events: AuditEvent[], total: number }
//   - 结果按 timestamp_unix 倒序
//   - total 为过滤后总数；limit 默认 100 clamp 1..500；offset >= 0
//   - q 对 summary/target/action/detail 键值做大小写不敏感子串匹配
//   - actor/credential_id 精确匹配；since_ts/until_ts 为 Unix 秒闭区间
// ---------------------------------------------------------------------------

const PAGE_SIZE_OPTIONS = [
  { value: "20", label: "每页 20 条" },
  { value: "50", label: "每页 50 条" },
];

/** datetime-local 字符串（本地时区）→ Unix 秒；空/非法返回 undefined（不下发该参数）。 */
function localDatetimeToUnix(value: string): number | undefined {
  if (!value) return undefined;
  const t = new Date(value).getTime();
  return Number.isFinite(t) ? Math.floor(t / 1000) : undefined;
}

export interface AuditLogViewProps {
  /** 节点下拉选项来源（来自 App 的节点列表） */
  nodes?: NodeRecord[];
}

export function AuditLogView({ nodes = [] }: AuditLogViewProps) {
  const [category, setCategory] = useState<CategoryFilterId>("all");
  const [status, setStatus] = useState<StatusFilterId>("all");
  const [nodeId, setNodeId] = useState<string>("");
  const [q, setQ] = useState("");
  // 输入框即时值与已提交关键词分离（回车/按钮提交，避免逐键请求）
  const [qDraft, setQDraft] = useState("");
  // F-02 归因过滤：actor / credential_id（PAT 非秘密 id）/ 时间范围（datetime-local 字符串）。
  // credential_id 初值可由 URL 注入（令牌卡片「审计」入口跳 /audit?credential_id=xxx）。
  const [actor, setActor] = useState("");
  const [actorDraft, setActorDraft] = useState("");
  const [credentialId, setCredentialId] = useState(() => {
    try {
      return new URLSearchParams(window.location.search).get("credential_id") ?? "";
    } catch {
      return "";
    }
  });
  const [credentialDraft, setCredentialDraft] = useState(credentialId);
  const [sinceLocal, setSinceLocal] = useState("");
  const [untilLocal, setUntilLocal] = useState("");
  const [limit, setLimit] = useState(20);
  const [offset, setOffset] = useState(0);

  const [events, setEvents] = useState<AuditEvent[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const [expandedIds, setExpandedIds] = useState<Set<string>>(new Set());

  // 防竞态：仅最后一次请求的结果可落地（参照 AlertsCenterView fetchSeqRef 模式）
  const fetchSeqRef = useRef(0);

  const fetchAudit = useCallback(
    async (filter: AuditQueryFilter, silent = false) => {
      const seq = ++fetchSeqRef.current;
      if (!silent) setLoading(true);
      try {
        const qs = buildAuditQuery(filter);
        const resp = await fetch(`/api/v1/audit${qs ? `?${qs}` : ""}`);
        const json = (await resp.json().catch(() => ({}))) as Partial<AuditListResponse> & {
          error?: string;
        };
        if (seq !== fetchSeqRef.current) return;
        if (!resp.ok) {
          setErrorMsg(json.error || `加载审计日志失败 (HTTP ${resp.status})`);
          return;
        }
        setEvents((json.events as AuditEvent[] | undefined) ?? []);
        setTotal(typeof json.total === "number" ? json.total : 0);
        setErrorMsg(null);
      } catch (err) {
        if (seq === fetchSeqRef.current) setErrorMsg(String(err));
      } finally {
        if (seq === fetchSeqRef.current) setLoading(false);
      }
    },
    []
  );

  // 当前筛选状态快照（筛选/分页变化即拉取；q/actor/credential_id 仅在提交后变化，因已提交值单独 state）
  const filterSnapshot = useMemo<AuditQueryFilter>(
    () => ({
      category,
      node_id: nodeId,
      status,
      q,
      actor,
      credential_id: credentialId,
      since_ts: localDatetimeToUnix(sinceLocal),
      until_ts: localDatetimeToUnix(untilLocal),
      limit,
      offset,
    }),
    [category, nodeId, status, q, actor, credentialId, sinceLocal, untilLocal, limit, offset]
  );

  useEffect(() => {
    void fetchAudit(filterSnapshot);
  }, [filterSnapshot, fetchAudit]);

  const submitKeyword = () => {
    const next = qDraft.trim();
    if (next === q) return;
    setOffset(0);
    setQ(next);
  };

  const submitActor = () => {
    const next = actorDraft.trim();
    if (next === actor) return;
    setOffset(0);
    setActor(next);
  };

  const submitCredential = () => {
    const next = credentialDraft.trim();
    if (next === credentialId) return;
    setOffset(0);
    setCredentialId(next);
  };

  const changeCategory = (v: string) => {
    setOffset(0);
    setCategory(v as CategoryFilterId);
  };
  const changeStatus = (v: string) => {
    setOffset(0);
    setStatus(v as StatusFilterId);
  };
  const changeNode = (v: string) => {
    setOffset(0);
    setNodeId(v);
  };
  const changePageSize = (v: string) => {
    setOffset(0);
    setLimit(Number(v));
  };

  const goPrev = () => {
    setOffset((prev) => Math.max(0, prev - limit));
  };
  const goNext = () => {
    setOffset((prev) => Math.min(Math.max(0, total - limit), prev + limit));
  };

  const toggleExpand = (id: string) => {
    setExpandedIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  const nodeOptions = useMemo(
    () => [
      { value: "", label: "全部节点" },
      ...[...nodes]
        .sort((a, b) =>
          (a.host.hostname || a.id).localeCompare(b.host.hostname || b.id, undefined, {
            numeric: true,
          })
        )
        .map((n) => ({
          value: n.id,
          label: n.host.hostname || n.id,
          sublabel: n.status === "online" ? undefined : n.id,
        })),
    ],
    [nodes]
  );

  const hasFilter =
    category !== "all" ||
    status !== "all" ||
    nodeId !== "" ||
    q !== "" ||
    actor !== "" ||
    credentialId !== "" ||
    sinceLocal !== "" ||
    untilLocal !== "";
  const pageStart = total === 0 ? 0 : offset + 1;
  const pageEnd = Math.min(offset + events.length, total);

  return (
    <div className="space-y-4">
      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        {/* 筛选控制栏 */}
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-3">
          <div className="flex flex-wrap items-center gap-2">
            <CustomSelect
              value={category}
              onChange={changeCategory}
              className="w-36"
              ariaLabel="选择分类"
              options={ALL_CATEGORY_FILTERS.map((f) => ({ value: f.id, label: f.label }))}
            />
            <CustomSelect
              value={status}
              onChange={changeStatus}
              className="w-28"
              ariaLabel="选择状态"
              options={STATUS_FILTERS.map((f) => ({ value: f.id, label: f.label }))}
            />
            <CustomSelect
              value={nodeId}
              onChange={changeNode}
              className="w-40"
              ariaLabel="选择节点"
              options={nodeOptions}
            />

            <input
              type="text"
              value={actorDraft}
              onChange={(e) => setActorDraft(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") submitActor();
              }}
              placeholder="操作者..."
              aria-label="按操作者过滤"
              className="w-28 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
            />
            <input
              type="text"
              value={credentialDraft}
              onChange={(e) => setCredentialDraft(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") submitCredential();
              }}
              placeholder="令牌 ID..."
              aria-label="按凭据 id 过滤"
              className="w-32 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
            />
            <div className="flex items-center gap-1 text-xs text-zinc-500">
              <input
                type="datetime-local"
                value={sinceLocal}
                onChange={(e) => {
                  setOffset(0);
                  setSinceLocal(e.target.value);
                }}
                aria-label="时间范围起点"
                className="rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1.5 text-xs text-zinc-300 focus:border-blue-500 focus:outline-none"
              />
              <span>~</span>
              <input
                type="datetime-local"
                value={untilLocal}
                onChange={(e) => {
                  setOffset(0);
                  setUntilLocal(e.target.value);
                }}
                aria-label="时间范围终点"
                className="rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1.5 text-xs text-zinc-300 focus:border-blue-500 focus:outline-none"
              />
            </div>

            <div className="relative">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
              <input
                type="text"
                value={qDraft}
                onChange={(e) => setQDraft(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") submitKeyword();
                }}
                placeholder="搜索摘要 / 对象 / 动作 / 详情..."
                className="w-56 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
              />
            </div>
            {qDraft.trim() !== q && (
              <button
                type="button"
                onClick={submitKeyword}
                className="bp-btn rounded-lg border border-sky-500/40 bg-sky-500/10 px-2.5 py-1.5 text-xs text-sky-300 hover:bg-sky-500/20"
              >
                搜索
              </button>
            )}
            {q && (
              <button
                type="button"
                onClick={() => {
                  setQDraft("");
                  setOffset(0);
                  setQ("");
                }}
                className="bp-btn rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-400 hover:text-zinc-200"
                title="清除关键词"
              >
                清除关键词「{q}」
              </button>
            )}
            {actor && (
              <button
                type="button"
                onClick={() => {
                  setActorDraft("");
                  setOffset(0);
                  setActor("");
                }}
                className="bp-btn rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-400 hover:text-zinc-200"
                title="清除操作者过滤"
              >
                操作者「{actor}」
              </button>
            )}
            {credentialId && (
              <button
                type="button"
                onClick={() => {
                  setCredentialDraft("");
                  setOffset(0);
                  setCredentialId("");
                }}
                className="bp-btn rounded-lg border border-violet-500/40 bg-violet-500/10 px-2.5 py-1.5 text-xs text-violet-300 hover:bg-violet-500/20"
                title="清除令牌凭据过滤"
              >
                令牌「{credentialId}」
              </button>
            )}
          </div>

          <div className="flex items-center gap-2">
            <CustomSelect
              value={String(limit)}
              onChange={changePageSize}
              ariaLabel="选择每页条数"
              options={PAGE_SIZE_OPTIONS}
            />
            <button
              type="button"
              disabled={loading}
              onClick={() => void fetchAudit(filterSnapshot, true)}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
              title="重新拉取当前页"
            >
              <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
              <span>刷新</span>
            </button>
          </div>
        </div>

        {/* 列表 */}
        {errorMsg ? (
          <div className="rounded-lg border border-red-500/30 bg-red-500/10 px-4 py-6 text-center text-xs text-red-300">
            {errorMsg}
          </div>
        ) : loading && events.length === 0 ? (
          <div className="space-y-1.5">
            {Array.from({ length: 6 }, (_, i) => (
              <div key={i} className="rounded-lg border border-zinc-800/80 bg-zinc-950/70 px-3 py-2.5">
                <div className="flex flex-wrap items-center gap-2.5">
                  <SkeletonBlock className="h-5 w-16 rounded" />
                  <SkeletonBlock className="h-5 w-12 rounded" />
                  <SkeletonBlock className="h-5 w-24 rounded font-mono" />
                  <SkeletonBlock className="h-4 min-w-0 flex-1" />
                </div>
                <SkeletonBlock className="mt-2 h-3.5 w-1/3" />
              </div>
            ))}
          </div>
        ) : events.length === 0 ? (
          <div className="flex items-center justify-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-10 text-xs text-zinc-500">
            <ScrollText className="h-4 w-4" />
            <span>{hasFilter ? "当前筛选条件下无匹配审计记录" : "暂无审计记录"}</span>
          </div>
        ) : (
          <div className="space-y-1.5">
            {events.map((ev) => (
              <AuditEventRow
                key={ev.id}
                event={ev}
                expanded={expandedIds.has(ev.id)}
                onToggle={() => toggleExpand(ev.id)}
              />
            ))}
          </div>
        )}

        {/* 分页栏 */}
        <div className="mt-3 flex flex-wrap items-center justify-between gap-2 border-t border-zinc-800/80 pt-3 text-xs text-zinc-400">
          <span className="tabular-nums">
            {total === 0
              ? "共 0 条"
              : `第 ${pageStart}-${pageEnd} 条 / 共 ${total} 条`}
          </span>
          <div className="flex items-center gap-1.5">
            <button
              type="button"
              disabled={offset <= 0 || loading}
              onClick={goPrev}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            >
              <ChevronLeft className="h-3.5 w-3.5" />
              <span>上一页</span>
            </button>
            <span className="px-1 tabular-nums text-zinc-500">
              {Math.floor(offset / limit) + 1} / {Math.max(1, Math.ceil(total / limit))} 页
            </span>
            <button
              type="button"
              disabled={offset + limit >= total || loading}
              onClick={goNext}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            >
              <span>下一页</span>
              <ChevronRight className="h-3.5 w-3.5" />
            </button>
          </div>
        </div>
      </section>
    </div>
  );
}

// ===========================================================================
// 单条审计事件行：可展开查看脱敏 detail 键值对与 client_ip
// ===========================================================================

function AuditEventRow({
  event,
  expanded,
  onToggle,
}: {
  event: AuditEvent;
  expanded: boolean;
  onToggle: () => void;
}) {
  const detailEntries = useMemo(() => orderedDetailEntries(event.detail), [event.detail]);
  const failed = event.status === "failed";
  const hasDetail = detailEntries.length > 0 || Boolean(event.client_ip || event.actor);

  return (
    <div
      className={clsx(
        "rounded-lg border transition-colors",
        failed ? "border-rose-500/25 bg-rose-500/5" : "border-zinc-800/80 bg-zinc-950/70"
      )}
    >
      <button
        type="button"
        onClick={onToggle}
        disabled={!hasDetail}
        className={clsx(
          "flex w-full flex-wrap items-start gap-2.5 px-3 py-2.5 text-left",
          hasDetail && "cursor-pointer hover:bg-white/[0.03]"
        )}
      >
        <span
          className={clsx(
            "mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-xs font-semibold",
            categoryTone(event.category)
          )}
        >
          {categoryLabel(event.category)}
        </span>
        <span
          className={clsx(
            "mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-xs font-semibold",
            auditStatusTone(event.status)
          )}
        >
          {auditStatusLabel(event.status)}
        </span>
        <span className="mt-0.5 shrink-0 rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 font-mono text-xs text-zinc-400">
          {event.action}
        </span>
        {event.auth_method && (
          <span
            className={clsx(
              "mt-0.5 shrink-0 rounded border px-1.5 py-0.5 text-xs font-semibold",
              authMethodTone(event.auth_method)
            )}
            title="凭据类型"
          >
            {authMethodLabel(event.auth_method)}
          </span>
        )}
        {event.credential_id && (
          <span
            className="mt-0.5 shrink-0 rounded border border-violet-500/35 bg-violet-500/10 px-1.5 py-0.5 font-mono text-xs text-violet-300"
            title="凭据 id（PAT 非秘密标识）"
          >
            {event.credential_id}
          </span>
        )}

        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
            <span className="break-all text-xs font-semibold text-zinc-100">{event.summary}</span>
            {(event.hostname || event.node_id) && (
              <span className="text-[13px] text-zinc-500">{event.hostname || event.node_id}</span>
            )}
            {event.target && (
              <span className="truncate font-mono text-[13px] text-zinc-500" title={event.target}>
                → {event.target}
              </span>
            )}
            <span
              className="text-[13px] text-zinc-500 tabular-nums"
              title={new Date(event.timestamp_unix * 1000).toLocaleString()}
            >
              {auditRelativeTimeLabel(event.timestamp_unix)}（{formatAuditTime(event.timestamp_unix)}）
            </span>
          </div>
        </div>

        {hasDetail && (
          <ChevronDown
            className={clsx(
              "mt-0.5 h-3.5 w-3.5 shrink-0 text-zinc-500 transition-transform duration-150",
              expanded && "rotate-180 text-sky-400"
            )}
          />
        )}
      </button>

      {expanded && hasDetail && (
        <div className="border-t border-zinc-800/70 px-3 py-2.5">
          {detailEntries.length > 0 && (
            <dl className="grid gap-x-4 gap-y-1 sm:grid-cols-2">
              {detailEntries.map((entry) => (
                <div key={entry.key} className="flex min-w-0 items-start gap-2 text-[13px]">
                  <dt className="shrink-0 font-mono text-zinc-500">{entry.key}</dt>
                  <dd className="min-w-0 flex-1 break-all font-mono text-zinc-300">
                    {entry.redacted ? (
                      <span className="inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-900 px-1.5 py-0.5 text-zinc-500">
                        <ShieldCheck className="h-3 w-3" />
                        <span>已脱敏</span>
                      </span>
                    ) : (
                      entry.value || "-"
                    )}
                  </dd>
                </div>
              ))}
            </dl>
          )}
          {event.actor && <div className="text-xs text-zinc-400">操作者 <span className="font-mono text-zinc-200">{event.actor}</span></div>}
          {event.credential_id && (
            <div className="text-xs text-zinc-400">
              凭据 <span className="font-mono text-zinc-200">{event.credential_id}</span>
              {event.auth_method ? `（${authMethodLabel(event.auth_method)}）` : ""}
            </div>
          )}
          {event.client_ip && (
            <p className="mt-1.5 text-[13px] text-zinc-500">
              来源 IP：<span className="font-mono text-zinc-300">{event.client_ip}</span>
            </p>
          )}
        </div>
      )}
    </div>
  );
}

export default AuditLogView;