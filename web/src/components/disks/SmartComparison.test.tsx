// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { SmartComparison } from "./SmartComparison";
import type { PhysicalDiskDetail } from "../../types/backplane";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function disk(overrides: Partial<PhysicalDiskDetail> & { id: string }): PhysicalDiskDetail {
  return {
    device: overrides.device ?? "sda",
    health_status: overrides.health_status ?? "passed",
    smart_supported: true,
    attributes: [],
    ...overrides,
  };
}

let root: Root;
let container: HTMLDivElement;

beforeEach(() => {
  localStorage.clear();
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});

afterEach(() => {
  act(() => root.unmount());
  container.remove();
});

function render(node: Parameters<typeof SmartComparison>[0]) {
  act(() => root.render(createElement(SmartComparison, node)));
}

describe("SmartComparison rendering", () => {
  it("shows muted serial notice when serial unavailable", () => {
    render({ nodeId: "node-1", disk: disk({ id: "d1", serial: "" }) });
    expect(container.textContent).toContain("未获取到可靠磁盘序列号");
    expect(container.querySelector("[data-testid='smart-baseline-notice']")).toBeTruthy();
  });

  it("save baseline shows badge and timestamp", () => {
    const d = disk({ id: "d1", serial: "ABC123" });
    render({ nodeId: "node-1", disk: d });
    expect(container.textContent).toContain("SMART 健康基线");
    const saveBtn = [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("保存基线"));
    expect(saveBtn).toBeTruthy();
    act(() => saveBtn!.click());
    expect(container.textContent).toContain("基线时间");
    expect(container.textContent).toContain("与基线一致");
  });

  it("update/clear cycle after baseline exists", () => {
    const d = disk({ id: "d1", serial: "S1", temp_c: 30 });
    render({ nodeId: "node-1", disk: d });
    act(() => [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("保存基线"))!.click());
    const updateBtn = [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("更新基线"));
    expect(updateBtn).toBeTruthy();
    act(() => updateBtn!.click());
    const clearBtn = [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("清除基线"));
    expect(clearBtn).toBeTruthy();
    act(() => clearBtn!.click());
    expect(container.textContent).not.toContain("清除基线");
    expect([...container.querySelectorAll("button")].some((b) => b.textContent?.includes("保存基线"))).toBe(true);
  });
});