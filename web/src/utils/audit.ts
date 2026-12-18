import type { AuditCategory, AuditStatus } from "../types/backplane";

// ---------------------------------------------------------------------------
// 操作审计纯函数工具（T7）
//
// 与后端冻结 HTTP 契约 1:1 对齐（snake_case 字段见 backplane.ts /
// internal/master/audit_store.go）：
//   GET /api/v1/audit?category=...&node_id=...&status=...&q=...&limit=...&offset=...
//   响应 AuditListResponse：{ events: AuditEvent[], total: number }
// 本文件不依赖 React / fetch / DOM，全部可被 Vitest 直接单测。
// ---------------------------------------------------------------------------

// == 1. 分类 / 状态筛选选项 ================================================

export type CategoryFilterId = "all" | AuditCategory;

export type StatusFilterId = "all" | AuditStatus;

export const STATUS_FILTERS: Array<{ id: StatusFilterId; label: string }> = [
  { id: "all", label: "全部状态" },
  { id: "success", label: "成功" },
  { id: "failed", label: "失败" },
];

// 冻结 10 个 AuditCategory（顺序与 Go: AuditCategory 一致，含第 3 轮 Wave 1 新增 runtime）
export const AUDIT_CATEGORIES: AuditCategory[] = [
  "service",
  "sources",
  "ai_endpoints",
  "webservices",
  "alerts",
  "bmc_power",
  "node_meta",
  "tokens",
  "net_probe",
  "runtime",
  "operations",
];

export const REDACTED_PLACEHOLDER = "<redacted>";

// == 2. 中文标签与样式映射 ================================================
// 注意：ALL_CATEGORY_FILTERS 在标签映射之后才初始化，避免 TDZ。

const CATEGORY_LABELS: Record<AuditCategory, string> = {
  service: "服务管理",
  sources: "软件源",
  ai_endpoints: "AI 端点",
  webservices: "Web 服务",
  alerts: "告警操作",
  bmc_power: "BMC 电源",
  node_meta: "节点元数据",
  tokens: "令牌",
  net_probe: "网络探测",
  runtime: "容器与 VM",
  operations: "运维任务",
};

const CATEGORY_TONES: Record<AuditCategory, string> = {
  service: "border-sky-500/35 bg-sky-500/10 text-sky-300",
  sources: "border-violet-500/35 bg-violet-500/10 text-violet-300",
  ai_endpoints: "border-fuchsia-500/35 bg-fuchsia-500/10 text-fuchsia-300",
  webservices: "border-cyan-500/35 bg-cyan-500/10 text-cyan-300",
  alerts: "border-amber-500/40 bg-amber-500/10 text-amber-300",
  bmc_power: "border-orange-500/40 bg-orange-500/10 text-orange-300",
  node_meta: "border-emerald-500/35 bg-emerald-500/10 text-emerald-300",
  tokens: "border-rose-500/40 bg-rose-500/10 text-rose-300",
  net_probe: "border-blue-500/35 bg-blue-500/10 text-blue-300",
  operations: "border-sky-500/35 bg-sky-500/10 text-sky-300",
  runtime: "border-teal-500/35 bg-teal-500/10 text-teal-300",
};

const STATUS_LABELS: Record<AuditStatus, string> = {
  success: "成功",
  failed: "失败",
};

const STATUS_TONES: Record<AuditStatus, string> = {
  success: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300",
  failed: "border-rose-500/40 bg-rose-500/15 text-rose-300",
};

/** category 中文标签；非法值原样返回以便排查。 */
/** 分类下拉选项（all + 冻结 10 分类；须在标签映射初始化之后求值）。 */
export const ALL_CATEGORY_FILTERS: Array<{ id: CategoryFilterId; label: string }> = [
  { id: "all", label: "全部分类" },
  ...AUDIT_CATEGORIES.map((c) => ({ id: c as CategoryFilterId, label: CATEGORY_LABELS[c] })),
];

export function categoryLabel(category: AuditCategory | string): string {
  return category in CATEGORY_LABELS ? CATEGORY_LABELS[category as AuditCategory] : String(category);
}

export function categoryTone(category: AuditCategory | string): string {
  return category in CATEGORY_TONES
    ? CATEGORY_TONES[category as AuditCategory]
    : "border-zinc-700 bg-zinc-800/60 text-zinc-300";
}

export function auditStatusLabel(status: AuditStatus | string): string {
  return status in STATUS_LABELS ? STATUS_LABELS[status as AuditStatus] : String(status);
}

export function auditStatusTone(status: AuditStatus | string): string {
  return status in STATUS_TONES ? STATUS_TONES[status as AuditStatus] : STATUS_TONES.failed;
}

// == 2b. 凭据归因（F-02：auth_method / credential_id）========================

/** 凭据类型中文标签：pat → PAT 令牌，cookie → 控制台会话；未知值原样返回。 */
export function authMethodLabel(method: string | undefined): string {
  if (!method) return "会话";
  if (method === "pat") return "PAT 令牌";
  if (method === "cookie") return "控制台会话";
  return method;
}

/** 凭据类型徽标样式：pat 用紫色区分自动化令牌，cookie 用中性色。 */
export function authMethodTone(method: string | undefined): string {
  if (method === "pat") return "border-violet-500/35 bg-violet-500/10 text-violet-300";
  return "border-zinc-700 bg-zinc-800/60 text-zinc-300";
}

// == 3. 查询参数拼接（与后端 GET /api/v1/audit 冻结契约对齐）===============

export interface AuditQueryFilter {
  category?: CategoryFilterId;
  node_id?: string;
  status?: StatusFilterId;
  /** 关键词：后端对 summary/target/action/detail 键值做大小写不敏感子串匹配 */
  q?: string;
  /** 操作者用户名（精确匹配 AuditEvent.actor） */
  actor?: string;
  /** PAT 非秘密 id（精确匹配 AuditEvent.credential_id） */
  credential_id?: string;
  /** timestamp_unix >= since_ts（Unix 秒，<=0 或省略表示不限下界） */
  since_ts?: number;
  /** timestamp_unix <= until_ts（Unix 秒，<=0 或省略表示不限上界） */
  until_ts?: number;
  /** limit 默认 100，clamp 1..500（与后端语义一致） */
  limit?: number;
  /** offset >= 0 */
  offset?: number;
}

const DEFAULT_LIMIT = 100;
const MIN_LIMIT = 1;
const MAX_LIMIT = 500;

/** limit 归一化：非有限数取默认 100；否则 clamp 到 1..500 并取整。 */
export function clampLimit(limit?: number): number {
  if (limit === undefined || !Number.isFinite(limit)) return DEFAULT_LIMIT;
  const n = Math.floor(limit);
  if (n < MIN_LIMIT) return MIN_LIMIT;
  if (n > MAX_LIMIT) return MAX_LIMIT;
  return n;
}

/** offset 归一化：非有限数或负数取 0。 */
export function clampOffset(offset?: number): number {
  if (offset === undefined || !Number.isFinite(offset)) return 0;
  return Math.max(0, Math.floor(offset));
}

/**
 * 拼接 GET /api/v1/audit 的 query 参数对象（category/node_id/status/q/actor/credential_id
 * 为空串时跳过；since_ts/until_ts <=0 或省略时跳过）。
 * limit/offset 始终下发（已 clamp），便于后端语义稳定。
 */
export function buildAuditParams(filter: AuditQueryFilter): Record<string, string> {
  const params: Record<string, string> = {};
  const category = filter.category?.trim() ?? "";
  if (category && category !== "all") params.category = category;
  const nodeId = filter.node_id?.trim() ?? "";
  if (nodeId) params.node_id = nodeId;
  const status = filter.status?.trim() ?? "";
  if (status && status !== "all") params.status = status;
  const q = filter.q?.trim() ?? "";
  if (q) params.q = q;
  const actor = filter.actor?.trim() ?? "";
  if (actor) params.actor = actor;
  const credentialId = filter.credential_id?.trim() ?? "";
  if (credentialId) params.credential_id = credentialId;
  if (filter.since_ts !== undefined && Number.isFinite(filter.since_ts) && filter.since_ts > 0) {
    params.since_ts = String(Math.floor(filter.since_ts));
  }
  if (filter.until_ts !== undefined && Number.isFinite(filter.until_ts) && filter.until_ts > 0) {
    params.until_ts = String(Math.floor(filter.until_ts));
  }
  params.limit = String(clampLimit(filter.limit));
  params.offset = String(clampOffset(filter.offset));
  return params;
}

/** 拼接 query string（不含前导 ?）；参数顺序固定为分类/节点/状态/关键词/操作者/凭据/时间范围/limit/offset。 */
export function buildAuditQuery(filter: AuditQueryFilter): string {
  return new URLSearchParams(buildAuditParams(filter)).toString();
}

// == 4. 时间格式化 ================================================

/** Unix 秒 -> 本地时间字符串 YYYY/MM/DD HH:MM:SS（0/undefined 显示 "-"）。 */
export function formatAuditTime(unix?: number): string {
  if (!unix || unix <= 0) return "-";
  const d = new Date(unix * 1000);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}/${pad(d.getMonth() + 1)}/${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

/** 相对时间简述（"3 分钟前" / "刚刚"），负数按 0 处理。 */
export function auditRelativeTimeLabel(unix: number, nowUnix?: number): string {
  const now = nowUnix ?? Math.floor(Date.now() / 1000);
  const diff = Math.max(0, Math.floor(now - unix));
  if (diff < 60) return "刚刚";
  if (diff < 3600) return `${Math.floor(diff / 60)} 分钟前`;
  if (diff < 86400) return `${Math.floor(diff / 3600)} 小时前`;
  return `${Math.floor(diff / 86400)} 天前`;
}

// == 5. detail 键值有序展示与脱敏识别 ======================================

/** detail 值含 <redacted> 占位符 => 该键值已被后端脱敏。 */
export function isRedactedValue(v: string): boolean {
  return typeof v === "string" && v.includes(REDACTED_PLACEHOLDER);
}

export interface DetailEntry {
  key: string;
  value: string;
  redacted: boolean;
}

/** detail 键值对按 key 字典序排序输出（保证展示稳定有序），并标记脱敏。 */
export function orderedDetailEntries(detail?: Record<string, string>): DetailEntry[] {
  if (!detail) return [];
  return Object.keys(detail)
    .sort()
    .map((k) => ({ key: k, value: detail[k] ?? "", redacted: isRedactedValue(detail[k] ?? "") }));
}