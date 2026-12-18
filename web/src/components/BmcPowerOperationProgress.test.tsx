// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { BmcPowerOperationProgress } from "./BmcPowerOperationProgress";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function inspectRes(op: Record<string, unknown>) {
  return { ok: true, status: 200, json: async () => op };
}

async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

function renderProgress() {
  const container = document.createElement("div");
  document.body.append(container);
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(createElement(BmcPowerOperationProgress, { operationId: "bm_1" }));
  });
  return {
    unmount: () => act(() => root!.unmount()),
    text: () => container.textContent ?? "",
  };
}

describe("BmcPowerOperationProgress", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });
  afterEach(() => {
    document.body.innerHTML = "";
  });

  it("shows verifying (dispatched, verifying) label and not verified", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        inspectRes({
          operation_id: "bm_1",
          target_ip: "10.0.0.9",
          operation: "on",
          reset_type: "On",
          dispatch_status: "dispatched",
          verification_status: "verifying",
          elapsed_ms: 3000,
          via_node: "n1",
          last_power_state: "Off",
        })
      )
    );
    const p = renderProgress();
    await flush();
    expect(p.text()).toContain("已派发，正在验证电源状态...");
    expect(p.text()).not.toContain("电源状态已验证");
    p.unmount();
  });

  it("shows verified once backend reaches verified", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        inspectRes({
          operation_id: "bm_1",
          target_ip: "10.0.0.9",
          operation: "on",
          reset_type: "On",
          dispatch_status: "dispatched",
          verification_status: "verified",
          elapsed_ms: 5000,
          via_node: "n1",
          last_power_state: "On",
          agent_recovery: "recovered",
        })
      )
    );
    const p = renderProgress();
    await flush();
    expect(p.text()).toContain("电源状态已验证");
    p.unmount();
  });

  it("polls in order: the next request only starts after the previous settles", async () => {
    let inFlight = 0;
    let maxConcurrent = 0;
    let firstResolve: (() => void) | null = null;
    const fetchMock = vi.fn(async () => {
      inFlight++;
      maxConcurrent = Math.max(maxConcurrent, inFlight);
      if (firstResolve === null) {
        await new Promise<void>((resolve) => {
          firstResolve = resolve;
        });
      }
      inFlight--;
      return inspectRes({
        operation_id: "bm_1",
        target_ip: "10.0.0.9",
        operation: "on",
        dispatch_status: "dispatched",
        verification_status: "verifying",
        elapsed_ms: 100,
      });
    });
    vi.stubGlobal("fetch", fetchMock);
    const p = renderProgress();
    await flush();
    // 首个请求仍在途：串行轮询绝不允许第二个请求并发发出。
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(maxConcurrent).toBe(1);
    firstResolve!();
    await flush();
    expect(maxConcurrent).toBe(1);
    p.unmount();
  });

  it("stops polling after a terminal status", async () => {
    const fetchMock = vi.fn(async () =>
      inspectRes({
        operation_id: "bm_1",
        target_ip: "10.0.0.9",
        operation: "on",
        dispatch_status: "dispatched",
        verification_status: "verified",
        elapsed_ms: 5000,
        last_power_state: "On",
        last_observed_at_unix: 1765990000,
      })
    );
    vi.stubGlobal("fetch", fetchMock);
    const p = renderProgress();
    await flush();
    // 终态后不再调度下一轮轮询（> 一个轮询周期）。
    await new Promise((resolve) => setTimeout(resolve, 2500));
    expect(fetchMock).toHaveBeenCalledTimes(1);
    p.unmount();
  });

  it("keeps polling while verified and agent_recovery is waiting (cycle recovery tracking)", async () => {
    const responses = [
      inspectRes({
        operation_id: "bm_1",
        target_ip: "10.0.0.9",
        operation: "cycle",
        dispatch_status: "dispatched",
        verification_status: "verified",
        elapsed_ms: 5000,
        last_power_state: "On",
        agent_recovery: "waiting",
      }),
      inspectRes({
        operation_id: "bm_1",
        target_ip: "10.0.0.9",
        operation: "cycle",
        dispatch_status: "dispatched",
        verification_status: "verified",
        elapsed_ms: 8000,
        last_power_state: "On",
        agent_recovery: "recovered",
      }),
    ];
    let calls = 0;
    const fetchMock = vi.fn(async () => responses[Math.min(calls++, responses.length - 1)]);
    vi.stubGlobal("fetch", fetchMock);
    const p = renderProgress();
    await flush();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    // verified + waiting：恢复追踪未收敛，必须继续轮询（> 一个轮询周期）。
    await new Promise((resolve) => setTimeout(resolve, 2500));
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(p.text()).toContain("电源状态已验证");
    p.unmount();
  });

  it("stops polling once verified and recovery converged", async () => {
    const fetchMock = vi.fn(async () =>
      inspectRes({
        operation_id: "bm_1",
        target_ip: "10.0.0.9",
        operation: "cycle",
        dispatch_status: "dispatched",
        verification_status: "verified",
        elapsed_ms: 9000,
        last_power_state: "On",
        agent_recovery: "recovered",
      })
    );
    vi.stubGlobal("fetch", fetchMock);
    const p = renderProgress();
    await flush();
    await new Promise((resolve) => setTimeout(resolve, 2500));
    expect(fetchMock).toHaveBeenCalledTimes(1);
    p.unmount();
  });
});
