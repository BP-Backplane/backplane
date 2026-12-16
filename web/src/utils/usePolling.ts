/**
 * 统一轮询 hook：立即执行 fn，之后每 intervalMs 轮询一次。
 *
 * 规则（调度决策均为上方导出的纯函数，便于单测）：
 * - pauseWhenHidden（默认 true）时 document.hidden 期间跳过 tick；页面重新可见且
 *   距上次执行超过 intervalMs（或从未执行）时立即补跑一次。
 * - 永不重叠执行：上一次 fn 未结束时跳过 tick。
 * - deps 变化或卸载时中止 in-flight 请求（fn 收到 AbortSignal，需透传给 fetch）。
 * - 连续失败时轮询间隔按 2 倍退避并以 maxDelayMs 封顶；成功后复位。
 * - 返回 { refresh }：立即强制执行一次（忽略 hidden 限制），并复位失败退避。
 *
 * fn 抛出的 AbortError 视为取消，不计入失败次数。
 */
import { useCallback, useEffect, useRef } from "react";
import { isAbortError } from "./api";

/** 连续失败退避的默认封顶（60s）。 */
export const DEFAULT_MAX_BACKOFF_MS = 60_000;

/** hidden 且开启 pauseWhenHidden 时跳过本次 tick；用户手动 refresh（force）不受限制。 */
export function shouldRunTick(hidden: boolean, pauseWhenHidden: boolean): boolean {
  return !pauseWhenHidden || !hidden;
}

/** 页面重新可见时是否需要立即补跑：pauseWhenHidden 开启、当前可见，且距上次执行超过 intervalMs（含从未执行）。 */
export function shouldCatchUpOnVisible(
  pauseWhenHidden: boolean,
  hidden: boolean,
  lastRunAt: number | null,
  now: number,
  intervalMs: number
): boolean {
  if (!pauseWhenHidden || hidden) return false;
  return lastRunAt === null || now - lastRunAt > intervalMs;
}

/** 连续失败时轮询间隔按 2 的幂放大并以 maxDelayMs 封顶；无失败时返回 intervalMs。 */
export function nextPollDelayMs(consecutiveFailures: number, intervalMs: number, maxDelayMs: number): number {
  if (consecutiveFailures <= 0) return intervalMs;
  const capped = Math.min(maxDelayMs, intervalMs * 2 ** Math.min(consecutiveFailures, 16));
  return Math.max(intervalMs, capped);
}

export interface UsePollingOptions {
  intervalMs: number;
  /** 默认 true。false 时暂停周期轮询（卸载/重建时仍中止 in-flight 请求），refresh() 仍可手动触发。 */
  enabled?: boolean;
  /** 默认 true：document.hidden 期间跳过 tick，可见后若过期则补跑。 */
  pauseWhenHidden?: boolean;
  /** 透传到内部 effect 依赖：变化时中止 in-flight 请求并立即重跑。 */
  deps?: readonly unknown[];
  /** 连续失败退避封顶，默认 60s。 */
  maxDelayMs?: number;
}

export interface UsePollingResult {
  refresh: () => void;
}

export function usePolling(
  fn: (signal: AbortSignal) => Promise<void>,
  options: UsePollingOptions
): UsePollingResult {
  const {
    intervalMs,
    enabled = true,
    pauseWhenHidden = true,
    deps = [],
    maxDelayMs = DEFAULT_MAX_BACKOFF_MS,
  } = options;

  // fn 经常是每次渲染新建的闭包；经 ref 透传，避免轮询 effect 因 fn 身份变化而重建。
  const fnRef = useRef(fn);
  fnRef.current = fn;

  const refreshImplRef = useRef<() => void>(() => {});
  const refresh = useCallback(() => refreshImplRef.current(), []);

  useEffect(() => {
    let disposed = false;
    let running = false;
    let timer: number | null = null;
    let controller: AbortController | null = null;
    let consecutiveFailures = 0;
    let lastRunAt: number | null = null;

    const schedule = (delayMs: number) => {
      if (disposed) return;
      if (timer !== null) window.clearTimeout(timer);
      timer = window.setTimeout(() => void runOnce(), delayMs);
    };

    const runOnce = async (force = false) => {
      if (disposed || running) return;
      if (!force && !shouldRunTick(document.hidden, pauseWhenHidden)) return;
      running = true;
      lastRunAt = Date.now();
      controller = new AbortController();
      try {
        await fnRef.current(controller.signal);
        consecutiveFailures = 0;
      } catch (err) {
        if (!isAbortError(err)) consecutiveFailures += 1;
      } finally {
        controller = null;
        running = false;
        // enabled=false 时 refresh() 只执行单次，不得借 finally 重新启动周期轮询
        if (!disposed && enabled) schedule(nextPollDelayMs(consecutiveFailures, intervalMs, maxDelayMs));
      }
    };

    refreshImplRef.current = () => {
      if (disposed) return;
      consecutiveFailures = 0;
      if (timer !== null) {
        window.clearTimeout(timer);
        timer = null;
      }
      void runOnce(true);
    };

    const onVisibilityChange = () => {
      if (!enabled || document.hidden) return;
      if (!shouldCatchUpOnVisible(pauseWhenHidden, document.hidden, lastRunAt, Date.now(), intervalMs)) return;
      consecutiveFailures = 0;
      if (timer !== null) {
        window.clearTimeout(timer);
        timer = null;
      }
      void runOnce();
    };
    document.addEventListener("visibilitychange", onVisibilityChange);

    if (enabled) void runOnce();

    return () => {
      disposed = true;
      controller?.abort();
      if (timer !== null) window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [enabled, intervalMs, pauseWhenHidden, maxDelayMs, ...deps]);

  return { refresh };
}