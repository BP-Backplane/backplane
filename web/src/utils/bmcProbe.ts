import type {
  BmcBatchProbeItem,
  BmcBatchProbeResponse,
  BmcErrorKind,
  BmcOperationInspect,
  BmcOperationVerificationStatus,
  BmcPowerOperation,
} from "../types/backplane";

/**
 * BMC 批量探测辅助纯函数。
 * 与 Master 侧契约对齐：POST /api/v1/bmc/probe-batch 单批最多 64 个 IP
 * （internal/master/server.go MaxBatchProbeIPs），超出需前端分批调用。
 */
export const BMC_BATCH_PROBE_MAX_IPS = 64;

/** 失败原因分类的中文标签与徽标着色（timeout/auth/unreachable/tls/other 各自不同色）。 */
export const BMC_ERROR_KIND_META: Record<
  BmcErrorKind,
  { label: string; hint: string; badge: string }
> = {
  timeout: {
    label: "超时",
    hint: "BMC 响应过慢，可适当重试",
    badge: "border-amber-500/40 bg-amber-500/15 text-amber-300",
  },
  auth: {
    label: "认证失败",
    hint: "检查凭据（401/403）：请核对只读用户名密码后重新保存凭证",
    badge: "border-rose-500/40 bg-rose-500/15 text-rose-300",
  },
  unreachable: {
    label: "不可达",
    hint: "网络不可达或端口未开放（refused / no route / dial i/o timeout），请检查 BMC 网络连通性",
    badge: "border-orange-500/40 bg-orange-500/15 text-orange-300",
  },
  tls: {
    label: "TLS 异常",
    hint: "证书校验失败，请检查 BMC 证书链或改用 http 访问",
    badge: "border-violet-500/40 bg-violet-500/15 text-violet-300",
  },
  other: {
    label: "未知错误",
    hint: "探测失败，请查看错误详情",
    badge: "border-zinc-600 bg-zinc-800 text-zinc-300",
  },
};

/** 归一化 error_kind：未知/缺省一律按 other 处理，保证 UI 侧可直接查表。 */
export function normalizeErrorKind(kind: string | undefined): BmcErrorKind {
  return kind === "timeout" || kind === "auth" || kind === "unreachable" || kind === "tls" || kind === "other"
    ? kind
    : "other";
}

/** 将 IP 列表按每批 ≤ maxSize 分片，并去除空白与重复项（与后端去重语义一致）。 */
export function chunkIps(ips: string[], maxSize: number = BMC_BATCH_PROBE_MAX_IPS): string[][] {
  const seen = new Set<string>();
  const batches: string[][] = [];
  let current: string[] = [];
  for (const raw of ips) {
    const ip = raw.trim();
    if (!ip || seen.has(ip)) continue;
    seen.add(ip);
    current.push(ip);
    if (current.length === maxSize) {
      batches.push(current);
      current = [];
    }
  }
  if (current.length > 0) batches.push(current);
  return batches;
}

/** 把逐批返回的结果聚合成 ip -> item 的查找表；同 IP 多批（理论不会发生）时保留首个失败结果。 */
export function buildProbeResultMap(
  batches: BmcBatchProbeItem[][]
): Record<string, BmcBatchProbeItem> {
  const map: Record<string, BmcBatchProbeItem> = {};
  for (const batch of batches) {
    for (const item of batch) {
      const existing = map[item.ip];
      if (!existing || (!existing.ok && item.ok)) {
        map[item.ip] = item;
      }
    }
  }
  return map;
}

/** 单批失败时构造一个本地 item（error_kind 记为 other，由 UI 提示按网络错误处理）。 */
export function failedBatchItems(ips: string[], message: string): BmcBatchProbeItem[] {
  return ips.map((ip) => ({
    ip,
    ok: false,
    error: message,
    error_kind: "other",
    elapsed_ms: 0,
  }));
}

/**
 * 单批探测请求（POST /api/v1/bmc/probe-batch 的薄封装），返回该批 results。
 * 目前仅被 bmcProbe.test.ts 契约回归使用：BmcManagerView 组件内为展示逐批进度
 * 直接调 fetch（需同步 setState 进度回调），勿因“无组件引用”误删本函数。
 * HTTP/网络错误时抛出，由调用方转换为失败批次。
 */
export async function requestProbeBatch(ips: string[]): Promise<BmcBatchProbeItem[]> {
  const resp = await fetch("/api/v1/bmc/probe-batch", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ips }),
  });
  const json = (await resp.json().catch(() => ({})) as Partial<BmcBatchProbeResponse> & { error?: string });
  if (!resp.ok) {
    throw new Error(json.error || `HTTP ${resp.status}`);
  }
  return json.results ?? [];
}

/** 格式化耗时毫秒数：<1000 显示 ms，否则保留一位小数的 s。 */
export function formatElapsedMs(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) return "-";
  if (ms < 1000) return `${Math.round(ms)}ms`;
  return `${(ms / 1000).toFixed(1)}s`;
}

/**
 * 危险电源操作（off/cycle）清单：必须经二次确认弹窗且后端要求 confirm:true。
 * on 为安全操作，可直接下发。
 */
export const BMC_DANGEROUS_OPERATIONS: readonly BmcPowerOperation[] = ["off", "cycle"];

/** 是否为危险操作（需 confirm 门槛）。 */
export function isDangerousPowerOperation(op: BmcPowerOperation): boolean {
  return BMC_DANGEROUS_OPERATIONS.includes(op);
}

/** 归一化电源操作文本，非法值回退 null（UI 可直接禁用提交）。 */
export function normalizePowerOperation(op: string | undefined): BmcPowerOperation | null {
  return op === "on" || op === "off" || op === "cycle" ? op : null;
}

/** POST /api/v1/bmc/power 响应体（成功与失败均由 Master 返回 JSON error 字段）。 */
interface BmcPowerResponse {
  ok?: boolean;
  via_node?: string;
  output?: string;
  data?: Record<string, unknown>;
  error?: string;
  operation_id?: string;
  dispatch_status?: string;
  verification_status?: BmcOperationVerificationStatus;
}

/**
 * 下发 BMC 电源指令：POST /api/v1/bmc/power。
 * off/cycle 自动附加 confirm:true（调用方已负责二次确认）。
 * HTTP 非 2xx 时抛出携带后端 error 文案的 Error。
 */
export async function requestBmcPower(
  targetIp: string,
  operation: BmcPowerOperation,
  confirm = true
): Promise<BmcPowerResponse> {
  const body = {
    target_ip: targetIp.trim(),
    operation,
    confirm: isDangerousPowerOperation(operation) ? confirm : false,
  };
  const resp = await fetch("/api/v1/bmc/power", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  const json = (await resp.json().catch(() => ({})) as BmcPowerResponse) ?? {};
  if (!resp.ok || !json.ok) {
    throw new Error(json.error || `HTTP ${resp.status}`);
  }
  return json;
}

/** GET /api/v1/bmc/operations/{id}：查询电源操作验证进度。 */
export async function fetchBmcOperation(operationId: string): Promise<BmcOperationInspect | null> {
  const resp = await fetch(`/api/v1/bmc/operations/${encodeURIComponent(operationId)}`);
  if (!resp.ok) return null;
  return (await resp.json()) as BmcOperationInspect;
}

/** localStorage 中按 BMC IP 保存最近电源操作 operation_id 的键前缀（页面刷新后可重开时间线）。 */
const BMC_POWER_OP_STORAGE_PREFIX = "bmc-power-op-";

/** 保存某 BMC IP 最近一次电源操作的 operation_id（刷新/重启后可重新打开验证时间线）。 */
export function saveLastPowerOp(ip: string, operationId: string): void {
  try {
    localStorage.setItem(BMC_POWER_OP_STORAGE_PREFIX + ip.trim(), operationId);
  } catch {
    // localStorage 不可用（隐私模式等）时静默降级，仅失去刷新后重开能力
  }
}

/** 读取某 BMC IP 保存的最近电源操作 operation_id（无则空串）。 */
export function loadLastPowerOp(ip: string): string {
  try {
    return localStorage.getItem(BMC_POWER_OP_STORAGE_PREFIX + ip.trim()) ?? "";
  } catch {
    return "";
  }
}

/** 验证生命周期状态的中文标签与徽标着色。 */
export const BMC_VERIFICATION_STATUS_META: Record<
  BmcOperationVerificationStatus,
  { label: string; badge: string }
> = {
  requested: { label: "已受理", badge: "border-zinc-600 bg-zinc-800 text-zinc-300" },
  dispatched: { label: "已派发", badge: "border-sky-500/40 bg-sky-500/15 text-sky-300" },
  verifying: { label: "已派发，正在验证电源状态...", badge: "border-amber-500/40 bg-amber-500/15 text-amber-300" },
  verified: { label: "电源状态已验证", badge: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300" },
  waiting_agent: { label: "等待主机恢复确认", badge: "border-violet-500/40 bg-violet-500/15 text-violet-300" },
  timed_out: { label: "验证超时", badge: "border-rose-500/40 bg-rose-500/15 text-rose-300" },
  indeterminate: { label: "无法确认", badge: "border-zinc-600 bg-zinc-800 text-zinc-300" },
};

/** 归一化验证状态文本，未知值回退 indeterminate。 */
export function normalizeVerificationStatus(s: string | undefined): BmcOperationVerificationStatus {
  switch (s) {
    case "requested":
    case "dispatched":
    case "verifying":
    case "verified":
    case "waiting_agent":
    case "timed_out":
    case "indeterminate":
      return s;
    default:
      return "indeterminate";
  }
}