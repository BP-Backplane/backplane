// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { TimeSeriesChart, type TimeSeriesPoint } from "./TimeSeriesChart";
import { resetChartSync } from "../utils/chartSync";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

const SERIES = [{ key: "a", label: "A", color: "#38bdf8" }];
const PRESETS = [{ id: "15m", label: "15m", sec: 900 }];

function baseProps(points: TimeSeriesPoint[]) {
  return {
    title: "t",
    points,
    series: SERIES,
    presets: PRESETS,
    defaultPresetId: "15m",
    maxSpanSec: 900,
    emptyText: "empty",
    formatYTick: (v: number) => `${v}`,
    formatValue: (v: number) => `${v}`,
    yMinFixed: 0,
    height: 200,
    enableCompareToggle: true,
  };
}

function pts(ts: number[], vals: number[]): TimeSeriesPoint[] {
  return ts.map((t, i) => ({ ts: t, values: { a: vals[i] } }));
}

function findButton(container: HTMLElement, text: string): HTMLButtonElement {
  const btns = Array.from(container.querySelectorAll("button"));
  const b = btns.find((x) => (x.textContent ?? "").includes(text));
  if (!b) throw new Error(`button not found: ${text}`);
  return b as HTMLButtonElement;
}

function mainLineD(container: HTMLElement): string {
  const p = container.querySelector('path[stroke-width="2"]');
  return p?.getAttribute("d") ?? "";
}

let root: Root | null = null;
let container: HTMLElement;

beforeEach(() => {
  resetChartSync();
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});

afterEach(() => {
  act(() => root?.unmount());
  root = null;
  container.remove();
});

describe("TimeSeriesChart pause / resume", () => {
  it("freezes displayed data while paused and catches up on resume", () => {
    const initial = pts([0, 10, 20], [1, 2, 3]);
    act(() => root!.render(createElement(TimeSeriesChart, baseProps(initial))));
    const dBefore = mainLineD(container);
    expect(dBefore.length).toBeGreaterThan(0);

    // Pause
    act(() => findButton(container, "暂停").click());
    expect(container.textContent).toContain("已暂停");
    const dPaused = mainLineD(container);
    expect(dPaused).toBe(dBefore);

    // Live samples arrive while paused: must NOT shift the frozen view.
    const extended = pts([0, 10, 20, 30, 40], [1, 2, 3, 4, 5]);
    act(() => root!.render(createElement(TimeSeriesChart, baseProps(extended))));
    expect(mainLineD(container)).toBe(dPaused);

    // Resume: catches up to the latest data.
    act(() => findButton(container, "恢复").click());
    expect(container.textContent).not.toContain("已暂停");
    expect(mainLineD(container)).not.toBe(dPaused);
  });

  it("paused prop from parent also freezes", () => {
    const initial = pts([0, 10, 20], [1, 2, 3]);
    act(() =>
      root!.render(createElement(TimeSeriesChart, { ...baseProps(initial), paused: true }))
    );
    const dFrozen = mainLineD(container);
    const extended = pts([0, 10, 20, 30], [1, 2, 3, 9]);
    act(() => root!.render(createElement(TimeSeriesChart, { ...baseProps(extended), paused: true })));
    expect(mainLineD(container)).toBe(dFrozen);
  });
});

describe("TimeSeriesChart previous-window comparison", () => {
  it("toggles a dashed comparison overlay and delta readout", () => {
    const data = pts([0, 60, 120, 180, 240], [10, 20, 30, 40, 50]);
    act(() => root!.render(createElement(TimeSeriesChart, baseProps(data))));
    // No comparison path before toggle.
    expect(container.querySelector('path[stroke-dasharray="5 3"]')).toBeNull();

    act(() => findButton(container, "对比上一周期").click());
    // Dashed comparison envelope appears.
    const cmp = container.querySelector('path[stroke-dasharray="5 3"]');
    expect(cmp).not.toBeNull();
    expect((cmp?.getAttribute("d") ?? "").length).toBeGreaterThan(0);
  });
});

describe("TimeSeriesChart Y-axis stability", () => {
  function yAxisTicks(container: HTMLElement): string[] {
    return Array.from(container.querySelectorAll('text[text-anchor="end"]')).map((t) => t.textContent ?? "");
  }

  it("keeps the Y axis fixed for data fluctuating within one nice band", () => {
    // yMinFixed=0，maxV 走 niceCeil 量化；850 与 900 同处 (800,1000] 档位 → 轴不变。
    const low = pts([0, 10, 20], [100, 850, 200]);
    const high = pts([0, 10, 20], [100, 900, 200]);
    act(() => root!.render(createElement(TimeSeriesChart, baseProps(low))));
    const ticksLow = yAxisTicks(container);
    act(() => root!.render(createElement(TimeSeriesChart, baseProps(high))));
    const ticksHigh = yAxisTicks(container);
    expect(ticksHigh).toEqual(ticksLow);
    expect(ticksLow.length).toBeGreaterThan(0);
  });

  it("breaks the line at gap (undefined) buckets instead of dropping to zero", () => {
    const data: TimeSeriesPoint[] = [
      { ts: 0, values: { a: 10 } },
      { ts: 60, values: { a: undefined } },
      { ts: 120, values: { a: 30 } },
    ];
    act(() => root!.render(createElement(TimeSeriesChart, baseProps(data))));
    const d = mainLineD(container);
    // 两段独立子路径（M...M...），缺口处不连线到 0。
    const mCount = (d.match(/M/g) ?? []).length;
    expect(mCount).toBe(2);
    expect(d).not.toContain(" 0 0");
  });
});