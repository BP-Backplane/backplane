// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ClusterTopologyView } from "./ClusterTopologyView";

/**
 * P1-10 回归：设备遥测弹窗身份串台。
 *
 * 场景：设备 A 的采集请求 in-flight 时关闭弹窗并打开设备 B，
 * A 的迟到响应不得把 A 的功率/序列号/温度/端口写进 B 的弹窗。
 */

interface DeferredProbe {
  body: Record<string, unknown>;
  signal: AbortSignal;
  resolve: (resp: MockResponse) => void;
}

interface MockResponse {
  ok: boolean;
  status: number;
  json: () => Promise<Record<string, unknown>>;
}

const TOPOLOGY = {
  nodes: [
    {
      id: "bmc:r730-a",
      kind: "HOST",
      name: "r730-a-bmc",
      status: "unknown",
      metadata: {
        role: "BMC",
        unmanaged: true,
        manageability: "appliance",
        mgmt_ip: "10.10.20.11",
        mac: "aa:bb:cc:dd:ee:01",
      },
    },
    {
      id: "switch:sw01",
      kind: "SWITCH",
      name: "sw01",
      status: "unknown",
      metadata: {
        unmanaged: true,
        manageability: "appliance",
        mgmt_ip: "10.10.20.12",
      },
    },
  ],
  edges: [],
};

const A_REDFISH_DATA = {
  redfish: {
    manufacturer: "Dell Inc.",
    model: "PowerEdge R730",
    serial_number: "A-SERIAL-001",
    power_state: "on",
    power_watts: 350,
    bios_version: "2.20.1",
    temperatures: [{ name: "CPU1", value: 42 }],
  },
};

const B_SNMP_DATA = {
  snmp: {
    sys_name: "sw01",
    sys_descr: "test switch",
    ports_up: 4,
    ports_total: 8,
    interfaces: [],
  },
};

function jsonResponse(payload: Record<string, unknown>): MockResponse {
  return { ok: true, status: 200, json: async () => payload };
}

let deferredProbes: DeferredProbe[] = [];
let container: HTMLDivElement;
let root: Root;

beforeEach(() => {
  (globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;
  deferredProbes = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: unknown, init?: { body?: unknown; signal?: AbortSignal }) => {
      const url = String(input);
      if (url.includes("/api/v1/topology")) {
        return jsonResponse(TOPOLOGY);
      }
      if (url.includes("/api/v1/appliances/probe")) {
        // 模拟可人为控制完成时机的请求：abort 不自动 reject，
        // 由测试决定响应何时（以及是否）到达，以覆盖迟到响应串台场景。
        return new Promise<MockResponse>((resolve) => {
          deferredProbes.push({
            body: JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>,
            signal: init?.signal as AbortSignal,
            resolve,
          });
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    })
  );
});

afterEach(() => {
  act(() => {
    root?.unmount();
  });
  container?.remove();
  vi.unstubAllGlobals();
});

async function flush() {
  await act(async () => {
    await Promise.resolve();
  });
}

function renderView() {
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
}

async function renderAndLoad() {
  renderView();
  await act(async () => {
    root.render(createElement(ClusterTopologyView, { onSelectNode: () => {} }));
  });
  await flush();
}

function clickEl(el: Element) {
  act(() => {
    el.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true }));
  });
}

function buttonByText(text: string): HTMLButtonElement {
  const btn = Array.from(container.querySelectorAll("button")).find(
    (b) => b.textContent?.trim() === text
  );
  if (!btn) throw new Error(`button not found: ${text}`);
  return btn;
}

function cardByName(name: string): HTMLElement {
  const card = Array.from(container.querySelectorAll<HTMLElement>(".bp-btn.absolute")).find((el) =>
    el.textContent?.includes(name)
  );
  if (!card) throw new Error(`card not found: ${name}`);
  return card;
}

function clickCardButton(cardName: string, buttonText: string) {
  const card = cardByName(cardName);
  const btn = Array.from(card.querySelectorAll("button")).find(
    (b) => b.textContent?.trim() === buttonText
  );
  if (!btn) throw new Error(`button not found on card ${cardName}: ${buttonText}`);
  clickEl(btn);
}

function modalOverlay(): HTMLElement {
  const overlay = container.querySelector<HTMLElement>(".fixed.inset-0.z-50");
  if (!overlay) throw new Error("modal overlay not found");
  return overlay;
}

describe("ClusterTopologyView 设备遥测弹窗身份校验", () => {
  it("关闭弹窗中止 in-flight 采集，迟到响应不串台进其它设备弹窗", async () => {
    await renderAndLoad();

    // 打开设备 A（BMC）弹窗并发起 Redfish 采集（挂起）
    clickCardButton("r730-a-bmc", "闭源/只读");
    clickEl(buttonByText("立即采集 Redfish"));
    expect(deferredProbes).toHaveLength(1);
    expect(deferredProbes[0]!.body.target_ip).toBe("10.10.20.11");
    expect(deferredProbes[0]!.body.protocol).toBe("redfish");
    expect(deferredProbes[0]!.signal.aborted).toBe(false);

    // 关闭 A 的弹窗（点击遮罩层）→ in-flight 请求被中止
    clickEl(modalOverlay());
    expect(deferredProbes[0]!.signal.aborted).toBe(true);

    // 打开设备 B（交换机）弹窗
    clickCardButton("sw01", "闭源/只读");

    // A 的迟到响应此时才到达：不得写入 B 的弹窗
    await act(async () => {
      deferredProbes[0]!.resolve(jsonResponse({ ok: true, output: "只读采集成功", data: A_REDFISH_DATA }));
    });
    await flush();
    expect(container.textContent).toContain("r730-a-bmc"); // A 弹窗已关闭，仅树卡片可见
    expect(container.textContent).not.toContain("PowerEdge R730");
    expect(container.textContent).not.toContain("A-SERIAL-001");

    // B 发起 SNMP 采集并正常完成：B 弹窗显示 B 自己的遥测
    clickEl(buttonByText("立即采集 SNMP"));
    expect(deferredProbes).toHaveLength(2);
    expect(deferredProbes[1]!.body.target_ip).toBe("10.10.20.12");
    expect(deferredProbes[1]!.body.protocol).toBe("snmp");
    await act(async () => {
      deferredProbes[1]!.resolve(jsonResponse({ ok: true, output: "只读采集成功", data: B_SNMP_DATA }));
    });
    await flush();
    expect(container.textContent).toContain("SNMPv2c 交换机实测 (sw01)");
    expect(container.textContent).toContain("4/8");
    expect(container.textContent).not.toContain("PowerEdge R730");
    expect(container.textContent).not.toContain("A-SERIAL-001");
  });

  it("弹窗保持打开时，采集结果正常写回当前设备弹窗", async () => {
    await renderAndLoad();

    clickCardButton("r730-a-bmc", "闭源/只读");
    clickEl(buttonByText("立即采集 Redfish"));
    await act(async () => {
      deferredProbes[0]!.resolve(jsonResponse({ ok: true, output: "只读采集成功", data: A_REDFISH_DATA }));
    });
    await flush();

    expect(container.textContent).toContain("Redfish 实机遥测");
    expect(container.textContent).toContain("PowerEdge R730");
    expect(container.textContent).toContain("A-SERIAL-001");
    expect(container.textContent).toContain("350W");
  });

  it("组件卸载时中止 in-flight 采集请求", async () => {
    await renderAndLoad();

    clickCardButton("r730-a-bmc", "闭源/只读");
    clickEl(buttonByText("立即采集 Redfish"));
    expect(deferredProbes).toHaveLength(1);
    expect(deferredProbes[0]!.signal.aborted).toBe(false);

    act(() => {
      root.unmount();
    });
    expect(deferredProbes[0]!.signal.aborted).toBe(true);
  });
});