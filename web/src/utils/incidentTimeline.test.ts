import { describe, expect, it } from "vitest";
import {
  computeIncidentStats,
  correlateSiblingAlerts,
  filterMetricsInWindow,
  incidentWindow,
  isMetricInWindow,
  parseIncidentLogTime,
  splitIncidentKernelLogs,
} from "./incidentTimeline";
import type { AlertEvent, DmesgEntry, HostMetricSample } from "../types/backplane";

function event(partial: Partial<AlertEvent>): AlertEvent {
  return {
    id: "e1",
    rule_id: "r1",
    rule_type: "cpu_high",
    node_id: "node-a",
    hostname: "host-a",
    severity: "warning",
    title: "CPU 高负载",
    detail: "load 9.5",
    status: "firing",
    triggered_at_unix: 1700000000,
    ...partial,
  };
}

function metric(ts: number, cpu: number, mem: number): HostMetricSample {
  return {
    ts,
    cpu_pct: cpu,
    mem_used_pct: mem,
    mem_used_bytes: 0,
    mem_total_bytes: 0,
    net_rx_bps: 0,
    net_tx_bps: 0,
    disk_read_bps: 0,
    disk_write_bps: 0,
    disk_iops: 0,
  };
}

function log(time: string | undefined, message: string): DmesgEntry {
  return { level: "info", message, time };
}

const WIN = { startTs: 1700000000 - 900, endTs: 1700000000 + 900 };

describe("incidentWindow / isMetricInWindow / filterMetricsInWindow", () => {
  it("computes +/-15 minute window around trigger", () => {
    const w = incidentWindow(1700000000);
    expect(w.startTs).toBe(1700000000 - 900);
    expect(w.endTs).toBe(1700000000 + 900);
  });

  it("respects custom radius", () => {
    const w = incidentWindow(1700000000, 300);
    expect(w.startTs).toBe(1699999700);
    expect(w.endTs).toBe(1700000300);
  });

  it("flags samples inside window", () => {
    expect(isMetricInWindow(metric(WIN.startTs, 1, 1), WIN)).toBe(true);
    expect(isMetricInWindow(metric(WIN.endTs, 1, 1), WIN)).toBe(true);
    expect(isMetricInWindow(metric(WIN.startTs - 1, 1, 1), WIN)).toBe(false);
    expect(isMetricInWindow(metric(WIN.endTs + 1, 1, 1), WIN)).toBe(false);
  });

  it("filters out-of-window metrics keeping order", () => {
    const list = [
      metric(WIN.startTs - 100, 10, 20),
      metric(WIN.startTs + 50, 30, 40),
      metric(WIN.endTs - 50, 50, 60),
      metric(WIN.endTs + 100, 70, 80),
    ];
    const out = filterMetricsInWindow(list, WIN);
    expect(out).toHaveLength(2);
    expect(out[0].ts).toBe(WIN.startTs + 50);
    expect(out[1].ts).toBe(WIN.endTs - 50);
  });
});

describe("computeIncidentStats", () => {
  it("zero stats for empty input", () => {
    const s = computeIncidentStats([]);
    expect(s).toEqual({
      count: 0,
      cpuMax: 0,
      cpuAvg: 0,
      memMax: 0,
      memAvg: 0,
      diskReadMax: 0,
      diskWriteMax: 0,
      iopsMax: 0,
    });
  });

  it("aggregates max/avg", () => {
    const s = computeIncidentStats([
      metric(100, 10, 20),
      metric(200, 30, 40),
    ]);
    expect(s.count).toBe(2);
    expect(s.cpuMax).toBe(30);
    expect(s.cpuAvg).toBe(20);
    expect(s.memMax).toBe(40);
    expect(s.memAvg).toBe(30);
  });
});

describe("parseIncidentLogTime", () => {
  it("parses ISO 8601 to unix seconds", () => {
    expect(parseIncidentLogTime("2023-11-14T22:13:20Z")).toBe(1700000000);
  });

  it("returns null for missing/blank/unparsable", () => {
    expect(parseIncidentLogTime(undefined)).toBeNull();
    expect(parseIncidentLogTime("   ")).toBeNull();
    expect(parseIncidentLogTime("not-a-time")).toBeNull();
  });

  it("parses syslog style Mon d HH:MM:SS with inferred year", () => {
    // now chosen as 2023-11-14T22:13:20Z -> infer 2023
    const now = 1700000000;
    expect(parseIncidentLogTime("Nov 14 22:13:20", now)).toBe(1700000000);
    // if inferred ts is far in the future, year rolls back one year
    expect(parseIncidentLogTime("Dec 31 23:59:59", now)).toBeLessThan(now);
  });
});

describe("splitIncidentKernelLogs", () => {
  it("splits timestamped-correlated vs untimestamped, sorts correlated", () => {
    const ev = event({ triggered_at_unix: 1700000000 });
    const split = splitIncidentKernelLogs(
      [
        log(undefined, "no timestamp entry"),
        log("2023-11-14T22:14:00Z", "in window later"),
        log("2023-11-14T22:12:30Z", "in window earlier"),
        log("2023-11-14T21:00:00Z", "way out window"),
      ],
      ev
    );
    expect(split.correlated.map((c) => c.entry.message)).toEqual([
      "in window earlier",
      "in window later",
    ]);
    expect(split.untimestamped.map((e) => entryName(e))).toEqual([
      "no timestamp entry",
    ]);
  });

  function entryName(e: { message: string }): string {
    return e.message;
  }
});

describe("correlateSiblingAlerts", () => {
  it("returns same-node alerts in window excluding self, sorted by trigger", () => {
    const ev = event({ id: "e1", node_id: "node-a", triggered_at_unix: 1700000000 });
    const other = event({ id: "e2", node_id: "node-a", triggered_at_unix: 1699999990 });
    const self = event({ id: "e1", node_id: "node-a", triggered_at_unix: 1700000000 });
    const otherNode = event({ id: "e3", node_id: "node-b", triggered_at_unix: 1700000000 });
    const outWindow = event({ id: "e4", node_id: "node-a", triggered_at_unix: 1699990000 });
    const result = correlateSiblingAlerts([outWindow, otherNode, other, self], ev);
    expect(result.map((r) => r.id)).toEqual(["e2"]);
  });

  it("returns empty when no siblings", () => {
    const ev = event({ id: "e1", triggered_at_unix: 1700000000 });
    expect(correlateSiblingAlerts([ev], ev)).toHaveLength(0);
  });
});