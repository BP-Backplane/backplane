import type { WebSvcKind, WebSvcMetric, WebSvcStatus, WebSvcTargetConfig, WebSvcTargetView } from "../types/backplane";
import { formatBytes } from "./thermal";

// ============================================================================
// Web 服务监控视图纯函数（状态/来源徽标映射、凭据脱敏表单构造、
// 不可用原因可读文案、分类型核心指标提取）。
// 对接冻结契约 pkg/protocol/webservices.go，类型定义见 types/backplane.ts。
// ============================================================================

export type WebSvcKindFilter = "all" | WebSvcKind;

export const WEBSVC_KIND_FILTERS: Array<{ id: WebSvcKindFilter; label: string }> = [
  { id: "all", label: "全部" },
  { id: "nginx", label: "Nginx" },
  { id: "apache", label: "Apache" },
  { id: "php-fpm", label: "PHP-FPM" },
  { id: "mysql", label: "MySQL" },
  { id: "tomcat", label: "Tomcat" },
];

export const WEBSVC_KIND_LABELS: Record<WebSvcKind, string> = {
  nginx: "Nginx",
  apache: "Apache",
  "php-fpm": "PHP-FPM",
  mysql: "MySQL",
  tomcat: "Tomcat",
};

export function normalizeWebSvcKindFilter(value: string): WebSvcKindFilter {
  return WEBSVC_KIND_FILTERS.some((f) => f.id === value) ? (value as WebSvcKindFilter) : "all";
}

export function normalizeWebSvcKind(value: string): WebSvcKind | null {
  switch (value) {
    case "nginx":
    case "apache":
    case "php-fpm":
    case "mysql":
    case "tomcat":
      return value;
    default:
      return null;
  }
}

// ----------------------------------------------------------------------------
// 状态徽标
// ----------------------------------------------------------------------------

export interface BadgeMeta {
  label: string;
  cls: string;
}

export function webSvcStatusBadge(status: WebSvcStatus | string): BadgeMeta {
  switch (status) {
    case "healthy":
      return { label: "healthy", cls: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300" };
    case "degraded":
      return { label: "degraded", cls: "border-amber-500/40 bg-amber-500/15 text-amber-300" };
    case "down":
      return { label: "down", cls: "border-red-500/40 bg-red-500/15 text-red-300" };
    case "partial":
      return { label: "partial", cls: "border-sky-500/40 bg-sky-500/15 text-sky-300" };
    default:
      return { label: status || "unknown", cls: "border-zinc-700 bg-zinc-800/70 text-zinc-400" };
  }
}

// status_source 探测来源 → 可读标签 + 徽标配色
const STATUS_SOURCE_LABELS: Record<string, { label: string; cls: string }> = {
  stub_status: { label: "stub_status", cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300" },
  mod_status: { label: "mod_status", cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300" },
  status_page: { label: "status_page", cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300" },
  jmx: { label: "jmx", cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300" },
  mysqladmin: { label: "mysqladmin", cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300" },
  status_socket: { label: "status_socket", cls: "border-sky-500/30 bg-sky-500/10 text-sky-300" },
  process_probe: { label: "进程探测", cls: "border-zinc-700 bg-zinc-800/70 text-zinc-300" },
  unavailable: { label: "不可用", cls: "border-red-500/30 bg-red-500/10 text-red-300" },
};

export function webSvcStatusSourceBadge(statusSource: string): BadgeMeta {
  const known = STATUS_SOURCE_LABELS[statusSource];
  if (known) return known;
  return {
    label: statusSource || "unknown",
    cls: "border-zinc-700 bg-zinc-800/70 text-zinc-400",
  };
}

// ----------------------------------------------------------------------------
// 不可用原因可读文案
// ----------------------------------------------------------------------------

export function webservicesUnavailableHint(reason?: string): string | null {
  if (!reason || reason.trim() === "") return null;
  const r = reason.trim().toLowerCase();

  if (r.includes("credential") || r.includes("password") || r.includes("auth") || r.includes("凭据")) {
    return "尚未配置只读凭据，当前仅展示进程/端口探测数据。可在「目标与凭据」中填写状态端点或 socket 路径以启用深度监控。";
  }
  if (r.includes("timeout") || r.includes("timed out") || r.includes("超时")) {
    return "状态探测超时：状态端点或 socket 未在时限内响应，可检查目标地址、防火墙与监听状态。";
  }
  if (r.includes("connect") || r.includes("refused") || r.includes("dial")) {
    return "无法连接状态端点：目标端口/地址未监听或不可达，请确认服务已启动且网络可达。";
  }
  if (r.includes("403") || r.includes("forbidden") || r.includes("denied") || r.includes("拒绝")) {
    return "状态端点访问被拒绝（403）：请检查状态页访问白名单（如 stub_status allow/deny 或 MySQL 账号权限）。";
  }
  // 注意：404 与"服务未找到"必须分开，且"服务未找到"要先于 404 分支判断（
  // "service not found" 同时包含 "not found"，先去重避免分支顺序产生死代码）
  if (
    r.includes("target not found") ||
    r.includes("service not found") ||
    r.includes("no such process") ||
    r.includes("no such") ||
    r.includes("未找到") ||
    r.includes("missing")
  ) {
    return "未找到目标服务：进程/端口探测未命中，请确认服务正在运行或手动补充目标配置。";
  }
  if (r.includes("404") || r.includes("不存在")) {
    return "状态端点不存在（404）：可能未启用 status 模块，请核对 URL 路径或开启 ngx_http_stub_status_module / mod_status。";
  }
  if (r.includes("parse") || r.includes("invalid") || r.includes("解析")) {
    return "状态输出解析失败：端点返回内容与预期格式不符，请确认返回的是标准状态页文本。";
  }
  if (r.includes("unsupported") || r.includes("not supported") || r.includes("不支持")) {
    return "当前平台/版本不支持该深度探测方式，仅展示进程级指标。";
  }
  // 未识别的原因：原样透出，避免信息丢失
  return reason.trim();
}

// ----------------------------------------------------------------------------
// 凭据脱敏表单构造（密码只写不回显：留空即不覆盖）
// ----------------------------------------------------------------------------

export interface WebSvcTargetFormInput {
  id: string;
  kind: WebSvcKind;
  name: string;
  status_url: string;
  socket_path: string;
  host: string;
  port: string;
  username: string;
  password: string;
  api_key: string;
  enabled: boolean;
}

export function emptyWebSvcTargetForm(): WebSvcTargetFormInput {
  return {
    id: "",
    kind: "nginx",
    name: "",
    status_url: "",
    socket_path: "",
    host: "",
    port: "",
    username: "",
    password: "",
    api_key: "",
    enabled: true,
  };
}

export function webSvcTargetViewToForm(view: WebSvcTargetView): WebSvcTargetFormInput {
  return {
    // WebSvcTargetView 对 password 与 api_key 均为 write-only 语义：
    // 表单初始值恒为空（留空 = 保留服务端已存值），永不回填/回显明文。
    id: view.id,
    kind: view.kind,
    name: view.name,
    status_url: view.status_url ?? "",
    socket_path: view.socket_path ?? "",
    host: view.host ?? "",
    port: view.port ? String(view.port) : "",
    username: view.username ?? "",
    password: "",
    api_key: "",
    enabled: view.enabled,
  };
}

/**
 * 构造 PUT /api/v1/nodes/{id}/webservices-targets 请求体。
 * 规则：
 * - 所有字段去除首尾空白，空字符串不写入（Go omitempty 语义）；
 * - password 留空时完全省略（服务端据此判定「不覆盖已存密码」）；
 * - port 解析失败或 <= 0 时省略。
 */
export function buildWebSvcTargetPayload(nodeId: string, form: WebSvcTargetFormInput): WebSvcTargetConfig {
  const payload: WebSvcTargetConfig = {
    id: form.id.trim(),
    node_id: nodeId,
    kind: form.kind,
    name: form.name.trim(),
    enabled: form.enabled,
  };
  const url = form.status_url.trim();
  if (url) payload.status_url = url;
  const socket = form.socket_path.trim();
  if (socket) payload.socket_path = socket;
  const host = form.host.trim();
  if (host) payload.host = host;
  const portNum = Number.parseInt(form.port.trim(), 10);
  if (Number.isFinite(portNum) && portNum > 0 && portNum <= 65535) payload.port = portNum;
  const user = form.username.trim();
  if (user) payload.username = user;
  const pwd = form.password; // 密码原样传输，不做 trim；空串 = 不覆盖已存密码
  if (pwd) payload.password = pwd;
  const apiKey = form.api_key.trim();
  if (apiKey) payload.api_key = apiKey;
  return payload;
}

/** 表单前置校验：至少要有名称与至少一种探测方式（status_url / socket_path / host） */
export function validateWebSvcTargetForm(form: WebSvcTargetFormInput): string | null {
  if (!form.name.trim()) return "请填写目标名称";
  if (!form.status_url.trim() && !form.socket_path.trim() && !form.host.trim()) {
    return "至少填写一项探测方式：status_url、socket_path 或 host";
  }
  if (form.port.trim()) {
    const p = Number.parseInt(form.port.trim(), 10);
    if (!Number.isFinite(p) || p <= 0 || p > 65535) return "端口需为 1-65535 之间的整数";
  }
  return null;
}

// ----------------------------------------------------------------------------
// 分类型核心指标提取
// ----------------------------------------------------------------------------

export interface WebSvcCoreMetric {
  key: string;
  label: string;
  value: string;
  /** 可选 0-100 进度条（连接使用率等） */
  pct?: number;
  /** 高亮语气 */
  tone?: "warn" | "bad";
}

const WEBSVC_METRIC_ORDER: WebSvcKind[] = ["nginx", "apache", "php-fpm", "mysql", "tomcat"];

export function orderedWebSvcKinds(): WebSvcKind[] {
  return WEBSVC_METRIC_ORDER;
}

function pctOrDash(v: number): string {
  return Number.isFinite(v) ? `${v.toFixed(1)}%` : "-";
}

/** 提取单个 WebSvcMetric 的分类型差异化核心指标列表 */
export function coreWebSvcMetrics(m: WebSvcMetric): WebSvcCoreMetric[] {
  const out: WebSvcCoreMetric[] = [];
  switch (m.kind) {
    case "nginx":
      out.push({ key: "active_conns", label: "Active 连接", value: String(m.active_conns) });
      out.push({
        key: "conn_detail",
        label: "Reading / Writing / Waiting",
        value: `${m.reading} / ${m.writing} / ${m.waiting}`,
        tone: m.waiting > 0 ? "warn" : undefined,
      });
      out.push({
        key: "rps",
        label: "请求速率",
        value: `${m.requests_per_sec.toFixed(1)} req/s`,
      });
      break;
    case "apache":
      out.push({
        key: "workers",
        label: "Busy / Idle workers",
        value: `${m.busy_workers} / ${m.idle_workers}`,
        tone: m.busy_workers > 0 && m.idle_workers === 0 ? "warn" : undefined,
      });
      out.push({
        key: "rps",
        label: "请求速率",
        value: `${m.requests_per_sec.toFixed(1)} req/s`,
      });
      out.push({ key: "active_conns", label: "Active 连接", value: String(m.active_conns) });
      break;
    case "php-fpm":
      out.push({
        key: "listen_queue",
        label: "Listen Queue",
        value: String(m.listen_queue),
        tone: m.listen_queue > 0 ? "warn" : undefined,
      });
      out.push({
        key: "max_children",
        label: "Max Children",
        value: m.max_children_reached ? "已达上限" : "未达到",
        tone: m.max_children_reached ? "bad" : undefined,
      });
      out.push({ key: "workers", label: "Workers", value: String(m.worker_count) });
      break;
    case "mysql": {
      const usage = m.connection_usage_pct;
      out.push({ key: "threads_running", label: "Threads Running", value: String(m.threads_running) });
      out.push({
        key: "conns",
        label: "活跃 / 最大连接",
        value: `${m.active_conns} / ${m.max_connections || "-"}`,
        pct: usage,
        tone: usage >= 85 ? "bad" : usage >= 60 ? "warn" : undefined,
      });
      out.push({ key: "usage", label: "连接使用率", value: pctOrDash(usage) });
      out.push({
        key: "slow_queries",
        label: "慢查询累计",
        value: String(m.slow_queries),
        tone: m.slow_queries > 0 ? "warn" : undefined,
      });
      out.push({
        key: "bp_hit",
        label: "Buffer Pool 命中率",
        value: m.buffer_pool_hit_pct > 0 ? pctOrDash(m.buffer_pool_hit_pct) : "-",
        tone: m.buffer_pool_hit_pct > 0 && m.buffer_pool_hit_pct < 95 ? "warn" : undefined,
      });
      break;
    }
    case "tomcat":
      out.push({ key: "threads", label: "工作线程", value: String(m.threads) });
      out.push({ key: "active_conns", label: "Active 连接", value: String(m.active_conns) });
      out.push({ key: "rss", label: "常驻内存", value: formatBytes(m.rss_bytes) });
      break;
    default:
      break;
  }
  return out;
}

/** 通用附带指标（所有类型统一展示）：worker_count / rss_bytes / open_fds */
export function commonWebSvcMetrics(m: WebSvcMetric): WebSvcCoreMetric[] {
  return [
    { key: "worker_count", label: "Workers", value: String(m.worker_count) },
    { key: "rss_bytes", label: "RSS", value: formatBytes(m.rss_bytes) },
    { key: "open_fds", label: "Open FDs", value: String(m.open_fds) },
  ];
}

// ----------------------------------------------------------------------------
// 指标合并与按类型分组
// ----------------------------------------------------------------------------

/**
 * 将 discoveries 与 metrics 按 id 合并为展示行：
 * 有 metric 的行用真实状态；没有 metric 的 discovery 生成占位行（partial）。
 */
export interface WebSvcDisplayRow {
  id: string;
  kind: WebSvcKind;
  name: string;
  discovery?: {
    unit_name?: string;
    pids: number[];
    listen_ports: number[];
    endpoints: string[];
    config_path?: string;
    has_credentials: boolean;
  };
  metric?: WebSvcMetric;
  status: WebSvcStatus;
  hasMetric: boolean;
}

export function mergeWebSvcRows(
  discoveries: Array<{
    id: string;
    kind: WebSvcKind;
    name: string;
    unit_name?: string;
    pids: number[];
    listen_ports: number[];
    endpoints: string[];
    config_path?: string;
    has_credentials: boolean;
  }>,
  metrics: WebSvcMetric[]
): WebSvcDisplayRow[] {
  const metricById = new Map<string, WebSvcMetric>();
  for (const m of metrics) metricById.set(m.id, m);
  const rows: WebSvcDisplayRow[] = [];
  const seen = new Set<string>();
  for (const d of discoveries) {
    seen.add(d.id);
    const metric = metricById.get(d.id);
    rows.push({
      id: d.id,
      kind: d.kind,
      name: d.name,
      discovery: {
        unit_name: d.unit_name,
        pids: d.pids,
        listen_ports: d.listen_ports,
        endpoints: d.endpoints,
        config_path: d.config_path,
        has_credentials: d.has_credentials,
      },
      metric,
      status: metric?.status ?? "partial",
      hasMetric: !!metric,
    });
    metricById.delete(d.id);
  }
  // 仅有 metric 无 discovery（如已删除的自动发现但保留的自定义目标）也保留展示
  for (const [id, metric] of metricById) {
    rows.push({
      id,
      kind: metric.kind,
      name: metric.name,
      metric,
      status: metric.status,
      hasMetric: true,
    });
  }
  return rows.sort((a, b) => {
    const ka = WEBSVC_METRIC_ORDER.indexOf(a.kind);
    const kb = WEBSVC_METRIC_ORDER.indexOf(b.kind);
    return (ka === -1 ? 99 : ka) - (kb === -1 ? 99 : kb) || a.name.localeCompare(b.name);
  });
}

export function filterWebSvcRowsByKind(rows: WebSvcDisplayRow[], filter: WebSvcKindFilter): WebSvcDisplayRow[] {
  if (filter === "all") return rows;
  return rows.filter((r) => r.kind === filter);
}

export function webSvcRowsStatusSummary(rows: WebSvcDisplayRow[]): {
  healthy: number;
  degraded: number;
  down: number;
  partial: number;
} {
  const sum = { healthy: 0, degraded: 0, down: 0, partial: 0 };
  for (const r of rows) sum[r.status]++;
  return sum;
}

// ----------------------------------------------------------------------------
// 采集时间格式化
// ----------------------------------------------------------------------------

export function formatCollectedAt(unix?: number, now: number = Date.now()): string {
  if (!unix || unix <= 0) return "尚未采集";
  const diffSec = Math.max(0, Math.round(now / 1000 - unix));
  if (diffSec < 5) return "刚刚更新";
  if (diffSec < 60) return `${diffSec} 秒前`;
  const min = Math.floor(diffSec / 60);
  if (min < 60) return `${min} 分钟前`;
  const hrs = Math.floor(min / 60);
  if (hrs < 24) return `${hrs} 小时前`;
  return new Date(unix * 1000).toLocaleString([], { hour12: false });
}