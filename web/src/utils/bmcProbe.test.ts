import { describe, expect, it, vi } from "vitest";
import {
  BMC_BATCH_PROBE_MAX_IPS,
  BMC_ERROR_KIND_META,
  buildProbeResultMap,
  chunkIps,
  failedBatchItems,
  formatElapsedMs,
  isDangerousPowerOperation,
  normalizeErrorKind,
  normalizePowerOperation,
  requestBmcPower,
  requestProbeBatch,
} from "./bmcProbe";

describe("chunkIps", () => {
  it("splits into batches of at most 64 IPs", () => {
    const ips = Array.from({ length: 130 }, (_, i) => `10.0.0.${i % 251 || i}`);
    const batches = chunkIps(ips);
    expect(batches.length).toBe(3);
    expect(batches[0].length).toBe(BMC_BATCH_PROBE_MAX_IPS);
    expect(batches[1].length).toBe(BMC_BATCH_PROBE_MAX_IPS);
    expect(batches[2].length).toBe(2);
    expect(batches.flat()).toHaveLength(130);
  });

  it("trims blanks and deduplicates while preserving order", () => {
    const batches = chunkIps([" 10.0.0.1 ", "10.0.0.1", "", "10.0.0.2"]);
    expect(batches).toEqual([["10.0.0.1", "10.0.0.2"]]);
  });

  it("returns empty array for empty input", () => {
    expect(chunkIps([])).toEqual([]);
    expect(chunkIps(["", "  "])).toEqual([]);
  });
});

describe("normalizeErrorKind", () => {
  it("passes through known kinds and falls back to other", () => {
    expect(normalizeErrorKind("timeout")).toBe("timeout");
    expect(normalizeErrorKind("auth")).toBe("auth");
    expect(normalizeErrorKind("unreachable")).toBe("unreachable");
    expect(normalizeErrorKind("tls")).toBe("tls");
    expect(normalizeErrorKind("other")).toBe("other");
    expect(normalizeErrorKind(undefined)).toBe("other");
    expect(normalizeErrorKind("weird")).toBe("other");
  });
});

describe("BMC_ERROR_KIND_META", () => {
  it("covers all five kinds with distinct badge colors", () => {
    const kinds = ["timeout", "auth", "unreachable", "tls", "other"] as const;
    const badges = new Set<string>();
    for (const k of kinds) {
      expect(BMC_ERROR_KIND_META[k]).toBeDefined();
      expect(BMC_ERROR_KIND_META[k].label).toBeTruthy();
      badges.add(BMC_ERROR_KIND_META[k].badge);
    }
    expect(badges.size).toBe(kinds.length);
  });

  it("auth hint advises checking credentials instead of blind retry", () => {
    expect(BMC_ERROR_KIND_META.auth.hint).toContain("检查凭据");
    expect(BMC_ERROR_KIND_META.auth.hint).toContain("401/403");
  });
});

describe("buildProbeResultMap", () => {
  it("maps items by ip across batches", () => {
    const map = buildProbeResultMap([
      [
        { ip: "10.0.0.1", ok: true, elapsed_ms: 120 },
        { ip: "10.0.0.2", ok: false, error: "401", error_kind: "auth", elapsed_ms: 80 },
      ],
      [{ ip: "10.0.0.3", ok: false, error: "dial tcp: i/o timeout", error_kind: "unreachable", elapsed_ms: 5000 }],
    ]);
    expect(map["10.0.0.1"].ok).toBe(true);
    expect(map["10.0.0.2"].error_kind).toBe("auth");
    expect(map["10.0.0.3"].error_kind).toBe("unreachable");
  });
});

describe("failedBatchItems", () => {
  it("marks every ip failed with the given message", () => {
    const items = failedBatchItems(["10.0.0.1", "10.0.0.2"], "HTTP 500");
    expect(items).toHaveLength(2);
    expect(items.every((i) => !i.ok && i.error === "HTTP 500" && i.error_kind === "other")).toBe(true);
  });
});

describe("formatElapsedMs", () => {
  it("formats ms and seconds", () => {
    expect(formatElapsedMs(0)).toBe("-");
    expect(formatElapsedMs(120)).toBe("120ms");
    expect(formatElapsedMs(1500)).toBe("1.5s");
  });
});
describe("requestProbeBatch (task2 遗留回归)", () => {
  it("posts ips to /api/v1/bmc/probe-batch and returns results", async () => {
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      expect(url).toBe("/api/v1/bmc/probe-batch");
      expect(init?.method).toBe("POST");
      expect(JSON.parse(String(init?.body))).toEqual({ ips: ["10.0.0.1"] });
      return new Response(JSON.stringify({ results: [{ ip: "10.0.0.1", ok: true, elapsed_ms: 12 }] }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });
    vi.stubGlobal("fetch", fetchMock);
    const items = await requestProbeBatch(["10.0.0.1"]);
    expect(items).toEqual([{ ip: "10.0.0.1", ok: true, elapsed_ms: 12 }]);
    vi.unstubAllGlobals();
  });

  it("throws with server error message on non-2xx", async () => {
    vi.stubGlobal("fetch", async () =>
      new Response(JSON.stringify({ error: "当前没有在线节点可用于代理探测" }), { status: 503 })
    );
    await expect(requestProbeBatch(["10.0.0.1"])).rejects.toThrow("当前没有在线节点可用于代理探测");
    vi.unstubAllGlobals();
  });
});

describe("power operation helpers", () => {
  it("marks off/cycle as dangerous and on as safe", () => {
    expect(isDangerousPowerOperation("off")).toBe(true);
    expect(isDangerousPowerOperation("cycle")).toBe(true);
    expect(isDangerousPowerOperation("on")).toBe(false);
  });

  it("normalizePowerOperation passes valid ops and rejects others", () => {
    expect(normalizePowerOperation("on")).toBe("on");
    expect(normalizePowerOperation("CYCLE".toLowerCase())).toBe("cycle");
    expect(normalizePowerOperation("reboot")).toBeNull();
    expect(normalizePowerOperation(undefined)).toBeNull();
  });
});

describe("requestBmcPower", () => {
  it("sends confirm:true for dangerous ops and false for on", async () => {
    const bodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal("fetch", async (_url: string, init?: RequestInit) => {
      expect(_url).toBe("/api/v1/bmc/power");
      bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
      return new Response(JSON.stringify({ ok: true, output: "ok" }), { status: 200 });
    });
    await requestBmcPower("10.0.0.9", "on");
    await requestBmcPower("10.0.0.9", "off");
    await requestBmcPower("10.0.0.9", "cycle");
    expect(bodies[0]).toMatchObject({ target_ip: "10.0.0.9", operation: "on", confirm: false });
    expect(bodies[1]).toMatchObject({ target_ip: "10.0.0.9", operation: "off", confirm: true });
    expect(bodies[2]).toMatchObject({ target_ip: "10.0.0.9", operation: "cycle", confirm: true });
    vi.unstubAllGlobals();
  });

  it("throws when confirm is missing on dangerous ops (400 from backend)", async () => {
    vi.stubGlobal("fetch", async () =>
      new Response(JSON.stringify({ error: "off/cycle 为危险操作，必须在请求中携带 confirm:true" }), { status: 400 })
    );
    await expect(requestBmcPower("10.0.0.9", "off", false)).rejects.toThrow("confirm:true");
    vi.unstubAllGlobals();
  });
});
