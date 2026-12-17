import { useCallback, useSyncExternalStore } from "react";

/**
 * 图表联动 store（按 syncGroup 共享）：
 * - 悬停时间戳：onMouseMove 时发布，同组图表通过 useChartSync 读取并高亮最近采样点。
 * - 缩放时间范围 [startTs, endTs]：useChartSyncRange 读取，null 表示未缩放。
 * - 暂停标志：useChartSyncPaused，暂停时Incoming live 采样不移动视窗。
 */

type Listener = () => void;
type Range = [number, number];

const hoverTsByGroup = new Map<string, number | null>();
const zoomRangeByGroup = new Map<string, Range | null>();
const pausedByGroup = new Map<string, boolean>();
const listenersByGroup = new Map<string, Set<Listener>>();

function notify(group: string): void {
  const set = listenersByGroup.get(group);
  if (set) for (const listener of set) listener();
}

export function getChartSyncTs(group: string): number | null {
  return hoverTsByGroup.get(group) ?? null;
}

export function setChartSyncTs(group: string, ts: number | null): void {
  if ((hoverTsByGroup.get(group) ?? null) === ts) return;
  hoverTsByGroup.set(group, ts);
  notify(group);
}

export function getChartSyncRange(group: string): Range | null {
  return zoomRangeByGroup.get(group) ?? null;
}

export function setChartSyncRange(group: string, range: Range | null): void {
  const prev = zoomRangeByGroup.get(group) ?? null;
  if (prev === range) return;
  if (prev !== null && range !== null && prev[0] === range[0] && prev[1] === range[1]) return;
  zoomRangeByGroup.set(group, range);
  notify(group);
}

export function getChartSyncPaused(group: string): boolean {
  return pausedByGroup.get(group) ?? false;
}

export function setChartSyncPaused(group: string, paused: boolean): void {
  if ((pausedByGroup.get(group) ?? false) === paused) return;
  pausedByGroup.set(group, paused);
  notify(group);
}

export function subscribeChartSync(group: string, listener: Listener): () => void {
  let set = listenersByGroup.get(group);
  if (!set) {
    set = new Set();
    listenersByGroup.set(group, set);
  }
  set.add(listener);
  return () => {
    set.delete(listener);
  };
}

/** 订阅同组缩放范围变化。 */
export function subscribeChartSyncRange(group: string, listener: Listener): () => void {
  return subscribeChartSync(group, listener);
}

/** 清空全部联动状态（测试用）。 */
export function resetChartSync(): void {
  hoverTsByGroup.clear();
  zoomRangeByGroup.clear();
  pausedByGroup.clear();
  for (const set of listenersByGroup.values()) set.clear();
}

/**
 * 订阅同组图表的悬停时间戳；group 为空时不订阅、恒为 null。
 */
export function useChartSync(group?: string): number | null {
  const g = group ?? "";
  const subscribe = useCallback(
    (listener: Listener) => {
      if (!group) return () => {};
      return subscribeChartSync(group, listener);
    },
    [group]
  );
  const getSnapshot = useCallback(() => getChartSyncTs(g), [g]);
  return useSyncExternalStore(subscribe, getSnapshot);
}

/**
 * 订阅同组缩放时间范围；group 为空时恒为 null。
 */
export function useChartSyncRange(group?: string): Range | null {
  const g = group ?? "";
  const subscribe = useCallback(
    (listener: Listener) => {
      if (!group) return () => {};
      return subscribeChartSync(group, listener);
    },
    [group]
  );
  const getSnapshot = useCallback(() => getChartSyncRange(g), [g]);
  return useSyncExternalStore(subscribe, getSnapshot);
}

/**
 * 订阅同组暂停标志；group 为空时恒为 false。
 */
export function useChartSyncPaused(group?: string): boolean {
  const g = group ?? "";
  const subscribe = useCallback(
    (listener: Listener) => {
      if (!group) return () => {};
      return subscribeChartSync(group, listener);
    },
    [group]
  );
  const getSnapshot = useCallback(() => getChartSyncPaused(g), [g]);
  return useSyncExternalStore(subscribe, getSnapshot);
}