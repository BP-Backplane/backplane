// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { NodeRecord } from "../types/backplane";
import { SystemdUnitEditorModal } from "./SystemdUnitEditorModal";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

interface FakeRes {
  ok: boolean;
  json: () => Promise<unknown>;
}

interface CapturedCall {
  action: string;
  params: Record<string, unknown>;
  resolve: (res: FakeRes) => void;
  reject: (err: unknown) => void;
}

let calls: CapturedCall[] = [];

function node(id: string, status: NodeRecord["status"] = "online"): NodeRecord {
  return {
    id,
    status,
    agent_version: "1.2.3",
    host: {} as NodeRecord["host"],
    last_seen: "",
    created_at: "",
  };
}

function unitReadRes(content: string): FakeRes {
  return {
    ok: true,
    json: async () => ({
      ok: true,
      data: {
        unit_file: {
          unit: "x",
          mode: "direct",
          target_path: "/etc/systemd/system/x.service",
          content,
          exists: true,
        },
      },
    }),
  };
}

async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

function renderModal(n: NodeRecord, isOnline: boolean) {
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  const render = (online: boolean) =>
    act(() => {
      root!.render(
        createElement(SystemdUnitEditorModal, {
          node: n,
          unit: "x.service",
          isOnline: online,
          onClose: () => {},
          onSaved: () => {},
        })
      );
    });
  render(isOnline);
  return { container, setOnline: render };
}

function setDraftValue(container: HTMLElement, v: string) {
  const ta = container.querySelector("textarea");
  if (!ta) throw new Error("textarea 未渲染");
  act(() => {
    const setter = Object.getOwnPropertyDescriptor(
      window.HTMLTextAreaElement.prototype,
      "value"
    )?.set;
    setter?.call(ta, v);
    ta.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

function findButton(container: HTMLElement, text: string): HTMLButtonElement {
  const btn = Array.from(container.querySelectorAll("button")).find((b) =>
    b.textContent?.includes(text)
  );
  if (!btn) throw new Error(`按钮未渲染: ${text}`);
  return btn;
}

beforeEach(() => {
  calls = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((_url: string, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body ?? "{}")) as {
        action?: string;
        params?: Record<string, unknown>;
      };
      return new Promise<FakeRes>((resolve, reject) => {
        calls.push({
          action: body.action ?? "",
          params: body.params ?? {},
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

describe("SystemdUnitEditorModal", () => {
  it("脏草稿经 online -> offline -> online 后内容逐字节一致", async () => {
    const { container, setOnline } = renderModal(node("node-a"), true);
    act(() => {
      calls[0].resolve(unitReadRes("ORIGINAL"));
    });
    await flush();
    const draft = "[Service]\nExecStart=/bin/true\nExecStop=/bin/true\n";
    setDraftValue(container, draft);

    setOnline(false); // offline
    await flush();
    setOnline(true); // online again

    const ta = container.querySelector("textarea");
    expect(ta).toBeTruthy();
    expect((ta as HTMLTextAreaElement).value).toBe(draft);
  });

  it("离线期间保存配置与实机校验被禁用", async () => {
    const { container } = renderModal(node("node-a", "offline"), false);
    act(() => {
      calls[0].resolve(unitReadRes("ORIGINAL"));
    });
    await flush();
    expect(findButton(container, "保存配置").disabled).toBe(true);
    expect(findButton(container, "保存并重启服务").disabled).toBe(true);
    expect(findButton(container, "实机校验").disabled).toBe(true);
  });

  it("在线期间保存配置可用", async () => {
    const { container } = renderModal(node("node-a"), true);
    act(() => {
      calls[0].resolve(unitReadRes("ORIGINAL"));
    });
    await flush();
    setDraftValue(container, "[Service]\nExecStart=/bin/true\n");
    expect(findButton(container, "保存配置").disabled).toBe(false);
  });

  it("保存时远端被外部修改则提示冲突，仍要覆盖后写入草稿", async () => {
    const { container } = renderModal(node("node-a"), true);
    act(() => {
      calls[0].resolve(unitReadRes("BASELINE-CONTENT"));
    });
    await flush();
    const draft = "[Service]\nExecStart=/bin/true\nExecStop=/bin/true\n";
    setDraftValue(container, draft);

    act(() => {
      findButton(container, "保存配置").click();
    });
    const readSave = calls[1];
    act(() => {
      readSave.resolve(unitReadRes("EXTERNALLY-MODIFIED"));
    });
    await flush();

    expect(container.textContent).toContain("远端单元文件已被外部修改");
    expect(calls.filter((c) => c.action === "service_unit_save")).toHaveLength(0);

    act(() => {
      findButton(container, "仍要覆盖").click();
    });
    await flush();
    const saves = calls.filter((c) => c.action === "service_unit_save");
    expect(saves).toHaveLength(1);
    expect(saves[0].params.content).toBe(draft);
    expect(saves[0].params.expected_sha256).toBeTruthy();
  });

  it("慢速预保存读取期间重复点击保存不产生第二次提交", async () => {
    const { container } = renderModal(node("node-a"), true);
    act(() => {
      calls[0].resolve(unitReadRes("ORIGINAL"));
    });
    await flush();
    setDraftValue(container, "[Service]\nExecStart=/bin/true\n");
    act(() => {
      findButton(container, "保存配置").click();
      findButton(container, "保存配置").click();
    });
    await flush();
    expect(calls.filter((c) => c.action === "service_unit_read")).toHaveLength(2);
    expect(calls.filter((c) => c.action === "service_unit_save")).toHaveLength(0);
    act(() => {
      calls[1].resolve(unitReadRes("ORIGINAL"));
    });
    await flush();
    const saves = calls.filter((c) => c.action === "service_unit_save");
    expect(saves).toHaveLength(1);
    expect(saves[0].params.content).toBe("[Service]\nExecStart=/bin/true\n");
  });

  it("慢速保存期间草稿冻结：textarea 只读且内容不变，保存按钮禁用", async () => {
    const { container } = renderModal(node("node-a"), true);
    act(() => {
      calls[0].resolve(unitReadRes("ORIGINAL"));
    });
    await flush();
    const draft = "[Service]\nExecStart=/bin/true\nExecStop=/bin/true\n";
    setDraftValue(container, draft);
    act(() => {
      findButton(container, "保存配置").click();
    });
    act(() => {
      calls[1].resolve(unitReadRes("ORIGINAL"));
    });
    await flush();
    const ta = container.querySelector("textarea") as HTMLTextAreaElement;
    expect(ta).toBeTruthy();
    expect(ta.readOnly).toBe(true);
    expect(ta.value).toBe(draft);
    expect(findButton(container, "保存中...").disabled).toBe(true);
    expect(findButton(container, "执行中...").disabled).toBe(true);
  });

  it("冲突确认按钮在离线时禁用，恢复在线后恢复可用", async () => {
    const { container, setOnline } = renderModal(node("node-a"), true);
    act(() => {
      calls[0].resolve(unitReadRes("BASELINE-CONTENT"));
    });
    await flush();
    setDraftValue(container, "[Service]\nExecStart=/bin/true\n");
    act(() => {
      findButton(container, "保存配置").click();
    });
    act(() => {
      calls[1].resolve(unitReadRes("EXTERNALLY-MODIFIED"));
    });
    await flush();
    expect(container.textContent).toContain("远端单元文件已被外部修改");
    expect(findButton(container, "仍要覆盖").disabled).toBe(false);
    expect(findButton(container, "取消保存").disabled).toBe(false);

    setOnline(false);
    await flush();
    expect(findButton(container, "仍要覆盖").disabled).toBe(true);
    expect(findButton(container, "取消保存").disabled).toBe(true);

    setOnline(true);
    await flush();
    expect(findButton(container, "仍要覆盖").disabled).toBe(false);
    expect(findButton(container, "取消保存").disabled).toBe(false);
  });
});