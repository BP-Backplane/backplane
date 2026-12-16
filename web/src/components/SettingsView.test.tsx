// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { SystemInfo, SystemSettingsView, UpdateCheckResult } from "../types/backplane";
import { SettingsView } from "./SettingsView";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

interface FakeRes {
  ok: boolean;
  status: number;
  json: () => Promise<unknown>;
}

interface CapturedCheck {
  url: string;
  resolve: (res: FakeRes) => void;
}

const settingsFixture: SystemSettingsView = {
  intervals: {
    heartbeat_interval_sec: 5,
    heartbeat_timeout_sec: 15,
    topology_interval_sec: 30,
    ai_poll_interval_sec: 15,
    alert_eval_interval_sec: 10,
    web_overview_cache_ttl_sec: 10,
    perf_cache_ttl_sec: 60,
  },
  updates: {
    channel: "latest",
    repo_base_url: "https://git.itouc.cn",
    repo_owner: "Backplane",
    repo_name: "backplane",
    has_release_token: false,
  },
  database: {
    driver: "postgres",
    host: "db.lan",
    port: 5432,
    database: "backplane",
    username: "backplane",
    has_password: true,
    ssl_mode: "disable",
    table_prefix: "bp_",
    max_open_conns: 20,
    max_idle_conns: 5,
    conn_max_lifetime_sec: 300,
  },
  retention: {
    metrics_hours: 168,
    sensor_hours: 24,
    kernel_lines: 100000,
    audit_max_rows: 2000,
    alert_max_rows: 1000,
  },
  ai: { proxy_enabled: true },
  active_db_driver: "postgres",
  restart_required: false,
};

const infoFixture: SystemInfo = {
  version: "1.2.3",
  os: "linux",
  arch: "amd64",
  go_version: "1.24.0",
  uptime_sec: 100,
  executable: "backplaned",
  data_dir: "/data",
  agent_bin_dir: "/data/agents",
  active_db_driver: "postgres",
  restart_supported: true,
  total_nodes: 1,
  online_nodes: 1,
};

function checkRes(ch: "latest" | "stable", version: string): FakeRes {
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
  return { ok: true, status: 200, json: async () => result };
}

const settingsOk: FakeRes = { ok: true, status: 200, json: async () => settingsFixture };
const settingsFail: FakeRes = { ok: false, status: 500, json: async () => ({ error: "boom500" }) };
const infoOk: FakeRes = { ok: true, status: 200, json: async () => infoFixture };

/** 控制 GET /api/v1/system/settings 的首次加载成败。 */
let settingsMode: "ok" | "fail" = "fail";
let settingsGetCount = 0;
let checkCalls: CapturedCheck[] = [];

/** 冲刷微任务/宏任务队列，让 fetch 响应链与 setState 全部落地。 */
async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

function renderSettings() {
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(createElement(SettingsView));
  });
  return {
    container,
    unmount() {
      act(() => root?.unmount());
      root = null;
    },
  };
}

function textButtons(container: HTMLElement): string[] {
  return Array.from(container.querySelectorAll("button")).map((b) => b.textContent?.trim() ?? "");
}

function clickButton(container: HTMLElement, text: string) {
  const btn = Array.from(container.querySelectorAll("button")).find(
    (b) => b.textContent?.trim() === text
  );
  expect(btn, `未找到按钮: ${text}`).toBeDefined();
  act(() => {
    btn!.click();
  });
}

beforeEach(() => {
  settingsMode = "fail";
  settingsGetCount = 0;
  checkCalls = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init?: RequestInit) => {
      if (url.startsWith("/api/v1/system/settings")) {
        if (init?.method === "PUT") {
          return Promise.resolve({ ok: true, status: 200, json: async () => ({}) });
        }
        settingsGetCount += 1;
        return Promise.resolve(settingsMode === "ok" ? settingsOk : settingsFail);
      }
      if (url.startsWith("/api/v1/system/info")) {
        return Promise.resolve(infoOk);
      }
      if (url.startsWith("/api/v1/system/update/check")) {
        return new Promise<FakeRes>((resolve) => {
          checkCalls.push({ url, resolve });
        });
      }
      return Promise.resolve({ ok: true, status: 200, json: async () => ({}) });
    })
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("SettingsView 设置加载完整性", () => {
  it("首次设置加载失败时渲染可重试错误状态，不渲染默认值表单", async () => {
    settingsMode = "fail";
    const v = renderSettings();
    await flush();

    expect(v.container.textContent).toContain("系统设置加载失败");
    expect(v.container.textContent).toContain("boom500");
    // 可编辑表单（含默认 intervals/retention/数据库配置）不得渲染
    expect(v.container.textContent).not.toContain("探测与采集间隔");
    expect(v.container.textContent).not.toContain("持久化数据库后端");
    expect(textButtons(v.container)).toContain("重试加载");
    expect(settingsGetCount).toBe(1);

    // 重试成功后渲染正常表单
    settingsMode = "ok";
    clickButton(v.container, "重试加载");
    await flush();
    expect(settingsGetCount).toBe(2);
    expect(v.container.textContent).toContain("探测与采集间隔");
    expect(v.container.textContent).not.toContain("系统设置加载失败");
    v.unmount();
  });

  it("加载失败期间不发起任何全量设置保存", async () => {
    settingsMode = "fail";
    const v = renderSettings();
    await flush();
    // 错误状态下没有任何保存入口
    const btns = textButtons(v.container);
    expect(btns.filter((t) => t.includes("保存"))).toHaveLength(0);
    v.unmount();
  });
});

describe("SettingsView 升级渠道一致性", () => {
  it("切换更新渠道作废旧检查结果，重新检查后展示新渠道结果", async () => {
    settingsMode = "ok";
    const v = renderSettings();
    await flush();

    clickButton(v.container, "检查更新与升级");
    clickButton(v.container, "检查更新");
    expect(checkCalls).toHaveLength(1);
    expect(checkCalls[0].url).toContain("channel=latest");
    act(() => {
      checkCalls[0].resolve(checkRes("latest", "v9.9.9-latest"));
    });
    await flush();

    expect(v.container.textContent).toContain("v9.9.9-latest");
    expect(v.container.textContent).toContain("latest 渠道");
    expect(textButtons(v.container)).toContain("升级 Master 并同步 Agent 包");

    // 切换到 stable：旧渠道的检查卡片与升级按钮必须消失
    clickButton(v.container, "正式稳定版 (stable)");
    await flush();
    expect(v.container.textContent).not.toContain("v9.9.9-latest");
    expect(v.container.textContent).not.toContain("升级 Master 并同步 Agent 包");

    // 新渠道重新检查并展示
    clickButton(v.container, "检查更新");
    expect(checkCalls).toHaveLength(2);
    expect(checkCalls[1].url).toContain("channel=stable");
    act(() => {
      checkCalls[1].resolve(checkRes("stable", "v2.0.0-stable"));
    });
    await flush();
    expect(v.container.textContent).toContain("v2.0.0-stable");
    expect(v.container.textContent).toContain("stable 渠道");
    expect(textButtons(v.container)).toContain("升级 Master 并同步 Agent 包");
    v.unmount();
  });

  it("旧渠道的迟到检查响应不覆盖新渠道结果", async () => {
    settingsMode = "ok";
    const v = renderSettings();
    await flush();

    clickButton(v.container, "检查更新与升级");
    clickButton(v.container, "检查更新");
    const callA = checkCalls[0];

    // 响应未返回前切换渠道，再对新渠道发起检查
    clickButton(v.container, "正式稳定版 (stable)");
    await flush();
    clickButton(v.container, "检查更新");
    const callB = checkCalls[1];
    expect(callB.url).toContain("channel=stable");

    // 新渠道先返回，旧渠道慢响应后到
    act(() => {
      callB.resolve(checkRes("stable", "v2.0.0-stable"));
    });
    await flush();
    act(() => {
      callA.resolve(checkRes("latest", "v9.9.9-latest"));
    });
    await flush();

    expect(v.container.textContent).toContain("v2.0.0-stable");
    expect(v.container.textContent).not.toContain("v9.9.9-latest");
    v.unmount();
  });
});