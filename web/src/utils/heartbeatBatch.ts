import type { HeartbeatPayload, NodeRecord } from "../types/backplane";

/** 心跳批量合并的默认间隔（毫秒）：至多每秒一次 setNodes */
export const HEARTBEAT_BATCH_INTERVAL_MS = 1000;
/** status_history 最多保留的分钟桶数量 */
export const HEARTBEAT_STATUS_HISTORY_LIMIT = 24;

/** 心跳时间戳向下取整到分钟（0 / 缺失时回退到当前时间） */
export function heartbeatBucketMinute(timestampUnix: number | undefined, nowMs: number): number {
  const ts = timestampUnix || Math.floor(nowMs / 1000);
  return ts - (ts % 60);
}

/** 将单条心跳合并进节点记录，语义与旧逐条更新完全一致 */
export function mergeHeartbeat(
  node: NodeRecord,
  hb: HeartbeatPayload,
  opts: { nowISO: string; nowMs: number }
): NodeRecord {
  const minUnix = heartbeatBucketMinute(hb.timestamp_unix, opts.nowMs);
  const hist = [...(node.status_history ?? [])];
  const last = hist[hist.length - 1];
  if (!last || last.m < minUnix) {
    hist.push({ m: minUnix, up: true });
  }
  const trimmed =
    hist.length > HEARTBEAT_STATUS_HISTORY_LIMIT
      ? hist.slice(hist.length - HEARTBEAT_STATUS_HISTORY_LIMIT)
      : hist;
  return {
    ...node,
    status: "online",
    last_seen: opts.nowISO,
    last_heartbeat: hb,
    status_history: trimmed,
  };
}

/**
 * 把一批（nodeId -> 最新心跳）合并进节点列表：
 * 仅更新命中的节点，未命中节点保持对象引用与顺序不变。
 */
export function applyHeartbeats(
  nodes: NodeRecord[],
  updates: Map<string, HeartbeatPayload>,
  opts: { nowMs: number }
): NodeRecord[] {
  if (updates.size === 0) return nodes;
  const nowISO = new Date(opts.nowMs).toISOString();
  let changed = false;
  const next = nodes.map((n) => {
    const hb = updates.get(n.id);
    if (!hb) return n;
    changed = true;
    return mergeHeartbeat(n, hb, { nowISO, nowMs: opts.nowMs });
  });
  return changed ? next : nodes;
}

export interface HeartbeatBatcher {
  /** 记录一条心跳（同一节点多次记录仅保留最新负载）；首次记录后 intervalMs 到点触发一次 onFlush */
  record(nodeId: string, hb: HeartbeatPayload): void;
  /** 立即触发一次 flush（若无待合并数据则忽略） */
  flush(): void;
  /** 取消待执行的 flush 定时器，停止后续 flush */
  dispose(): void;
}

/** 创建心跳批量合并器：至多每 intervalMs 毫秒以单个 Map 触发一次 onFlush */
export function createHeartbeatBatcher(opts: {
  onFlush: (updates: Map<string, HeartbeatPayload>) => void;
  intervalMs?: number;
}): HeartbeatBatcher {
  const intervalMs = opts.intervalMs ?? HEARTBEAT_BATCH_INTERVAL_MS;
  let pending = new Map<string, HeartbeatPayload>();
  let timer: ReturnType<typeof setTimeout> | undefined;

  const clearTimer = () => {
    if (timer !== undefined) {
      clearTimeout(timer);
      timer = undefined;
    }
  };

  const doFlush = () => {
    if (pending.size === 0) return;
    const updates = pending;
    pending = new Map();
    opts.onFlush(updates);
  };

  return {
    record(nodeId, hb) {
      pending.set(nodeId, hb);
      if (timer === undefined) {
        timer = setTimeout(() => {
          timer = undefined;
          doFlush();
        }, intervalMs);
      }
    },
    flush() {
      clearTimer();
      doFlush();
    },
    dispose() {
      clearTimer();
      pending = new Map();
    },
  };
}