// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AlertEvent, DmesgEntry, HostMetricSample } from "../../types/backplane";
import { IncidentDrawer } from "./IncidentDrawer";
import { EventsSection } from "./EventsSection";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

interface FakeRes {
  ok: boolean;
  json: () => Promise<unknown>;
}

interface CapturedCall {
  url: string;
  signal: AbortSignal | undefined;
  resolve: (res: FakeRes) => void;
  reject: (err: unknown) => void;
}

let calls: CapturedCall[] = [];

function fetchMock(input: RequestInfo | URL, init?: RequestInit) {
  return new Promise<FakeRes>((resolve, reject) => {
    calls.push({ url: String(input), signal: init?.signal ?? undefined, resolve, reject });
  });
}

function ev(partial: Partial<AlertEvent> = {}): AlertEvent {
  return {
    id: "e1",
    rule_id: "r1",
    rule_type: "cpu_high",
    node_id: "node-a",
    hostname: "host-a",
    severity: "critical",
    title: "CPU 高负载",
    detail: "load 9.5",
    status: "firing",
    triggered_at_unix: 1700000000,
    ...partial,
  };
}

const metrics: HostMetricSample[] = [
  {
    ts: 1699999400,
    cpu_pct: 12,
    mem_used_pct: 30,
    mem_used_bytes: 0,
    mem_total_bytes: 0,
    net_rx_bps: 0,
    net_tx_bps: 0,
    disk_read_bps: 0,
    disk_write_bps: 0,
    disk_iops: 0,
  },
  {
    ts: 1700000100,
    cpu_pct: 95,
    mem_used_pct: 88,
    mem_used_bytes: 0,
    mem_total_bytes: 0,
    net_rx_bps: 0,
    net_tx_bps: 0,
    disk_read_bps: 0,
    disk_write_bps: 0,
    disk_iops: 4000,
  },
];

const logs: DmesgEntry[] = [
  { level: "warn", message: "cpu throttled", time: "2023-11-14T22:14:30Z" },
  { level: "info", message: "no time entry" },
];

async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

function renderDrawer(event: AlertEvent, events: AlertEvent[] = [], onClose = vi.fn()) {
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(
      createElement(IncidentDrawer, { event, events, onClose })
    );
  });
  return {
    container,
    setEvent(next: AlertEvent) {
      act(() => {
        root!.render(createElement(IncidentDrawer, { event: next, events, onClose }));
      });
    },
    unmount() {
      act(() => root?.unmount());
      root = null;
    },
  };
}

describe("IncidentDrawer", () => {
  beforeEach(() => {
    calls = [];
    vi.stubGlobal("fetch", vi.fn(fetchMock));
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("opens: fetches metrics history and kernel logs, renders alert summary and stats", () => {
    const drawer = renderDrawer(ev());
    // two requests issued
    expect(calls.length).toBe(2);
    expect(calls[0].url).toContain("/api/v1/nodes/node-a/metrics/history?since_ts=1699999100");
    expect(calls[1].url).toContain("/api/v1/nodes/node-a/kernel-logs");
    // resolve both
    const both = Promise.all([
      Promise.resolve(calls[0].resolve({ ok: true, json: async () => ({ history: metrics }) })),
      Promise.resolve(calls[1].resolve({ ok: true, json: async () => ({ entries: logs }) })),
    ]);
    return both.then(() => flush()).then(() => {
      expect(drawer.container.textContent).toContain("CPU 高负载");
      expect(drawer.container.textContent).toContain("严重");
      expect(drawer.container.textContent).toContain("前后 15 分钟关键指标");
      expect(drawer.container.textContent).toContain("cpu throttled");
      expect(drawer.container.textContent).toContain("无可靠时间戳日志");
    });
  });

  it("closes on Escape", () => {
    const onClose = vi.fn();
    const drawer = renderDrawer(ev(), [], onClose);
    const dialog = drawer.container.querySelector('[role="dialog"]') as HTMLElement;
    expect(dialog).toBeTruthy();
    dialog.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    return flush().then(() => {
      expect(onClose).toHaveBeenCalledTimes(1);
    });
  });

  it("aborts in-flight request on event switch (AbortController)", async () => {
    const drawer = renderDrawer(ev());
    await flush();
    const firstSignal = calls[0].signal;
    drawer.setEvent(ev({ id: "e2", node_id: "node-b" }));
    await flush();
    expect(firstSignal?.aborted).toBe(true);
    // new request issued for the switched node
    expect(calls.length).toBeGreaterThan(2);
    expect(calls.some((c) => c.url.includes("/api/v1/nodes/node-b/metrics/history"))).toBe(true);
    // old metrics are not written back: switched state keeps its own metrics slot
    drawer.unmount();
  });

  it("aborts on unmount", async () => {
    const drawer = renderDrawer(ev());
    await flush();
    const sig = calls[0].signal;
    drawer.unmount();
    expect(sig?.aborted).toBe(true);
  });
});

describe("EventsSection interaction", () => {
  beforeEach(() => {
    calls = [];
    vi.stubGlobal("fetch", vi.fn(fetchMock));
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("clicking event title opens incident drawer via onOpenEvent", async () => {
    const onOpenEvent = vi.fn();
    const container = document.createElement("div");
    const root = createRoot(container);
    act(() => {
      root.render(
        createElement(EventsSection, {
          totalEventCount: 1,
          filteredEvents: [ev()],
          filter: { status: "all", severity: "all", keyword: "" },
          setFilter: vi.fn(),
          silencedFilter: "all" as const,
          setSilencedFilter: vi.fn(),
          counts: { all: 1, firing: 1, acked: 0, resolved: 0 },
          loading: false,
          errorMsg: null,
          ackPendingIds: new Set<string>(),
          onRefresh: vi.fn(),
          firingTotal: 1,
          onOpenEvent,
        })
      );
    });
    await flush();
    const titleBtn = container.querySelector("button[aria-haspopup='dialog']") as HTMLButtonElement;
    expect(titleBtn).toBeTruthy();
    act(() => {
      titleBtn.click();
    });
    expect(onOpenEvent).toHaveBeenCalledTimes(1);
    expect(onOpenEvent.mock.calls[0][0].id).toBe("e1");
    act(() => root.unmount());
  });
});