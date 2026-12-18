// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ConsoleUser } from "../ConsoleAuth";
import { UsersSection } from "./UsersSection";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

interface FakeRes {
  ok: boolean;
  status: number;
  json: () => Promise<unknown>;
}

interface CallRec {
  method: string;
  url: string;
  body?: Record<string, unknown>;
}

/** 与后端 GET /api/v1/auth/tokens 条目一致。 */
interface APIToken {
  id: string;
  name: string;
  prefix: string;
  role: string;
  created_by: string;
  created_at_unix: number;
  expires_at_unix: number;
  last_used_unix: number;
  policy?: { permissions: string[]; groups: string[]; node_ids: string[] } | null;
}

/** 含两名管理员，避免「最后一名管理员不可删除」干扰常规删除用例。 */
const fixture: ConsoleUser[] = [
  { username: "root", role: "admin" },
  { username: "ops2", role: "admin" },
  { username: "alice", role: "operator" },
  { username: "bob", role: "viewer" },
];

let calls: CallRec[] = [];
let currentUsers: ConsoleUser[] = fixture;
let currentTokens: APIToken[] = [];
let currentNodes: Array<{ id: string; meta?: { group?: string } }> = [];
let holdUsers = false;
let heldResolves: Array<(r: FakeRes) => void> = [];

function resJson(obj: unknown, status = 200): FakeRes {
  return { ok: status >= 200 && status < 300, status, json: async () => obj };
}

beforeEach(() => {
  calls = [];
  currentUsers = fixture;
  currentTokens = [];
  currentNodes = [];
  holdUsers = false;
  heldResolves = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (url.startsWith("/api/v1/nodes")) {
        return Promise.resolve(resJson({ nodes: currentNodes }));
      }
      if (url.startsWith("/api/v1/auth/users")) {
        calls.push({
          method,
          url,
          body: init?.body ? (JSON.parse(init.body as string) as Record<string, unknown>) : undefined,
        });
        if (method === "GET") {
          if (holdUsers) {
            return new Promise<FakeRes>((resolve) => heldResolves.push(resolve));
          }
          return Promise.resolve(resJson({ users: currentUsers }));
        }
        return Promise.resolve(resJson({ ok: true }));
      }
      if (url.startsWith("/api/v1/auth/tokens")) {
        calls.push({
          method,
          url,
          body: init?.body ? (JSON.parse(init.body as string) as Record<string, unknown>) : undefined,
        });
        if (method === "GET") return Promise.resolve(resJson({ tokens: currentTokens }));
        if (method === "POST") {
          const body = (init?.body ? JSON.parse(init.body as string) : {}) as { name?: string; role?: string };
          const token: APIToken = {
            id: "tok-1",
            name: body.name ?? "",
            prefix: "bp_pat_tok1abc",
            role: body.role ?? "viewer",
            created_by: "root",
            created_at_unix: 1733000000,
            expires_at_unix: 0,
            last_used_unix: 0,
          };
          currentTokens = [token];
          return Promise.resolve(resJson({ token: token, secret: "bp_pat_secret1234567890abcdef" }));
        }
        if (method === "DELETE") {
          const id = url.split("/").pop();
          currentTokens = currentTokens.filter((t) => id !== t.id);
          return Promise.resolve(resJson({}, 204));
        }
      }
      return Promise.resolve(resJson({}));
    })
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
});

async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

function renderUsers() {
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(createElement(UsersSection));
  });
  return {
    container,
    unmount() {
      act(() => root?.unmount());
      root = null;
    },
  };
}

function buttons(container: HTMLElement): HTMLButtonElement[] {
  return Array.from(container.querySelectorAll("button"));
}

function clickButton(container: HTMLElement, text: string) {
  const btn = buttons(container).find((b) => b.textContent?.trim() === text);
  expect(btn, `未找到按钮: ${text}`).toBeDefined();
  act(() => btn!.click());
}

function rowUsernames(container: HTMLElement): string[] {
  return Array.from(container.querySelectorAll("tbody tr"))
    .map((tr) => tr.querySelector("td span")?.textContent?.trim() ?? "")
    .filter((x) => x !== "");
}

function setSearch(container: HTMLElement, value: string) {
  const input = container.querySelector<HTMLInputElement>('input[aria-label="按用户名搜索"]');
  expect(input).not.toBeNull();
  const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
  act(() => {
    setter.call(input!, value);
    input!.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

/** 按 aria-label 设置文本输入值（触发 React onChange）。 */
function setInputByLabel(container: HTMLElement, ariaLabel: string, value: string) {
  const input = container.querySelector<HTMLInputElement>(`input[aria-label="${ariaLabel}"]`);
  expect(input, `未找到输入框: ${ariaLabel}`).not.toBeNull();
  const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
  act(() => {
    setter.call(input!, value);
    input!.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

/** 按 aria-label 勾选/取消勾选复选框。 */
function toggleCheckbox(container: HTMLElement, ariaLabel: string) {
  const input = container.querySelector<HTMLInputElement>(`input[aria-label="${ariaLabel}"]`);
  expect(input, `未找到复选框: ${ariaLabel}`).not.toBeNull();
  act(() => input!.click());
}

function chooseRole(container: HTMLElement, label: string) {
  const trigger = container.querySelector<HTMLButtonElement>('button[aria-label="角色"]');
  expect(trigger).not.toBeNull();
  act(() => trigger!.click());
  const opt = Array.from(container.querySelectorAll<HTMLElement>('[role="option"]')).find((o) =>
    o.textContent?.trim() === label
  );
  expect(opt, `未找到角色选项: ${label}`).toBeDefined();
  act(() => opt!.click());
}

function pressEscape() {
  act(() => {
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
  });
}

/** 提交当前打开的表单（新增/编辑/重置密码弹窗）：jsdom 下 click 提交按钮不触发 submit，用 requestSubmit。 */
function submitForm(container: HTMLElement) {
  const forms = Array.from(container.querySelectorAll("form"));
  const form = forms[forms.length - 1];
  expect(form, "未找到可提交的表单").toBeDefined();
  act(() => form!.requestSubmit());
}

describe("UsersSection 角色概览与筛选", () => {
  it("渲染角色概览：总账号数与各角色计数", async () => {
    const v = renderUsers();
    await flush();

    const text = v.container.textContent ?? "";
    expect(text).toContain("共 4 个账号");
    expect(text).toContain("管理员");
    expect(text).toContain("运维员");
    expect(text).toContain("只读");
    // 概览条展示各角色权限说明
    expect(text).toContain("全部权限");
    expect(text).toContain("仅可查看监控");
    v.unmount();
  });

  it("按用户名搜索过滤表格行", async () => {
    const v = renderUsers();
    await flush();
    expect(rowUsernames(v.container)).toEqual(["root", "ops2", "alice", "bob"]);

    setSearch(v.container, "ali");
    await flush();
    expect(rowUsernames(v.container)).toEqual(["alice"]);

    setSearch(v.container, "root");
    await flush();
    expect(rowUsernames(v.container)).toEqual(["root"]);

    setSearch(v.container, "不存在");
    await flush();
    expect(rowUsernames(v.container)).toEqual([]);
    expect(v.container.textContent).toContain("无匹配账号");

    setSearch(v.container, "");
    await flush();
    expect(rowUsernames(v.container)).toHaveLength(4);
    v.unmount();
  });

  it("角色筛选 pill 过滤表格行，可切回全部", async () => {
    const v = renderUsers();
    await flush();

    clickButton(v.container, "只读");
    await flush();
    expect(rowUsernames(v.container)).toEqual(["bob"]);

    clickButton(v.container, "管理员");
    await flush();
    expect(rowUsernames(v.container)).toEqual(["root", "ops2"]);

    clickButton(v.container, "全部");
    await flush();
    expect(rowUsernames(v.container)).toHaveLength(4);
    v.unmount();
  });

  it("刷新按钮重新拉取账号列表", async () => {
    const v = renderUsers();
    await flush();
    expect(calls.filter((c) => c.method === "GET" && c.url.includes("/auth/users"))).toHaveLength(1);

    clickButton(v.container, "刷新");
    await flush();
    expect(calls.filter((c) => c.method === "GET" && c.url.includes("/auth/users"))).toHaveLength(2);
    v.unmount();
  });

  it("连续快速刷新时后到的过期响应不覆盖新列表", async () => {
    const v = renderUsers();
    await flush();

    // 切换为手动控制响应，连续触发两次刷新
    holdUsers = true;
    clickButton(v.container, "刷新");
    clickButton(v.container, "刷新");
    expect(heldResolves).toHaveLength(2);

    // 先返回新数据（第二次请求），再返回旧的迟到数据（第一次请求）
    currentUsers = [{ username: "carol", role: "operator" }];
    await act(async () => {
      heldResolves[1](resJson({ users: [{ username: "carol", role: "operator" }] }));
      await new Promise<void>((resolve) => setTimeout(resolve, 0));
    });
    await act(async () => {
      heldResolves[0](resJson({ users: [{ username: "stale", role: "viewer" }] }));
      await new Promise<void>((resolve) => setTimeout(resolve, 0));
    });

    expect(rowUsernames(v.container)).toEqual(["carol"]);
    v.unmount();
  });
});

describe("UsersSection 账号增删改", () => {
  it("创建账号：POST /api/v1/auth/users 并刷新列表", async () => {
    const v = renderUsers();
    await flush();

    clickButton(v.container, "新增账号");
    await flush();

    const nameInput = v.container.querySelector<HTMLInputElement>('input[name="username"]');
    expect(nameInput).not.toBeNull();
    const nameSetter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
    act(() => {
      nameSetter.call(nameInput!, "carol");
      nameInput!.dispatchEvent(new Event("input", { bubbles: true }));
    });
    chooseRole(v.container, "运维");

    const pwInputs = v.container.querySelectorAll<HTMLInputElement>('input[type="password"]');
    expect(pwInputs.length).toBeGreaterThanOrEqual(2);
    const pwSetter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
    act(() => {
      pwSetter.call(pwInputs[0], "password123456");
      pwInputs[0].dispatchEvent(new Event("input", { bubbles: true }));
      pwSetter.call(pwInputs[1], "password123456");
      pwInputs[1].dispatchEvent(new Event("input", { bubbles: true }));
    });

    submitForm(v.container);
    await flush();

    const create = calls.find((c) => c.method === "POST" && c.url.endsWith("/auth/users"));
    expect(create).toBeDefined();
    expect(create!.body).toMatchObject({ username: "carol", role: "operator" });
    // 创建成功后重新拉取列表
    expect(calls.filter((c) => c.method === "GET" && c.url.includes("/auth/users"))).toHaveLength(2);
    // 表单关闭
    expect(v.container.textContent).not.toContain("创建账号");
    v.unmount();
  });

  it("编辑账号：PUT /api/v1/auth/users/{username}", async () => {
    const v = renderUsers();
    await flush();

    const row = Array.from(v.container.querySelectorAll("tbody tr")).find((tr) =>
      tr.textContent?.includes("alice")
    );
    expect(row).toBeDefined();
    const editBtn = Array.from(row!.querySelectorAll("button")).find((b) => b.textContent?.trim() === "编辑");
    act(() => editBtn!.click());
    await flush();

    chooseRole(v.container, "管理员");
    submitForm(v.container);
    await flush();

    const put = calls.find((c) => c.method === "PUT" && c.url.endsWith("/auth/users/alice"));
    expect(put).toBeDefined();
    expect(put!.body).toMatchObject({ username: "alice", role: "admin" });
    v.unmount();
  });

  it("重置密码：PUT /api/v1/auth/users/{username} 携带新密码", async () => {
    const v = renderUsers();
    await flush();

    const row = Array.from(v.container.querySelectorAll("tbody tr")).find((tr) =>
      tr.textContent?.includes("bob")
    );
    const resetBtn = Array.from(row!.querySelectorAll("button")).find((b) => b.textContent?.trim() === "重置密码");
    act(() => resetBtn!.click());
    await flush();

    const pwInputs = v.container.querySelectorAll<HTMLInputElement>('input[type="password"]');
    const pwSetter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
    act(() => {
      pwSetter.call(pwInputs[0], "newpassword123456");
      pwInputs[0].dispatchEvent(new Event("input", { bubbles: true }));
      pwSetter.call(pwInputs[1], "newpassword123456");
      pwInputs[1].dispatchEvent(new Event("input", { bubbles: true }));
    });

    submitForm(v.container);
    await flush();

    const put = calls.find((c) => c.method === "PUT" && c.url.endsWith("/auth/users/bob"));
    expect(put).toBeDefined();
    expect(put!.body).toMatchObject({ username: "bob", role: "viewer", password: "newpassword123456" });
    // 弹窗关闭
    expect(v.container.textContent).not.toContain("重置 bob 的密码");
    v.unmount();
  });

  it("删除账号：role=dialog 弹窗确认后 DELETE /api/v1/auth/users/{username}", async () => {
    const v = renderUsers();
    await flush();

    const row = Array.from(v.container.querySelectorAll("tbody tr")).find((tr) =>
      tr.textContent?.includes("alice")
    );
    const delBtn = Array.from(row!.querySelectorAll("button")).find((b) => b.textContent?.trim() === "删除");
    act(() => delBtn!.click());
    await flush();

    const dialog = v.container.querySelector('[role="dialog"]');
    expect(dialog).not.toBeNull();
    expect(dialog!.getAttribute("aria-modal")).toBe("true");
    expect(dialog!.getAttribute("aria-labelledby")).toBeTruthy();

    clickButton(v.container, "确认删除");
    await flush();

    const del = calls.find((c) => c.method === "DELETE" && c.url.endsWith("/auth/users/alice"));
    expect(del).toBeDefined();
    // 弹窗关闭
    expect(v.container.querySelector('[role="dialog"]')).toBeNull();
    v.unmount();
  });

  it("仅一名管理员时该管理员删除按钮禁用", async () => {
    currentUsers = [{ username: "root", role: "admin" }];
    const v = renderUsers();
    await flush();

    const row = v.container.querySelector("tbody tr");
    const delBtn = Array.from(row!.querySelectorAll("button")).find((b) => b.textContent?.trim() === "删除");
    expect(delBtn!.disabled).toBe(true);
    v.unmount();
  });
});

describe("UsersSection API 令牌", () => {
  it("渲染令牌列表：名称、前缀、角色、创建人、过期时间", async () => {
    currentTokens = [
      { id: "tok-1", name: "bpctl", prefix: "bp_pat_bpctl123", role: "operator", created_by: "root", created_at_unix: 1733000000, expires_at_unix: 0, last_used_unix: 0 },
    ];
    const v = renderUsers();
    await flush();
    const text = v.container.textContent ?? "";
    expect(text).toContain("API 令牌");
    expect(text).toContain("bpctl");
    expect(text).toContain("bp_pat_bpctl123...");
    expect(text).toContain("永久");
    v.unmount();
  });

  it("创建令牌：POST /api/v1/auth/tokens 并显示一次性明文横幅", async () => {
    const v = renderUsers();
    await flush();

    const nameInput = v.container.querySelector<HTMLInputElement>('input[name="name"]');
    expect(nameInput).not.toBeNull();
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
    act(() => {
      setter.call(nameInput!, "claude-agent");
      nameInput!.dispatchEvent(new Event("input", { bubbles: true }));
    });

    submitForm(v.container);
    await flush();

    const create = calls.find((c) => c.method === "POST" && c.url.endsWith("/auth/tokens"));
    expect(create).toBeDefined();
    expect(create!.body).toMatchObject({ name: "claude-agent", role: "viewer", ttl_days: 0 });
    // 横幅包含横幅文字和明文令牌，仅显示一次的提示
    const text = v.container.textContent ?? "";
    expect(text).toContain("bp_pat_secret1234567890abcdef");
    expect(text).toContain("仅显示一次");
    v.unmount();
  });

  it("创建受限令牌：勾选权限策略 + 预设 + 分组/节点范围 → POST body 携带 policy", async () => {
    // 节点快照在挂载时拉取，须在渲染前预置。
    currentNodes = [
      { id: "node-a", meta: { group: "lab" } },
      { id: "node-b", meta: { group: "prod" } },
      { id: "node-c" },
    ];
    const v = renderUsers();
    await flush();

    const nameInput = v.container.querySelector<HTMLInputElement>('input[name="name"]');
    expect(nameInput).not.toBeNull();
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
    act(() => {
      setter.call(nameInput!, "scoped-agent");
      nameInput!.dispatchEvent(new Event("input", { bubbles: true }));
    });
    toggleCheckbox(v.container, "启用权限策略");
    await flush();
    // 生效权限预览：受限模式（允许/拒绝能力类目 + 节点范围并集语义 + 匹配节点数）。
    clickButton(v.container, "监控只读");
    await flush();
    setInputByLabel(v.container, "节点分组范围", "lab, prod");
    setInputByLabel(v.container, "节点 ID 范围", "node-a");
    await flush();
    const preview = v.container.querySelector('[data-testid="policy-preview"]')?.textContent ?? "";
    expect(preview).toContain("受限：允许 节点列表、拓扑、监控指标、AI 服务、告警查看");
    expect(preview).toContain("拒绝 告警确认、巡检执行");
    expect(preview).toContain("node-a 或 分组 lab、prod（并集，命中任一即可见）");
    expect(preview).toContain("匹配 2 个节点");

    submitForm(v.container);
    await flush();

    const create = calls.find((c) => c.method === "POST" && c.url.endsWith("/auth/tokens"));
    expect(create).toBeDefined();
    expect(create!.body).toMatchObject({ name: "scoped-agent", role: "viewer", ttl_days: 0 });
    expect(create!.body!.policy).toEqual({
      permissions: ["nodes.read", "topology.read", "metrics.read", "ai.read", "alerts.read"],
      groups: ["lab", "prod"],
      node_ids: ["node-a"],
    });
    v.unmount();
  });

  it("策略预览：node_ids 与 groups 双空时匹配 0 个节点（与后端冻结语义一致）", async () => {
    currentNodes = [
      { id: "node-a", meta: { group: "lab" } },
      { id: "node-b", meta: { group: "prod" } },
    ];
    const v = renderUsers();
    await flush();
    toggleCheckbox(v.container, "启用权限策略");
    await flush();
    clickButton(v.container, "监控只读");
    await flush();
    // 双维度都空：不是"不限"，而是匹配 0 个节点（全部节点不可见）。
    const preview = v.container.querySelector('[data-testid="policy-preview"]')?.textContent ?? "";
    expect(preview).toContain("空（匹配 0 个节点");
    expect(preview).toContain("匹配 0 个节点");
    expect(preview).not.toContain("不限（全部节点）");
    v.unmount();
  });

  it("未勾选权限策略时 POST body 不携带 policy（无限制，兼容旧行为）", async () => {
    const v = renderUsers();
    await flush();
    const nameInput = v.container.querySelector<HTMLInputElement>('input[name="name"]');
    expect(nameInput).not.toBeNull();
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
    act(() => {
      setter.call(nameInput!, "legacy-agent");
      nameInput!.dispatchEvent(new Event("input", { bubbles: true }));
    });
    expect(v.container.textContent).toContain("无限制：沿用角色全部权限");
    submitForm(v.container);
    await flush();
    const create = calls.find((c) => c.method === "POST" && c.url.endsWith("/auth/tokens"));
    expect(create).toBeDefined();
    expect(create!.body).not.toHaveProperty("policy");
    v.unmount();
  });

  it("令牌列表范围列：无策略显示无限制，有策略显示受限徽标", async () => {
    currentTokens = [
      { id: "tok-1", name: "full", prefix: "bp_pat_full1234", role: "admin", created_by: "root", created_at_unix: 1733000000, expires_at_unix: 0, last_used_unix: 0, policy: null },
      { id: "tok-2", name: "scoped", prefix: "bp_pat_scoped12", role: "viewer", created_by: "root", created_at_unix: 1733000000, expires_at_unix: 0, last_used_unix: 1733003600, policy: { permissions: ["nodes.read"], groups: ["lab"], node_ids: [] } },
    ];
    const v = renderUsers();
    await flush();
    const text = v.container.textContent ?? "";
    expect(text).toContain("无限制");
    expect(text).toContain("受限 · 1 权限 · 1 分组");
    v.unmount();
  });

  it("P2-02：已有令牌 tooltip 对受限令牌空维度写明匹配 0 个节点（不再是「不限」）", async () => {
    currentTokens = [
      { id: "tok-empty", name: "empty-scope", prefix: "bp_pat_emp0001", role: "viewer", created_by: "root", created_at_unix: 1733000000, expires_at_unix: 0, last_used_unix: 0, policy: { permissions: ["nodes.read"], groups: [], node_ids: [] } },
    ];
    const v = renderUsers();
    await flush();
    const badge = Array.from(v.container.querySelectorAll("span")).find((s) => s.textContent?.startsWith("受限"));
    expect(badge).toBeDefined();
    const title = badge!.getAttribute("title") ?? "";
    expect(title).toContain("分组：无（分组维度匹配 0 个节点）");
    expect(title).toContain("节点：无（节点维度匹配 0 个节点）");
    expect(title).not.toContain("不限");
    v.unmount();
  });

  it("P2-02：创建表单标签写明受限令牌下留空 = 该维度匹配 0 个节点", async () => {
    const v = renderUsers();
    await flush();
    toggleCheckbox(v.container, "启用权限策略");
    await flush();
    expect(v.container.textContent).toContain("节点分组（逗号分隔；受限令牌下留空 = 分组维度匹配 0 个节点）");
    expect(v.container.textContent).toContain("节点 ID（逗号分隔；受限令牌下留空 = 节点维度匹配 0 个节点）");
    v.unmount();
  });

  it("审计按钮跳转 /audit?credential_id={id} 查看该令牌审计记录", async () => {
    currentTokens = [
      { id: "tok-9", name: "audit-key", prefix: "bp_pat_audit123", role: "viewer", created_by: "root", created_at_unix: 1733000000, expires_at_unix: 0, last_used_unix: 0 },
    ];
    const assign = vi.fn();
    const originalLocation = window.location;
    // jsdom 的 Location.assign 不可重定义，整体替换 window.location（jsdom 支持的惯用 hack）。
    const win = window as unknown as { location?: Location };
    delete win.location;
    win.location = { href: originalLocation.href, assign } as unknown as Location;
    try {
      const v = renderUsers();
      await flush();
      const auditBtn = buttons(v.container).find((b) => b.textContent?.trim() === "审计");
      expect(auditBtn).toBeDefined();
      act(() => auditBtn!.click());
      expect(assign).toHaveBeenCalledWith("/audit?credential_id=tok-9");
      v.unmount();
    } finally {
      delete win.location;
      win.location = originalLocation;
    }
  });

  it("撤销令牌：行内按钮触发 DELETE /api/v1/auth/tokens/{id}", async () => {
    currentTokens = [
      { id: "tok-9", name: "old-key", prefix: "bp_pat_oldkey123", role: "viewer", created_by: "root", created_at_unix: 1733000000, expires_at_unix: 0, last_used_unix: 0 },
    ];
    const v = renderUsers();
    await flush();

    const delBtn = buttons(v.container).find((b) => b.textContent?.trim() === "撤销");
    expect(delBtn).toBeDefined();
    act(() => delBtn!.click());
    await flush();

    const del = calls.find((c) => c.method === "DELETE" && c.url.endsWith("/auth/tokens/tok-9"));
    expect(del).toBeDefined();
    expect(v.container.textContent).toContain("暂无 API 令牌");
    v.unmount();
  });
});

describe("UsersSection 弹窗 Escape 关闭", () => {
  it("删除确认弹窗：非 busy 时 Escape 关闭", async () => {
    const v = renderUsers();
    await flush();

    const row = Array.from(v.container.querySelectorAll("tbody tr")).find((tr) =>
      tr.textContent?.includes("bob")
    );
    const delBtn = Array.from(row!.querySelectorAll("button")).find((b) => b.textContent?.trim() === "删除");
    act(() => delBtn!.click());
    await flush();
    expect(v.container.querySelector('[role="dialog"]')).not.toBeNull();

    pressEscape();
    await flush();
    expect(v.container.querySelector('[role="dialog"]')).toBeNull();
    v.unmount();
  });

  it("重置密码弹窗：非 busy 时 Escape 关闭", async () => {
    const v = renderUsers();
    await flush();

    const row = Array.from(v.container.querySelectorAll("tbody tr")).find((tr) =>
      tr.textContent?.includes("bob")
    );
    const resetBtn = Array.from(row!.querySelectorAll("button")).find((b) => b.textContent?.trim() === "重置密码");
    act(() => resetBtn!.click());
    await flush();
    expect(v.container.querySelector('[role="dialog"]')).not.toBeNull();

    pressEscape();
    await flush();
    expect(v.container.querySelector('[role="dialog"]')).toBeNull();
    v.unmount();
  });
});