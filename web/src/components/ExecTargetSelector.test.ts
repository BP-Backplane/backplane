// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ExecTarget } from "../types/backplane";
import { useExecTargets } from "./ExecTargetSelector";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

interface FakeRes {
  ok: boolean;
  json: () => Promise<unknown>;
}

interface CapturedCall {
  url: string;
  action: string;
  signal: AbortSignal | undefined;
  resolve: (res: FakeRes) => void;
  reject: (err: unknown) => void;
}

let calls: CapturedCall[] = [];

function targetsRes(names: string[]): FakeRes {
  const targets: ExecTarget[] = names.map((name) => ({
    type: "host",
    id: name,
    name,
    engine: "host",
    status: "running",
  }));
  return { ok: true, json: async () => ({ ok: true, data: { targets } }) };
}

/** 冲刷微任务/宏任务队列，让 fetch 响应链与 setState 全部落地。 */
async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

type TargetsApi = ReturnType<typeof useExecTargets>;

/** 挂载 hook 并允许切换 nodeId（模拟节点快速切换）。 */
function renderTargets(initialNodeId: string, online = true) {
  let nodeId = initialNodeId;
  const results: TargetsApi[] = [];
  const Harness = () => {
    results.push(useExecTargets(nodeId, online));
    return null;
  };
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(createElement(Harness));
  });
  return {
    latest: (): TargetsApi => results[results.length - 1],
    setNodeId(next: string) {
      nodeId = next;
      act(() => {
        root!.render(createElement(Harness));
      });
    },
    unmount() {
      act(() => root?.unmount());
      root = null;
    },
  };
}

beforeEach(() => {
  calls = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body ?? "{}")) as { action?: string };
      return new Promise<FakeRes>((resolve, reject) => {
        calls.push({
          url,
          action: body.action ?? "",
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

describe("useExecTargets 竞态防护", () => {
  it("挂载时按节点发起 exec_targets_list", () => {
    renderTargets("node-a");
    expect(calls).toHaveLength(1);
    expect(calls[0].url).toContain("/api/v1/nodes/node-a/command");
    expect(calls[0].action).toBe("exec_targets_list");
  });

  it("旧节点的迟到响应不覆盖新节点的目标列表", async () => {
    const h = renderTargets("node-a");
    h.setNodeId("node-b");
    expect(calls).toHaveLength(2);
    expect(calls[1].url).toContain("/api/v1/nodes/node-b/command");

    // 新节点先返回
    act(() => {
      calls[1].resolve(targetsRes(["b-host"]));
    });
    await flush();
    expect(h.latest().targets.map((t) => t.name)).toEqual(["b-host"]);

    // 旧节点的慢响应后到，应被作废
    act(() => {
      calls[0].resolve(targetsRes(["a-host"]));
    });
    await flush();
    expect(h.latest().targets.map((t) => t.name)).toEqual(["b-host"]);
  });

  it("切换节点与卸载时中止在途请求", () => {
    const h = renderTargets("node-a");
    expect(calls[0].signal?.aborted).toBe(false);
    h.setNodeId("node-b");
    expect(calls[0].signal?.aborted).toBe(true);
    expect(calls[1].signal?.aborted).toBe(false);
    h.unmount();
    expect(calls[1].signal?.aborted).toBe(true);
  });

  it("被中止的 fetch 以 AbortError 拒绝时保留现有列表且不报错", async () => {
    const h = renderTargets("node-a");
    act(() => {
      calls[0].resolve(targetsRes(["a-host"]));
    });
    await flush();
    expect(h.latest().targets.map((t) => t.name)).toEqual(["a-host"]);

    h.setNodeId("node-b");
    const abortErr = Object.assign(new Error("aborted"), { name: "AbortError" });
    act(() => {
      calls[1].reject(abortErr);
    });
    await flush();
    expect(h.latest().targets.map((t) => t.name)).toEqual(["a-host"]);
    expect(h.latest().loading).toBe(false);
  });

  it("online=false 时不发起请求", () => {
    renderTargets("node-a", false);
    expect(calls).toHaveLength(0);
  });
});