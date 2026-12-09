// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { isAbortError, postNodeCommand } from "./api";

// jsdom 环境下 stub fetch 才能覆盖 postNodeCommand 内部 window.setTimeout 路径。
// 注：jsdom 依赖未安装时请改回 // @vitest-environment node 并同步调整 timer stub。

type FetchInit = RequestInit & { signal?: AbortSignal };

function mockFetch(impl: (url: string, init: FetchInit) => Promise<Response>) {
  const fn = vi.fn(impl);
  vi.stubGlobal("fetch", fn);
  return fn;
}

function jsonResponse(body: unknown, init?: ResponseInit): Response {
  return new Response(JSON.stringify(body), {
    status: init?.status ?? 200,
    headers: { "Content-Type": "application/json" },
  });
}

/** 推进挂起的 fetch：触发 AbortController.abort()，模拟浏览器超时中断。 */
async function advancePastTimeout(): Promise<void> {
  await vi.advanceTimersByTimeAsync(30_000);
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("postNodeCommand", () => {
  it("POST 到节点 command 端点（nodeId 转义）并返回 json.data", async () => {
    const fetchMock = mockFetch(async () => jsonResponse({ ok: true, data: { instances: ["a", "b"] } }));
    const data = await postNodeCommand<{ instances: string[] }>("n1:2", "runtime_list", undefined);
    expect(data).toEqual({ instances: ["a", "b"] });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/v1/nodes/n1%3A2/command");
    expect(init.method).toBe("POST");
    expect(init.headers).toEqual({ "Content-Type": "application/json" });
    expect(init.body).toBe(JSON.stringify({ action: "runtime_list", params: undefined }));
  });

  it("超时触发 AbortController.abort，fetch 被中断后以 AbortError 失败", async () => {
    // 捕获 signal 并模拟浏览器行为：signal abort 时 fetch 以 AbortError reject
    let capturedSignal: AbortSignal | undefined;
    mockFetch((_url, init) => {
      capturedSignal = init.signal ?? undefined;
      return new Promise<Response>((_resolve, reject) => {
        init.signal?.addEventListener("abort", () =>
          reject(Object.assign(new Error("The user aborted a request."), { name: "AbortError" }))
        );
      });
    });
    const promise = postNodeCommand("n1", "slow_action");
    // 断言 timer 已按默认 25s 排程，且 signal 尚未中止
    expect(vi.getTimerCount()).toBe(1);
    expect(capturedSignal?.aborted).toBe(false);
    const assertion = expect(promise).rejects.toMatchObject({ name: "AbortError" });
    await advancePastTimeout();
    await assertion;
    expect(capturedSignal?.aborted).toBe(true);
  });

  it("自定义 timeoutMs 生效：超时文案与计时均使用传入值", async () => {
    mockFetch((_url, init) => {
      return new Promise<Response>((_resolve, reject) => {
        init.signal?.addEventListener("abort", () =>
          reject(Object.assign(new Error("aborted"), { name: "AbortError" }))
        );
      });
    });
    const promise = postNodeCommand("n1", "ctrl_action", {}, { timeoutMs: 65_000 });
    const assertion = expect(promise).rejects.toMatchObject({ name: "AbortError" });
    // 推进 25s（默认超时刻度）：自定义 65s 未到期，promise 仍挂起
    await vi.advanceTimersByTimeAsync(25_000);
    expect(vi.getTimerCount()).toBe(1);
    await vi.advanceTimersByTimeAsync(40_000);
    await assertion;
  });

  it("非 2xx 且 json 无 error 字段：提取 HTTP 状态码报错", async () => {
    mockFetch(async () => jsonResponse({ ok: false }, { status: 502 }));
    await expect(postNodeCommand("n1", "x")).rejects.toThrow("指令失败 (HTTP 502)");
  });

  it("ok:false 拒收：优先采用后端 error 文案，即使 HTTP 200", async () => {
    mockFetch(async () => jsonResponse({ ok: false, error: "节点拒绝执行" }));
    await expect(postNodeCommand("n1", "x")).rejects.toThrow("节点拒绝执行");
  });

  it("json 解析失败（非法 JSON）：视为失败并按状态码报错", async () => {
    mockFetch(async () => new Response("<html>bad gateway</html>", { status: 500 }));
    await expect(postNodeCommand("n1", "x")).rejects.toThrow("指令失败 (HTTP 500)");
  });

  it("指定 dataKey：解包 data[dataKey]，缺失时回落整个 data（legacy fallback）", async () => {
    mockFetch(async () => jsonResponse({ ok: true, data: { runtime_list: { instances: ["a"] } } }));
    const wrapped = await postNodeCommand<{ instances: string[] }>(
      "n1",
      "runtime_list",
      undefined,
      { dataKey: "runtime_list" }
    );
    expect(wrapped).toEqual({ instances: ["a"] });

    // 旧后端未封装外层键：data 直接为负载本体，dataKey 缺失时回落整个 data
    mockFetch(async () => jsonResponse({ ok: true, data: { instances: ["b", "c"] } }));
    const legacy = await postNodeCommand<{ instances: string[] }>(
      "n1",
      "runtime_list",
      undefined,
      { dataKey: "runtime_list" }
    );
    expect(legacy).toEqual({ instances: ["b", "c"] });
  });

  it("默认不解包：data 为 map 时也原样返回（NodeNetworkView 行为）", async () => {
    mockFetch(async () => jsonResponse({ ok: true, data: { status: "ok", rules: 3 } }));
    const data = await postNodeCommand<{ status: string; rules: number }>("n1", "net_firewall_status");
    expect(data).toEqual({ status: "ok", rules: 3 });
  });

  it("data 缺失或为 null：返回 null", async () => {
    mockFetch(async () => jsonResponse({ ok: true }));
    expect(await postNodeCommand("n1", "x")).toBeNull();
    mockFetch(async () => jsonResponse({ ok: true, data: null }));
    expect(await postNodeCommand("n1", "x", undefined, { dataKey: "k" })).toBeNull();
  });
});

describe("isAbortError", () => {
  it("仅认 DOMException.name === AbortError，不依赖文案", () => {
    expect(isAbortError({ name: "AbortError" })).toBe(true);
    expect(isAbortError(new DOMException("The user aborted a request.", "AbortError"))).toBe(true);
    expect(isAbortError(new Error("The user aborted a request."))).toBe(false);
    expect(isAbortError(null)).toBe(false);
    expect(isAbortError(undefined)).toBe(false);
    expect(isAbortError("AbortError")).toBe(false);
  });
});
