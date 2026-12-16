// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { UpdateCheckResult } from "../../types/backplane";
import { useUpdatesState, type UpdateChannel } from "./useUpdatesState";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

interface FakeRes {
  ok: boolean;
  json: () => Promise<unknown>;
}

interface CapturedCall {
  url: string;
  method: string;
  body: string;
  signal: AbortSignal | undefined;
  resolve: (res: FakeRes) => void;
  reject: (err: unknown) => void;
}

let calls: CapturedCall[] = [];

function checkRes(ch: UpdateChannel, version: string): FakeRes {
  const result: UpdateCheckResult = {
    channel: ch,
    current_version: "0.1.0",
    master_os: "linux",
    master_arch: "amd64",
    latest_version: version,
    release_name: version,
    prerelease: ch === "latest",
    has_update: true,
    assets: [],
    agents: [
      {
        node_id: "n1",
        hostname: "node-1",
        os: "linux",
        arch: "amd64",
        status: "online",
        current_version: "0.1.0",
        needs_update: true,
        hosted_ready: true,
      },
    ],
  };
  return { ok: true, json: async () => result };
}

const masterOk: FakeRes = { ok: true, json: async () => ({ message: "ok", restart_pending: false }) };

/** 冲刷微任务/宏任务队列，让 fetch 响应链与 setState 全部落地。 */
async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

type UpdatesApi = ReturnType<typeof useUpdatesState>;

function renderUpdates() {
  const results: UpdatesApi[] = [];
  const Harness = () => {
    results.push(
      useUpdatesState({ onRestartPending: () => {}, reload: async () => {} })
    );
    return null;
  };
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(createElement(Harness));
  });
  return {
    latest: (): UpdatesApi => results[results.length - 1],
    unmount() {
      act(() => root?.unmount());
      root = null;
    },
  };
}

function checkCalls(): CapturedCall[] {
  return calls.filter((c) => c.url.includes("/api/v1/system/update/check"));
}

beforeEach(() => {
  calls = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init?: RequestInit) => {
      return new Promise<FakeRes>((resolve, reject) => {
        calls.push({
          url,
          method: init?.method ?? "GET",
          body: String(init?.body ?? ""),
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

describe("useUpdatesState 渠道一致性", () => {
  it("检查成功后 updateCheck 关联检查渠道，并自动勾选需升级节点", async () => {
    const h = renderUpdates();
    act(() => {
      void h.latest().checkUpdates("latest");
    });
    expect(checkCalls()).toHaveLength(1);
    expect(checkCalls()[0].url).toContain("channel=latest");
    act(() => {
      checkCalls()[0].resolve(checkRes("latest", "v9.9.9"));
    });
    await flush();

    expect(h.latest().updateCheck?.latest_version).toBe("v9.9.9");
    expect(h.latest().checkedChannel).toBe("latest");
    expect(h.latest().selectedNodeIDs).toEqual(["n1"]);
    expect(h.latest().checkingUpdate).toBe(false);
  });

  it("切换渠道作废旧渠道的检查结果与节点勾选", async () => {
    const h = renderUpdates();
    act(() => {
      void h.latest().checkUpdates("latest");
    });
    act(() => {
      checkCalls()[0].resolve(checkRes("latest", "v9.9.9"));
    });
    await flush();
    expect(h.latest().updateCheck).not.toBeNull();

    act(() => {
      h.latest().setUpdateChannel("stable");
    });
    expect(h.latest().updateChannel).toBe("stable");
    expect(h.latest().updateCheck).toBeNull();
    expect(h.latest().checkedChannel).toBeNull();
    expect(h.latest().selectedNodeIDs).toEqual([]);
  });

  it("切换到相同渠道不触发作废", async () => {
    const h = renderUpdates();
    act(() => {
      void h.latest().checkUpdates("latest");
    });
    act(() => {
      checkCalls()[0].resolve(checkRes("latest", "v9.9.9"));
    });
    await flush();

    act(() => {
      h.latest().setUpdateChannel("latest");
    });
    expect(h.latest().updateCheck?.latest_version).toBe("v9.9.9");
    expect(h.latest().checkedChannel).toBe("latest");
  });

  it("旧渠道的在途请求被中止，迟到响应不覆盖新渠道结果", async () => {
    const h = renderUpdates();
    act(() => {
      void h.latest().checkUpdates("latest");
    });
    const callA = checkCalls()[0];

    act(() => {
      h.latest().setUpdateChannel("stable");
    });
    expect(callA.signal?.aborted).toBe(true);

    act(() => {
      void h.latest().checkUpdates("stable");
    });
    const callB = checkCalls()[1];
    expect(callB.url).toContain("channel=stable");

    // 新渠道先返回
    act(() => {
      callB.resolve(checkRes("stable", "v2.0.0"));
    });
    await flush();
    expect(h.latest().updateCheck?.latest_version).toBe("v2.0.0");
    expect(h.latest().checkedChannel).toBe("stable");

    // 旧渠道的慢响应后到，应被作废
    act(() => {
      callA.resolve(checkRes("latest", "v9.9.9"));
    });
    await flush();
    expect(h.latest().updateCheck?.latest_version).toBe("v2.0.0");
    expect(h.latest().checkedChannel).toBe("stable");
    expect(h.latest().checkingUpdate).toBe(false);
  });

  it("同渠道连续检查时，第一次的迟到响应不覆盖第二次结果", async () => {
    const h = renderUpdates();
    act(() => {
      void h.latest().checkUpdates("latest");
    });
    const callA = checkCalls()[0];
    act(() => {
      void h.latest().checkUpdates("latest");
    });
    const callB = checkCalls()[1];
    expect(callA.signal?.aborted).toBe(true);

    act(() => {
      callB.resolve(checkRes("latest", "v2"));
    });
    await flush();
    act(() => {
      callA.resolve(checkRes("latest", "v1"));
    });
    await flush();
    expect(h.latest().updateCheck?.latest_version).toBe("v2");
    expect(h.latest().checkingUpdate).toBe(false);
  });

  it("被中止的请求以 AbortError 失败时不改变状态", async () => {
    const h = renderUpdates();
    act(() => {
      void h.latest().checkUpdates("latest");
    });
    const callA = checkCalls()[0];
    act(() => {
      h.latest().setUpdateChannel("stable");
    });
    const abortErr = Object.assign(new Error("aborted"), { name: "AbortError" });
    act(() => {
      callA.reject(abortErr);
    });
    await flush();
    expect(h.latest().updateCheck).toBeNull();
    expect(h.latest().checkingUpdate).toBe(false);
  });

  it("Master 升级提交与检查结果一致的渠道", async () => {
    const h = renderUpdates();
    act(() => {
      void h.latest().checkUpdates("latest");
    });
    act(() => {
      checkCalls()[0].resolve(checkRes("latest", "v9.9.9"));
    });
    await flush();

    act(() => {
      void h.latest().masterUpdate();
    });
    const masterCall = calls.find((c) => c.url.includes("/api/v1/system/update/master"))!;
    expect(JSON.parse(masterCall.body).channel).toBe("latest");
    act(() => {
      masterCall.resolve(masterOk);
    });
    await flush();
  });

  it("hydrate 以服务端渠道为准并作废旧检查结果", async () => {
    const h = renderUpdates();
    act(() => {
      void h.latest().checkUpdates("latest");
    });
    act(() => {
      checkCalls()[0].resolve(checkRes("latest", "v9.9.9"));
    });
    await flush();

    act(() => {
      h.latest().hydrate({
        channel: "stable",
        repo_base_url: "https://git.itouc.cn",
        repo_owner: "Backplane",
        repo_name: "backplane",
        has_release_token: false,
      });
    });
    expect(h.latest().updateChannel).toBe("stable");
    expect(h.latest().updateCheck).toBeNull();
    expect(h.latest().checkedChannel).toBeNull();
  });
});