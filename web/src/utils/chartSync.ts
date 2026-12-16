import { useCallback, useSyncExternalStore } from "react";

/**
 * 图表联动悬停：模块级 store，按 syncGroup 共享悬停时间戳。
 * 图表组件在 onMouseMove 时发布自身悬停点的 ts，
 * 同组其他图表通过 useChartSync 读取并高亮对应最近采样点。
 */

type Listener = () => void;

const hoverTsByGroup = new Map<string, number | null>();
const listenersByGroup = new Map<string, Set<Listener>>();

export function getChartSyncTs(group: string): number | null {
  return hoverTsByGroup.get(group) ?? null;
}

export function setChartSyncTs(group: string, ts: number | null): void {
  if ((hoverTsByGroup.get(group) ?? null) === ts) return;
  hoverTsByGroup.set(group, ts);
  const set = listenersByGroup.get(group);
  if (set) for (const listener of set) listener();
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

/** 清空全部联动状态（测试用）。 */
export function resetChartSync(): void {
  hoverTsByGroup.clear();
  for (const set of listenersByGroup.values()) set.clear();
}

/**
 * 订阅同组图表的悬停时间戳；group 为空时不订阅、恒为 null。
 * 返回当前组共享的悬停 ts（无则为 null）。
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