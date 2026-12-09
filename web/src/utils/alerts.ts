import type {
  AlertEvent,
  AlertSeverity,
  AlertStatus,
  AlertType,
  AlertRule,
  WebhookKind,
} from "../types/backplane";

// ---------------------------------------------------------------------------
// 告警中心纯函数工具（T2B.1）
//
// 与后端冻结 HTTP 契约 1:1 对齐（snake_case 字段见 backplane.ts）。
// 本文件不依赖 React / fetch / DOM，全部可被 Vitest 直接单测。
// ---------------------------------------------------------------------------

// == 1. 告警列表筛选与统计 ================================================

export type StatusFilterId = "all" | AlertStatus;

export const STATUS_FILTERS: Array<{ id: StatusFilterId; label: string }> = [
  { id: "all", label: "全部" },
  { id: "firing", label: "触发中" },
  { id: "acked", label: "已确认" },
  { id: "resolved", label: "已恢复" },
];

export type SeverityFilterId = "all" | AlertSeverity;

export const SEVERITY_FILTERS: Array<{ id: SeverityFilterId; label: string }> = [
  { id: "all", label: "全部级别" },
  { id: "critical", label: "严重" },
  { id: "warning", label: "警告" },
  { id: "info", label: "提示" },
];

export interface AlertFilterState {
  status: StatusFilterId;
  severity: SeverityFilterId;
  /** 关键词：对 title / detail / hostname / node_id 做大小写不敏感包含匹配 */
  keyword: string;
}

export const EMPTY_ALERT_FILTER: AlertFilterState = {
  status: "all",
  severity: "all",
  keyword: "",
};

/** 单条事件是否命中筛选（status / severity / keyword 三条件同时满足）。 */
export function matchesAlertFilter(event: AlertEvent, filter: AlertFilterState): boolean {
  if (filter.status !== "all" && event.status !== filter.status) return false;
  if (filter.severity !== "all" && event.severity !== filter.severity) return false;
  const q = filter.keyword.trim().toLowerCase();
  if (!q) return true;
  return (
    event.title.toLowerCase().includes(q) ||
    event.detail.toLowerCase().includes(q) ||
    event.hostname.toLowerCase().includes(q) ||
    event.node_id.toLowerCase().includes(q)
  );
}

/** 列表整体筛选（保持原顺序）。 */
export function filterAlertEvents(events: AlertEvent[], filter: AlertFilterState): AlertEvent[] {
  return events.filter((e) => matchesAlertFilter(e, filter));
}

export type AlertStatusCounts = Record<StatusFilterId, number>;

/** 按 status 统计（all = 总数）；firing 计数与后端 firing_count 语义一致。 */
export function countByStatus(events: AlertEvent[]): AlertStatusCounts {
  const counts: AlertStatusCounts = { all: events.length, firing: 0, acked: 0, resolved: 0 };
  for (const e of events) {
    if (e.status === "firing" || e.status === "acked" || e.status === "resolved") {
      counts[e.status]++;
    }
  }
  return counts;
}

/** 触发中事件的 firing_count（供 onFiringCountChange 上报）。 */
export function firingCount(events: AlertEvent[]): number {
  return events.reduce((acc, e) => (e.status === "firing" ? acc + 1 : acc), 0);
}

// == 2. 中文标签与样式映射 ================================================

const SEVERITY_LABELS: Record<AlertSeverity, string> = {
  info: "提示",
  warning: "警告",
  critical: "严重",
};

const SEVERITY_TONES: Record<AlertSeverity, string> = {
  info: "border-sky-500/35 bg-sky-500/10 text-sky-300",
  warning: "border-amber-500/40 bg-amber-500/15 text-amber-300",
  critical: "border-rose-500/40 bg-rose-500/20 text-rose-300",
};

const STATUS_LABELS: Record<AlertStatus, string> = {
  firing: "触发中",
  resolved: "已恢复",
  acked: "已确认",
};

const STATUS_TONES: Record<AlertStatus, string> = {
  firing: "border-rose-500/40 bg-rose-500/15 text-rose-300",
  acked: "border-amber-500/40 bg-amber-500/15 text-amber-300",
  resolved: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300",
};

const ALERT_TYPE_LABELS: Record<AlertType, string> = {
  node_offline: "节点离线",
  cpu_high: "CPU 高负载",
  mem_high: "内存高占用",
  temp_high: "温度过高",
  raid_degraded: "RAID 降级",
  kernel_alert: "内核异常",
  disk_io_saturation: "磁盘 IO 饱和",
  smart_bad_sector: "S.M.A.R.T. 坏道或介质错误",
  disk_temp_high: "物理硬盘过温",
  kernel_mce: "CPU Machine Check 异常",
  kernel_pcie_aer: "PCIe AER 错误",
};

const WEBHOOK_KIND_LABELS: Record<WebhookKind, string> = {
  generic: "通用 Webhook",
  feishu: "飞书",
  dingtalk: "钉钉",
  slack: "Slack",
  wecom: "企业微信",
  email: "邮件",
};

export const ALERT_TYPES: AlertType[] = [
  "node_offline",
  "cpu_high",
  "mem_high",
  "temp_high",
  "raid_degraded",
  "kernel_alert",
  "disk_io_saturation",
  "smart_bad_sector",
  "disk_temp_high",
  "kernel_mce",
  "kernel_pcie_aer",
];

export const WEBHOOK_KINDS: WebhookKind[] = ["generic", "feishu", "dingtalk", "slack", "wecom", "email"];

/** severity 中文标签；非法值原样返回以便排查。 */
export function severityLabel(severity: AlertSeverity | string): string {
  return severity in SEVERITY_LABELS ? SEVERITY_LABELS[severity as AlertSeverity] : String(severity);
}

export function severityTone(severity: AlertSeverity | string): string {
  return severity in SEVERITY_TONES ? SEVERITY_TONES[severity as AlertSeverity] : SEVERITY_TONES.info;
}

export function statusLabel(status: AlertStatus | string): string {
  return status in STATUS_LABELS ? STATUS_LABELS[status as AlertStatus] : String(status);
}

export function statusTone(status: AlertStatus | string): string {
  return status in STATUS_TONES ? STATUS_TONES[status as AlertStatus] : STATUS_TONES.resolved;
}

export function alertTypeLabel(type: AlertType | string): string {
  return type in ALERT_TYPE_LABELS ? ALERT_TYPE_LABELS[type as AlertType] : String(type);
}

export function webhookKindLabel(kind: WebhookKind | string): string {
  return kind in WEBHOOK_KIND_LABELS ? WEBHOOK_KIND_LABELS[kind as WebhookKind] : String(kind);
}

// == 3. 规则参数校验与归一化 ================================================

/** 规则编辑表单原始输入（string 便于表单绑定）。 */
export interface RuleDraftInput {
  severity: string;
  /** 可留空（表示规则无阈值语义）；填了必须是有限数值且 >= 0 */
  threshold: string;
  duration_sec: string;
  cooldown_sec: string;
}

export interface RuleDraftNormalized {
  severity: AlertSeverity;
  threshold?: number;
  duration_sec?: number;
  cooldown_sec?: number;
}

export type RuleDraftResult =
  | { ok: true; rule: RuleDraftNormalized }
  | { ok: false; errors: string[] };

const SEVERITIES: AlertSeverity[] = ["info", "warning", "critical"];

/** 解析非负整数字符串；失败返回 null（"" / 空白 / 负数 / 小数 / NaN 均失败）。 */
export function parseNonNegativeInt(raw: string): number | null {
  const s = raw.trim();
  if (!s) return null;
  if (!/^\d+$/.test(s)) return null;
  const n = Number(s);
  if (!Number.isSafeInteger(n) || n < 0) return null;
  return n;
}

/** 解析阈值：可留空；填了必须为有限数值且 >= 0（允许小数）。 */
export function parseThreshold(raw: string): { ok: true; value?: number } | { ok: false } {
  const s = raw.trim();
  if (!s) return { ok: true, value: undefined };
  const n = Number(s);
  if (!Number.isFinite(n) || Number.isNaN(n) || n < 0) return { ok: false };
  return { ok: true, value: n };
}

/**
 * 校验并归一化规则表单输入。
 * - severity 必须为 info/warning/critical
 * - threshold：留空合法；非空需有限数值 >= 0
 * - duration_sec / cooldown_sec：留空合法；非空需非负整数（duration 负数报错）
 */
export function normalizeRuleDraft(input: RuleDraftInput): RuleDraftResult {
  const errors: string[] = [];
  const severity = input.severity.trim();
  if (!SEVERITIES.includes(severity as AlertSeverity)) {
    errors.push(`级别非法（须为 info / warning / critical）：${input.severity || "(空)"}`);
  }

  const thresholdRes = parseThreshold(input.threshold);
  if (!thresholdRes.ok) {
    errors.push(`阈值须为不小于 0 的数值：${input.threshold}`);
  }

  const durations: Array<[string, string]> = [
    ["duration_sec", input.duration_sec],
    ["cooldown_sec", input.cooldown_sec],
  ];
  const normalized: Record<string, number | undefined> = {};
  for (const [field, raw] of durations) {
    const s = raw.trim();
    if (!s) continue; // 留空 => 不下发该字段
    const n = parseNonNegativeInt(s);
    if (n === null) {
      errors.push(`${field} 须为非负整数：${raw}`);
    } else {
      normalized[field] = n;
    }
  }

  if (errors.length > 0) return { ok: false, errors };

  const rule: RuleDraftNormalized = { severity: severity as AlertSeverity };
  // 此分支 thresholdRes.ok 必为 true（错误已在上方拦截），安全收窄
  if (thresholdRes.ok && thresholdRes.value !== undefined) rule.threshold = thresholdRes.value;
  if (normalized.duration_sec !== undefined) rule.duration_sec = normalized.duration_sec;
  if (normalized.cooldown_sec !== undefined) rule.cooldown_sec = normalized.cooldown_sec;
  return { ok: true, rule };
}

/** 归一化结果转 PUT 请求 body（snake_case，仅含可下发字段）。 */
export function rulePatchBody(rule: RuleDraftNormalized): Record<string, unknown> {
  const body: Record<string, unknown> = { severity: rule.severity };
  if (rule.threshold !== undefined) body.threshold = rule.threshold;
  if (rule.duration_sec !== undefined) body.duration_sec = rule.duration_sec;
  if (rule.cooldown_sec !== undefined) body.cooldown_sec = rule.cooldown_sec;
  return body;
}

// == 4. Webhook 提交表单构造 ================================================

/** Webhook 表单原始输入（编辑时 has_* 表示后端已存凭据）。 */
export interface WebhookDraftInput {
  name: string;
  kind: WebhookKind;
  url: string;
  email?: string;
  enabled: boolean;
  events: string[];
  secret: string;
  signing_secret: string;
  /** 编辑已有 Webhook 时后端脱敏视图的凭据标记 */
  has_secret: boolean;
  has_signing_secret: boolean;
}

export type WebhookBodyResult =
  | { ok: true; body: Record<string, unknown> }
  | { ok: false; error: string };

/** 校验 URL：必须可解析、协议为 http/https、主机名非空。 */
export function isValidWebhookUrl(raw: string): boolean {
  const s = raw.trim();
  if (!s) return false;
  try {
    const u = new URL(s);
    if (u.protocol !== "http:" && u.protocol !== "https:") return false;
    return u.hostname.length > 0;
  } catch {
    return false;
  }
}

/**
 * 构造 Webhook 保存请求 body（snake_case）。
 * - 新建（无 has_* 基线）或填写了 secret/signing_secret 才携带对应键；
 *   编辑时输入留空 => payload 完全省略该键（后端语义为不覆盖）。
 * - name 非空；url 必须为 http/https 且可解析。
 * - events 去空白、去空串。
 */
export function buildWebhookBody(input: WebhookDraftInput): WebhookBodyResult {
  const name = input.name.trim();
  if (!name) return { ok: false, error: "名称不能为空" };

  const url = input.url.trim();
  const email = input.email?.trim() ?? "";
  if (input.kind === "email" && !/^[^\s@]+@[^\s@]+$/.test(email)) {
    return { ok: false, error: "请输入有效的收件邮箱地址" };
  }
  if (input.kind !== "email" && !isValidWebhookUrl(url)) {
    return { ok: false, error: `URL 须为可解析的 http/https 地址：${input.url || "(空)"}` };
  }
  if (!WEBHOOK_KINDS.includes(input.kind)) {
    return { ok: false, error: `渠道类型非法：${input.kind}` };
  }

  const events = input.events.map((e) => e.trim()).filter((e) => e.length > 0);

  const body: Record<string, unknown> = {
    name,
    kind: input.kind,
    ...(input.kind === "email" ? { email } : { url }),
    enabled: input.enabled,
    events,
  };

  const secret = input.secret.trim();
  if (input.kind !== "email" && secret) body.secret = secret;
  const signingSecret = input.signing_secret.trim();
  if (input.kind !== "email" && signingSecret) body.signing_secret = signingSecret;

  return { ok: true, body };
}

// == 5. 展示辅助（纯函数，可测） ============================================

/** Unix 秒 -> 本地时间 HH:MM:SS（0/undefined 显示 "-"）。 */
export function formatUnixTime(unix?: number): string {
  if (!unix || unix <= 0) return "-";
  const d = new Date(unix * 1000);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

/** 相对时间简述（"3 分钟前" / "刚刚"），负数按 0 处理。 */
export function relativeTimeLabel(unix: number, nowUnix?: number): string {
  const now = nowUnix ?? Math.floor(Date.now() / 1000);
  const diff = Math.max(0, Math.floor(now - unix));
  if (diff < 60) return "刚刚";
  if (diff < 3600) return `${Math.floor(diff / 60)} 分钟前`;
  if (diff < 86400) return `${Math.floor(diff / 3600)} 小时前`;
  return `${Math.floor(diff / 86400)} 天前`;
}

/** 规则参数摘要（用于规则列表展示，如 "阈值 90 / 持续 300s / 冷却 600s"）。 */
export function ruleParamsSummary(rule: Pick<AlertRule, "threshold" | "duration_sec" | "cooldown_sec">): string {
  const parts: string[] = [];
  if (rule.threshold !== undefined) parts.push(`阈值 ${rule.threshold}`);
  if (rule.duration_sec !== undefined) parts.push(`持续 ${rule.duration_sec}s`);
  if (rule.cooldown_sec !== undefined) parts.push(`冷却 ${rule.cooldown_sec}s`);
  return parts.length ? parts.join(" / ") : "无参数";
}
