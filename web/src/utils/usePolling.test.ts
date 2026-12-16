// @vitest-environment jsdom
import { act, createElement, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  DEFAULT_MAX_BACKOFF_MS,
  nextPollDelayMs,
  shouldCatchUpOnVisible,
  shouldRunTick,
  usePolling,
} from "./usePolling";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function renderHook<T>(render: () => T): { results: T[]; latest: () => T; unmount: () => void } {
  const results: T[] = [];
  const Harness = () => {
    results.push(render());
    return null;
  };
  const container = document.createElement("div");
  let root: Root | null = null;
  act(() => {
    root = createRoot(container);
    root.render(createElement(Harness));
  });
  return {
    results,
    latest: () => results[results.length - 1],
    unmount: () => {
      act(() => root?.unmount());
      root = null;
    },
  };
}

function deferred(): { promise: Promise<void>; resolve: () => void } {
  let resolve!: () => void;
  const promise = new Promise<void>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

/** 覆写 jsdom 的 visibility 状态并派发 visibilitychange（事件监听器在 usePolling 内同步补跑）。 */
function setHidden(hidden: boolean): void {
  Object.defineProperty(document, "hidden", { configurable: true, get: () => hidden });
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => (hidden ? "hidden" : "visible") });
  document.dispatchEvent(new Event("visibilitychange"));
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
  setHidden(false);
});

describe("shouldRunTick", () => {
  it("可见时始终执行", () => {
    expect(shouldRunTick(false, true)).toBe(true);
    expect(shouldRunTick(false, false)).toBe(true);
  });
  it("pauseWhenHidden 开启时 hidden 跳过，关闭时仍执行", () => {
    expect(shouldRunTick(true, true)).toBe(false);
    expect(shouldRunTick(true, false)).toBe(true);
  });
});

describe("nextPollDelayMs", () => {
  it("无失败时返回 intervalMs", () => {
    expect(nextPollDelayMs(0, 1000, 60_000)).toBe(1000);
    expect(nextPollDelayMs(-1, 1000, 60_000)).toBe(1000);
  });
  it("失败次数越多间隔翻倍放大", () => {
    expect(nextPollDelayMs(1, 1000, 60_000)).toBe(2000);
    expect(nextPollDelayMs(2, 1000, 60_000)).toBe(4000);
    expect(nextPollDelayMs(3, 1000, 60_000)).toBe(8000);
  });
  it("封顶生效且不小于 intervalMs", () => {
    expect(nextPollDelayMs(10, 1000, 2500)).toBe(2500);
    expect(nextPollDelayMs(1, 5000, 1000)).toBe(5000);
  });
});

describe("shouldCatchUpOnVisible", () => {
  it("pauseWhenHidden 关闭或仍 hidden 时不补跑", () => {
    expect(shouldCatchUpOnVisible(false, false, 0, 10_000, 1000)).toBe(false);
    expect(shouldCatchUpOnVisible(true, true, 0, 10_000, 1000)).toBe(false);
  });
  it("距上次执行超过 intervalMs（或从未执行）时补跑", () => {
    expect(shouldCatchUpOnVisible(true, false, 0, 10_000, 1000)).toBe(true);
    expect(shouldCatchUpOnVisible(true, false, null, 10_000, 1000)).toBe(true);
  });
  it("距上次执行不足 intervalMs 时不补跑", () => {
    expect(shouldCatchUpOnVisible(true, false, 9500, 10_000, 1000)).toBe(false);
  });
});

describe("usePolling", () => {
  it("立即执行一次，之后按 intervalMs 周期执行", async () => {
    const fn = vi.fn(async () => {});
    renderHook(() => usePolling(fn, { intervalMs: 1000 }));
    expect(fn).toHaveBeenCalledTimes(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    expect(fn).toHaveBeenCalledTimes(2);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    expect(fn).toHaveBeenCalledTimes(3);
  });

  it("hidden 期间跳过 tick，重新可见且已过期时补跑一次", async () => {
    setHidden(true);
    const fn = vi.fn(async () => {});
    renderHook(() => usePolling(fn, { intervalMs: 1000 }));
    expect(fn).not.toHaveBeenCalled();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5000);
    });
    expect(fn).not.toHaveBeenCalled();
    setHidden(false);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(fn).toHaveBeenCalledTimes(1);
  });

  it("pauseWhenHidden=false 时 hidden 期间仍按周期执行", async () => {
    setHidden(true);
    const fn = vi.fn(async () => {});
    renderHook(() => usePolling(fn, { intervalMs: 1000, pauseWhenHidden: false }));
    expect(fn).toHaveBeenCalledTimes(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2000);
    });
    expect(fn).toHaveBeenCalledTimes(3);
  });

  it("上一次未完成时不重叠执行", async () => {
    const pending = deferred();
    const fn = vi.fn(() => pending.promise);
    renderHook(() => usePolling(fn, { intervalMs: 100 }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(500);
    });
    expect(fn).toHaveBeenCalledTimes(1);
    pending.resolve();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(100);
    });
    expect(fn).toHaveBeenCalledTimes(2);
  });

  it("卸载时中止 in-flight 请求", () => {
    const pending = deferred();
    const captured: { signal: AbortSignal | null } = { signal: null };
    const fn = vi.fn((signal: AbortSignal) => {
      captured.signal = signal;
      return pending.promise;
    });
    const h = renderHook(() => usePolling(fn, { intervalMs: 1000 }));
    expect(captured.signal?.aborted).toBe(false);
    h.unmount();
    expect(captured.signal?.aborted).toBe(true);
  });

  it("deps 变化时中止旧请求并以新依赖立即重跑", async () => {
    const pending = deferred();
    const signals: AbortSignal[] = [];
    const fn = vi.fn((signal: AbortSignal) => {
      signals.push(signal);
      return pending.promise;
    });
    let setNodeId: (v: string) => void = () => {};
    const Harness = () => {
      const [nodeId, setter] = useState("a");
      setNodeId = setter;
      usePolling(fn, { intervalMs: 1000, deps: [nodeId] });
      return null;
    };
    const container = document.createElement("div");
    act(() => {
      createRoot(container).render(createElement(Harness));
    });
    expect(signals).toHaveLength(1);
    expect(signals[0]?.aborted).toBe(false);
    // 请求仍在飞行中时切换依赖：立即中止旧请求并以新依赖重新执行
    act(() => {
      setNodeId("b");
    });
    expect(signals[0]?.aborted).toBe(true);
    expect(signals).toHaveLength(2);
    expect(signals[1]?.aborted).toBe(false);
    pending.resolve();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
  });

  it("连续失败按 2 倍退避并封顶，成功后复位", async () => {
    let fail = true;
    const fn = vi.fn(async () => {
      if (fail) throw new Error("boom");
    });
    renderHook(() => usePolling(fn, { intervalMs: 1000, maxDelayMs: 3000 }));
    // 第 1 次失败 → 下次 2000ms 后
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1999);
    });
    expect(fn).toHaveBeenCalledTimes(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(fn).toHaveBeenCalledTimes(2);
    // 第 2 次失败 → 4000ms 被封顶为 3000ms
    fail = false;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2999);
    });
    expect(fn).toHaveBeenCalledTimes(2);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(fn).toHaveBeenCalledTimes(3);
    // 成功后按正常间隔
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    expect(fn).toHaveBeenCalledTimes(4);
  });

  it("AbortError 不计入失败，间隔不复位放大", async () => {
    const abortErr = Object.assign(new Error("aborted"), { name: "AbortError" });
    let thrown = false;
    const fn = vi.fn(async () => {
      if (!thrown) {
        thrown = true;
        throw abortErr;
      }
    });
    renderHook(() => usePolling(fn, { intervalMs: 1000 }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    expect(fn).toHaveBeenCalledTimes(2);
  });

  it("enabled=false 时不周期执行，refresh 仍可手动触发", async () => {
    const fn = vi.fn(async () => {});
    const h = renderHook(() => usePolling(fn, { intervalMs: 1000, enabled: false }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5000);
    });
    expect(fn).not.toHaveBeenCalled();
    h.latest().refresh();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(fn).toHaveBeenCalledTimes(1);
    // 手动 refresh 后不应恢复周期轮询
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5000);
    });
    expect(fn).toHaveBeenCalledTimes(1);
  });

  it("refresh 立即执行且忽略 hidden", async () => {
    setHidden(true);
    const fn = vi.fn(async () => {});
    const h = renderHook(() => usePolling(fn, { intervalMs: 1000 }));
    expect(fn).not.toHaveBeenCalled();
    h.latest().refresh();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(fn).toHaveBeenCalledTimes(1);
  });

  it("默认退避封顶为 60s", () => {
    expect(DEFAULT_MAX_BACKOFF_MS).toBe(60_000);
    expect(nextPollDelayMs(3, 1000, DEFAULT_MAX_BACKOFF_MS)).toBe(8000);
  });
});