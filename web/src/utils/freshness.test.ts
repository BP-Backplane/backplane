import { describe, expect, it } from "vitest";
import { computeFreshness, formatFreshnessLabel, parseUnixSeconds } from "./freshness";

const NOW_MS = Date.UTC(2026, 0, 1, 0, 1, 0); // 2026-01-01T00:01:00Z
const NOW_SEC = Math.floor(NOW_MS / 1000);
const isoAt = (sec: number) => new Date(sec * 1000).toISOString();

describe("parseUnixSeconds", () => {
  it("parses ISO 8601 timestamps to unix seconds", () => {
    expect(parseUnixSeconds("2026-01-01T00:00:30.000Z")).toBe(1_767_225_630);
  });

  it("returns 0 for empty / invalid input", () => {
    expect(parseUnixSeconds("")).toBe(0);
    expect(parseUnixSeconds("not-a-date")).toBe(0);
  });
});

describe("formatFreshnessLabel", () => {
  it("buckets age into relative labels", () => {
    expect(formatFreshnessLabel(0)).toBe("刚刚更新");
    expect(formatFreshnessLabel(2)).toBe("刚刚更新");
    expect(formatFreshnessLabel(3)).toBe("3 秒前更新");
    expect(formatFreshnessLabel(59)).toBe("59 秒前更新");
    expect(formatFreshnessLabel(60)).toBe("1 分钟前更新");
    expect(formatFreshnessLabel(3599)).toBe("59 分钟前更新");
    expect(formatFreshnessLabel(3600)).toBe("1 小时前更新");
    expect(formatFreshnessLabel(90_000)).toBe("25 小时前更新");
  });

  it("floors fractional ages and guards invalid input", () => {
    expect(formatFreshnessLabel(3.9)).toBe("3 秒前更新");
    expect(formatFreshnessLabel(-1)).toBe("未知");
    expect(formatFreshnessLabel(Number.NaN)).toBe("未知");
  });
});

describe("computeFreshness", () => {
  it("uses lastHeartbeatUnix when available and marks fresh under threshold", () => {
    const res = computeFreshness("", NOW_SEC - 5, NOW_MS);
    expect(res).toEqual({ ageSec: 5, label: "5 秒前更新", stale: false });
  });

  it("keeps stale true exactly at threshold and beyond", () => {
    expect(computeFreshness("", NOW_SEC - 20, NOW_MS)).toEqual({
      ageSec: 20,
      label: "20 秒前更新",
      stale: false,
    });
    expect(computeFreshness("", NOW_SEC - 21, NOW_MS).stale).toBe(true);
  });

  it("honors a custom staleAfterSec", () => {
    expect(computeFreshness("", NOW_SEC - 29, NOW_MS, 30).stale).toBe(false);
    expect(computeFreshness("", NOW_SEC - 31, NOW_MS, 30).stale).toBe(true);
  });

  it("falls back to lastSeenISO when heartbeat timestamp is missing", () => {
    const res = computeFreshness(isoAt(NOW_SEC - 10), undefined, NOW_MS);
    expect(res).toEqual({ ageSec: 10, label: "10 秒前更新", stale: false });
  });

  it("falls back to lastSeenISO when heartbeat timestamp is invalid (0 / NaN)", () => {
    expect(computeFreshness(isoAt(NOW_SEC - 40), 0, NOW_MS).stale).toBe(true);
    expect(computeFreshness(isoAt(NOW_SEC - 40), Number.NaN, NOW_MS).label).toBe("40 秒前更新");
  });

  it("prefers heartbeat timestamp over lastSeenISO", () => {
    const res = computeFreshness(isoAt(NOW_SEC - 300), NOW_SEC - 2, NOW_MS);
    expect(res).toEqual({ ageSec: 2, label: "刚刚更新", stale: false });
  });

  it("returns unknown + stale when both timestamps are invalid", () => {
    expect(computeFreshness("", undefined, NOW_MS)).toEqual({ ageSec: 0, label: "未知", stale: true });
    expect(computeFreshness("garbage", undefined, NOW_MS).stale).toBe(true);
  });

  it("clamps negative age (clock skew) to zero and stays fresh", () => {
    const res = computeFreshness("", NOW_SEC + 30, NOW_MS);
    expect(res).toEqual({ ageSec: 0, label: "刚刚更新", stale: false });
  });

  it("reports hour-scale labels for long outages", () => {
    const res = computeFreshness(isoAt(NOW_SEC - 3 * 3600), undefined, NOW_MS);
    expect(res).toEqual({ ageSec: 3 * 3600, label: "3 小时前更新", stale: true });
  });
});