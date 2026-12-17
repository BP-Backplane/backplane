import { describe, expect, it } from "vitest";
import { computeClusterStats } from "./clusterStats";
import type { HeartbeatPayload, HostSummary, NodeRecord } from "../types/backplane";

function host(partial: Partial<HostSummary> = {}): HostSummary {
  return {
    hostname: partial.hostname ?? "node",
    os: partial.os ?? "linux",
    kernel: partial.kernel ?? "6.0",
    arch: partial.arch ?? "amd64",
    cpu_cores: partial.cpu_cores ?? 4,
    mem_total_bytes: partial.mem_total_bytes ?? 8 * 1024 ** 3,
    mem_used_bytes: partial.mem_used_bytes ?? 0,
    uptime_sec: 0,
    ...partial,
  };
}

function node(partial: Partial<NodeRecord> & Pick<NodeRecord, "status">): NodeRecord {
  return {
    id: partial.id ?? "n1",
    agent_version: "1.0",
    host: partial.host ?? host(),
    last_heartbeat: partial.last_heartbeat,
    last_seen: "2026-12-17T00:00:00Z",
    created_at: "2026-12-17T00:00:00Z",
    ...partial,
  };
}

function hb(partial: Partial<HeartbeatPayload> = {}): HeartbeatPayload {
  return {
    node_id: "n1",
    timestamp_unix: 1,
    uptime_sec: 0,
    mem_used_bytes: partial.mem_used_bytes ?? 0,
    load1: 0,
    load5: 0,
    load15: 0,
    ...partial,
  };
}

describe("computeClusterStats memory scope", () => {
  it("all online with valid heartbeats: percentage matches used/total caption", () => {
    const stats = computeClusterStats([
      node({ status: "online", host: host({ mem_total_bytes: 8 * 1024 ** 3 }), last_heartbeat: hb({ mem_used_bytes: 2 * 1024 ** 3 }) }),
      node({ id: "n2", status: "online", host: host({ mem_total_bytes: 8 * 1024 ** 3 }), last_heartbeat: hb({ mem_used_bytes: 6 * 1024 ** 3 }) }),
    ]);
    expect(stats.onlineCount).toBe(2);
    expect(stats.mem.sampledCount).toBe(2);
    expect(stats.mem.offlineCount).toBe(0);
    expect(stats.mem.usedBytes).toBe(8 * 1024 ** 3);
    expect(stats.mem.totalBytes).toBe(16 * 1024 ** 3);
    expect(stats.mem.totalAllBytes).toBe(16 * 1024 ** 3);
    expect(stats.mem.pct).toBe(50);
  });

  it("offline nodes excluded from memory numerator and denominator", () => {
    const stats = computeClusterStats([
      node({ status: "online", host: host({ mem_total_bytes: 8 * 1024 ** 3 }), last_heartbeat: hb({ mem_used_bytes: 8 * 1024 ** 3 }) }),
      node({ id: "off", status: "offline", host: host({ mem_total_bytes: 32 * 1024 ** 3, mem_used_bytes: 32 * 1024 ** 3 }) }),
    ]);
    expect(stats.onlineCount).toBe(1);
    expect(stats.mem.sampledCount).toBe(1);
    expect(stats.mem.offlineCount).toBe(1);
    expect(stats.mem.totalBytes).toBe(8 * 1024 ** 3);
    expect(stats.mem.totalAllBytes).toBe(40 * 1024 ** 3);
    expect(stats.mem.pct).toBe(100);
  });

  it("online node without heartbeat does not dilute denominator", () => {
    const stats = computeClusterStats([
      node({ status: "online", host: host({ mem_total_bytes: 8 * 1024 ** 3 }), last_heartbeat: hb({ mem_used_bytes: 4 * 1024 ** 3 }) }),
      node({ id: "no-hb", status: "online", host: host({ mem_total_bytes: 16 * 1024 ** 3 }), last_heartbeat: undefined }),
    ]);
    expect(stats.onlineCount).toBe(2);
    expect(stats.mem.sampledCount).toBe(1);
    expect(stats.mem.totalBytes).toBe(8 * 1024 ** 3);
    expect(stats.mem.pct).toBe(50);
  });

  it("online node with heartbeat but non-finite/negative mem_used is uncollected", () => {
    const stats = computeClusterStats([
      node({ status: "online", host: host({ mem_total_bytes: 8 * 1024 ** 3 }), last_heartbeat: hb({ mem_used_bytes: 4 * 1024 ** 3 }) }),
      node({ id: "bad", status: "online", host: host({ mem_total_bytes: 16 * 1024 ** 3 }), last_heartbeat: hb({ mem_used_bytes: -1 }) }),
    ]);
    expect(stats.mem.sampledCount).toBe(1);
    expect(stats.mem.totalBytes).toBe(8 * 1024 ** 3);
    expect(stats.mem.pct).toBe(50);
  });

  it("no online nodes: pct is null (uncollected), not fake 0", () => {
    const stats = computeClusterStats([node({ id: "off", status: "offline" })]);
    expect(stats.onlineCount).toBe(0);
    expect(stats.mem.sampledCount).toBe(0);
    expect(stats.mem.offlineCount).toBe(1);
    expect(stats.mem.pct).toBeNull();
    expect(stats.mem.usedBytes).toBe(0);
    expect(stats.mem.totalBytes).toBe(0);
  });

  it("online nodes exist but none sampled yet: pct is null (uncollected)", () => {
    const stats = computeClusterStats([
      node({ status: "online", host: host({ mem_total_bytes: 8 * 1024 ** 3 }), last_heartbeat: undefined }),
      node({ id: "n2", status: "online", host: host({ mem_total_bytes: 8 * 1024 ** 3 }), last_heartbeat: undefined }),
    ]);
    expect(stats.onlineCount).toBe(2);
    expect(stats.mem.sampledCount).toBe(0);
    expect(stats.mem.pct).toBeNull();
    expect(stats.mem.totalBytes).toBe(0);
    expect(stats.mem.totalAllBytes).toBe(16 * 1024 ** 3);
  });

  it("real zero usage is distinct from uncollected: pct 0 with used=0", () => {
    const stats = computeClusterStats([
      node({ status: "online", host: host({ mem_total_bytes: 8 * 1024 ** 3 }), last_heartbeat: hb({ mem_used_bytes: 0 }) }),
    ]);
    expect(stats.mem.sampledCount).toBe(1);
    expect(stats.mem.usedBytes).toBe(0);
    expect(stats.mem.totalBytes).toBe(8 * 1024 ** 3);
    expect(stats.mem.pct).toBe(0);
  });

  it("Go zero-value LastHeartbeat (timestamp_unix 0, mem_used_bytes 0) is uncollected: pct null", () => {
    // Go 端 NodeRecord.LastHeartbeat 是值结构体，未采集节点整体序列化为此形态。
    const stats = computeClusterStats([
      node({
        status: "online",
        host: host({ mem_total_bytes: 8 * 1024 ** 3 }),
        last_heartbeat: hb({ timestamp_unix: 0, mem_used_bytes: 0 }),
      }),
    ]);
    expect(stats.onlineCount).toBe(1);
    expect(stats.mem.sampledCount).toBe(0);
    expect(stats.mem.usedBytes).toBe(0);
    expect(stats.mem.totalBytes).toBe(0);
    expect(stats.mem.pct).toBeNull();
  });

  it("Go zero-value LastHeartbeat mixed with real sample: only sample dilutes nothing, null vs 0", () => {
    const stats = computeClusterStats([
      node({
        id: "zero-hb",
        status: "online",
        host: host({ mem_total_bytes: 8 * 1024 ** 3 }),
        last_heartbeat: hb({ timestamp_unix: 0, mem_used_bytes: 0 }),
      }),
      node({
        id: "real",
        status: "online",
        host: host({ mem_total_bytes: 8 * 1024 ** 3 }),
        last_heartbeat: hb({ timestamp_unix: 1700000000, mem_used_bytes: 0 }),
      }),
    ]);
    expect(stats.mem.sampledCount).toBe(1);
    expect(stats.mem.totalBytes).toBe(8 * 1024 ** 3);
    expect(stats.mem.pct).toBe(0);
  });

  it("empty node list", () => {
    const stats = computeClusterStats([]);
    expect(stats.onlineCount).toBe(0);
    expect(stats.mem.sampledCount).toBe(0);
    expect(stats.mem.pct).toBeNull();
    expect(stats.cpuPct).toBe(0);
  });
});

describe("computeClusterStats cpu", () => {
  it("cores-weighted average across online nodes, falls back to summary", () => {
    const stats = computeClusterStats([
      node({ status: "online", host: host({ cpu_cores: 2 }), last_heartbeat: hb({ cpu_usage_pct: 50 }) }),
      node({ id: "n2", status: "online", host: host({ cpu_cores: 6 }), last_heartbeat: hb({ cpu_usage_pct: 100 }) }),
    ]);
    // (50*2 + 100*6) / 8 = 87.5
    expect(stats.cpuPct).toBe(87.5);
  });

  it("no online cores: uses summary.cpu_usage_pct when provided", () => {
    const stats = computeClusterStats([node({ id: "off", status: "offline" })], { cpu_usage_pct: 42 });
    expect(stats.cpuPct).toBe(42);
  });

  it("totalCores sums all nodes, falls back to summary", () => {
    const stats = computeClusterStats([
      node({ status: "online", host: host({ cpu_cores: 4 }) }),
      node({ id: "n2", status: "offline", host: host({ cpu_cores: 8 }) }),
    ]);
    expect(stats.totalCores).toBe(12);
    const fb = computeClusterStats([node({ status: "online", host: host({ cpu_cores: 0 }) })], { cpu_cores_total: 16 });
    expect(fb.totalCores).toBe(16);
  });
});