import type { SensorSnapshot } from "../types/backplane";

/** 传感器趋势图最多保留的快照点数（与旧版内联逻辑 slice(-900) 一致）。 */
export const SENSOR_HISTORY_MAX_POINTS = 900;

/** 传感器趋势时间窗（秒），24h。 */
export const SENSOR_HISTORY_SPAN_SEC = 24 * 3600;

/**
 * 按节点隔离的传感器历史状态：nodeId 为隔离键，snapshots 只应包含该节点的样本。
 * 切换节点时必须整体重置（见 reduceTopologyHistory），不得跨节点合并。
 */
export interface SensorHistoryState {
  nodeId: string;
  snapshots: SensorSnapshot[];
}

/** 用选中节点的 sensor_history 初始化状态（规范：过滤过期样本、升序、限长）。 */
export function initialSensorHistoryState(
  nodeId: string,
  history: SensorSnapshot[] | undefined,
  nowSec: number
): SensorHistoryState {
  return { nodeId, snapshots: resetSensorSnapshots(history, nowSec) };
}

/** 节点切换：整体采用新节点的 sensor_history（undefined/空 → 空数组），绝不携带旧节点样本。 */
export function resetSensorSnapshots(history: SensorSnapshot[] | undefined, nowSec: number): SensorSnapshot[] {
  return mergeSensorSnapshots(history ?? [], [], nowSec);
}

/**
 * 同一节点内合并两组快照：按 ts 去重，冲突时 preferred 优先；
 * 丢弃早于 nowSec - SENSOR_HISTORY_SPAN_SEC 的样本，升序排列并截断到 SENSOR_HISTORY_MAX_POINTS。
 */
export function mergeSensorSnapshots(
  preferred: SensorSnapshot[],
  fallback: SensorSnapshot[],
  nowSec: number
): SensorSnapshot[] {
  const cutoff = nowSec - SENSOR_HISTORY_SPAN_SEC;
  const byTs = new Map<number, SensorSnapshot>();
  for (const s of fallback) {
    if (s.ts >= cutoff) byTs.set(s.ts, s);
  }
  for (const s of preferred) {
    if (s.ts >= cutoff) byTs.set(s.ts, s);
  }
  return Array.from(byTs.values())
    .sort((a, b) => a.ts - b.ts)
    .slice(-SENSOR_HISTORY_MAX_POINTS);
}

/**
 * 将 topo.sensor_history 同步进既有状态：nodeId 变化时重置为新节点历史（空历史也重置），
 * 同一节点时以 topo 数据为 preferred 合并（topo 历史为空则保持原有样本）。
 */
export function reduceTopologyHistory(
  state: SensorHistoryState,
  nodeId: string,
  history: SensorSnapshot[] | undefined,
  nowSec: number
): SensorHistoryState {
  if (state.nodeId !== nodeId) {
    return { nodeId, snapshots: resetSensorSnapshots(history, nowSec) };
  }
  return { nodeId, snapshots: mergeSensorSnapshots(history ?? [], state.snapshots, nowSec) };
}

/**
 * 追加实时样本：ts 不晚于最后一点时拒绝（返回原数组），
 * 按样本 ts 过滤超出 24h 窗口的旧样本，并截断到 SENSOR_HISTORY_MAX_POINTS。
 */
export function appendLiveSample(snapshots: SensorSnapshot[], sample: SensorSnapshot): SensorSnapshot[] {
  const last = snapshots[snapshots.length - 1];
  if (last && last.ts >= sample.ts) return snapshots;
  const cutoff = sample.ts - SENSOR_HISTORY_SPAN_SEC;
  return [...snapshots.filter((p) => p.ts >= cutoff), sample].slice(-SENSOR_HISTORY_MAX_POINTS);
}