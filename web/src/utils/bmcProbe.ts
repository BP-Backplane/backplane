import type { BmcBatchProbeItem, BmcBatchProbeResponse, BmcErrorKind } from "../types/backplane";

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

/** 单批请求探测：POST /api/v1/bmc/probe-batch，返回该批 results；HTTP/网络错误时抛出。 */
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