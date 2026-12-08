import { describe, expect, it } from "vitest";
import {
  computeTimeDomain,
  DEFAULT_CHART_PRESET,
  findNearestIndexByTS,
  MAX_CHART_SPAN_SEC,
} from "./chartTime";

describe("chartTime", () => {
  it("computes fixed window preset domains relative to latest timestamp", () => {
    const now = 1_796_700_000;
    expect(DEFAULT_CHART_PRESET).toBe("15m");
    expect(computeTimeDomain(now, DEFAULT_CHART_PRESET, null)).toEqual([now - 900, now]);
    expect(computeTimeDomain(now, "1h", null)).toEqual([now - 3600, now]);
    expect(computeTimeDomain(now, "24h", null)).toEqual([now - MAX_CHART_SPAN_SEC, now]);
  });

  it("clamps custom zoom/pan ranges within [latest-24h, latest]", () => {
    const now = 1_796_700_000;
    expect(computeTimeDomain(now, null, [now - 500, now + 200])).toEqual([now - 700, now]);
    expect(computeTimeDomain(now, null, [now - 90000, now - 89000])).toEqual([
      now - MAX_CHART_SPAN_SEC,
      now - MAX_CHART_SPAN_SEC + 1000,
    ]);
  });

  it("finds nearest point by timestamp using binary search", () => {
    const pts = [{ ts: 100 }, { ts: 220 }, { ts: 240 }, { ts: 360 }];
    expect(findNearestIndexByTS(pts, 110)).toBe(0);
    expect(findNearestIndexByTS(pts, 215)).toBe(1);
    expect(findNearestIndexByTS(pts, 235)).toBe(2);
    expect(findNearestIndexByTS(pts, 500)).toBe(3);
  });
});
