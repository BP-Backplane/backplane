/** 轻量事件总线：仅传递最近一次 WS 事件时间字符串，避免驱动 App 级 state 更新 */

type Listener = (time: string) => void;

const listeners = new Set<Listener>();
let current: string | null = null;

export function getWsEventTime(): string | null {
  return current;
}

export function emitWsEventTime(time: string): void {
  current = time;
  for (const listener of Array.from(listeners)) {
    listener(time);
  }
}

export function subscribeWsEventTime(listener: Listener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}