// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { NodeRecord, NodeTopologyResponse, ServiceUnit } from "../types/backplane";
import { NodeServicesView } from "./NodeServicesView";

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

function topo(nodeId: string): NodeTopologyResponse {
  return {
    node_id: nodeId,
    collected_at_unix: 0,
    topology_hash: "",
    graph: { nodes: [], edges: [] },
  };
}

function unit(name: string): ServiceUnit {
  return {
    name,
    description: `${name} daemon`,
    load_state: "loaded",
    active_state: "active",
    sub_state: "running",
    unit_file_state: "enabled",
    main_pid: 1000,
  };
}

function snapshotRes(names: string[]): FakeRes {
  return {
    ok: true,
    json: async () => ({
      ok: true,
      data: {
        services: names.map(unit),
        processes: [],
        ports: [],
        interfaces: [],
        disks: [],
        service_manager: "systemd",
        platform_supported: true,
      },
    }),
  };
}

function logsRes(marker: string): FakeRes {
  return {
    ok: true,
    json: async () => ({
      ok: true,
      data: { entries: [{ level: "info", message: marker }] },
    }),
  };
}

const historyOk: FakeRes = { ok: true, json: async () => ({ ok: true, history: [] }) };

/** 冲刷微任务/宏任务队列，让 fetch 响应链与 setState 全部落地。 */
async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

/** 等待 ms 毫秒并冲刷队列，用于触发 executeServiceControl 的延迟刷新回调。 */
async function waitMs(ms: number) {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, ms));
  });
}

function renderView(nodeRec: NodeRecord) {
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(createElement(NodeServicesView, { node: nodeRec, topo: topo(nodeRec.id) }));
  });
  return {
    container,
    setNode(next: NodeRecord) {
      act(() => {
        root!.render(createElement(NodeServicesView, { node: next, topo: topo(next.id) }));
      });
    },
    unmount() {
      act(() => root?.unmount());
      root = null;
    },
  };
}

function commandCalls(action: string): CapturedCall[] {
  return calls.filter((c) => c.action === action);
}

function unitFor(call: CapturedCall): string {
  return String(call.params.unit ?? "");
}

/** 挂载并让 services_snapshot 返回指定服务列表。 */
async function mountWithServices(nodeRec: NodeRecord, names: string[]) {
  const v = renderView(nodeRec);
  const snap = commandCalls("services_snapshot")[0];
  const hist = calls.find((c) => c.action === "");
  act(() => {
    snap.resolve(snapshotRes(names));
    hist?.resolve(historyOk);
  });
  await flush();
  return v;
}

function rowFor(container: HTMLElement, name: string): HTMLElement {
  const rows = Array.from(container.querySelectorAll<HTMLTableRowElement>("tbody tr"));
  const row = rows.find((r) => r.textContent?.includes(name));
  if (!row) throw new Error(`服务行未渲染: ${name}`);
  return row;
}

function clickRow(container: HTMLElement, name: string) {
  act(() => {
    rowFor(container, name).click();
  });
}

function clickStop(container: HTMLElement, name: string) {
  const btn = Array.from(rowFor(container, name).querySelectorAll("button")).find(
    (b) => b.getAttribute("title") === "停止服务"
  );
  if (!btn) throw new Error(`停止按钮未渲染: ${name}`);
  act(() => {
    btn.click();
  });
}

const controlOk: FakeRes = { ok: true, json: async () => ({ ok: true, data: {} }) };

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

describe("NodeServicesView 服务日志竞态防护", () => {
  it("切换服务中止旧请求，旧服务的迟到响应不覆盖新服务日志", async () => {
    const v = await mountWithServices(node("node-a"), ["alpha.service", "beta.service"]);
    clickRow(v.container, "alpha.service");
    const logsA = commandCalls("service_logs")[0];
    expect(unitFor(logsA)).toBe("alpha.service");

    // alpha 响应未返回前切换到 beta
    clickRow(v.container, "beta.service");
    const logsB = commandCalls("service_logs")[1];
    expect(unitFor(logsB)).toBe("beta.service");
    expect(logsA.signal?.aborted).toBe(true);

    // beta 先返回；alpha 的慢响应迟到
    act(() => {
      logsB.resolve(logsRes("BETA-LOG"));
    });
    await flush();
    expect(v.container.textContent).toContain("BETA-LOG");

    act(() => {
      logsA.resolve(logsRes("ALPHA-LOG"));
    });
    await flush();
    expect(v.container.textContent).toContain("BETA-LOG");
    expect(v.container.textContent).not.toContain("ALPHA-LOG");
  });

  it("切换服务时清空旧服务日志与错误，加载期间不残留", async () => {
    const v = await mountWithServices(node("node-a"), ["alpha.service", "beta.service"]);
    clickRow(v.container, "alpha.service");
    const logsA = commandCalls("service_logs")[0];
    act(() => {
      logsA.resolve(logsRes("ALPHA-LOG"));
    });
    await flush();
    expect(v.container.textContent).toContain("ALPHA-LOG");

    // 切到 beta，其日志请求尚在途
    clickRow(v.container, "beta.service");
    await flush();
    expect(v.container.textContent).not.toContain("ALPHA-LOG");
    expect(v.container.textContent).toContain("正在拉取 journalctl 日志");
  });

  it("被中止的旧请求以 AbortError 失败时不展示错误，新请求的真实错误仍展示", async () => {
    const v = await mountWithServices(node("node-a"), ["alpha.service", "beta.service"]);
    clickRow(v.container, "alpha.service");
    const logsA = commandCalls("service_logs")[0];
    clickRow(v.container, "beta.service");
    const logsB = commandCalls("service_logs")[1];

    const abortErr = Object.assign(new Error("aborted"), { name: "AbortError" });
    act(() => {
      logsA.reject(abortErr);
    });
    await flush();
    expect(v.container.textContent).not.toContain("aborted");

    act(() => {
      logsB.reject(new Error("boom"));
    });
    await flush();
    expect(v.container.textContent).toContain("boom");
  });

  it("控制操作后的延迟日志刷新按当前选中服务校验，切换后不刷新旧单元", async () => {
    const v = await mountWithServices(node("node-a"), ["alpha.service", "beta.service"]);
    clickRow(v.container, "alpha.service");
    const logsA = commandCalls("service_logs")[0];
    act(() => {
      logsA.resolve(logsRes("ALPHA-LOG"));
    });
    await flush();

    // 停止当前选中的 alpha（响应不带 service → 走延迟刷新路径）
    clickStop(v.container, "alpha.service");
    const ctrl = commandCalls("service_control")[0];
    expect(ctrl.params).toEqual({ unit: "alpha.service", operation: "stop" });
    act(() => {
      ctrl.resolve(controlOk);
    });
    await flush();

    // 400ms 延迟到期前切到 beta
    clickRow(v.container, "beta.service");
    expect(unitFor(commandCalls("service_logs")[1])).toBe("beta.service");

    await waitMs(500);
    // 延迟刷新不得串到旧单元 alpha：alpha 仍只有初次选中时的一次请求
    const alphaRefreshes = commandCalls("service_logs").filter((c) => unitFor(c) === "alpha.service");
    expect(alphaRefreshes).toHaveLength(1);
  });

  it("控制操作后切换节点，延迟刷新不串回旧节点", async () => {
    const v = await mountWithServices(node("node-a"), ["alpha.service", "beta.service"]);
    clickRow(v.container, "alpha.service");

    clickStop(v.container, "alpha.service");
    const ctrl = commandCalls("service_control")[0];
    act(() => {
      ctrl.resolve(controlOk);
    });
    await flush();

    const snapBefore = commandCalls("services_snapshot").length;
    v.setNode(node("node-b"));
    // 新节点立即拉取快照
    const snapB = commandCalls("services_snapshot")[snapBefore];
    expect(snapB.url).toContain("/api/v1/nodes/node-b/command");

    await waitMs(500);
    // 300ms 延迟快照刷新到期：不得再出现指向旧节点 node-a 的快照请求
    const laterSnaps = commandCalls("services_snapshot").slice(snapBefore);
    expect(laterSnaps.length).toBeGreaterThan(0);
    expect(laterSnaps.every((c) => c.url.includes("/api/v1/nodes/node-b/"))).toBe(true);
  });

  it("卸载时中止在途日志请求", async () => {
    const v = await mountWithServices(node("node-a"), ["alpha.service"]);
    clickRow(v.container, "alpha.service");
    const logsA = commandCalls("service_logs")[0];
    expect(logsA.signal?.aborted).toBe(false);
    v.unmount();
    expect(logsA.signal?.aborted).toBe(true);
  });
});

describe("NodeServicesView 服务快照竞态防护", () => {
  it("旧节点慢快照迟到后仅展示新节点数据", async () => {
    const v = renderView(node("node-a"));
    const snapA = commandCalls("services_snapshot")[0];
    expect(snapA.url).toContain("/api/v1/nodes/node-a/command");

    // A 响应未返回前切换到 node-b，新节点立即拉取快照
    v.setNode(node("node-b"));
    const snapB = commandCalls("services_snapshot")[1];
    expect(snapB.url).toContain("/api/v1/nodes/node-b/command");
    expect(snapA.signal?.aborted).toBe(true);

    act(() => {
      snapB.resolve(snapshotRes(["beta.service"]));
    });
    await flush();
    expect(v.container.textContent).toContain("beta.service");

    // A 的慢响应迟到：不得覆盖 B 的快照
    act(() => {
      snapA.resolve(snapshotRes(["alpha.service"]));
    });
    await flush();
    expect(v.container.textContent).toContain("beta.service");
    expect(v.container.textContent).not.toContain("alpha.service");
  });

  it("旧请求的 finally 不清除新节点的 loading 状态", async () => {
    const v = renderView(node("node-a"));
    const snapA = commandCalls("services_snapshot")[0];

    v.setNode(node("node-b"));
    const snapB = commandCalls("services_snapshot")[1];
    expect(v.container.textContent).toContain("采集中...");

    // A 的迟到响应先返回：B 仍在加载，按钮保持采集态
    act(() => {
      snapA.resolve(snapshotRes(["alpha.service"]));
    });
    await flush();
    expect(v.container.textContent).toContain("采集中...");

    act(() => {
      snapB.resolve(snapshotRes(["beta.service"]));
    });
    await flush();
    expect(v.container.textContent).toContain("刷新数据");
    expect(v.container.textContent).toContain("beta.service");
  });

  it("被中止的旧快照以 AbortError 失败时不展示错误，新节点的真实错误仍展示", async () => {
    const v = renderView(node("node-a"));
    const snapA = commandCalls("services_snapshot")[0];
    v.setNode(node("node-b"));
    const snapB = commandCalls("services_snapshot")[1];

    const abortErr = Object.assign(new Error("aborted"), { name: "AbortError" });
    act(() => {
      snapA.reject(abortErr);
    });
    await flush();
    expect(v.container.textContent).not.toContain("aborted");

    act(() => {
      snapB.reject(new Error("snap-boom"));
    });
    await flush();
    expect(v.container.textContent).toContain("snap-boom");
  });

  it("卸载时中止在途快照请求并忽略迟到响应", async () => {
    const v = renderView(node("node-a"));
    const snapA = commandCalls("services_snapshot")[0];
    expect(snapA.signal?.aborted).toBe(false);
    v.unmount();
    expect(snapA.signal?.aborted).toBe(true);
    // 卸载后迟到响应：setState 被 React 忽略，不抛异常
    act(() => {
      snapA.resolve(snapshotRes(["alpha.service"]));
    });
    await flush();
  });
});
describe("NodeServicesView 离线期编辑器草稿保持", () => {
  /** 注入初始加载内容，模拟从主机读取 systemd 服务文件 */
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

  function rowButton(container: HTMLElement, name: string, title: string): HTMLButtonElement {
    const row = rowFor(container, name);
    const btn = Array.from(row.querySelectorAll("button")).find(
      (b) => b.getAttribute("title") === title
    );
    if (!btn) throw new Error(`按钮未渲染: ${name} / ${title}`);
    return btn;
  }

  function openEditor(container: HTMLElement, name: string) {
    act(() => {
      rowButton(container, name, "编辑 systemd 服务文件").click();
    });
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

  function draftValue(container: HTMLElement): string {
    const ta = container.querySelector("textarea");
    if (!ta) throw new Error("textarea 未渲染");
    return (ta as HTMLTextAreaElement).value;
  }

  it("脏编辑器草稿经 online -> offline -> online 后内容逐字节一致", async () => {
    const v = await mountWithServices(node("node-a"), ["alpha.service"]);
    openEditor(v.container, "alpha.service");
    const read = commandCalls("service_unit_read")[0];
    act(() => {
      read.resolve(unitReadRes("ORIGINAL"));
    });
    await flush();
    setDraftValue(v.container, "DIRTY-DRAFT");

    // online -> offline
    v.setNode({ ...node("node-a"), status: "offline" });
    await flush();

    // offline -> online
    v.setNode({ ...node("node-a"), status: "online" });
    const snap1 = commandCalls("services_snapshot")[1];
    act(() => {
      snap1.resolve(snapshotRes(["alpha.service"]));
    });
    await flush();

    // 编辑器弹窗仍在，草稿内容逐字节一致
    expect(v.container.querySelector("textarea")).toBeTruthy();
    expect(draftValue(v.container)).toBe("DIRTY-DRAFT");
  });

  it("离线期间远程保存被禁用", async () => {
    const v = await mountWithServices(node("node-a"), ["alpha.service"]);
    openEditor(v.container, "alpha.service");
    const read = commandCalls("service_unit_read")[0];
    act(() => {
      read.resolve(unitReadRes("ORIGINAL"));
    });
    await flush();
    setDraftValue(v.container, "DIRTY-DRAFT");

    v.setNode({ ...node("node-a"), status: "offline" });
    await flush();

    const saveBtn = Array.from(v.container.querySelectorAll("button")).find(
      (b) => b.textContent?.includes("保存配置")
    );
    if (!saveBtn) throw new Error("保存配置按钮未渲染");
    expect(saveBtn.disabled).toBe(true);

    const verifyBtn = Array.from(v.container.querySelectorAll("button")).find(
      (b) => b.textContent?.includes("实机校验")
    );
    if (!verifyBtn) throw new Error("实机校验按钮未渲染");
    expect(verifyBtn.disabled).toBe(true);
  });

  it("迟到的离线期快照响应不改变当前快照状态", async () => {
    const v = renderView(node("node-a"));
    const snap0 = commandCalls("services_snapshot")[0];
    expect(snap0.signal?.aborted).toBe(false);

    // 节点离线：连接性 effect 中止在途请求并作废旧序号
    v.setNode({ ...node("node-a"), status: "offline" });
    await flush();
    expect(snap0.signal?.aborted).toBe(true);

    // 重连：拉取新快照
    v.setNode({ ...node("node-a"), status: "online" });
    const snap1 = commandCalls("services_snapshot")[1];
    act(() => {
      snap1.resolve(snapshotRes(["NEW-DATA.service"]));
    });
    await flush();
    expect(v.container.textContent).toContain("NEW-DATA.service");

    // 迟到的旧离线期响应：不得覆盖当前快照
    act(() => {
      snap0.resolve(snapshotRes(["STALE-OLD.service"]));
    });
    await flush();
    expect(v.container.textContent).toContain("NEW-DATA.service");
    expect(v.container.textContent).not.toContain("STALE-OLD.service");
  });

  it("重连后保存检测远端被外部修改并阻止静默覆盖", async () => {
    const v = await mountWithServices(node("node-a"), ["alpha.service"]);
    openEditor(v.container, "alpha.service");
    const read = commandCalls("service_unit_read")[0];
    act(() => {
      read.resolve(unitReadRes("BASELINE-CONTENT"));
    });
    await flush();
    setDraftValue(v.container, "[Service]\nExecStart=/bin/true\nExecStop=/bin/true\n");

    // 模拟重连：节点离线再上线
    v.setNode({ ...node("node-a"), status: "offline" });
    await flush();
    v.setNode({ ...node("node-a"), status: "online" });
    const snap1 = commandCalls("services_snapshot")[1];
    act(() => {
      snap1.resolve(snapshotRes(["alpha.service"]));
    });
    await flush();

    // 点击保存：handleSave 拉取远端内容，与基线比对后报冲突
    const saveBtn = Array.from(v.container.querySelectorAll("button")).find(
      (b) => b.textContent?.includes("保存配置")
    );
    if (!saveBtn) throw new Error("保存配置按钮未渲染");
    act(() => {
      saveBtn.click();
    });
    // handleSave 发起的第二次 service_unit_read：模拟远端已被外部修改
    const readSave = commandCalls("service_unit_read")[1];
    act(() => {
      readSave.resolve(unitReadRes("EXTERNALLY-MODIFIED-CONTENT"));
    });
    await flush();

    // 远端内容被外部修改（与基线不一致），报冲突
    expect(v.container.textContent).toContain("远端单元文件已被外部修改");
    expect(commandCalls("service_unit_save")).toHaveLength(0);

    // 仍要覆盖：触发保存
    const overwriteBtn = Array.from(v.container.querySelectorAll("button")).find(
      (b) => b.textContent?.includes("仍要覆盖")
    );
    if (!overwriteBtn) throw new Error("仍要覆盖按钮未渲染");
    act(() => {
      overwriteBtn.click();
    });
    await flush();
    const saves = commandCalls("service_unit_save");
    expect(saves).toHaveLength(1);
    expect(saves[0].params.content).toBe("[Service]\nExecStart=/bin/true\nExecStop=/bin/true\n");
  });
});
