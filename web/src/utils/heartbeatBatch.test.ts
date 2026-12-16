import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { HeartbeatPayload, NodeRecord } from "../types/backplane";
import {
  HEARTBEAT_STATUS_HISTORY_LIMIT,
  applyHeartbeats,
  createHeartbeatBatcher,
  heartbeatBucketMinute,
  mergeHeartbeat,
} from "./heartbeatBatch";

const NOW_MS = Date.UTC(2026, 0, 1, 0, 0, 30); // 2026-01-01T00:00:30Z
const NOW_ISO = new Date(NOW_MS).toISOString();

function makeNode(id: string, history?: { m: number; up: boolean }[]): NodeRecord {
  return {
    id,
    status: "offline",
    agent_version: "1.0.0",
    host: { hostname: id } as NodeRecord["host"],
    last_seen: "1970-01-01T00:00:00.000Z",
    created_at: "1970-01-01T00:00:00.000Z",
    status_history: history,
  };
}

function makeHeartbeat(overrides: Partial<HeartbeatPayload> = {}): HeartbeatPayload {
  return {
    node_id: "n1",
    timestamp_unix: 1_767_225_630,
    uptime_sec: 100,
    mem_used_bytes: 2048,
    load1: 0.5,
    load5: 0.4,
    load15: 0.3,
    ...overrides,
  };
}

describe("heartbeatBucketMinute", () => {
  it("floors timestamp to the minute", () => {
    expect(heartbeatBucketMinute(1_767_225_630, NOW_MS)).toBe(1_767_225_600);
  });

  it("falls back to current time when timestamp is 0/undefined", () => {
    const floorNow = Math.floor(NOW_MS / 1000);
    expect(heartbeatBucketMinute(0, NOW_MS)).toBe(floorNow - (floorNow % 60));
    expect(heartbeatBucketMinute(undefined, NOW_MS)).toBe(floorNow - (floorNow % 60));
  });
});

describe("mergeHeartbeat", () => {
  it("marks online, sets last_seen / last_heartbeat and pushes first minute bucket", () => {
    const node = makeNode("n1");
    const hb = makeHeartbeat();
    const merged = mergeHeartbeat(node, hb, { nowISO: NOW_ISO, nowMs: NOW_MS });
    expect(merged.status).toBe("online");
    expect(merged.last_seen).toBe(NOW_ISO);
    expect(merged.last_heartbeat).toBe(hb);
    expect(merged.status_history).toEqual([{ m: 1_767_225_600, up: true }]);
    expect(merged.id).toBe("n1");
    expect(merged.host).toBe(node.host);
  });

  it("does not duplicate a bucket in the same minute", () => {
    const history = [{ m: 1_767_225_600, up: true }];
    const node = makeNode("n1", history);
    const merged = mergeHeartbeat(node, makeHeartbeat({ timestamp_unix: 1_767_225_650 }), {
      nowISO: NOW_ISO,
      nowMs: NOW_MS,
    });
    expect(merged.status_history).toEqual(history);
  });

  it("pushes a new bucket when minute advances", () => {
    const node = makeNode("n1", [{ m: 1_767_225_600, up: true }]);
    const merged = mergeHeartbeat(node, makeHeartbeat({ timestamp_unix: 1_767_225_660 }), {
      nowISO: NOW_ISO,
      nowMs: NOW_MS,
    });
    expect(merged.status_history).toEqual([
      { m: 1_767_225_600, up: true },
      { m: 1_767_225_660, up: true },
    ]);
  });

  it("trims status_history to the latest 24 buckets", () => {
    const old = Array.from({ length: 24 }, (_, i) => ({ m: 1_767_225_600 - (24 - i) * 60, up: true }));
    const node = makeNode("n1", old);
    const merged = mergeHeartbeat(node, makeHeartbeat({ timestamp_unix: 1_767_225_660 }), {
      nowISO: NOW_ISO,
      nowMs: NOW_MS,
    });
    expect(merged.status_history).toHaveLength(HEARTBEAT_STATUS_HISTORY_LIMIT);
    expect(merged.status_history?.[0]?.m).toBe(1_767_225_600 - 23 * 60); // oldest kept after trim
    expect(merged.status_history?.at(-1)?.m).toBe(1_767_225_660);
  });
});

describe("applyHeartbeats", () => {
  it("returns the same array when there are no updates", () => {
    const nodes = [makeNode("n1")];
    expect(applyHeartbeats(nodes, new Map(), { nowMs: NOW_MS })).toBe(nodes);
  });

  it("merges only matching nodes and keeps identity / order for the rest", () => {
    const a = makeNode("a");
    const b = makeNode("b");
    const c = makeNode("c");
    const updates = new Map<string, HeartbeatPayload>([["b", makeHeartbeat({ node_id: "b" })]]);
    const next = applyHeartbeats([a, b, c], updates, { nowMs: NOW_MS });
    expect(next).toHaveLength(3);
    expect(next[0]).toBe(a);
    expect(next[2]).toBe(c);
    expect(next[1]).not.toBe(b);
    expect(next[1].status).toBe("online");
  });

  it("ignores updates for unknown node ids", () => {
    const a = makeNode("a");
    const updates = new Map<string, HeartbeatPayload>([["zzz", makeHeartbeat()]]);
    expect(applyHeartbeats([a], updates, { nowMs: NOW_MS })).toEqual([a]);
  });
});

describe("createHeartbeatBatcher", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("coalesces multiple heartbeats and flushes once per interval", () => {
    const flushed: Map<string, HeartbeatPayload>[] = [];
    const batcher = createHeartbeatBatcher({
      onFlush: (u) => flushed.push(u),
      intervalMs: 1000,
    });
    batcher.record("a", makeHeartbeat({ node_id: "a", uptime_sec: 1 }));
    batcher.record("b", makeHeartbeat({ node_id: "b", uptime_sec: 2 }));
    batcher.record("a", makeHeartbeat({ node_id: "a", uptime_sec: 3 }));
    vi.advanceTimersByTime(1000);
    expect(flushed).toHaveLength(1);
    expect(Array.from(flushed[0].keys()).sort()).toEqual(["a", "b"]);
    expect(flushed[0].get("a")?.uptime_sec).toBe(3);

    // 再次记录 -> 下一次 interval 再 flush 一次
    batcher.record("a", makeHeartbeat({ node_id: "a", uptime_sec: 4 }));
    vi.advanceTimersByTime(1000);
    expect(flushed).toHaveLength(2);
    batcher.dispose();
  });

  it("flush() applies pending updates immediately and cancels the timer", () => {
    const flushed: Map<string, HeartbeatPayload>[] = [];
    const batcher = createHeartbeatBatcher({ onFlush: (u) => flushed.push(u), intervalMs: 1000 });
    batcher.record("a", makeHeartbeat());
    batcher.flush();
    expect(flushed).toHaveLength(1);
    vi.advanceTimersByTime(5000);
    expect(flushed).toHaveLength(1);
    batcher.dispose();
  });

  it("dispose() cancels pending flush", () => {
    const onFlush = vi.fn();
    const batcher = createHeartbeatBatcher({ onFlush, intervalMs: 1000 });
    batcher.record("a", makeHeartbeat());
    batcher.dispose();
    vi.advanceTimersByTime(5000);
    expect(onFlush).not.toHaveBeenCalled();
  });
});