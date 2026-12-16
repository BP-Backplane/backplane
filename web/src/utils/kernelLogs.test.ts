import { describe, expect, it } from "vitest";
import {
  KERNEL_LOG_RETENTION_CAP,
  LEVEL_FILTERS,
  canonicalizeLevel,
  countByLevel,
  detectKernelLogFamily,
  levelBadgeText,
  levelBadgeTone,
  matchesLevelFilter,
  needsKernelLogResync,
  platformOriginLabel,
  resolveEntrySourceFamily,
  sourceBadgeText,
  type LevelFilterId,
} from "./kernelLogs";
import type { DmesgEntry } from "../types/backplane";

function entry(partial: Partial<DmesgEntry>): DmesgEntry {
  return { level: "info", message: "m", ...partial };
}

describe("detectKernelLogFamily", () => {
  it("detects windows/darwin/linux variants", () => {
    expect(detectKernelLogFamily("windows")).toBe("windows");
    expect(detectKernelLogFamily("Microsoft Windows 11 Pro")).toBe("windows");
    expect(detectKernelLogFamily("Windows Server 2022")).toBe("windows");
    expect(detectKernelLogFamily("Darwin")).toBe("darwin");
    expect(detectKernelLogFamily("macOS")).toBe("darwin");
    expect(detectKernelLogFamily("linux")).toBe("linux");
    expect(detectKernelLogFamily("Ubuntu 22.04 LTS")).toBe("linux");
    // "darwin" must not be misdetected via a "win" substring of "windows".
    expect(detectKernelLogFamily("darwin")).toBe("darwin");
  });
  it("returns unknown for empty/garbage input", () => {
    expect(detectKernelLogFamily(undefined)).toBe("unknown");
    expect(detectKernelLogFamily("")).toBe("unknown");
    expect(detectKernelLogFamily("freebsd")).toBe("unknown");
  });
});

describe("resolveEntrySourceFamily", () => {
  it("maps backend source strings", () => {
    expect(resolveEntrySourceFamily({ source: "dmesg" }, "linux")).toBe("linux");
    expect(resolveEntrySourceFamily({ source: "journal-k" }, "windows")).toBe("linux");
    expect(resolveEntrySourceFamily({ source: "macos-log" }, "linux")).toBe("darwin");
    expect(resolveEntrySourceFamily({ source: "windows-eventlog" }, "linux")).toBe("windows");
  });
  it("falls back to default family for legacy empty/unknown sources", () => {
    expect(resolveEntrySourceFamily({ source: "" }, "darwin")).toBe("darwin");
    expect(resolveEntrySourceFamily({}, "windows")).toBe("windows");
    expect(resolveEntrySourceFamily({ source: "weird-src" }, "windows")).toBe("windows");
  });
});

describe("platformOriginLabel", () => {
  it("shows family-level banners without entry", () => {
    expect(platformOriginLabel("linux")).toContain("dmesg");
    expect(platformOriginLabel("darwin")).toContain("Unified Kernel Log");
    expect(platformOriginLabel("windows")).toContain("System 事件日志");
  });
  it("shows journal fallback for journal-k entries on linux", () => {
    const label = platformOriginLabel("linux", { source: "journal-k" });
    expect(label).toContain("journalctl -k");
  });
  it("follows entry source even when default family differs", () => {
    expect(platformOriginLabel("linux", { source: "windows-eventlog" })).toContain("System 事件日志");
  });
});

describe("canonicalizeLevel", () => {
  it("maps syslog levels", () => {
    expect(canonicalizeLevel("emerg")).toBe("critical");
    expect(canonicalizeLevel("alert")).toBe("critical");
    expect(canonicalizeLevel("crit")).toBe("critical");
    expect(canonicalizeLevel("err")).toBe("err");
    expect(canonicalizeLevel("warn")).toBe("warn");
    expect(canonicalizeLevel("notice")).toBe("notice");
    expect(canonicalizeLevel("info")).toBe("info");
    expect(canonicalizeLevel("debug")).toBe("debug");
  });
  it("maps windows/macOS synonyms case-insensitively", () => {
    expect(canonicalizeLevel("Critical")).toBe("critical");
    expect(canonicalizeLevel("Error")).toBe("err");
    expect(canonicalizeLevel("Warning")).toBe("warn");
    expect(canonicalizeLevel("Information")).toBe("info");
    expect(canonicalizeLevel("Verbose")).toBe("debug");
    expect(canonicalizeLevel("Fault")).toBe("critical");
    expect(canonicalizeLevel("default")).toBe("notice");
  });
  it("maps numeric Windows levels", () => {
    // Windows numeric Level: 1=Critical, 2=Error, 3=Warning, 4=Information, 5=Verbose.
    expect(canonicalizeLevel("1")).toBe("critical");
    expect(canonicalizeLevel("2")).toBe("err");
    expect(canonicalizeLevel("3")).toBe("warn");
    expect(canonicalizeLevel("4")).toBe("info");
    expect(canonicalizeLevel("5")).toBe("debug");
  });
  it("defaults unknown/missing levels to info so nothing vanishes", () => {
    expect(canonicalizeLevel("")).toBe("info");
    expect(canonicalizeLevel(undefined)).toBe("info");
    expect(canonicalizeLevel("unknown")).toBe("info");
  });
});

describe("matchesLevelFilter / countByLevel", () => {
  it("critical filter catches emerg/alert/crit variants", () => {
    expect(matchesLevelFilter("emerg", "critical")).toBe(true);
    expect(matchesLevelFilter("ALERT", "critical")).toBe(true);
    expect(matchesLevelFilter("crit", "critical")).toBe(true);
    expect(matchesLevelFilter("err", "critical")).toBe(false);
  });
  it("mixed-spelling levels are counted in the right buckets", () => {
    const counts = countByLevel([
      entry({ level: "err" }),
      entry({ level: "Error" }),
      entry({ level: "Warning" }),
      entry({ level: "warn" }),
      entry({ level: "Information" }),
      entry({ level: "Fault" }),
      entry({ level: "Debug" }),
      entry({ level: "Verbose" }),
      entry({ level: "" }),
      entry({ level: "unknown" }),
    ]);
    expect(counts.all).toBe(10);
    expect(counts.err).toBe(2);
    expect(counts.warn).toBe(2);
    expect(counts.info).toBe(3); // Information + "" + unknown
    expect(counts.debug).toBe(2);
    expect(counts.critical).toBe(1); // Fault
    expect(counts.notice).toBe(0);
  });
  it("every declared filter has a count key", () => {
    const counts = countByLevel([]);
    for (const f of LEVEL_FILTERS) {
      expect(counts[f.id as LevelFilterId]).toBe(0);
    }
  });
});

describe("sourceBadgeText / levelBadge helpers", () => {
  it("renders friendly badges for known sources", () => {
    expect(sourceBadgeText({ source: "dmesg" })).toBe("dmesg");
    expect(sourceBadgeText({ source: "journal-k" })).toBe("journalctl -k");
    expect(sourceBadgeText({ source: "macos-log" })).toBe("macos-log");
    expect(sourceBadgeText({ source: "windows-eventlog" })).toBe("eventlog");
  });
  it("hides badges for legacy entries", () => {
    expect(sourceBadgeText({})).toBe("");
    expect(sourceBadgeText({ source: "" })).toBe("");
  });
  it("levelBadgeText shows raw level or info fallback", () => {
    expect(levelBadgeText("ERR")).toBe("err");
    expect(levelBadgeText("")).toBe("info");
  });
  it("levelBadgeTone groups by canonical level", () => {
    expect(levelBadgeTone("crit")).toBe(levelBadgeTone("Fault"));
    expect(levelBadgeTone("warning")).toBe(levelBadgeTone("Warning"));
    expect(levelBadgeTone("information")).toBe(levelBadgeTone("Information"));
    expect(levelBadgeTone("info")).toBe(levelBadgeTone("info"));
    expect(levelBadgeTone("")).toBe(levelBadgeTone("info"));
  });
});

describe("needsKernelLogResync (retention-cap stall detection)", () => {
  it("exports the default Master retention cap", () => {
    expect(KERNEL_LOG_RETENTION_CAP).toBe(100000);
  });
  it("flags a cursor pinned at the full archive (delta would stay empty forever)", () => {
    // Master 归档满 100000 条、前端 since_idx 也是 100000：merged[100000:] 恒为空。
    expect(needsKernelLogResync({ sinceIdx: 100000, total: 100000 })).toBe(true);
  });
  it("flags any cursor while the archive sits at the cap (eviction in effect)", () => {
    expect(needsKernelLogResync({ sinceIdx: 99500, total: 100000 })).toBe(true);
    expect(needsKernelLogResync({ sinceIdx: 0, total: 100000 })).toBe(true);
  });
  it("flags a stale cursor past the archive (eviction/reset shrank it)", () => {
    expect(needsKernelLogResync({ sinceIdx: 5000, total: 3000 })).toBe(true);
  });
  it("stays false while caught up below the cap (incremental still works)", () => {
    expect(needsKernelLogResync({ sinceIdx: 5000, total: 5000 })).toBe(false);
    expect(needsKernelLogResync({ sinceIdx: 100, total: 99999 })).toBe(false);
  });
  it("honors a custom (e.g. smaller) retention cap", () => {
    expect(needsKernelLogResync({ sinceIdx: 5000, total: 5000, retentionCap: 5000 })).toBe(true);
    expect(needsKernelLogResync({ sinceIdx: 4999, total: 5000, retentionCap: 5000 })).toBe(true);
    expect(needsKernelLogResync({ sinceIdx: 4999, total: 5000, retentionCap: 100000 })).toBe(false);
  });
  it("ignores unknown/empty totals (legacy Master or empty archive)", () => {
    expect(needsKernelLogResync({ sinceIdx: 100000, total: Number.NaN })).toBe(false);
    expect(needsKernelLogResync({ sinceIdx: 100, total: 0 })).toBe(false);
  });
});
