// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { GroupInspectionModal } from "./GroupInspectionModal";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

vi.mock("../CustomSelect", () => ({
  CustomSelect: ({ value, options, onChange, ariaLabel }: {
    value: string;
    options: { value: string; label: string }[];
    onChange: (value: string) => void;
    ariaLabel?: string;
  }) => createElement(
    "select",
    { value, "aria-label": ariaLabel, onChange: (e: Event) => onChange((e.target as HTMLSelectElement).value) },
    options.map((option) => createElement("option", { key: option.value, value: option.value }, option.label)),
  ),
}));

interface CapturedCall {
  url: string;
  body: object;
  signal: AbortSignal | undefined;
}

let calls: CapturedCall[] = [];
let containers: Root[] = [];

class FakeRes {
  ok = true;
  body: ReadableStream<Uint8Array> | null = null;

  constructor(lines: string[]) {
    const encoder = new TextEncoder();
    const payload = encoder.encode(lines.map((line) => `${line}\n`).join(""));
    this.body = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(payload);
        controller.close();
      },
    });
  }
}

function setup(): void {
  calls = [];
  const host = document.createElement("div");
  document.body.append(host);
  containers.push(createRoot(host));
}

function render(node: Parameters<typeof GroupInspectionModal>[0]): void {
  act(() => {
    containers.at(-1)?.render(createElement(GroupInspectionModal, node));
  });
}

beforeEach(() => {
  vi.stubGlobal("fetch", vi.fn(async (url: string, init: RequestInit) => {
    calls.push({ url, body: JSON.parse(String(init.body)), signal: init.signal ?? undefined });
    return new FakeRes([
      '{"total":2}',
      '{"node_id":"n1","name":"节点一","status":"success","severity":"ok"}',
      '{"node_id":"n2","name":"节点二","status":"offline"}',
    ]);
  }));
});

afterEach(() => {
  vi.unstubAllGlobals();
  containers.forEach((container) => act(() => container.unmount()));
  containers = [];
  document.body.innerHTML = "";
});

describe("GroupInspectionModal", () => {
  it("requires at least one check and disables the start button without group", () => {
    setup();
    render({ groups: [], initialGroup: "", onClose: () => {} });
    const start = [...document.querySelectorAll("button")].find((b) => b.textContent === "开始巡检") as HTMLButtonElement;
    expect(start.disabled).toBe(true);
  });

  it("renders checkboxes for the three checks, toggles them and runs with the chosen checks", () => {
    setup();
    render({ groups: ["prod"], initialGroup: "prod", onClose: () => {} });
    const boxes = [...document.querySelectorAll('input[type="checkbox"]')] as HTMLInputElement[];
    expect(boxes).toHaveLength(3);
    expect(boxes.map((b) => b.checked)).toEqual([true, false, false]);
    act(() => {
      boxes[0].click();
    });
    expect(boxes.map((b) => b.checked)).toEqual([false, false, false]);
    act(() => {
      boxes[1].click();
      boxes[2].click();
    });
    expect(boxes.map((b) => b.checked)).toEqual([false, true, true]);
    act(() => {
      (document.querySelectorAll("button")[1] as HTMLButtonElement).click();
    });
    expect(calls).toHaveLength(1);
    expect(calls[0].url).toBe("/api/v1/inspections");
    expect(calls[0].body).toEqual({ group: "prod", checks: ["disks", "kernel"] });
  });

  it("shows results with severity badges and offers CSV export", async () => {
    setup();
    render({ groups: ["prod"], initialGroup: "prod", onClose: () => {} });
    await act(async () => {
      (document.querySelectorAll("button")[1] as HTMLButtonElement).click();
    });
    expect([...document.querySelectorAll("details")].map((d) => d.querySelector("summary")?.textContent)).toEqual([
      "节点一完成正常",
      "节点二离线",
    ]);
    const csvBtn = [...document.querySelectorAll("button")].find((b) => b.textContent === "CSV 导出") as HTMLButtonElement;
    expect(csvBtn).toBeDefined();
    const clicked = vi.fn();
    vi.stubGlobal("URL", { createObjectURL: () => "blob:inspection", revokeObjectURL: () => {} });
    const anchor = { click: clicked, href: "", download: "" };
    vi.spyOn(document, "createElement").mockImplementation((tag: string) => {
      if (tag === "a") return anchor as unknown as HTMLElement;
      return document.createElement("div");
    });
    act(() => {
      csvBtn.click();
    });
    expect(clicked).toHaveBeenCalled();
  });
});