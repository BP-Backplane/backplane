import { afterEach, describe, expect, it, vi } from "vitest";
import {
  getChartSyncTs,
  resetChartSync,
  setChartSyncTs,
  subscribeChartSync,
} from "./chartSync";

describe("chartSync store", () => {
  afterEach(() => {
    resetChartSync();
  });

  it("defaults to null per group", () => {
    expect(getChartSyncTs("g1")).toBeNull();
    expect(getChartSyncTs("other")).toBeNull();
  });

  it("publishes and reads back a hovered timestamp", () => {
    setChartSyncTs("g1", 1700000000);
    expect(getChartSyncTs("g1")).toBe(1700000000);
  });

  it("groups are independent", () => {
    setChartSyncTs("a", 10);
    setChartSyncTs("b", 20);
    expect(getChartSyncTs("a")).toBe(10);
    expect(getChartSyncTs("b")).toBe(20);
  });

  it("notifies subscribers on change and can clear with null", () => {
    const listener = vi.fn();
    const unsubscribe = subscribeChartSync("g1", listener);
    setChartSyncTs("g1", 100);
    setChartSyncTs("g1", 200);
    setChartSyncTs("g1", null);
    expect(listener).toHaveBeenCalledTimes(3);
    unsubscribe();
    setChartSyncTs("g1", 300);
    expect(listener).toHaveBeenCalledTimes(3);
    expect(getChartSyncTs("g1")).toBe(300);
  });

  it("does not notify when the value is unchanged", () => {
    setChartSyncTs("g1", 100);
    const listener = vi.fn();
    subscribeChartSync("g1", listener);
    setChartSyncTs("g1", 100); // 相同值，不通知
    setChartSyncTs("g1", 200); // 变化，通知
    setChartSyncTs("g1", 200); // 相同值，不通知
    expect(listener).toHaveBeenCalledTimes(1);
  });

  it("only notifies the matching group", () => {
    const a = vi.fn();
    const b = vi.fn();
    subscribeChartSync("a", a);
    subscribeChartSync("b", b);
    setChartSyncTs("b", 7);
    expect(a).not.toHaveBeenCalled();
    expect(b).toHaveBeenCalledTimes(1);
  });

  it("supports multiple listeners and per-listener unsubscribe", () => {
    const l1 = vi.fn();
    const l2 = vi.fn();
    const un1 = subscribeChartSync("g", l1);
    subscribeChartSync("g", l2);
    un1();
    setChartSyncTs("g", 1);
    expect(l1).not.toHaveBeenCalled();
    expect(l2).toHaveBeenCalledTimes(1);
  });

  it("reset clears all groups", () => {
    setChartSyncTs("g1", 1);
    setChartSyncTs("g2", 2);
    resetChartSync();
    expect(getChartSyncTs("g1")).toBeNull();
    expect(getChartSyncTs("g2")).toBeNull();
  });
});