// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EnrollAgentPanel } from "./EnrollAgentPanel";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

interface FakeRes {
  ok: boolean;
  status: number;
  json: () => Promise<unknown>;
}

interface TokenCall {
  reusable: boolean;
  signal: AbortSignal | undefined;
  resolve: (res: FakeRes) => void;
  reject: (err: unknown) => void;
}

let calls: TokenCall[] = [];

function tokenRes(token: string): FakeRes {
  return { ok: true, status: 200, json: async () => ({ token }) };
}

/** 冲刷微任务/宏任务队列，让 fetch 响应链与 setState 全部落地。 */
async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

function renderPanel() {
  const container = document.createElement("div");
  document.body.append(container);
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(createElement(EnrollAgentPanel, {}));
  });
  return {
    container,
    /** 点击模式切换按钮（「单次令牌 (1h)」/「批量复用 (24h)」）。 */
    clickMode(reusable: boolean) {
      const btn = Array.from(container.querySelectorAll("button")).find((b) =>
        reusable ? b.textContent === "批量复用 (24h)" : b.textContent === "单次令牌 (1h)"
      );
      expect(btn).toBeDefined();
      act(() => btn!.click());
    },
    buttonByLabel(label: string): HTMLButtonElement | undefined {
      return Array.from(container.querySelectorAll("button")).find(
        (b) => b.textContent === label
      ) as HTMLButtonElement | undefined;
    },
    unmount() {
      act(() => root?.unmount());
      root = null;
      container.remove();
    },
  };
}

beforeEach(() => {
  calls = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((_url: string, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body ?? "{}")) as { reusable?: boolean };
      return new Promise<FakeRes>((resolve, reject) => {
        calls.push({
          reusable: body.reusable === true,
          signal: init?.signal ?? undefined,
          resolve,
          reject,
        });
      });
    })
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("EnrollAgentPanel 令牌签发竞态与模式绑定", () => {
  it("挂载时签发单次令牌，结果绑定单次模式后展示", async () => {
    const p = renderPanel();
    expect(calls).toHaveLength(1);
    expect(calls[0].reusable).toBe(false);
    act(() => calls[0].resolve(tokenRes("tok-single")));
    await flush();
    expect(p.container.textContent).toContain("tok-single");
    p.unmount();
  });

  it("签发期间快速切换模式时中止旧请求，旧模式的慢响应不覆盖新模式结果", async () => {
    const p = renderPanel();
    const single = calls[0];
    p.clickMode(true);
    const reusableCall = calls[1];
    expect(reusableCall.reusable).toBe(true);
    expect(single.signal?.aborted).toBe(true);

    // 新模式先返回，旧模式的慢响应后到
    act(() => reusableCall.resolve(tokenRes("tok-reusable")));
    await flush();
    expect(p.container.textContent).toContain("tok-reusable");
    act(() => single.resolve(tokenRes("tok-single")));
    await flush();

    expect(p.container.textContent).toContain("tok-reusable");
    expect(p.container.textContent).not.toContain("tok-single");
    // 一键纳管命令同样绑定新模式令牌
    const cmdBtn = p.buttonByLabel("复制一键纳管命令");
    expect(cmdBtn?.disabled).toBe(false);
    p.unmount();
  });

  it("模式切换后新响应到达前，旧模式令牌即失效：不展示且复制按钮不可用", async () => {
    const p = renderPanel();
    act(() => calls[0].resolve(tokenRes("tok-single")));
    await flush();
    expect(p.container.textContent).toContain("tok-single");
    expect(p.buttonByLabel("仅复制 Token")).toBeDefined();

    p.clickMode(true);
    // 切换后立即（新模式请求未返回）：旧令牌不得展示，复制按钮隐藏/禁用
    expect(p.container.textContent).not.toContain("tok-single");
    expect(p.buttonByLabel("仅复制 Token")).toBeUndefined();
    expect(p.buttonByLabel("复制一键纳管命令")?.disabled).toBe(true);
    p.unmount();
  });

  it("被中止的旧请求以 AbortError 失败时不展示错误，最新请求正常完成", async () => {
    const p = renderPanel();
    const single = calls[0];
    p.clickMode(true);
    const reusableCall = calls[1];
    const abortErr = Object.assign(new Error("aborted"), { name: "AbortError" });
    act(() => single.reject(abortErr));
    await flush();
    expect(p.container.textContent).not.toContain("aborted");
    expect(p.container.textContent).not.toContain("签发注册令牌失败");

    act(() => reusableCall.resolve(tokenRes("tok-reusable")));
    await flush();
    expect(p.container.textContent).toContain("tok-reusable");
    p.unmount();
  });

  it("最新请求的真实错误正常展示", async () => {
    const p = renderPanel();
    act(() => calls[0].reject(new Error("boom")));
    await flush();
    expect(p.container.textContent).toContain("boom");
    p.unmount();
  });

  it("卸载时中止在途签发请求（覆盖弹窗关闭场景）", () => {
    const p = renderPanel();
    const call = calls[0];
    expect(call.signal?.aborted).toBe(false);
    p.unmount();
    expect(call.signal?.aborted).toBe(true);
  });
});