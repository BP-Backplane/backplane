// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { NodeRecord } from "../types/backplane";
import { NodeTerminalView } from "./NodeTerminalView";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

const { termInstances, MockTerminal, da2DisposeSpy } = vi.hoisted(() => {
  const da2DisposeSpy = vi.fn();
  class MockTerminal {
    cols = 100;
    rows = 30;
    options: Record<string, unknown> = { fontSize: 13 };
    focusCalls = 0;
    blurCalls = 0;
    openEl: HTMLElement | null = null;
    writeCalls: unknown[] = [];
    csiHandlers: Array<{ id: unknown; cb: () => boolean }> = [];
    parser = {
      registerCsiHandler: (id: unknown, cb: () => boolean) => {
        this.csiHandlers.push({ id, cb });
        return { dispose: da2DisposeSpy };
      },
    };

    constructor() {
      termInstances.push(this);
    }
    loadAddon(_addon: unknown) {}
    open(el: HTMLElement) {
      this.openEl = el;
    }
    focus() {
      this.focusCalls += 1;
    }
    blur() {
      this.blurCalls += 1;
    }
    write(data: unknown) {
      this.writeCalls.push(data);
    }
    writeln(_data: string) {}
    clear() {}
    dispose() {}
    onData(_handler: (d: string) => void) {
      return { dispose: () => {} };
    }
    onResize(_handler: (dims: { cols: number; rows: number }) => void) {
      return { dispose: () => {} };
    }
  }
  const termInstances: InstanceType<typeof MockTerminal>[] = [];
  return { termInstances, MockTerminal, da2DisposeSpy };
});

vi.mock("@xterm/xterm", () => ({ Terminal: MockTerminal }));
vi.mock("@xterm/addon-fit", () => ({
  FitAddon: class {
    fit() {}
    dispose() {}
  },
}));

/** 手动控制 open/close 时机的假 WebSocket，模拟连接完成延迟到达的竞态。 */
class FakeWebSocket {
  static OPEN = 1;
  static CONNECTING = 0;
  static CLOSING = 2;
  static CLOSED = 3;
  url: string;
  readyState = 1;
  binaryType = "";
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onclose: (() => void) | null = null;
  onerror: (() => void) | null = null;
  sent: string[] = [];
  closeCalls = 0;

  constructor(url: string) {
    this.url = url;
    sockets.push(this);
  }
  send(data: string) {
    this.sent.push(data);
  }
  close() {
    this.closeCalls += 1;
    this.readyState = 3;
  }
  /** 手动触发 onopen。 */
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
}

let sockets: FakeWebSocket[] = [];

function nodeRec(id: string): NodeRecord {
  return {
    id,
    status: "online",
    agent_version: "1.2.3",
    host: {} as NodeRecord["host"],
    last_seen: "",
    created_at: "",
  };
}

let root: Root | null = null;
let container: HTMLElement | null = null;

async function renderView() {
  container = document.createElement("div");
  document.body.append(container);
  root = createRoot(container);
  await act(async () => {
    root!.render(createElement(NodeTerminalView, { node: nodeRec("node-a") }));
  });
  return {
    /** pane 根容器（清屏按钮行 + xterm 挂载点的父级）。 */
    paneRoot(index: number): HTMLElement {
      return termInstances[index].openEl!.parentElement as HTMLElement;
    },
    findButton(text: string): HTMLButtonElement {
      const btn = Array.from(container!.querySelectorAll("button")).find((b) =>
        b.textContent?.includes(text)
      );
      if (!btn) throw new Error(`button not found: ${text}`);
      return btn as HTMLButtonElement;
    },
    /** 标签页头（点击切换激活标签）。 */
    tabHeader(index: number): HTMLElement {
      const header = container!.querySelectorAll('[class*="rounded-t-lg"]')[index];
      if (!header) throw new Error(`tab header not found: ${index}`);
      return header as HTMLElement;
    },
  };
}

beforeEach(() => {
  termInstances.length = 0;
  sockets = [];
  vi.useFakeTimers();
  vi.stubGlobal("WebSocket", FakeWebSocket);
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
  );
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => ({ ok: true, json: async () => ({ ok: true, data: { targets: [] } }) }))
  );
});

afterEach(() => {
  if (root) {
    act(() => root!.unmount());
    root = null;
  }
  container?.remove();
  container = null;
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("NodeTerminalView 后台标签焦点归属", () => {
  it("后台 pane 的 WebSocket onopen 完成时不抢焦点，仅激活 pane 聚焦", async () => {
    const v = await renderView();
    const ws1 = sockets[0]; // tab-1（宿主机）：挂载时激活，WS 尚未 open
    expect(ws1).toBeDefined();

    // 新建标签并切到它：tab-1 转为后台，此时两个 WS 都还没 open
    act(() => v.findButton("新建标签").click());
    const ws2 = sockets[1];
    expect(ws2).toBeDefined();

    // tab-2 先 open（当前激活）→ 应聚焦；tab-1 后 open（后台）→ 不得抢焦点
    act(() => ws2.open());
    act(() => ws1.open());

    expect(termInstances[0].focusCalls).toBe(0); // 后台 tab-1 从未聚焦
    expect(termInstances[1].focusCalls).toBe(1); // 激活 tab-2 恰好聚焦一次
  });

  it("激活后 30ms 内切走会取消延迟聚焦定时器，后台 pane 不再抢焦点", async () => {
    const v = await renderView();

    // 切到 tab-2（排入延迟聚焦定时器），随即切回 tab-1
    act(() => v.findButton("新建标签").click());
    act(() => v.tabHeader(0).click());

    // 越过 30ms 窗口：tab-2 的定时器必须已被取消，只剩 tab-1 切回时的定时器
    act(() => vi.advanceTimersByTime(30));

    expect(termInstances[1].focusCalls).toBe(0); // tab-2 切走后不再聚焦
    expect(termInstances[0].focusCalls).toBe(1); // tab-1 切回时的延迟聚焦正常生效
  });

  it("后台 pane 容器置为 inert，滞留其中的焦点被移出", async () => {
    const v = await renderView();
    const pane1 = v.paneRoot(0);
    expect(pane1.hasAttribute("inert")).toBe(false); // 激活 pane 不是 inert

    const clearBtn = pane1.querySelector("button") as HTMLButtonElement;
    act(() => clearBtn.focus());
    expect(document.activeElement).toBe(clearBtn);

    // 切到 tab-2：pane-1 转为后台
    act(() => v.findButton("新建标签").click());

    expect(pane1.hasAttribute("inert")).toBe(true); // 后台 pane inert，键盘/鼠标不可达
    expect(document.activeElement).not.toBe(clearBtn); // 滞留焦点被 blur 移出
  });

  it("点击清屏或终端容器区域后将键盘焦点交还给终端", async () => {
    const v = await renderView();
    const pane1 = v.paneRoot(0);
    const clearBtn = pane1.querySelector("button") as HTMLButtonElement;
    const before = termInstances[0].focusCalls;

    act(() => clearBtn.click());
    expect(termInstances[0].focusCalls).toBe(before + 1);

    act(() => {
      termInstances[0].openEl!.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
    });
    expect(termInstances[0].focusCalls).toBe(before + 2);
  });

  it("注册 DA2（CSI > c）拦截处理器以兼容 vim.basic 交互，并在卸载时释放", async () => {
    da2DisposeSpy.mockClear();
    await renderView();
    const handlers = termInstances[0].csiHandlers;
    expect(handlers).toHaveLength(1);
    expect(handlers[0].id).toEqual({ prefix: ">", final: "c" });
    expect(handlers[0].cb()).toBe(true);

    act(() => root!.unmount());
    root = null;
    expect(da2DisposeSpy).toHaveBeenCalledTimes(1);
  });
});