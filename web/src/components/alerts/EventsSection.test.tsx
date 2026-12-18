// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { AlertEvent } from "../../types/backplane";
import { DELIVERY_STATE_META, DeliveryBadge } from "./EventsSection";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function event(partial: Partial<AlertEvent> = {}): AlertEvent {
  return {
    id: "ae_1",
    rule_id: "ar_cpu_high",
    rule_type: "cpu_high",
    node_id: "n1",
    hostname: "host-n1",
    severity: "warning",
    title: "CPU 过高",
    detail: "",
    status: "firing",
    triggered_at_unix: 1700000000,
    ...partial,
  };
}

function renderBadge(ev: AlertEvent): { container: HTMLElement; root: Root } {
  const container = document.createElement("div");
  const root = createRoot(container);
  act(() => {
    root.render(createElement(DeliveryBadge, { event: ev }));
  });
  return { container, root };
}

describe("EventsSection DeliveryBadge", () => {
  afterEach(() => {
    document.body.innerHTML = "";
    vi.clearAllMocks();
  });

  it("四种投递状态徽标文案与元数据一致", () => {
    expect(DELIVERY_STATE_META.pending.label).toBe("待发送");
    expect(DELIVERY_STATE_META.suppressed.label).toBe("已静默");
    expect(DELIVERY_STATE_META.delivered.label).toBe("已投递");
    expect(DELIVERY_STATE_META.failed.label).toBe("投递失败");

    for (const state of ["pending", "suppressed", "delivered", "failed"] as const) {
      const { container, root } = renderBadge(event({ delivery_state: state }));
      expect(container.textContent).toBe(DELIVERY_STATE_META[state].label);
      act(() => root.unmount());
    }
  });

  it("无 delivery_state 不渲染徽标", () => {
    const { container, root } = renderBadge(event());
    expect(container.textContent).toBe("");
    act(() => root.unmount());
  });

  it("suppressed 且事件已带 silenced 标记时不重复展示（由既有已静默徽标承载）", () => {
    const { container, root } = renderBadge(event({ delivery_state: "suppressed", silenced: true }));
    expect(container.textContent).toBe("");
    act(() => root.unmount());
  });

  it("suppressed 但事件未带 silenced 标记时照常展示", () => {
    const { container, root } = renderBadge(event({ delivery_state: "suppressed" }));
    expect(container.textContent).toBe("已静默");
    act(() => root.unmount());
  });
});