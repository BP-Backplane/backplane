/**
 * 数据新鲜度纯函数：根据最后心跳时间计算相对时间文案与过期标记。
 *
 * 优先使用 lastHeartbeatUnix（心跳 payload 自带的采集时间戳）；
 * 缺省时回退解析 lastSeenISO（节点最后上报时间，Master 侧随心跳刷新）。
 * 两者都无效时视为过期（stale），避免把陈旧指标误当作实时数据。
 */

/** 新鲜度结果：ageSec 为距今秒数（无效时为 0），label 为展示文案，stale 表示心跳超期/时间无效 */
export interface Freshness {
  ageSec: number;
  label: string;
  stale: boolean;
}

/** 解析 ISO 时间为 Unix 秒；无效（空串 / 非法日期）返回 0 */
export function parseUnixSeconds(iso: string): number {
  if (!iso) return 0;
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) return 0;
  return Math.floor(ms / 1000);
}

/**
 * 计算数据新鲜度。
 * @param lastSeenISO 节点最后上报时间（ISO 8601），作为心跳时间戳缺省时的回退
 * @param lastHeartbeatUnix 最近一次心跳的 Unix 秒时间戳（可能缺省）
 * @param nowMs 当前时间（毫秒），由调用方注入以便测试
 * @param staleAfterSec 超过该秒数视为过期（默认 20s，略大于 Master 默认心跳间隔）
 */
export function computeFreshness(
  lastSeenISO: string,
  lastHeartbeatUnix: number | undefined,
  nowMs: number,
  staleAfterSec = 20
): Freshness {
  let ts = Number.isFinite(lastHeartbeatUnix ?? NaN) ? Math.floor(lastHeartbeatUnix as number) : 0;
  if (ts <= 0) ts = parseUnixSeconds(lastSeenISO);
  if (ts <= 0) return { ageSec: 0, label: "未知", stale: true };

  const ageSec = Math.max(0, Math.floor(nowMs / 1000) - ts);
  const stale = ageSec > staleAfterSec;
  return { ageSec, label: formatFreshnessLabel(ageSec), stale };
}

/** 把秒数格式化为相对时间文案：<3s「刚刚更新」；<60s「N 秒前更新」；<3600s「N 分钟前更新」；其余「N 小时前更新」 */
export function formatFreshnessLabel(ageSec: number): string {
  if (!Number.isFinite(ageSec) || ageSec < 0) return "未知";
  if (ageSec < 3) return "刚刚更新";
  if (ageSec < 60) return `${Math.floor(ageSec)} 秒前更新`;
  if (ageSec < 3600) return `${Math.floor(ageSec / 60)} 分钟前更新`;
  return `${Math.floor(ageSec / 3600)} 小时前更新`;
}