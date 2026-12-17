import { describe, expect, it } from "vitest";
import { buildPreviousWindow, windowDelta } from "./chartCompare";

function pts(spec: Array<[number, Record<string, number | undefined>]>) {
  return spec.map(([ts, values]) => ({ ts, values }));
}

describe("buildPreviousWindow", () => {
  it("shifts each point back by the full window width", () => {
    // window width = 300 (0..300), so previous window is [-300..0]
    const prev = buildPreviousWindow(
      pts([
        [0, { a: 1 }],
        [150, { a: 2 }],
        [300, { a: 3 }],
      ])
    );
    expect(prev.map((p) => p.ts)).toEqual([-300, -150, 0]);
  });

  it("fills values from the corresponding backward-offset point, never zero-filling", () => {
    const prev = buildPreviousWindow(
      pts([
        [0, { a: 10 }],
        [100, { a: 20 }],
        [200, { a: 30 }],
      ])
    );
    // offset = len-1 = 2; prev[i] uses src index i-2
    // prev[0]=src[-2] out of range -> undefined; prev[1]=src[-1] -> undefined; prev[2]=src[0]=10
    expect(prev[0].values.a).toBeUndefined();
    expect(prev[1].values.a).toBeUndefined();
    expect(prev[2].values.a).toBe(10);
    // no zeros introduced
    expect(prev.some((p) => p.values.a === 0)).toBe(false);
  });

  it("keeps missing keys undefined rather than 0", () => {
    const prev = buildPreviousWindow(
      pts([
        [0, { a: 1, b: 2 }],
        [10, { a: 3 }],
        [20, { a: 4, b: 5 }],
      ])
    );
    // prev[2] = src[0] = {a:1,b:2}
    expect(prev[2].values).toEqual({ a: 1, b: 2 });
    // prev[0], prev[1] out of range
    expect(prev[0].values).toEqual({});
    expect(prev[1].values).toEqual({});
  });

  it("returns empty for degenerate inputs", () => {
    expect(buildPreviousWindow([])).toEqual([]);
    expect(buildPreviousWindow(pts([[5, { a: 1 }]]))).toEqual([]);
    expect(buildPreviousWindow(pts([[5, { a: 1 }], [5, { a: 2 }]]))).toEqual([]);
  });
});

describe("windowDelta", () => {
  it("computes current - previous and nulls missing sides", () => {
    const d = windowDelta({ ts: 0, values: { a: 10, b: 5, c: 1 } }, { ts: -10, values: { a: 3, b: 5 } });
    expect(d).toEqual({ a: 7, b: 0, c: null });
  });
});