// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { FileEntry, NodeRecord } from "../types/backplane";
import { NodeFilesView } from "./NodeFilesView";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

interface FakeRes {
  ok: boolean;
  json: () => Promise<unknown>;
}

interface CapturedCall {
  url: string;
  action: string;
  params: Record<string, unknown>;
  signal: AbortSignal | undefined;
  resolve: (res: FakeRes) => void;
  reject: (err: unknown) => void;
}

let calls: CapturedCall[] = [];

function node(id: string): NodeRecord {
  return {
    id,
    status: "online",
    agent_version: "1.2.3",
    host: {} as NodeRecord["host"],
    last_seen: "",
    created_at: "",
  };
}

function entry(name: string, path: string): FileEntry {
  return {
    name,
    path,
    size: 10,
    mode: "-rw-r--r--",
    mode_octal: "0644",
    mod_time_unix: 0,
    is_dir: false,
  };
}

function listingRes(result: { path: string; entries: FileEntry[]; roots?: string[] }): FakeRes {
  return {
    ok: true,
    json: async () => ({
      ok: true,
      data: {
        result: {
          target_type: "host",
          path: result.path,
          separator: "/",
          roots: result.roots,
          entries: result.entries,
        },
      },
    }),
  };
}

const targetsOk: FakeRes = { ok: true, json: async () => ({ ok: true, data: { targets: [] } }) };

/** 冲刷微任务/宏任务队列，让 fetch 响应链与 setState 全部落地。 */
async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

function renderView(nodeRec: NodeRecord) {
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(createElement(NodeFilesView, { node: nodeRec }));
  });
  return {
    container,
    setNode(next: NodeRecord) {
      act(() => {
        root!.render(createElement(NodeFilesView, { node: next }));
      });
    },
    unmount() {
      act(() => root?.unmount());
      root = null;
    },
  };
}

function fsListCalls(): CapturedCall[] {
  return calls.filter((c) => c.action === "fs_list");
}

beforeEach(() => {
  calls = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body ?? "{}")) as {
        action?: string;
        params?: Record<string, unknown>;
      };
      return new Promise<FakeRes>((resolve, reject) => {
        calls.push({
          url,
          action: body.action ?? "",
          params: body.params ?? {},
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

describe("NodeFilesView fs_list 竞态防护", () => {
  it("挂载时发起 exec_targets_list 与根目录 fs_list", async () => {
    const v = renderView(node("node-a"));
    const targetsCall = calls.find((c) => c.action === "exec_targets_list");
    expect(targetsCall?.url).toContain("/api/v1/nodes/node-a/command");
    const list = fsListCalls();
    expect(list).toHaveLength(1);
    expect(list[0].url).toContain("/api/v1/nodes/node-a/command");
    expect(list[0].params).toEqual({ target_type: "host", target_id: "", path: "" });
    act(() => {
      targetsCall!.resolve(targetsOk);
      list[0].resolve(listingRes({ path: "/", entries: [entry("a-file", "/a-file")] }));
    });
    await flush();
    expect(v.container.textContent).toContain("a-file");
  });

  it("切换节点时中止旧请求，旧节点的迟到响应不覆盖新节点列表", async () => {
    const v = renderView(node("node-a"));
    const targetsCall = calls.find((c) => c.action === "exec_targets_list")!;
    const listA = fsListCalls()[0];
    act(() => {
      targetsCall.resolve(targetsOk);
    });
    await flush();

    v.setNode(node("node-b"));
    const listB = fsListCalls()[1];
    expect(listB.url).toContain("/api/v1/nodes/node-b/command");
    expect(listA.signal?.aborted).toBe(true);

    // 新节点先返回，旧节点的慢响应后到
    act(() => {
      listB.resolve(listingRes({ path: "/", entries: [entry("b-file", "/b-file")] }));
    });
    await flush();
    act(() => {
      listA.resolve(listingRes({ path: "/", entries: [entry("a-file", "/a-file")] }));
    });
    await flush();

    expect(v.container.textContent).toContain("b-file");
    expect(v.container.textContent).not.toContain("a-file");
  });

  it("连续切换目录时，旧目录的迟到响应不覆盖新目录", async () => {
    const v = renderView(node("node-a"));
    const targetsCall = calls.find((c) => c.action === "exec_targets_list")!;
    const listRoot = fsListCalls()[0];
    act(() => {
      targetsCall.resolve(targetsOk);
      listRoot.resolve(
        listingRes({ path: "/", roots: ["/", "/mnt"], entries: [entry("data", "/data")] })
      );
    });
    await flush();

    // 点击 /mnt 根目录按钮，在其响应返回前又切回 /
    const buttons = Array.from(v.container.querySelectorAll("button"));
    const mntBtn = buttons.find((b) => b.textContent === "/mnt");
    const rootBtn = buttons.find((b) => b.textContent === "/");
    expect(mntBtn).toBeDefined();
    expect(rootBtn).toBeDefined();

    act(() => {
      mntBtn!.click();
    });
    const listMnt = fsListCalls()[1];
    expect(listMnt.params.path).toBe("/mnt");

    act(() => {
      rootBtn!.click();
    });
    const listSlash = fsListCalls()[2];
    expect(listSlash.params.path).toBe("/");
    expect(listMnt.signal?.aborted).toBe(true);

    // / 先返回，/mnt 的慢响应后到
    act(() => {
      listSlash.resolve(
        listingRes({ path: "/", roots: ["/", "/mnt"], entries: [entry("root-file", "/root-file")] })
      );
    });
    await flush();
    act(() => {
      listMnt.resolve(
        listingRes({ path: "/mnt", roots: ["/", "/mnt"], entries: [entry("mnt-file", "/mnt/mnt-file")] })
      );
    });
    await flush();

    expect(v.container.textContent).toContain("root-file");
    expect(v.container.textContent).not.toContain("mnt-file");
  });

  it("被中止的请求以 AbortError 失败时不展示错误，新请求正常完成", async () => {
    const v = renderView(node("node-a"));
    const targetsCall = calls.find((c) => c.action === "exec_targets_list")!;
    const listA = fsListCalls()[0];
    act(() => {
      targetsCall.resolve(targetsOk);
    });
    await flush();

    v.setNode(node("node-b"));
    const listB = fsListCalls()[1];
    const abortErr = Object.assign(new Error("aborted"), { name: "AbortError" });
    act(() => {
      listA.reject(abortErr);
    });
    await flush();
    expect(v.container.textContent).not.toContain("aborted");

    act(() => {
      listB.resolve(listingRes({ path: "/", entries: [entry("b-file", "/b-file")] }));
    });
    await flush();
    expect(v.container.textContent).toContain("b-file");
  });

  it("真实错误仍正常展示", async () => {
    const v = renderView(node("node-a"));
    const targetsCall = calls.find((c) => c.action === "exec_targets_list")!;
    const list = fsListCalls()[0];
    act(() => {
      targetsCall.resolve(targetsOk);
      list.reject(new Error("boom"));
    });
    await flush();
    expect(v.container.textContent).toContain("boom");
  });

  it("卸载时中止在途列表请求", () => {
    const v = renderView(node("node-a"));
    const list = fsListCalls()[0];
    expect(list.signal?.aborted).toBe(false);
    v.unmount();
    expect(list.signal?.aborted).toBe(true);
  });
});