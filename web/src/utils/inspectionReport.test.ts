import { describe, expect, it } from "vitest";
import { exportInspectionCSV, resultSeverity, sortResultsWithAnomaliesFirst, type InspectionResult } from "./inspectionReport";

function result(partial: Partial<InspectionResult> & { node_id: string; status: InspectionResult["status"] }): InspectionResult {
  return { name: partial.node_id, ...partial };
}

describe("resultSeverity", () => {
  it("falls back to offline for offline status", () => {
    expect(resultSeverity(result({ node_id: "a", status: "offline" }))).toBe("offline");
  });

  it("prefers explicit severity over status fallback", () => {
    expect(resultSeverity(result({ node_id: "a", status: "success", severity: "warning" }))).toBe("warning");
    expect(resultSeverity(result({ node_id: "a", status: "failed", severity: "error" }))).toBe("error");
  });

  it("defaults to ok for success without severity", () => {
    expect(resultSeverity(result({ node_id: "a", status: "success" }))).toBe("ok");
  });
});

describe("sortResultsWithAnomaliesFirst", () => {
  it("puts critical, error, warning before ok and offline", () => {
    const sorted = sortResultsWithAnomaliesFirst([
      result({ node_id: "ok", status: "success" }),
      result({ node_id: "offline", status: "offline" }),
      result({ node_id: "warn", status: "success", severity: "warning" }),
      result({ node_id: "err", status: "failed", severity: "error" }),
      result({ node_id: "crit", status: "success", severity: "critical" }),
    ]);
    expect(sorted.map((r) => r.node_id)).toEqual(["crit", "err", "warn", "ok", "offline"]);
  });

  it("distinguishes offline vs error vs anomaly without mutating input", () => {
    const input = [
      result({ node_id: "offline", status: "offline", message: "节点离线" }),
      result({ node_id: "err", status: "failed", severity: "error", message: "巡检命令执行失败：boom" }),
      result({ node_id: "anomaly", status: "success", severity: "critical", findings: [{ check: "disks", severity: "critical", summary: "磁盘故障" }] }),
    ];
    const sorted = sortResultsWithAnomaliesFirst(input);
    expect(sorted.map((r) => r.node_id)).toEqual(["anomaly", "err", "offline"]);
    expect(input.map((r) => r.node_id)).toEqual(["offline", "err", "anomaly"]);
  });
});

describe("exportInspectionCSV", () => {
  it("escapes quotes, commas and newlines", () => {
    const csv = exportInspectionCSV([
      result({ node_id: 'n"1', name: "x,y", status: "success", message: "a,b\nb,c" }),
    ]);
    expect(csv).toBe('"n""1","x,y",success,ok,"a,b\nb,c"');
  });

  it("joins findings summaries and falls back to message", () => {
    const csv = exportInspectionCSV([
      result({ node_id: "a", status: "success", findings: [{ check: "disks", severity: "warning", summary: "sda 异常" }, { check: "kernel", severity: "warning", summary: "BUG" }] }),
      result({ node_id: "b", status: "offline", message: "节点离线" }),
    ]);
    expect(csv).toBe('a,a,success,ok,sda 异常; BUG\nb,b,offline,offline,节点离线');
  });
});