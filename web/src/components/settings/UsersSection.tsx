import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import clsx from "clsx";
import { KeyRound, Pencil, Plus, RefreshCw, ScrollText, Search, ShieldCheck, Trash2, UserPlus, X } from "lucide-react";
import { toast } from "sonner";
import { consoleRequest, CONSOLE_ROLE_LABEL, CONSOLE_ROLE_ORDER, useConsoleUser, type ConsoleRole, type ConsoleUser } from "../ConsoleAuth";
import { CustomSelect } from "../CustomSelect";
import { TableSkeleton } from "../Skeleton";
import { isAbortError } from "../../utils/api";

const BTN_PRIMARY =
  "bp-btn inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-45";
const BTN_SECONDARY =
  "bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:bg-zinc-900 hover:text-zinc-100 disabled:opacity-45";
const BTN_DANGER =
  "bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:border-rose-500/60 hover:bg-rose-500/10 hover:text-rose-200 disabled:opacity-45";
const INPUT_CLASS =
  "w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-zinc-600 disabled:opacity-50";

const ROLE_BADGE: Record<ConsoleRole, string> = {
  admin: "border-amber-500/40 bg-amber-500/10 text-amber-300",
  operator: "border-sky-500/40 bg-sky-500/10 text-sky-300",
  viewer: "border-zinc-600 bg-zinc-800/70 text-zinc-300",
};

/** 顶部角色概览与筛选标签使用的中文角色名（与后端 console role 一一对应）。 */
const ROLE_LABEL_ZH: Record<ConsoleRole, string> = {
  admin: "管理员",
  operator: "运维员",
  viewer: "只读",
};

/** 角色权限概览（概览条与筛选区共用）。 */
const ROLE_GUIDE: Record<ConsoleRole, string> = {
  admin: "全部权限：系统设置、节点运维、账号与权限管理、升级与重启。",
  operator: "可查看监控与拓扑，可执行巡检、节点元数据/拓扑维护、服务控制等运维操作；不能修改系统设置与账号。",
  viewer: "仅可查看监控、拓扑、告警与日志；不能执行任何变更操作。",
};

/** 概览条与筛选标签的角色展示顺序（管理员 → 运维员 → 只读）。 */
const ROLE_STRIP_ORDER: ConsoleRole[] = ["admin", "operator", "viewer"];

function RoleBadge({ role }: { role: ConsoleRole }) {
  return (
    <span className={clsx("inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-xs font-medium", ROLE_BADGE[role])}>
      <ShieldCheck className="h-3 w-3" />
      {CONSOLE_ROLE_LABEL[role]}
    </span>
  );
}

/** 隐藏的原生 select 承载表单值，CustomSelect 提供深色主题下拉外观。 */
function RoleSelect({ name, defaultRole, ariaLabel = "角色" }: { name: string; defaultRole: ConsoleRole; ariaLabel?: string }) {
  const [role, setRole] = useState<ConsoleRole>(defaultRole);
  return (
    <div className="relative">
      <select name={name} value={role} onChange={(e) => setRole(e.target.value as ConsoleRole)} className="sr-only" tabIndex={-1} aria-hidden="true">
        {CONSOLE_ROLE_ORDER.map((r) => (
          <option key={r} value={r}>{CONSOLE_ROLE_LABEL[r]}</option>
        ))}
      </select>
      <CustomSelect
        ariaLabel={ariaLabel}
        className="w-full"
        value={role}
        options={CONSOLE_ROLE_ORDER.map((r) => ({ value: r, label: CONSOLE_ROLE_LABEL[r] }))}
        onChange={(v) => setRole(v as ConsoleRole)}
      />
    </div>
  );
}

type UserFormState = { mode: "create" } | { mode: "edit"; user: ConsoleUser };

/** PAT 权限策略（与后端 TokenPolicy 1:1；null/缺省表示无限制）。 */
type TokenPolicy = {
  permissions: string[];
  groups: string[];
  node_ids: string[];
};

/** 后端对外输出的 API 令牌条目（GET /api/v1/auth/tokens）。 */
type APIToken = {
  id: string;
  name: string;
  prefix: string;
  role: ConsoleRole;
  created_by: string;
  created_at_unix: number;
  expires_at_unix: number;
  last_used_unix: number;
  policy?: TokenPolicy | null;
};

const TOKEN_TTL_OPTIONS = [
  { value: "0", label: "永久" },
  { value: "7", label: "7天" },
  { value: "30", label: "30天" },
  { value: "90", label: "90天" },
];

/** PAT 权限目录（与后端 tokenPermissionCatalog 一一对应，顺序一致）。 */
const TOKEN_PERMISSIONS: Array<{ id: string; label: string }> = [
  { id: "nodes.read", label: "节点列表" },
  { id: "topology.read", label: "拓扑" },
  { id: "metrics.read", label: "监控指标" },
  { id: "ai.read", label: "AI 服务" },
  { id: "alerts.read", label: "告警查看" },
  { id: "alerts.ack", label: "告警确认" },
  { id: "inspections.run", label: "巡检执行" },
];

const TOKEN_PERMISSION_LABELS: Record<string, string> = Object.fromEntries(
  TOKEN_PERMISSIONS.map((p) => [p.id, p.label])
);

/** 常用权限预设：一键填充权限集合（分组/节点范围仍由用户自行收窄）。 */
const TOKEN_PERMISSION_PRESETS: Array<{ id: string; label: string; permissions: string[] }> = [
  {
    id: "monitoring",
    label: "监控只读",
    permissions: ["nodes.read", "topology.read", "metrics.read", "ai.read", "alerts.read"],
  },
  { id: "inspection", label: "巡检执行", permissions: ["nodes.read", "inspections.run"] },
  { id: "alert-response", label: "告警处理", permissions: ["alerts.read", "alerts.ack"] },
];

/** 逗号/空白分隔列表 → 去空去重数组。 */
function splitList(raw: string): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  for (const part of raw.split(/[,，\s]+/)) {
    const v = part.trim();
    if (!v || seen.has(v)) continue;
    seen.add(v);
    out.push(v);
  }
  return out;
}

function formatUnix(ts: number): string {
  if (!ts) return "从未";
  return new Date(ts * 1000).toLocaleString();
}

/** 令牌策略摘要（title 提示）：权限/分组/节点三维中文摘要。
 *  P2-02：与后端冻结语义对齐——受限令牌下空维度不是「不限」：node_ids 与 groups
 *  双维度都空 = 匹配 0 个节点；单维度为空 = 该维度不贡献任何节点匹配。 */
function policyTitle(policy: TokenPolicy): string {
  const perms = policy.permissions.map((p) => TOKEN_PERMISSION_LABELS[p] ?? p).join("、") || "无";
  const groups = policy.groups.length > 0 ? policy.groups.join("、") : "无（分组维度匹配 0 个节点）";
  const nodes = policy.node_ids.length > 0 ? policy.node_ids.join("、") : "无（节点维度匹配 0 个节点）";
  return `权限：${perms}；分组：${groups}；节点：${nodes}`;
}

/** API 令牌（PAT）管理卡片：创建表单（含权限策略）+ 一次性明文横幅 + 令牌列表。 */
function ApiTokensCard() {
  const [tokens, setTokens] = useState<APIToken[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [busy, setBusy] = useState(false);
  const [formError, setFormError] = useState("");
  const [secret, setSecret] = useState<string | null>(null);
  const [copied, setCopied] = useState(false);
  // F-02 策略表单状态：scopeEnabled=false 时下发无 policy（无限制，兼容旧行为）。
  const [scopeEnabled, setScopeEnabled] = useState(false);
  const [perms, setPerms] = useState<string[]>([]);
  const [groupsText, setGroupsText] = useState("");
  const [nodesText, setNodesText] = useState("");
  // 节点快照（用于受限策略预览的「匹配节点数」）；加载失败时预览省略计数。
  const [allNodes, setAllNodes] = useState<Array<{ id: string; group: string }> | null>(null);

  const loadTokens = useCallback(async () => {
    try {
      const res = await consoleRequest<{ tokens?: APIToken[] }>("tokens");
      setTokens(res.tokens ?? []);
      setLoadError("");
    } catch (failure) {
      setLoadError(failure instanceof Error ? failure.message : String(failure));
    }
  }, []);

  useEffect(() => {
    void loadTokens();
  }, [loadTokens]);

  useEffect(() => {
    let cancelled = false;
    void (async () => {
      try {
        const res = await fetch("/api/v1/nodes");
        if (!res.ok) return;
        const payload = (await res.json().catch(() => ({}))) as { nodes?: Array<{ id: string; meta?: { group?: string } }> };
        if (cancelled) return;
        const nodes = Array.isArray(payload.nodes) ? payload.nodes : [];
        setAllNodes(nodes.map((n) => ({ id: n.id, group: n.meta?.group ?? "" })));
      } catch {
        // 节点快照仅用于预览计数，失败时静默降级。
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  const createToken = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const data = new FormData(event.currentTarget);
    const name = String(data.get("name") ?? "").trim();
    const role = String(data.get("token-role")) as ConsoleRole;
    const ttlDays = Number(data.get("ttl_days") ?? 0);
    setFormError("");
    setBusy(true);
    try {
      const body: Record<string, unknown> = { name, role, ttl_days: ttlDays };
      if (scopeEnabled) {
        body.policy = {
          permissions: perms,
          groups: splitList(groupsText),
          node_ids: splitList(nodesText),
        };
      }
      const res = await consoleRequest<{ token: APIToken; secret: string }>("tokens", "POST", body);
      setSecret(res.secret);
      setCopied(false);
      await loadTokens();
    } catch (failure) {
      setFormError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setBusy(false);
    }
  };

  const togglePerm = (id: string) => {
    setPerms((prev) => (prev.includes(id) ? prev.filter((p) => p !== id) : [...prev, id]));
  };

  /**
   * 生效权限预览（与后端冻结语义一致）：
   *   - 权限之间为并集（勾选即允许对应操作），未勾选的能力类目显式列为「拒绝」；
   *   - 节点范围为 node_ids 与 groups 的并集（OR）：命中任一节点 ID 或任一分组即可见；
   *   - 节点快照可用时追加实时匹配节点数。
   */
  const policyPreview = (() => {
    if (!scopeEnabled) return "无限制：沿用角色全部权限（兼容旧令牌行为）";
    const groupList = splitList(groupsText);
    const nodeList = splitList(nodesText);
    const allowed = perms.length > 0 ? perms.map((p) => TOKEN_PERMISSION_LABELS[p] ?? p).join("、") : "无（全部拒绝）";
    const deniedList = TOKEN_PERMISSIONS.filter((p) => !perms.includes(p.id)).map((p) => p.label);
    const denied = deniedList.length > 0 ? deniedList.join("、") : "无";
    let scopeText: string;
    if (nodeList.length === 0 && groupList.length === 0) {
      // 与后端 nodeInScope 冻结语义一致：双维度都空的受限令牌匹配 0 个节点
      // （不是"不限"——受限令牌任一维度空集合即该维度全部拒绝）。
      scopeText = "空（匹配 0 个节点：node_ids 与 groups 均未配置，全部节点不可见）";
    } else {
      const parts: string[] = [];
      if (nodeList.length > 0) parts.push(nodeList.join("、"));
      if (groupList.length > 0) parts.push(`分组 ${groupList.join("、")}`);
      scopeText = `${parts.join(" 或 ")}（并集，命中任一即可见）`;
    }
    let countText = "";
    if (allNodes !== null) {
      const matched =
        nodeList.length === 0 && groupList.length === 0
          ? 0
          : allNodes.filter((n) => nodeList.includes(n.id) || groupList.includes(n.group)).length;
      countText = `，匹配 ${matched} 个节点`;
    }
    return `受限：允许 ${allowed}；拒绝 ${denied}；节点范围：${scopeText}${countText}`;
  })();

  const revokeToken = async (token: APIToken) => {
    setBusy(true);
    setFormError("");
    try {
      await consoleRequest(`tokens/${encodeURIComponent(token.id)}`, "DELETE");
      await loadTokens();
    } catch (failure) {
      setFormError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setBusy(false);
    }
  };

  const copySecret = async () => {
    if (!secret) return;
    try {
      await navigator.clipboard.writeText(secret);
      setCopied(true);
    } catch {
      setFormError("复制失败，请手动选中复制");
    }
  };

  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-4">
      <div>
        <h3 className="text-sm font-semibold text-zinc-100">API 令牌（供 CLI / AI Agent 调用）</h3>
        <p className="mt-0.5 text-xs text-zinc-400">
          个人访问令牌（PAT），CLI 与 AI Agent 通过 <code className="rounded border border-zinc-800 bg-zinc-950 px-1 py-0.5 font-mono text-[11px]">Authorization: Bearer bp_pat_...</code> 调用控制台 API。
        </p>
      </div>

      {secret && (
        <div className="rounded-lg border border-emerald-500/30 bg-emerald-500/10 p-3 space-y-2">
          <div className="flex items-center justify-between gap-2">
            <span className="text-xs font-medium text-emerald-300">令牌已创建，明文仅显示一次，请立即复制保存。</span>
            <button type="button" onClick={copySecret} className={BTN_SECONDARY}>
              {copied ? "已复制" : "复制"}
            </button>
          </div>
          <code className="block break-all rounded border border-zinc-800 bg-zinc-950 px-2 py-1.5 font-mono text-xs text-emerald-200">{secret}</code>
        </div>
      )}

      <form onSubmit={(e) => void createToken(e)} className="grid grid-cols-1 gap-3 sm:grid-cols-4">
        <div>
          <label className="mb-1 block text-xs font-medium text-zinc-400">名称</label>
          <input name="name" autoComplete="off" placeholder="例如：bpctl / claude-agent" className={INPUT_CLASS} required />
        </div>
        <div>
          <label className="mb-1 block text-xs font-medium text-zinc-400">角色</label>
          <RoleSelect name="token-role" defaultRole="viewer" ariaLabel="令牌角色" />
        </div>
        <div>
          <label className="mb-1 block text-xs font-medium text-zinc-400">有效期</label>
          <select name="ttl_days" className={INPUT_CLASS} defaultValue="0">
            {TOKEN_TTL_OPTIONS.map((o) => (
              <option key={o.value} value={o.value}>{o.label}</option>
            ))}
          </select>
        </div>
        <div className="sm:col-span-4 space-y-2 rounded-lg border border-zinc-800/70 bg-zinc-950/40 p-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <label className="flex items-center gap-2 text-xs font-medium text-zinc-300">
              <input
                type="checkbox"
                checked={scopeEnabled}
                onChange={(e) => setScopeEnabled(e.target.checked)}
                className="h-3.5 w-3.5"
                aria-label="启用权限策略"
              />
              权限策略（仅在角色权限内收窄）
            </label>
            <span className="text-xs text-zinc-500" data-testid="policy-preview">{policyPreview}</span>
          </div>
          {scopeEnabled && (
            <div className="space-y-2">
              <div className="flex flex-wrap items-center gap-1.5">
                <span className="text-xs text-zinc-500">预设：</span>
                {TOKEN_PERMISSION_PRESETS.map((preset) => (
                  <button
                    key={preset.id}
                    type="button"
                    onClick={() => setPerms(preset.permissions)}
                    className="rounded-full border border-zinc-800 bg-zinc-950 px-2.5 py-1 text-xs text-zinc-300 hover:border-sky-500/50 hover:text-sky-200"
                  >
                    {preset.label}
                  </button>
                ))}
              </div>
              <div className="flex flex-wrap gap-x-3 gap-y-1.5">
                {TOKEN_PERMISSIONS.map((p) => (
                  <label key={p.id} className="flex items-center gap-1.5 text-xs text-zinc-300">
                    <input
                      type="checkbox"
                      checked={perms.includes(p.id)}
                      onChange={() => togglePerm(p.id)}
                      className="h-3.5 w-3.5"
                      aria-label={`权限 ${p.label}`}
                    />
                    {p.label}
                    <code className="font-mono text-[11px] text-zinc-500">{p.id}</code>
                  </label>
                ))}
              </div>
              <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                <div>
                  <label className="mb-1 block text-xs font-medium text-zinc-400">节点分组（逗号分隔；受限令牌下留空 = 分组维度匹配 0 个节点）</label>
                  <input
                    value={groupsText}
                    onChange={(e) => setGroupsText(e.target.value)}
                    placeholder="例如：lab,prod"
                    className={INPUT_CLASS}
                    aria-label="节点分组范围"
                  />
                </div>
                <div>
                  <label className="mb-1 block text-xs font-medium text-zinc-400">节点 ID（逗号分隔；受限令牌下留空 = 节点维度匹配 0 个节点）</label>
                  <input
                    value={nodesText}
                    onChange={(e) => setNodesText(e.target.value)}
                    placeholder="例如：node-a,node-b"
                    className={INPUT_CLASS}
                    aria-label="节点 ID 范围"
                  />
                </div>
              </div>
            </div>
          )}
        </div>
        <div className="flex items-end justify-end sm:col-span-4">
          <button type="submit" disabled={busy} className={BTN_PRIMARY}>
            {busy ? "创建中…" : "创建令牌"}
          </button>
        </div>
        {formError && (
          <p role="alert" className="text-xs text-rose-400 sm:col-span-4">{formError}</p>
        )}
      </form>

      {loadError ? (
        <div role="alert" className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-xs text-rose-300">
          加载 API 令牌列表失败：{loadError}
          <button type="button" onClick={() => void loadTokens()} className="ml-2 underline hover:text-rose-200">
            重试
          </button>
        </div>
      ) : tokens === null ? (
        <TableSkeleton rows={2} cols={6} />
      ) : (
        <div className="overflow-x-auto rounded-lg border border-zinc-800">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-zinc-800 bg-zinc-950/70 text-[13px] text-zinc-400">
              <tr>
                <th className="py-2 pl-3 pr-3">名称</th>
                <th className="py-2 pr-3">前缀</th>
                <th className="py-2 pr-3">角色</th>
                <th className="py-2 pr-3">范围</th>
                <th className="py-2 pr-3">创建人</th>
                <th className="py-2 pr-3">过期时间</th>
                <th className="py-2 pr-3">最近使用</th>
                <th className="py-2 pr-3 text-right">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/60">
              {tokens.length === 0 && (
                <tr>
                  <td colSpan={8} className="py-4 text-center text-zinc-500">暂无 API 令牌</td>
                </tr>
              )}
              {tokens.map((t) => (
                <tr key={t.id} className="hover:bg-white/[0.02]">
                  <td className="py-2 pl-3 pr-3"><span className="font-medium text-zinc-200">{t.name}</span></td>
                  <td className="py-2 pr-3"><span className="font-mono text-zinc-400">{t.prefix}...</span></td>
                  <td className="py-2 pr-3"><RoleBadge role={t.role} /></td>
                  <td className="py-2 pr-3">
                    {t.policy ? (
                      <span
                        className="inline-flex items-center gap-1 rounded-md border border-violet-500/35 bg-violet-500/10 px-1.5 py-0.5 text-xs text-violet-300"
                        title={policyTitle(t.policy)}
                      >
                        受限 · {t.policy.permissions.length} 权限
                        {t.policy.groups.length > 0 ? ` · ${t.policy.groups.length} 分组` : ""}
                        {t.policy.node_ids.length > 0 ? ` · ${t.policy.node_ids.length} 节点` : ""}
                      </span>
                    ) : (
                      <span className="inline-flex items-center rounded-md border border-zinc-700 bg-zinc-800/60 px-1.5 py-0.5 text-xs text-zinc-300" title="无策略：沿用角色全部权限">
                        无限制
                      </span>
                    )}
                  </td>
                  <td className="py-2 pr-3"><span className="text-zinc-300">{t.created_by}</span></td>
                  <td className="py-2 pr-3 text-zinc-400">{t.expires_at_unix ? formatUnix(t.expires_at_unix) : "永久"}</td>
                  <td className="py-2 pr-3 text-zinc-400">{formatUnix(t.last_used_unix)}</td>
                  <td className="py-2 pr-3">
                    <div className="flex justify-end gap-1.5">
                      <button
                        type="button"
                        onClick={() => window.location.assign(`/audit?credential_id=${encodeURIComponent(t.id)}`)}
                        className={BTN_SECONDARY}
                        title="查看该令牌触发的审计记录"
                      >
                        <ScrollText className="h-3 w-3" />
                        审计
                      </button>
                      <button type="button" disabled={busy} onClick={() => void revokeToken(t)} className={BTN_DANGER}>
                        <Trash2 className="h-3 w-3" />
                        撤销
                      </button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

export function UsersSection() {
  const me = useConsoleUser();
  const [users, setUsers] = useState<ConsoleUser[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [form, setForm] = useState<UserFormState | null>(null);
  const [formError, setFormError] = useState("");
  const [busy, setBusy] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState<ConsoleUser | null>(null);
  const [deleteError, setDeleteError] = useState("");
  const [resetting, setResetting] = useState<ConsoleUser | null>(null);
  const [resetError, setResetError] = useState("");
  const [query, setQuery] = useState("");
  const [roleFilter, setRoleFilter] = useState<ConsoleRole | "all">("all");

  // 请求序号 + AbortController：卸载或连续快速刷新时，过期响应一律丢弃，避免旧数据覆盖新列表。
  const loadSeqRef = useRef(0);
  const loadAbortRef = useRef<AbortController | null>(null);

  const loadUsers = useCallback(async () => {
    loadAbortRef.current?.abort();
    const ctrl = new AbortController();
    loadAbortRef.current = ctrl;
    const seq = ++loadSeqRef.current;
    try {
      const res = await fetch("/api/v1/auth/users", { signal: ctrl.signal });
      const payload = (await res.json().catch(() => ({}))) as { users?: ConsoleUser[]; error?: string };
      if (!res.ok) throw new Error(payload.error || `请求失败（HTTP ${res.status}）`);
      if (seq !== loadSeqRef.current) return;
      setUsers(payload.users ?? []);
      setLoadError("");
    } catch (failure) {
      if (seq !== loadSeqRef.current) return;
      if (isAbortError(failure)) return;
      setLoadError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      if (loadAbortRef.current === ctrl) loadAbortRef.current = null;
    }
  }, []);

  useEffect(() => {
    void loadUsers();
    return () => {
      loadAbortRef.current?.abort();
      loadAbortRef.current = null;
      loadSeqRef.current += 1;
    };
  }, [loadUsers]);

  const isSelf = (u: ConsoleUser) => me != null && u.username === me.username;
  const adminCount = users?.filter((u) => u.role === "admin").length ?? 0;
  const roleCount = (r: ConsoleRole) => users?.filter((u) => u.role === r).length ?? 0;

  const filteredUsers = (users ?? []).filter((u) => {
    if (roleFilter !== "all" && u.role !== roleFilter) return false;
    if (query && !u.username.toLowerCase().includes(query.trim().toLowerCase())) return false;
    return true;
  });

  const openCreate = () => {
    setFormError("");
    setForm({ mode: "create" });
  };
  const openEdit = (u: ConsoleUser) => {
    setFormError("");
    setForm({ mode: "edit", user: u });
  };

  const saveUser = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!form) return;
    const data = new FormData(event.currentTarget);
    const username = form.mode === "edit" ? form.user.username : String(data.get("username")).trim();
    const role = String(data.get("role")) as ConsoleRole;
    const password = String(data.get("password") ?? "");
    const confirm = String(data.get("confirm") ?? "");
    if (password && password !== confirm) {
      setFormError("两次输入的密码不一致");
      return;
    }
    setFormError("");
    setBusy(true);
    try {
      await consoleRequest(form.mode === "edit" ? `users/${encodeURIComponent(username)}` : "users", form.mode === "edit" ? "PUT" : "POST", {
        username,
        role,
        password,
      });
      toast.success(form.mode === "edit" ? `账号 ${username} 已保存` : `账号 ${username} 已创建`);
      setForm(null);
      await loadUsers();
    } catch (failure) {
      setFormError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setBusy(false);
    }
  };

  const removeUser = async (target: ConsoleUser) => {
    setBusy(true);
    setDeleteError("");
    try {
      await consoleRequest(`users/${encodeURIComponent(target.username)}`, "DELETE");
      setConfirmDelete(null);
      if (form?.mode === "edit" && form.user.username === target.username) setForm(null);
      await loadUsers();
    } catch (failure) {
      setDeleteError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setBusy(false);
    }
  };

  const resetPassword = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!resetting) return;
    const data = new FormData(event.currentTarget);
    const password = String(data.get("password") ?? "");
    const confirm = String(data.get("confirm") ?? "");
    if (password !== confirm) {
      setResetError("两次输入的新密码不一致");
      return;
    }
    setResetError("");
    setBusy(true);
    try {
      await consoleRequest(`users/${encodeURIComponent(resetting.username)}`, "PUT", {
        username: resetting.username,
        role: resetting.role,
        password,
      });
      toast.success(`${resetting.username} 的密码已重置，该账号现有会话已下线`);
      setResetting(null);
    } catch (failure) {
      setResetError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setBusy(false);
    }
  };

  // 删除确认 / 重置密码弹窗：非 busy 时支持 Escape 关闭。
  useEffect(() => {
    if (!confirmDelete) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !busy) setConfirmDelete(null);
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [confirmDelete, busy]);

  useEffect(() => {
    if (!resetting) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !busy) setResetting(null);
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [resetting, busy]);

  return (
    <div className="space-y-4">
      <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">控制台账号</h3>
            <p className="mt-0.5 text-xs text-zinc-400">
              管理可登录控制台的用户与角色；至少保留一名管理员。密码长度须为 12 ~ 256 字节。
            </p>
          </div>
          <button type="button" onClick={openCreate} className={BTN_PRIMARY}>
            <UserPlus className="h-3.5 w-3.5" />
            新增账号
          </button>
        </div>

        {/* 角色概览与权限说明 */}
        <div className="rounded-xl border border-zinc-800/70 bg-zinc-950/40 p-3">
          <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
            <span className="text-zinc-300">
              共 <span className="font-mono font-semibold text-zinc-100">{users?.length ?? 0}</span> 个账号
            </span>
            <span className="text-zinc-500">至少保留一名管理员；密码 12 ~ 256 字节。</span>
          </div>
          <div className="mt-2 grid grid-cols-1 gap-2 sm:grid-cols-3">
            {ROLE_STRIP_ORDER.map((r) => (
              <div key={r} className="rounded-lg border border-zinc-800/80 bg-zinc-900/40 px-2.5 py-2">
                <div className="flex items-center justify-between gap-2">
                  <span className={clsx("inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-xs font-medium", ROLE_BADGE[r])}>
                    <ShieldCheck className="h-3 w-3" />
                    {ROLE_LABEL_ZH[r]}
                  </span>
                  <span className="font-mono text-xs font-semibold text-zinc-200">{roleCount(r)}</span>
                </div>
                <p className="mt-1.5 text-xs leading-snug text-zinc-500">{ROLE_GUIDE[r]}</p>
              </div>
            ))}
          </div>
        </div>

        {/* 搜索 + 角色筛选 + 手动刷新 */}
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative min-w-[12rem] flex-1">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
            <input
              type="text"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="按用户名搜索"
              aria-label="按用户名搜索"
              className={clsx(INPUT_CLASS, "pl-8")}
            />
          </div>
          <div className="flex flex-wrap items-center gap-1" role="group" aria-label="按角色筛选">
            <button
              type="button"
              aria-pressed={roleFilter === "all"}
              onClick={() => setRoleFilter("all")}
              className={clsx(
                "rounded-full border px-2.5 py-1 text-xs transition-colors",
                roleFilter === "all"
                  ? "border-sky-500/60 bg-sky-500/15 text-sky-200"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
              )}
            >
              全部
            </button>
            {ROLE_STRIP_ORDER.map((r) => (
              <button
                key={r}
                type="button"
                aria-pressed={roleFilter === r}
                onClick={() => setRoleFilter(r)}
                className={clsx(
                  "rounded-full border px-2.5 py-1 text-xs transition-colors",
                  roleFilter === r
                    ? "border-sky-500/60 bg-sky-500/15 text-sky-200"
                    : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
                )}
              >
                {ROLE_LABEL_ZH[r]}
              </button>
            ))}
          </div>
          <button
            type="button"
            onClick={() => void loadUsers()}
            aria-label="刷新账号列表"
            className={BTN_SECONDARY}
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", users === null && "animate-spin")} />
            刷新
          </button>
        </div>

        {loadError ? (
          <div role="alert" className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-xs text-rose-300">
            加载账号列表失败：{loadError}
            <button type="button" onClick={() => void loadUsers()} className="ml-2 underline hover:text-rose-200">
              重试
            </button>
          </div>
        ) : users === null ? (
          <TableSkeleton rows={5} cols={3} />
        ) : (
          <div className="overflow-x-auto rounded-lg border border-zinc-800">
            <table className="w-full text-left text-xs">
              <thead className="border-b border-zinc-800 bg-zinc-950/70 text-[13px] text-zinc-400">
                <tr>
                  <th className="py-2 pl-3 pr-3">用户名</th>
                  <th className="py-2 pr-3">角色</th>
                  <th className="py-2 pr-3 text-right">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-zinc-800/60">
                {filteredUsers.length === 0 && (
                  <tr>
                    <td colSpan={3} className="py-4 text-center text-zinc-500">
                      {users.length === 0 ? "暂无账号" : "无匹配账号"}
                    </td>
                  </tr>
                )}
                {filteredUsers.map((u) => (
                  <tr key={u.username} className="hover:bg-white/[0.02]">
                    <td className="py-2 pl-3 pr-3">
                      <span className="font-mono font-medium text-zinc-200">{u.username}</span>
                      {isSelf(u) && (
                        <span className="ml-2 rounded border border-emerald-500/30 bg-emerald-500/10 px-1.5 py-0.5 text-xs text-emerald-300">
                          当前登录
                        </span>
                      )}
                    </td>
                    <td className="py-2 pr-3">
                      <RoleBadge role={u.role} />
                    </td>
                    <td className="py-2 pr-3">
                      <div className="flex justify-end gap-1.5">
                        <button type="button" onClick={() => openEdit(u)} className={BTN_SECONDARY}>
                          <Pencil className="h-3 w-3" />
                          编辑
                        </button>
                        <button
                          type="button"
                          onClick={() => {
                            setResetError("");
                            setResetting(u);
                          }}
                          className={BTN_SECONDARY}
                        >
                          <KeyRound className="h-3 w-3" />
                          重置密码
                        </button>
                        <button
                          type="button"
                          disabled={isSelf(u) || (u.role === "admin" && adminCount <= 1)}
                          title={
                            isSelf(u)
                              ? "不能删除当前登录账号"
                              : u.role === "admin" && adminCount <= 1
                                ? "至少保留一名管理员"
                                : undefined
                          }
                          onClick={() => {
                            setDeleteError("");
                            setConfirmDelete(u);
                          }}
                          className={BTN_DANGER}
                        >
                          <Trash2 className="h-3 w-3" />
                          删除
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <ApiTokensCard />

      {form && (
        <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4">
          <div className="flex items-center justify-between gap-2">
            <h4 className="flex items-center gap-1.5 text-sm font-semibold text-zinc-100">
              {form.mode === "create" ? <Plus className="h-4 w-4 text-sky-400" /> : <Pencil className="h-4 w-4 text-sky-400" />}
              {form.mode === "create" ? "新增账号" : `编辑账号 · ${form.user.username}`}
            </h4>
            <button type="button" onClick={() => setForm(null)} aria-label="关闭表单" className="rounded-md p-1 text-zinc-400 hover:bg-white/[0.06] hover:text-zinc-200">
              <X className="h-4 w-4" />
            </button>
          </div>
          <form key={form.mode === "edit" ? form.user.username : "create"} onSubmit={(e) => void saveUser(e)} className="mt-3 grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div>
              <label className="mb-1 block text-xs font-medium text-zinc-400">用户名</label>
              {form.mode === "edit" ? (
                <input value={form.user.username} readOnly className={clsx(INPUT_CLASS, "cursor-not-allowed text-zinc-400")} />
              ) : (
                <input name="username" autoComplete="off" placeholder="登录用户名" className={INPUT_CLASS} required />
              )}
            </div>
            <div>
              <label className="mb-1 block text-xs font-medium text-zinc-400">角色</label>
              <RoleSelect name="role" defaultRole={form.mode === "edit" ? form.user.role : "viewer"} />
            </div>
            <div>
              <label className="mb-1 block text-xs font-medium text-zinc-400">密码</label>
              <input
                name="password"
                type="password"
                autoComplete="new-password"
                minLength={12}
                maxLength={256}
                placeholder={form.mode === "edit" ? "留空表示不修改密码" : "初始密码（12 ~ 256 字节）"}
                className={INPUT_CLASS}
                required={form.mode === "create"}
              />
            </div>
            <div>
              <label className="mb-1 block text-xs font-medium text-zinc-400">确认密码</label>
              <input
                name="confirm"
                type="password"
                autoComplete="new-password"
                minLength={12}
                maxLength={256}
                placeholder="再次输入密码"
                className={INPUT_CLASS}
                required={form.mode === "create"}
              />
            </div>
            {formError && (
              <p role="alert" className="text-xs text-rose-400 sm:col-span-3">{formError}</p>
            )}
            <div className="flex justify-end gap-2 sm:col-span-3">
              <button type="button" onClick={() => setForm(null)} className={BTN_SECONDARY}>取消</button>
              <button type="submit" disabled={busy} className={BTN_PRIMARY}>
                {busy ? "保存中…" : form.mode === "create" ? "创建账号" : "保存修改"}
              </button>
            </div>
          </form>
        </div>
      )}

      {confirmDelete && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
          <div
            role="dialog"
            aria-modal="true"
            aria-labelledby="users-delete-title"
            className="w-full max-w-md rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
          >
            <div className="flex items-center justify-between gap-2">
              <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
                <Trash2 className="h-4 w-4 text-rose-400" />
                <span id="users-delete-title">删除账号 {confirmDelete.username}</span>
              </div>
              <button
                type="button"
                aria-label="关闭"
                disabled={busy}
                onClick={() => setConfirmDelete(null)}
                className="rounded-md p-1 text-zinc-400 hover:bg-white/[0.06] hover:text-zinc-200 disabled:opacity-45"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <p className="mt-2 text-xs leading-relaxed text-zinc-400">
              该账号将立即失效并被移除{isSelf(confirmDelete) ? "（你当前正以该账号登录）" : ""}。此操作不可撤销，是否确认删除？
            </p>
            {deleteError && <p role="alert" className="mt-2 text-xs text-rose-400">{deleteError}</p>}
            <div className="mt-5 flex justify-end gap-2">
              <button type="button" onClick={() => setConfirmDelete(null)} className={BTN_SECONDARY}>取消</button>
              <button
                type="button"
                disabled={busy}
                onClick={() => void removeUser(confirmDelete)}
                className="rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-45"
              >
                {busy ? "删除中…" : "确认删除"}
              </button>
            </div>
          </div>
        </div>
      )}

      {resetting && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
          <div
            role="dialog"
            aria-modal="true"
            aria-labelledby="users-reset-title"
            className="w-full max-w-md rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
          >
            <div className="flex items-center justify-between gap-2">
              <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
                <KeyRound className="h-4 w-4 text-sky-400" />
                <span id="users-reset-title">重置 {resetting.username} 的密码</span>
              </div>
              <button
                type="button"
                aria-label="关闭"
                disabled={busy}
                onClick={() => setResetting(null)}
                className="rounded-md p-1 text-zinc-400 hover:bg-white/[0.06] hover:text-zinc-200 disabled:opacity-45"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <p className="mt-2 text-xs leading-relaxed text-zinc-400">设置新密码后该账号现有会话将被强制下线。密码长度须为 12 ~ 256 字节。</p>
            <form
              onSubmit={(e) => void resetPassword(e)}
              className="mt-3 space-y-2"
            >
              <input
                name="password"
                type="password"
                autoComplete="new-password"
                autoFocus
                minLength={12}
                maxLength={256}
                placeholder="新密码（12 ~ 256 字节）"
                className={INPUT_CLASS}
                required
              />
              <input
                name="confirm"
                type="password"
                autoComplete="new-password"
                minLength={12}
                maxLength={256}
                placeholder="确认新密码"
                className={INPUT_CLASS}
                required
              />
              {resetError && <p role="alert" className="text-xs text-rose-400">{resetError}</p>}
              <div className="flex justify-end gap-2 pt-1">
                <button type="button" onClick={() => setResetting(null)} className={BTN_SECONDARY}>取消</button>
                <button type="submit" disabled={busy} className={BTN_PRIMARY}>
                  {busy ? "提交中…" : "重置密码"}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
}
