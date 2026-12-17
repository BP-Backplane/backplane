// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { toast } from "sonner";
import type { FileEntry, NodeRecord } from "../types/backplane";
import { NodeFilesView } from "./NodeFilesView";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

// toast 打桩：断言重名拒绝等提示，避免依赖 sonner 的 Toaster 挂载。
vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() },
}));

// 编辑器打桩：跳过 codemirror 真实挂载，暴露保存/弄脏按钮用于断言 fs_write 身份绑定
// 与草稿保留。stub 内部维护 draft state，模拟真实编辑器的草稿生命周期。
// 注意：本测试文件与 FileEditorModal 同目录（components/），路径为 ./ 而非 files/ 内的 ../。
vi.mock("./FileEditorModal", async () => {
  const { createElement: ce, useState } = await import("react");
  return {
    FileEditorModal: ({
      file,
      onSave,
    }: {
      file: { path: string; content: string };
      onSave: (content: string) => Promise<boolean>;
    }) => {
      const [draft, setDraft] = useState(file.content);
      return ce(
        "div",
        { "data-testid": "editor-stub", "data-draft": draft },
        ce("span", null, `${file.path}:${file.content}`),
        ce("button", { type: "button", onClick: () => setDraft(`${file.content}-dirty`) }, "stub-dirty"),
        ce("button", { type: "button", onClick: () => void onSave(draft) }, "stub-save")
      );
    },
  };
});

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
const mountedContainers: HTMLElement[] = [];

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

interface FakeTarget {
  type: string;
  id: string;
  name: string;
  engine: string;
  status: string;
}

function targetsRes(list: FakeTarget[]): FakeRes {
  return { ok: true, json: async () => ({ ok: true, data: { targets: list } }) };
}

const hostTarget: FakeTarget = { type: "host", id: "host", name: "宿主机", engine: "host", status: "running" };
const lxcTarget: FakeTarget = { type: "lxc", id: "101", name: "web-101", engine: "pve-lxc", status: "running" };

function readRes(path: string, content: string): FakeRes {
  return {
    ok: true,
    json: async () => ({
      ok: true,
      data: { file: { path, size: content.length, content, is_binary: false } },
    }),
  };
}

function fsCall(action: string, nth = 0): CapturedCall {
  const matches = calls.filter((c) => c.action === action);
  expect(matches.length).toBeGreaterThan(nth);
  return matches[nth];
}

/** 渲染视图并让 exec_targets_list 返回 宿主机 + LXC 101，根目录列表含 a-file。 */
async function mountWithHostAndLxc() {
  const v = renderView(node("node-a"));
  const targetsCall = calls.find((c) => c.action === "exec_targets_list")!;
  const listRoot = fsListCalls()[0];
  act(() => {
    targetsCall.resolve(targetsRes([hostTarget, lxcTarget]));
    listRoot.resolve(listingRes({ path: "/", entries: [entry("a-file", "/a-file")] }));
  });
  await flush();
  return { v, listRoot };
}

/** 通过执行目标选择器切换到 LXC 101。 */
async function switchToLxc(v: { container: HTMLElement }) {
  const trigger = v.container.querySelector<HTMLButtonElement>(
    'button[aria-label="切换执行目标（宿主机 / LXC / Docker）"]'
  );
  expect(trigger).not.toBeNull();
  act(() => trigger!.click());
  const opt = Array.from(v.container.querySelectorAll('[role="option"]')).find((o) =>
    o.textContent?.includes("web-101")
  ) as HTMLElement | undefined;
  expect(opt).not.toBeUndefined();
  act(() => opt!.click());
  await flush();
}

/** 点击表格中含指定文本的名称按钮（打开文件/进入目录）。 */
function clickRowButton(v: { container: HTMLElement }, text: string) {
  const btn = Array.from(v.container.querySelectorAll("button")).find((b) =>
    b.textContent?.includes(text)
  );
  expect(btn).not.toBeUndefined();
  act(() => btn!.click());
}

/** 在「新建文件」弹窗输入框中写入受控值。 */
function setNewFileNameValue(v: { container: HTMLElement }, value: string) {
  const input = v.container.querySelector<HTMLInputElement>('input[placeholder="例如 config.yaml"]');
  expect(input).not.toBeNull();
  const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
  act(() => {
    setter.call(input!, value);
    input!.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

/** 冲刷微任务/宏任务队列，让 fetch 响应链与 setState 全部落地。 */
async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

/** 反复冲刷直到容器出现指定文本（等待 lazy 编辑器等异步加载完成），超时则原样返回供断言。 */
async function flushUntilText(container: HTMLElement, needle: string, maxTries = 10) {
  for (let i = 0; i < maxTries; i++) {
    if (container.textContent?.includes(needle)) return;
    await flush();
  }
}

function renderView(nodeRec: NodeRecord) {
  const container = document.createElement("div");
  // jsdom 仅在容器挂载于 document 时，按钮点击才会触发表单隐式提交；
  // 挂到 body 以便测试 PromptModal 的 submit 流程。
  document.body.appendChild(container);
  mountedContainers.push(container);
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
      container.remove();
    },
  };
}

function fsListCalls(): CapturedCall[] {
  return calls.filter((c) => c.action === "fs_list");
}

beforeEach(() => {
  calls = [];
  vi.clearAllMocks();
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
  while (mountedContainers.length > 0) mountedContainers.pop()!.remove();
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

describe("NodeFilesView 执行目标身份绑定（P1-01）", () => {
  it("切换执行目标后清空旧列表，迟到的 fs_read 不再打开编辑器", async () => {
    const { v } = await mountWithHostAndLxc();

    // 在宿主机上打开文件，fs_read 在途
    clickRowButton(v, "a-file");
    const readCall = fsCall("fs_read");
    expect(readCall.params).toMatchObject({ target_type: "host", target_id: "", path: "/a-file" });

    await switchToLxc(v);
    // 旧请求被中止，旧列表清空：a-file 不再可操作，展示加载态
    expect(readCall.signal?.aborted).toBe(true);
    expect(v.container.textContent).not.toContain("a-file");
    expect(v.container.textContent).toContain("正在加载目录...");

    // 新列表与旧目标的迟到读取先后返回
    const listLxc = fsListCalls()[1];
    expect(listLxc.params).toMatchObject({ target_type: "lxc", target_id: "101", path: "/" });
    act(() => {
      readCall.resolve(readRes("/a-file", "host-secret"));
      listLxc.resolve(listingRes({ path: "/", entries: [entry("b-file", "/b-file")] }));
    });
    await flush();

    // 编辑器不应打开：既无编辑器占位/内容，也只展示新目标列表
    expect(v.container.textContent).not.toContain("正在加载代码编辑器");
    expect(v.container.textContent).not.toContain("host-secret");
    expect(v.container.textContent).not.toContain("/a-file:host-secret");
    expect(v.container.textContent).toContain("b-file");
  });

  it("编辑器保存按打开时捕获的目标身份写入，而非切换后的当前目标", async () => {
    const { v } = await mountWithHostAndLxc();

    clickRowButton(v, "a-file");
    const readCall = fsCall("fs_read");
    act(() => readCall.resolve(readRes("/a-file", "host-content")));
    await flushUntilText(v.container, "/a-file:host-content");
    expect(v.container.textContent).toContain("/a-file:host-content");

    // 切换执行目标：编辑器保持打开并绑定宿主机身份
    await switchToLxc(v);
    const listLxc = fsListCalls()[1];
    act(() =>
      listLxc.resolve(listingRes({ path: "/", entries: [entry("b-file", "/b-file")] }))
    );
    await flush();
    expect(v.container.textContent).toContain("/a-file:host-content");
    expect(v.container.textContent).toContain("b-file");

    // 保存：fs_write 必须使用宿主机身份 + 原路径，而不是已切换的 lxc
    const saveBtn = Array.from(v.container.querySelectorAll("button")).find(
      (b) => b.textContent === "stub-save"
    );
    expect(saveBtn).not.toBeUndefined();
    act(() => saveBtn!.click());
    const writeCall = fsCall("fs_write");
    expect(writeCall.params).toEqual({
      target_type: "host",
      target_id: "",
      path: "/a-file",
      content: "host-content",
    });

    // 保存成功后的目录刷新跟随当前视图（lxc）
    act(() => writeCall.resolve({ ok: true, json: async () => ({ ok: true }) }));
    await flush();
    expect(fsListCalls()[2].params).toMatchObject({ target_type: "lxc", target_id: "101" });
  });

  it("切换节点后迟到的 fs_read 不打开旧节点编辑器", async () => {
    const v = renderView(node("node-a"));
    const targetsCall = calls.find((c) => c.action === "exec_targets_list")!;
    const listA = fsListCalls()[0];
    act(() => {
      targetsCall.resolve(targetsOk);
      listA.resolve(listingRes({ path: "/", entries: [entry("a-file", "/a-file")] }));
    });
    await flush();

    clickRowButton(v, "a-file");
    const readCall = fsCall("fs_read");

    v.setNode(node("node-b"));
    expect(readCall.signal?.aborted).toBe(true);
    const listB = fsListCalls()[1];
    act(() => {
      readCall.resolve(readRes("/a-file", "node-a-secret"));
      listB.resolve(listingRes({ path: "/", entries: [entry("b-file", "/b-file")] }));
    });
    await flush();

    expect(v.container.textContent).not.toContain("正在加载代码编辑器");
    expect(v.container.textContent).not.toContain("node-a-secret");
    expect(v.container.textContent).toContain("b-file");
  });

  it("切换节点时关闭已打开的编辑器，不残留旧节点会话", async () => {
    const v = renderView(node("node-a"));
    const targetsCall = calls.find((c) => c.action === "exec_targets_list")!;
    const listA = fsListCalls()[0];
    act(() => {
      targetsCall.resolve(targetsOk);
      listA.resolve(listingRes({ path: "/", entries: [entry("a-file", "/a-file")] }));
    });
    await flush();

    clickRowButton(v, "a-file");
    act(() => fsCall("fs_read").resolve(readRes("/a-file", "node-a-content")));
    await flushUntilText(v.container, "/a-file:node-a-content");
    expect(v.container.textContent).toContain("/a-file:node-a-content");

    v.setNode(node("node-b"));
    const listB = fsListCalls()[1];
    act(() => listB.resolve(listingRes({ path: "/", entries: [entry("b-file", "/b-file")] })));
    await flush();

    expect(v.container.textContent).not.toContain("/a-file:node-a-content");
    expect(v.container.textContent).toContain("b-file");
  });

  it("切换执行目标时关闭重命名/删除等依赖当前上下文的弹窗", async () => {
    const { v } = await mountWithHostAndLxc();

    // 打开删除确认弹窗（垃圾桶按钮 title="删除"）
    const delBtn = v.container.querySelector<HTMLButtonElement>('button[title="删除"]');
    expect(delBtn).not.toBeNull();
    act(() => delBtn!.click());
    expect(v.container.textContent).toContain("确认删除");

    await switchToLxc(v);
    const listLxc = fsListCalls()[1];
    act(() => listLxc.resolve(listingRes({ path: "/", entries: [entry("b-file", "/b-file")] })));
    await flush();

    // 旧目标的删除确认弹窗已关闭，不会对新目标误操作
    expect(v.container.textContent).not.toContain("确认删除");
    expect(v.container.textContent).not.toContain("/a-file");
    expect(v.container.textContent).toContain("b-file");
  });
});

describe("NodeFilesView 新建文件防覆盖（P1-02）", () => {
  async function mountWithExistingAFile() {
    const v = renderView(node("node-a"));
    const targetsCall = calls.find((c) => c.action === "exec_targets_list")!;
    const list = fsListCalls()[0];
    act(() => {
      targetsCall.resolve(targetsOk);
      list.resolve(listingRes({ path: "/", entries: [entry("a.txt", "/a.txt")] }));
    });
    await flush();
    return v;
  }

  function openNewFileModal(v: { container: HTMLElement }) {
    const btn = Array.from(v.container.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("新建文件")
    );
    expect(btn).not.toBeUndefined();
    act(() => btn!.click());
  }

  function submitNewFileForm(v: { container: HTMLElement }) {
    const submit = Array.from(v.container.querySelectorAll("button")).find(
      (b) => b.textContent === "确定"
    );
    expect(submit).not.toBeUndefined();
    act(() => submit!.click());
  }

  it("重名时拒绝创建：不发送 fs_create，避免静默截断已有文件", async () => {
    const v = await mountWithExistingAFile();
    openNewFileModal(v);
    setNewFileNameValue(v, "a.txt");
    submitNewFileForm(v);
    await flush();

    expect(calls.filter((c) => c.action === "fs_create")).toHaveLength(0);
    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining("a.txt"));
  });

  it("重名拒绝后改新名称可正常创建并打开编辑器", async () => {
    const v = await mountWithExistingAFile();
    openNewFileModal(v);
    setNewFileNameValue(v, "a.txt");
    submitNewFileForm(v);
    await flush();
    expect(calls.filter((c) => c.action === "fs_create")).toHaveLength(0);

    // 同一弹窗中改为不重名名称后提交成功：使用排他创建命令 fs_create
    setNewFileNameValue(v, "b.txt");
    submitNewFileForm(v);
    const writeCall = fsCall("fs_create");
    expect(writeCall.params).toEqual({
      target_type: "host",
      target_id: "",
      path: "/b.txt",
      content: "",
    });
    act(() => writeCall.resolve({ ok: true, json: async () => ({ ok: true }) }));
    await flushUntilText(v.container, "/b.txt:");
    expect(toast.success).toHaveBeenCalledWith("已创建文件 b.txt");
    expect(v.container.textContent).toContain("/b.txt:");
  });
});
describe("NodeFilesView 编辑器草稿与重连（P1-06）", () => {
  it("脏草稿跨 online→offline→online 保留，离线保存被拦截，重连触发冲突检查", async () => {
    const { v } = await mountWithHostAndLxc();
    clickRowButton(v, "a-file");
    const readCall = fsCall("fs_read");
    act(() => readCall.resolve(readRes("/a-file", "host-content")));
    await flushUntilText(v.container, "/a-file:host-content");

    // 弄脏草稿
    const dirtyBtn = Array.from(v.container.querySelectorAll("button")).find(
      (b) => b.textContent === "stub-dirty"
    );
    expect(dirtyBtn).not.toBeUndefined();
    act(() => dirtyBtn!.click());
    expect(
      v.container.querySelector('[data-testid="editor-stub"]')?.getAttribute("data-draft")
    ).toBe("host-content-dirty");

    // 离线：编辑器保持打开，草稿保留
    v.setNode({ ...node("node-a"), status: "offline" });
    await flush();
    expect(v.container.textContent).toContain("节点当前离线");
    let stub = v.container.querySelector('[data-testid="editor-stub"]');
    expect(stub).not.toBeNull();
    expect(stub!.getAttribute("data-draft")).toBe("host-content-dirty");

    // 离线保存被拦截：不发送 fs_write
    const saveBtn = Array.from(v.container.querySelectorAll("button")).find(
      (b) => b.textContent === "stub-save"
    );
    expect(saveBtn).not.toBeUndefined();
    act(() => saveBtn!.click());
    await flush();
    expect(calls.filter((c) => c.action === "fs_write")).toHaveLength(0);
    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining("离线"));

    // 回到在线：草稿保留，重连发起 fs_read 冲突检查
    v.setNode(node("node-a"));
    await flush();
    stub = v.container.querySelector('[data-testid="editor-stub"]');
    expect(stub).not.toBeNull();
    expect(stub!.getAttribute("data-draft")).toBe("host-content-dirty");
    const reads = calls.filter((c) => c.action === "fs_read");
    const conflictRead = reads[reads.length - 1];
    expect(conflictRead.params).toMatchObject({ target_type: "host", path: "/a-file" });

    // 远端内容一致：不提示冲突
    act(() => conflictRead.resolve(readRes("/a-file", "host-content")));
    await flush();
    expect(v.container.textContent).not.toContain("离线期间已被修改");
  });

  it("重连时远端内容变化则提示冲突，草稿不被覆盖", async () => {
    const { v } = await mountWithHostAndLxc();
    clickRowButton(v, "a-file");
    act(() => fsCall("fs_read").resolve(readRes("/a-file", "old-content")));
    await flushUntilText(v.container, "/a-file:old-content");

    v.setNode({ ...node("node-a"), status: "offline" });
    await flush();
    v.setNode(node("node-a"));
    await flush();
    const reads = calls.filter((c) => c.action === "fs_read");
    act(() => reads[reads.length - 1].resolve(readRes("/a-file", "remote-changed")));
    await flush();

    expect(toast.info).toHaveBeenCalledWith(expect.stringContaining("离线期间已被修改"));
    // 草稿/展示内容仍是打开时的版本
    expect(v.container.textContent).toContain("/a-file:old-content");
    expect(
      v.container.querySelector('[data-testid="editor-stub"]')?.getAttribute("data-draft")
    ).toBe("old-content");
  });

  it("Windows 盘符根条目不渲染删除按钮，普通条目保留", async () => {
    const v = renderView(node("node-a"));
    const targetsCall = calls.find((c) => c.action === "exec_targets_list")!;
    const list = fsListCalls()[0];
    act(() => {
      targetsCall.resolve(targetsOk);
      list.resolve({
        ok: true,
        json: async () => ({
          ok: true,
          data: {
            result: {
              target_type: "host",
              path: "/",
              separator: "\\",
              perm_model: "windows",
              roots: ["C:\\"],
              entries: [
                {
                  name: "C:\\",
                  path: "C:\\",
                  size: 0,
                  mode: "d----",
                  mode_octal: "",
                  win_attrs: "-",
                  mod_time_unix: 0,
                  is_dir: true,
                },
                {
                  name: "data",
                  path: "C:\\data",
                  size: 1,
                  mode: "d----",
                  mode_octal: "",
                  mod_time_unix: 0,
                  is_dir: true,
                },
              ],
            },
          },
        }),
      });
    });
    await flush();

    const rows = Array.from(v.container.querySelectorAll("tbody tr"));
    expect(rows).toHaveLength(2);
    const delCount = (row: Element) => row.querySelectorAll('button[title="删除"]').length;
    expect(delCount(rows[0])).toBe(0);
    expect(delCount(rows[1])).toBe(1);
  });
});
