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
});
