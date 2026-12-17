// @vitest-environment jsdom
import { beforeEach, describe, expect, it } from "vitest";
import {
  SMART_BASELINE_STORAGE_KEY,
  normalizeSerial,
  readSmartBaselineStore,
  writeSmartBaselineStore,
  getSmartBaseline,
  saveSmartBaseline,
  updateSmartBaseline,
  clearSmartBaseline,
  compareSmartWithBaseline,
} from "./smartBaseline";
import type { SmartBaselineRecord, SmartBaselineStore } from "./smartBaseline";
import type { PhysicalDiskDetail } from "../types/backplane";

function disk(overrides: Partial<PhysicalDiskDetail> & { id: string }): PhysicalDiskDetail {
  return {
    device: overrides.device ?? "sda",
    health_status: overrides.health_status ?? "passed",
    smart_supported: true,
    attributes: [],
    ...overrides,
  };
}

function smartSeq(items: Array<{ id: string; raw: number; label?: string }>): PhysicalDiskDetail["attributes"] {
  return items.map((i) => ({
    id: i.id,
    name: i.id,
    label: i.label ?? i.id,
    current_display: String(i.raw),
    raw_value: i.raw,
    healthy_range: "",
    unhealthy_rule: "",
    status: "healthy" as const,
  }));
}

describe("smartBaseline serial matching", () => {
  it("normalizes known serials (trim, uppercase, strip underscores)", () => {
    expect(normalizeSerial("  abc123XYZ ")).toBe("ABC123XYZ");
    expect(normalizeSerial("WD-WMC6_12345")).toBe("WDWMC612345");
  });

  it("rejects empty, placeholder and device-name serials", () => {
    expect(normalizeSerial("")).toBeNull();
    expect(normalizeSerial("   ")).toBeNull();
    expect(normalizeSerial("unknown")).toBeNull();
    expect(normalizeSerial("N/A")).toBeNull();
    expect(normalizeSerial("-")).toBeNull();
    expect(normalizeSerial("0")).toBeNull();
    expect(normalizeSerial("TO-BE-FILLED")).toBeNull();
    expect(normalizeSerial("sda")).toBeNull();
    expect(normalizeSerial("nvme0n1")).toBeNull();
    expect(normalizeSerial("vda1")).toBeNull();
  });
});

describe("smartBaseline persistence", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  it("save then read returns saved record; missing serial saves nothing", () => {
    const d = disk({ id: "disk-1", serial: "ABC123" });
    const rec = saveSmartBaseline("node-1", d, 1000);
    expect(rec).not.toBeNull();
    expect(rec?.saved_at_unix).toBe(1000);
    expect(readSmartBaselineStore()["node-1"]?.["ABC123"]).toEqual(rec);

    const none = saveSmartBaseline("node-1", disk({ id: "disk-2", serial: "" }));
    expect(none).toBeNull();
    expect(readSmartBaselineStore()["node-1"]?.[""]).toBeUndefined();
  });

  it("update overwrites and clear removes one or all serials", () => {
    saveSmartBaseline("node-1", disk({ id: "d1", serial: "S1" }), 1);
    saveSmartBaseline("node-1", disk({ id: "d2", serial: "S2" }), 2);
    const updated = updateSmartBaseline("node-1", disk({ id: "d1", serial: "S1", temp_c: 40 }), 3);
    expect(updated?.saved_at_unix).toBe(3);
    expect(getSmartBaseline("node-1", "S1")?.saved_at_unix).toBe(3);

    expect(clearSmartBaseline("node-1", "S1")).toBe(true);
    expect(getSmartBaseline("node-1", "S1")).toBeNull();
    expect(getSmartBaseline("node-1", "S2")).not.toBeNull();

    expect(clearSmartBaseline("node-1", "MISSING")).toBe(false);
    expect(clearSmartBaseline("node-1")).toBe(true);
    expect(getSmartBaseline("node-1", "S2")).toBeNull();
    expect(clearSmartBaseline("node-9")).toBe(false);
  });

  it("readSmartBaselineStore tolerates corrupt data", () => {
    localStorage.setItem(SMART_BASELINE_STORAGE_KEY, "{not json");
    expect(readSmartBaselineStore()).toEqual({});
    localStorage.setItem(SMART_BASELINE_STORAGE_KEY, "[1,2]");
    expect(readSmartBaselineStore()).toEqual({});
    const store: SmartBaselineStore = { "n": { "S": { saved_at_unix: 1, attributes: {} } } };
    writeSmartBaselineStore(store);
    expect(readSmartBaselineStore()).toEqual(store);
  });
});

describe("smartBaseline degradation detection", () => {
  it("detects new bad sectors and uncorrectable delta", () => {
    const base: SmartBaselineRecord = {
      saved_at_unix: 100,
      attributes: {
        "5": { raw_value: 0 },
        "197": { raw_value: 0 },
        "198": { raw_value: 2 },
      },
      temp_c: 35,
      health_status: "passed",
    };
    const d = disk({
      id: "d",
      serial: "S1",
      temp_c: 36,
      health_status: "passed",
      attributes: smartSeq([
        { id: "5", raw: 3 },
        { id: "197", raw: 1 },
        { id: "198", raw: 5 },
      ]),
    });
    const cmp = compareSmartWithBaseline(d, base);
    expect(cmp.newBadSectors).toBe(7);
    expect(cmp.uncorrectableDelta).toBe(3);
    expect(cmp.mediaErrorsDelta).toBe(0);
    expect(cmp.tempDeltaC).toBe(1);
    expect(cmp.healthRegression).toBe(false);
    expect(cmp.degraded).toBe(true);
  });

  it("NVMe media errors and temp rise flagged", () => {
    const base: SmartBaselineRecord = {
      saved_at_unix: 100,
      attributes: { nvme_media_errors: { raw_value: 0 }, nvme_spare: { raw_value: 100 } },
      temp_c: 40,
      health_status: "passed",
    };
    const d = disk({
      id: "d",
      serial: "S1",
      temp_c: 52,
      health_status: "passed",
      attributes: smartSeq([
        { id: "nvme_media_errors", raw: 12 },
        { id: "nvme_spare", raw: 100 },
      ]),
    });
    const cmp = compareSmartWithBaseline(d, base);
    expect(cmp.mediaErrorsDelta).toBe(12);
    expect(cmp.tempDeltaC).toBe(12);
    expect(cmp.degraded).toBe(true);
  });

  it("stable disk yields no degradation", () => {
    const base: SmartBaselineRecord = {
      saved_at_unix: 1,
      attributes: { "5": { raw_value: 0 }, "197": { raw_value: 0 } },
      temp_c: 30,
      health_status: "passed",
    };
    const d = disk({ id: "d", serial: "S1", temp_c: 31, health_status: "passed", attributes: smartSeq([{ id: "5", raw: 0 }, { id: "197", raw: 0 }]) });
    expect(compareSmartWithBaseline(d, base).degraded).toBe(false);
  });

  it("health regression detected", () => {
    const base: SmartBaselineRecord = { saved_at_unix: 1, attributes: {}, health_status: "passed" };
    const d = disk({ id: "d", serial: "S1", health_status: "fail" });
    expect(compareSmartWithBaseline(d, base).healthRegression).toBe(true);
  });
});