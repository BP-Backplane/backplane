import type {
  FirewallEngine,
  NetErrorKind,
  NetFirewallStatus,
  NetProbeMode,
  NetProbeRequest,
  PortBinding,
} from "../types/backplane";

// 重导出供消费方按同一模块路径引用引擎类型（类型层面无运行时开销）。
export type { FirewallEngine } from "../types/backplane";

// ---------------------------------------------------------------------------
// 网络诊断视图纯函数（T8 前端，Wave 2）。
//
// 与 Go 侧 pkg/protocol/netprobe.go 的 ValidateNetProbeRequest 对齐：
// 前端提前校验/收敛参数（同样的语义），Agent 侧仍会二次裁决——两边规则
// 不一致时以 Go 侧为准，这里只做「尽早给出中文错误提示」的体验层收敛。
// ---------------------------------------------------------------------------

export const NET_PROBE_TIMEOUT_MIN = 500;
export const NET_PROBE_TIMEOUT_MAX = 8000;
export const NET_PROBE_TIMEOUT_DEFAULT = 3000;
export const NET_PROBE_HOST_MAX_LEN = 253;

/** 探测模式元数据：标签、默认端口（undefined 表示该模式无端口概念或必填）。 */
export const NET_PROBE_MODES: Array<{
  id: NetProbeMode;
  label: string;
  hint: string;
  /** 显式端口是否必填 */
  portRequired: boolean;
  /** 缺省端口（http/https 的 scheme 默认） */
  defaultPort?: number;
}> = [
  { id: "dns", label: "DNS 解析", hint: "仅域名解析，不需要端口", portRequired: false },
  { id: "tcp", label: "TCP 连接", hint: "解析 + 端口连接，端口必填", portRequired: true },
  { id: "http", label: "HTTP 探测", hint: "TCP + HTTP 请求，默认 80", portRequired: false, defaultPort: 80 },
  { id: "https", label: "HTTPS 探测", hint: "TCP + TLS + HTTP，默认 443", portRequired: false, defaultPort: 443 },
];

// host 危险字符集：与 Go netProbeDangerChars 对齐的「任何出现即拒绝」集合。
// 差异说明：Go 侧 path 裁决实际只拒绝 `` ` $ ; | & `` 五个元字符（斜杠是路径分隔
// 符天然放行），因此 path 不能共用本集合，见 validateProbePath。
const HOST_DANGER_CHARS = new Set([
  ";", "|", "&", "$", "`", "'", "\"", "/", "\\", "<", ">", "(", ")", "{", "}",
  "[", "]", "*", "?", "!", "~", "#", "%", "^", " ", "\t", "\r", "\n",
]);

/** path 危险字符集：与 Go netProbeValidatePath 内联裁决逐字符对齐（仅五个 shell 元字符）。 */
export const PATH_DANGER_CHARS = new Set(["`", "$", ";", "|", "&"]);

/** 危险字符检测：返回第一个命中字符；无命中返回 null。host/path 共用入口、集合各自传入。 */
export function containsDangerChars(s: string, set: ReadonlySet<string>): string | null {
  for (const c of s) {
    if (set.has(c)) return c;
  }
  return null;
}

function hasControlOrSpace(s: string): boolean {
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c <= 0x20 || c === 0x7f) return true;
  }
  return false;
}

/**
 * 轻量 IPv4 校验（点分十进制 0..255，不强制禁前导零——与 Go net.ParseIP
 * 的严格性略有差异，但 Go 侧会二次裁决，这里只拦明显非法值）。
 */
function isIPv4(s: string): boolean {
  const parts = s.split(".");
  if (parts.length !== 4) return false;
  for (const p of parts) {
    if (!/^\d{1,3}$/.test(p)) return false;
    if (Number(p) > 255) return false;
  }
  return true;
}

/**
 * 轻量 IPv6 校验：仅覆盖常见字面量（允许 1 处 "::" 压缩、1..8 组 16 进制、
 * 末尾可选内嵌 IPv4）。校验目的只是前端预检，最终以 Go 侧为准。
 */
function isIPv6(s: string): boolean {
  // 剥内嵌 IPv4 尾段（如 ::ffff:192.0.2.1）
  let body = s;
  const lastColon = body.lastIndexOf(":");
  if (lastColon >= 0 && body.slice(lastColon + 1).includes(".")) {
    const v4 = body.slice(lastColon + 1);
    if (!isIPv4(v4)) return false;
    body = body.slice(0, lastColon + 1) + "0:0";
  }
  const doubleColonParts = body.split("::");
  if (doubleColonParts.length > 2) return false;
  const groupRe = /^[0-9a-fA-F]{1,4}$/;
  const checkGroups = (seg: string, allowEmpty: boolean): boolean => {
    if (seg === "") return allowEmpty;
    const groups = seg.split(":");
    return groups.length <= 8 && groups.every((g) => groupRe.test(g));
  };
  if (doubleColonParts.length === 2) {
    return checkGroups(doubleColonParts[0], true) && checkGroups(doubleColonParts[1], true);
  }
  return checkGroups(body, false);
}

/** host 预检：拒绝空白/危险字符，接受裸 IP、[IPv6] 与 RFC1123 域名字符集。 */
export function validateProbeHost(raw: string): string | null {
  const h = raw.trim();
  if (!h) return "探测目标 host 不能为空";
  if (h.length > NET_PROBE_HOST_MAX_LEN) return `host 长度超过上限 ${NET_PROBE_HOST_MAX_LEN}`;
  // IPv6 字面量允许 "[2001:db8::1]" 形式：方括号成对合法，先剥括号再跑字符集校验
  //（对齐 Go 侧「剥括号前仍需检查危险字符」的裁决）。
  let h2 = h;
  if (h2.startsWith("[")) {
    if (!h2.endsWith("]") || h2.slice(1, -1).includes("[")) {
      return "IPv6 字面量必须为 [地址] 形式";
    }
    h2 = h2.slice(1, -1);
    if (hasControlOrSpace(h2)) return "host 含空白或控制字符";
    const bracketHit = containsDangerChars(h2, HOST_DANGER_CHARS);
    if (bracketHit) return `host 含危险字符 "${bracketHit}"`;
    if (!isIPv6(h2)) return "括号内不是合法 IPv6 地址";
    return null;
  }
  if (hasControlOrSpace(h2)) return "host 含空白或控制字符";
  const hostHit = containsDangerChars(h2, HOST_DANGER_CHARS);
  if (hostHit) return `host 含危险字符 "${hostHit}"`;
  if (isIPv4(h2) || isIPv6(h2)) return null;
  // RFC1123 域名字符集：标签 [a-zA-Z0-9-]、不以 - 开头/结尾、至少两段、TLD 含字母
  const labels = h2.split(".");
  if (labels.length < 2) return "host 必须是合法域名（含点分）或 IP 地址";
  for (const lb of labels) {
    if (lb.length === 0 || lb.length > 63) return "host 标签长度非法";
    if (lb.startsWith("-") || lb.endsWith("-")) return "host 标签不能以 - 开头或结尾";
    if (!/^[a-zA-Z0-9-]+$/.test(lb)) return "host 含非法域名字符";
  }
  if (!/[a-zA-Z]/.test(labels[labels.length - 1])) return "host 顶级域名非法";
  return null;
}

/**
 * path 预检（仅 http/https）：默认 "/"、必须 "/" 开头、拒绝空白与危险字符及 ".." 段。
 * 危险字符集与 Go netProbeValidatePath 逐字符对齐：前导 "/" 放行，其余部分只拒
 * `` ` $ ; | & ``（Go 未把 <>(){}[] 等纳入 path 集合，此处不得自行加严）。
 */
export function validateProbePath(raw: string | undefined): string | null {
  const p = (raw ?? "").trim();
  if (!p || p === "/") return null; // 空视为默认 "/"
  if (!p.startsWith("/")) return "path 必须以 / 开头";
  const rest = p.slice(1);
  if (rest === "") return null;
  if (rest.includes("\\")) return "path 含反斜杠";
  if (hasControlOrSpace(rest)) return "path 含空白或控制字符";
  const hit = containsDangerChars(rest, PATH_DANGER_CHARS);
  if (hit) return `path 含危险字符 "${hit}"`;
  if (rest.split("/").includes("..")) return "path 含非法目录穿越段 ..";
  return null;
}

/** timeout_ms clamp：空/0 → 默认 3000；越界收敛 500..8000（对齐 Go 侧）。 */
export function clampTimeoutMs(raw: number | undefined | null): number {
  const t = Math.floor(Number(raw ?? 0) || 0);
  if (t <= 0) return NET_PROBE_TIMEOUT_DEFAULT;
  if (t < NET_PROBE_TIMEOUT_MIN) return NET_PROBE_TIMEOUT_MIN;
  if (t > NET_PROBE_TIMEOUT_MAX) return NET_PROBE_TIMEOUT_MAX;
  return t;
}

/** buildProbeParams 的返回形态。 */
export type BuildProbeResult =
  | { ok: false; error: string }
  | { ok: true; params: NetProbeRequest };

/**
 * 校验并构造 net_probe 的 params（与 Go ValidateNetProbeRequest 同语义）：
 *   - dns 模式忽略端口；tcp 必填正整数端口 1..65535；
 *   - http/https 选填端口，缺省补 80/443；
 *   - timeout_ms clamp 500..8000；path 默认 "/"。
 * portRaw 接受用户输入框的字符串（空串 = 未填）。
 */
export function buildProbeParams(input: {
  mode: NetProbeMode;
  hostRaw: string;
  portRaw?: string | number | null;
  timeoutRaw?: string | number | null;
  pathRaw?: string | null;
}): BuildProbeResult {
  const hostErr = validateProbeHost(input.hostRaw);
  if (hostErr) return { ok: false, error: hostErr };

  const mode = NET_PROBE_MODES.find((m) => m.id === input.mode);
  if (!mode) return { ok: false, error: `非法的探测模式 ${String(input.mode)}` };

  const portRaw = input.portRaw;
  const portStr = portRaw === null || portRaw === undefined ? "" : String(portRaw).trim();
  // timeoutRaw 非空但不可解析为有限数时直接报错（不静默回落默认值）；
  // clampTimeoutMs 自身保持纯函数收敛语义（NaN→3000）不变。
  const timeoutRawStr =
    input.timeoutRaw === undefined || input.timeoutRaw === null ? "" : String(input.timeoutRaw).trim();
  if (timeoutRawStr !== "" && !Number.isFinite(Number(timeoutRawStr))) {
    return { ok: false, error: `超时必须是数字（ms，收到 "${timeoutRawStr}"）` };
  }
  let port = 0;
  if (portStr !== "") {
    if (!/^\d+$/.test(portStr)) {
      return { ok: false, error: `端口必须是正整数（收到 "${portStr}"）` };
    }
    port = Number(portStr);
    if (port < 1 || port > 65535) {
      return { ok: false, error: `端口越界（合法范围 1..65535，收到 ${port}）` };
    }
  }

  const params: NetProbeRequest = {
    host: input.hostRaw.trim().toLowerCase(),
    mode: input.mode,
    timeout_ms: clampTimeoutMs(
      timeoutRawStr === "" ? undefined : Number(timeoutRawStr)
    ),
  };
  // IPv6 "[addr]" 形式剥括号（host 规整化对齐 Go 侧）
  if (params.host.startsWith("[") && params.host.endsWith("]")) {
    params.host = params.host.slice(1, -1);
  }

  switch (input.mode) {
    case "dns": {
      // dns 模式忽略端口（对齐 Go：显式端口越界仍拒绝；合法端口不下发）
      if (portStr !== "" && (port < 1 || port > 65535)) {
        return { ok: false, error: `非法的端口 ${port}（合法范围 1..65535）` };
      }
      break;
    }
    case "tcp":
      if (port < 1 || port > 65535) {
        return { ok: false, error: `TCP 模式必须显式指定端口（1..65535，收到 ${portStr || "(空)"}）` };
      }
      params.port = port;
      break;
    default: {
      // http / https：缺省按 scheme 补默认端口
      if (port < 1) params.port = mode.defaultPort ?? 80;
      else params.port = port;
      const pathErr = validateProbePath(input.pathRaw ?? undefined);
      if (pathErr) return { ok: false, error: pathErr };
      const p = (input.pathRaw ?? "").trim();
      params.path = p || "/";
      break;
    }
  }
  return { ok: true, params };
}

// ---------------------------------------------------------------------------
// error_kind 徽章（参照 kernelLogs.ts 的 levelBadgeText/levelBadgeTone 风格）
// ---------------------------------------------------------------------------

const ERROR_KIND_LABELS: Record<NetErrorKind, string> = {
  dns: "DNS 解析失败",
  timeout: "连接超时",
  refused: "连接被拒绝",
  tls: "TLS/证书失败",
  http: "HTTP 响应异常",
  invalid: "参数非法",
  other: "未知错误",
};

export const NET_ERROR_KINDS: NetErrorKind[] = ["dns", "timeout", "refused", "tls", "http", "invalid", "other"];

/** error_kind 中文短标签；未知/缺省回落 "other"。 */
export function netErrorKindText(kind?: string | null): string {
  const k = (kind ?? "").toLowerCase().trim() as NetErrorKind;
  return ERROR_KIND_LABELS[k] ?? ERROR_KIND_LABELS.other;
}

/** error_kind 徽章 Tailwind 配色。 */
export function netErrorKindTone(kind?: string | null): string {
  switch ((kind ?? "").toLowerCase().trim() as NetErrorKind) {
    case "dns":
      return "border-sky-500/40 bg-sky-500/15 text-sky-300";
    case "timeout":
      return "border-amber-500/40 bg-amber-500/15 text-amber-300";
    case "refused":
      return "border-rose-500/40 bg-rose-500/15 text-rose-300";
    case "tls":
      return "border-orange-500/40 bg-orange-500/15 text-orange-300";
    case "http":
      return "border-red-500/40 bg-red-500/15 text-red-300";
    case "invalid":
      return "border-zinc-600 bg-zinc-800/70 text-zinc-300";
    default:
      return "border-zinc-700 bg-zinc-800/60 text-zinc-400";
  }
}

/** HTTP 状态码徽章配色（2xx 绿 / 3xx 蓝 / 4xx 琥珀 / 5xx 红）。 */
export function httpStatusTone(status?: number | null): string {
  const s = status ?? 0;
  if (s >= 200 && s < 300) return "border-emerald-500/40 bg-emerald-500/15 text-emerald-300";
  if (s >= 300 && s < 400) return "border-sky-500/40 bg-sky-500/15 text-sky-300";
  if (s >= 400 && s < 500) return "border-amber-500/40 bg-amber-500/15 text-amber-300";
  if (s >= 500) return "border-rose-500/40 bg-rose-500/15 text-rose-300";
  return "border-zinc-700 bg-zinc-800/60 text-zinc-400";
}

// ---------------------------------------------------------------------------
// 防火墙引擎三态与端口表工具
// ---------------------------------------------------------------------------

/** 引擎启用三态："on" 已启用 / "off" 已禁用 / "unknown" 未知（enabled===undefined）。 */
export type FirewallEngineState = "on" | "off" | "unknown";

export function firewallEngineState(engine: Pick<FirewallEngine, "available" | "enabled">): FirewallEngineState {
  // available=false 时 enabled 无意义，一律按未知展示（未安装/无权限判断）。
  if (!engine.available || engine.enabled === undefined) return "unknown";
  return engine.enabled ? "on" : "off";
}

/** 三态中文标签。 */
export function firewallEngineStateText(state: FirewallEngineState): string {
  switch (state) {
    case "on":
      return "已启用";
    case "off":
      return "已禁用";
    default:
      return "未知";
  }
}

/** 三态徽章/卡片 Tailwind 配色（未知 = 灰色，必须区别于禁用）。 */
export function firewallEngineStateTone(state: FirewallEngineState): string {
  switch (state) {
    case "on":
      return "border-emerald-500/40 bg-emerald-500/10 text-emerald-300";
    case "off":
      return "border-amber-500/40 bg-amber-500/10 text-amber-300";
    default:
      return "border-zinc-700 bg-zinc-800/40 text-zinc-400";
  }
}

/** 监听端口来源徒标：本次采集 / 心跳拓扑。 */
export type SourceKind = "collect" | "heartbeat";

/**
 * 监听端口筛选 + 排序：关键字匹配 port/address/process（大小写不敏感，空关键字
 * 全放行），默认按 port 升序、同 port 按 address 字典序保证稳定。
 */
export function filterAndSortPorts(ports: PortBinding[], keyword: string): PortBinding[] {
  const q = keyword.trim().toLowerCase();
  const filtered = ports.filter((p) => {
    if (!q) return true;
    return (
      String(p.port).includes(q) ||
      (p.address ?? "").toLowerCase().includes(q) ||
      (p.process ?? "").toLowerCase().includes(q)
    );
  });
  // 显式索引排序，避免 locale 差异导致的同端口顺序不稳定
  return filtered
    .slice()
    .sort((a, b) => (a.port - b.port) || (a.address < b.address ? -1 : a.address > b.address ? 1 : 0));
}

/** 防火墙快照的引擎统计摘要（已启用/已禁用/未知 + 可用引擎数）。 */
export function firewallEngineSummary(status: NetFirewallStatus): {
  on: number;
  off: number;
  unknown: number;
  total: number;
} {
  const engines = Array.isArray(status.engines) ? status.engines : [];
  const summary = { on: 0, off: 0, unknown: 0, total: engines.length };
  for (const e of engines) {
    summary[firewallEngineState(e)]++;
  }
  return summary;
}

/** TLS 证书到期剩余天数的友好文案（对称 floor：剩余/已过不足 1 天分别归 0 天 / 1 天前）。 */
export function formatTlsExpiry(expiryUnix?: number | null): string | null {
  if (!expiryUnix || expiryUnix <= 0) return null;
  const days = Math.floor((expiryUnix * 1000 - Date.now()) / 86400000);
  const date = new Date(expiryUnix * 1000).toLocaleDateString([], { hour12: false });
  if (days < 0) return `证书已于 ${date} 过期（${-days} 天前）`;
  return `证书 ${date} 到期（剩 ${days} 天）`;
}
