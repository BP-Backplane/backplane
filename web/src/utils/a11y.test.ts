import { describe, expect, it } from "vitest";
import { stepHighlightIndex } from "./a11y";

describe("stepHighlightIndex", () => {
  it("wraps around at the end for ArrowDown", () => {
    expect(stepHighlightIndex("ArrowDown", 0, 3)).toBe(1);
    expect(stepHighlightIndex("ArrowDown", 2, 3)).toBe(0);
  });

  it("wraps around at the start for ArrowUp", () => {
    expect(stepHighlightIndex("ArrowUp", 2, 3)).toBe(1);
    expect(stepHighlightIndex("ArrowUp", 0, 3)).toBe(2);
  });

  it("starts from the beginning for ArrowDown with no current highlight", () => {
    expect(stepHighlightIndex("ArrowDown", -1, 3)).toBe(0);
  });

  it("starts from the end for ArrowUp with no current highlight", () => {
    expect(stepHighlightIndex("ArrowUp", -1, 3)).toBe(2);
  });

  it("handles Home and End", () => {
    expect(stepHighlightIndex("Home", 1, 4)).toBe(0);
    expect(stepHighlightIndex("End", 1, 4)).toBe(3);
    expect(stepHighlightIndex("Home", -1, 1)).toBe(0);
    expect(stepHighlightIndex("End", -1, 1)).toBe(0);
  });

  it("treats out-of-range current indices as no highlight", () => {
    expect(stepHighlightIndex("ArrowDown", 99, 3)).toBe(0);
    expect(stepHighlightIndex("ArrowUp", 99, 3)).toBe(2);
  });

  it("returns -1 for an empty list", () => {
    expect(stepHighlightIndex("ArrowDown", 0, 0)).toBe(-1);
    expect(stepHighlightIndex("ArrowUp", -1, 0)).toBe(-1);
    expect(stepHighlightIndex("Home", 0, 0)).toBe(-1);
    expect(stepHighlightIndex("End", 0, 0)).toBe(-1);
  });

  it("works with a single item", () => {
    expect(stepHighlightIndex("ArrowDown", 0, 1)).toBe(0);
    expect(stepHighlightIndex("ArrowUp", 0, 1)).toBe(0);
  });
});