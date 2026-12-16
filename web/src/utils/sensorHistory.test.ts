import { describe, expect, it } from "vitest";
import type { SensorSnapshot } from "../types/backplane";
import {
  appendLiveSample,
  initialSensorHistoryState,
  mergeSensorSnapshots,
  reduceTopologyHistory,
  resetSensorSnapshots,
  SENSOR_HISTORY_MAX_POINTS,
  SENSOR_HISTORY_SPAN_SEC,
} from "./sensorHistory";

const NOW = 1_796_700_000;

function snap(ts: number, temp = 50): SensorSnapshot {
  return { ts, temps: [{ name: "cpu_package", value: temp }] };
}

function tsValues(snaps: SensorSnapshot[]): number[] {
  return snaps.map((s) => s.ts);
}

describe("sensorHistory", () => {
  describe("initialSensorHistoryState / resetSensorSnapshots", () => {
    it("undefined/empty history yields empty snapshots (node without history)", () => {
      expect(resetSensorSnapshots(undefined, NOW)).toEqual([]);
      expect(resetSensorSnapshots([], NOW)).toEqual([]);
      expect(initialSensorHistoryState("node-a", undefined, NOW)).toEqual({ nodeId: "node-a", snapshots: [] });
    });

    it("normalizes: drops samples older than 24h and sorts ascending", () => {
      const hist = [snap(NOW - 10), snap(NOW - 300), snap(NOW - SENSOR_HISTORY_SPAN_SEC - 5)];
      expect(tsValues(resetSensorSnapshots(hist, NOW))).toEqual([NOW - 300, NOW - 10]);
    });

    it("caps at SENSOR_HISTORY_MAX_POINTS keeping the newest samples", () => {
      const count = SENSOR_HISTORY_MAX_POINTS + 50;
      const hist = Array.from({ length: count }, (_, i) => snap(NOW - (count - i)));
      const out = resetSensorSnapshots(hist, NOW);
      expect(out).toHaveLength(SENSOR_HISTORY_MAX_POINTS);
      expect(out[0].ts).toBe(NOW - SENSOR_HISTORY_MAX_POINTS);
      expect(out[out.length - 1].ts).toBe(NOW - 1);
    });
  });

  describe("mergeSensorSnapshots (24h backfill hydration)", () => {
    it("dedupes by ts with preferred winning over fallback", () => {
      const preferred = [snap(NOW - 100, 60), snap(NOW - 50, 61)];
      const fallback = [snap(NOW - 100, 40), snap(NOW - 300, 62)];
      const merged = mergeSensorSnapshots(preferred, fallback, NOW);
      expect(merged.map((s) => [s.ts, s.temps[0].value])).toEqual([
        [NOW - 300, 62],
        [NOW - 100, 60],
        [NOW - 50, 61],
      ]);
    });

    it("merges live samples with backfilled history, sorted and deduped", () => {
      const prev = [snap(NOW - 100, 60), snap(NOW - 50, 61)];
      const hist24 = [snap(NOW - 3600, 40), snap(NOW - 100, 99)];
      const merged = mergeSensorSnapshots(prev, hist24, NOW);
      expect(merged.map((s) => [s.ts, s.temps[0].value])).toEqual([
        [NOW - 3600, 40],
        [NOW - 100, 60],
        [NOW - 50, 61],
      ]);
    });

    it("drops samples older than the 24h window", () => {
      const prev = [snap(NOW - SENSOR_HISTORY_SPAN_SEC - 1, 60), snap(NOW - 10, 61)];
      expect(tsValues(mergeSensorSnapshots(prev, [], NOW))).toEqual([NOW - 10]);
    });
  });

  describe("reduceTopologyHistory (node-switch isolation)", () => {
    it("resets to the new node's history on node switch, never keeping old-node samples", () => {
      let state = initialSensorHistoryState("node-a", [snap(NOW - 100, 70), snap(NOW - 50, 71)], NOW);
      state = reduceTopologyHistory(state, "node-b", [snap(NOW - 200, 40)], NOW);
      expect(state.nodeId).toBe("node-b");
      expect(tsValues(state.snapshots)).toEqual([NOW - 200]);
    });

    it("resets to empty when the new node has no sensor_history (old bug kept previous node's history)", () => {
      let state = initialSensorHistoryState("node-a", [snap(NOW - 100, 70)], NOW);
      state = reduceTopologyHistory(state, "node-b", undefined, NOW);
      expect(state.nodeId).toBe("node-b");
      expect(state.snapshots).toEqual([]);
      state = reduceTopologyHistory(state, "node-c", [], NOW);
      expect(state.snapshots).toEqual([]);
    });

    it("merges within the same node with topo history preferred", () => {
      let state = initialSensorHistoryState("node-a", [snap(NOW - 100, 70)], NOW);
      state = reduceTopologyHistory(state, "node-a", [snap(NOW - 50, 80)], NOW);
      expect(state.nodeId).toBe("node-a");
      expect(state.snapshots.map((s) => [s.ts, s.temps[0].value])).toEqual([
        [NOW - 100, 70],
        [NOW - 50, 80],
      ]);
    });

    it("keeps existing snapshots when same-node topo history is empty", () => {
      let state = initialSensorHistoryState("node-a", [snap(NOW - 100, 70)], NOW);
      state = reduceTopologyHistory(state, "node-a", [], NOW);
      expect(tsValues(state.snapshots)).toEqual([NOW - 100]);
    });
  });

  describe("appendLiveSample", () => {
    it("appends a strictly newer sample", () => {
      const out = appendLiveSample([snap(100, 60)], snap(200, 61));
      expect(out.map((s) => [s.ts, s.temps[0].value])).toEqual([
        [100, 60],
        [200, 61],
      ]);
    });

    it("rejects samples not newer than the last point (returns same array)", () => {
      const prev = [snap(200)];
      expect(appendLiveSample(prev, snap(200))).toBe(prev);
      expect(appendLiveSample(prev, snap(100))).toBe(prev);
    });

    it("drops samples outside the 24h window and caps at SENSOR_HISTORY_MAX_POINTS", () => {
      const stale = [snap(NOW - SENSOR_HISTORY_SPAN_SEC - 10, 30), snap(NOW - 100, 60)];
      const windowed = appendLiveSample(stale, snap(NOW, 61));
      expect(windowed.map((s) => s.ts)).toEqual([NOW - 100, NOW]);

      const prev = Array.from({ length: SENSOR_HISTORY_MAX_POINTS }, (_, i) => snap(i + 1));
      const out = appendLiveSample(prev, snap(SENSOR_HISTORY_MAX_POINTS + 1));
      expect(out).toHaveLength(SENSOR_HISTORY_MAX_POINTS);
      expect(out[0].ts).toBe(2);
      expect(out[out.length - 1].ts).toBe(SENSOR_HISTORY_MAX_POINTS + 1);
    });
  });
});