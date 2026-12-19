// @vitest-environment jsdom
import { act, createElement, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type {
  AINodeDetailResponse,
  AIServiceRecord,
  AIOverviewResponse,
  HostSummary,
  NodeRecord,
  NodeTopologyResponse,
} from "../types/backplane";
import { AIServicesView } from "./AIServicesView";
import { NodeWorkspace } from "./NodeWorkspace";
import { gatewayService } from "./ai/aiGatewayFixtures";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

interface FakeRes {
  ok: boolean;
  json: () => Promise<unknown>;
}

interface AiCall {
  url: string;
  resolve: (res: FakeRes) => void;
}

/** 捕获发往节点 AI 详情接口的请求（轮询与手动刷新共用该 URL 形态）。 */
let aiCalls: AiCall[] = [];
/** 捕获发往集群 AI overview 接口的请求。 */
let overviewCalls: AiCall[] = [];
/** 捕获发往 /api/v1/ai/ip-stats 的请求（S5 网关下钻测试用）。 */
let ipStatsCalls: AiCall[] = [];
/** 为 true 时 ip-stats 响应挂起，由测试显式 resolve（乱序/竞态测试用）。 */
let ipStatsPending = false;

const NODE_ID = "n1";
const AI_URL_RE = /^\/api\/v1\/nodes\/[^/]+\/ai(\?|$)/;

function summary(): AINodeDetailResponse["summary"] {
  return {
    total_services: 1,
    inference_services: 1,
    training_jobs: 0,
    healthy_services: 1,
    degraded_services: 0,
    loaded_models: 1,
    total_gpus: 1,
    gpu_util_avg_pct: 12.5,
    vram_used_mb: 1024,
    vram_total_mb: 8192,
    vram_util_pct: 12.5,
    gen_toks_per_sec: 20,
    prompt_toks_per_sec: 120,
    requests_running: 0,
    requests_waiting: 0,
    kv_cache_avg_pct: 5,
    nodes_with_ai: 1,
    online_nodes: 1,
  };
}

function service(): AIServiceRecord {
  return {
    id: "svc-1",
    node_id: NODE_ID,
    hostname: "node-1",
    name: "vllm-main",
    engine: "vllm",
    role: "inference",
    source: "docker",
    status: "running",
    capabilities: {
      can_stop: true,
      can_restart: true,
      can_logs: true,
      can_benchmark: true,
      can_manage_models: true,
    },
  };
}

function detailPayload(): AINodeDetailResponse {
  return {
    node_id: NODE_ID,
    hostname: "node-1",
    status: "online",
    collected_at_unix: 1_700_000_000,
    summary: summary(),
    services: [service()],
    trends: [],
    manual_endpoints: [],
  };
}

function detailRes(): FakeRes {
  return { ok: true, json: async () => detailPayload() };
}

function nodeRecord(): NodeRecord {
  return {
    id: NODE_ID,
    status: "online",
    agent_version: "1.2.3",
    host: {} as HostSummary,
    last_seen: "",
    created_at: "",
  };
}

/** 冲刷微任务队列，让 fetch 响应链与 setState 全部落地（多拍，覆盖 json() 等链式微任务）。 */
async function flushMicrotasks() {
  await act(async () => {
    for (let i = 0; i < 10; i++) {
      await Promise.resolve();
    }
  });
}

beforeEach(() => {
  vi.useFakeTimers();
  aiCalls = [];
  overviewCalls = [];
  ipStatsCalls = [];
  ipStatsPending = false;
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string) => {
      if (AI_URL_RE.test(url)) {
        return new Promise<FakeRes>((resolve) => {
          aiCalls.push({ url, resolve });
        });
      }
      if (url.startsWith("/api/v1/ai/overview")) {
        return new Promise<FakeRes>((resolve) => {
          overviewCalls.push({ url, resolve });
        });
      }
      if (url.startsWith("/api/v1/ai/ip-stats")) {
        let resolveFn: (res: FakeRes) => void = () => undefined;
        const p = new Promise<FakeRes>((resolve) => {
          resolveFn = resolve;
        });
        ipStatsCalls.push({ url, resolve: resolveFn });
        if (!ipStatsPending) {
          resolveFn({
            ok: true,
            json: async () => ({ generated_unix: 0, total_ips: 0, total_requests: 0, stats: [] }),
          });
        }
        return p;
      }
      // 其他接口：立即返回空数据，静默降级。
      return Promise.resolve<FakeRes>({
        ok: true,
        json: async () => ({ generated_unix: 0, total_ips: 0, total_requests: 0, stats: [] }),
      });
    })
  );
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

describe("AIServicesView 轮询反馈循环回归", () => {
  it("onDetailChange 不稳定 + 父组件 setState：仅 1 次初始请求，之后遵守 15s 轮询节奏", async () => {
    const detailCalls: AINodeDetailResponse[] = [];
    // 复刻 NodeWorkspace 修复前的最坏场景：内联回调每次渲染都是新身份，
    // 且每次成功响应都触发父组件 setState 强制重渲染。
    function ParentHarness() {
      const [, setRenderTick] = useState(0);
      return createElement(AIServicesView, {
        nodes: [nodeRecord()],
        nodeId: NODE_ID,
        onDetailChange: (detail: AINodeDetailResponse) => {
          detailCalls.push(detail);
          setRenderTick((t) => t + 1);
        },
      });
    }

    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(ParentHarness));
    });

    // 挂载即发起首次请求（usePolling 立即执行）。
    expect(aiCalls).toHaveLength(1);

    // 首次响应落地：onDetailChange 被调用、父组件 setState 重渲染并生成新回调身份，
    // 但 fetchData 身份不变 → 不得触发反馈式立即重拉。
    await act(async () => {
      aiCalls[0].resolve(detailRes());
    });
    await flushMicrotasks();
    expect(detailCalls).toHaveLength(1);
    expect(aiCalls).toHaveLength(1);

    // 不足 15s：无请求。
    await act(async () => {
      await vi.advanceTimersByTimeAsync(14_000);
    });
    expect(aiCalls).toHaveLength(1);

    // 满 15s：第一次周期轮询。
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1_000);
    });
    expect(aiCalls).toHaveLength(2);
    await act(async () => {
      aiCalls[1].resolve(detailRes());
    });
    await flushMicrotasks();
    expect(detailCalls).toHaveLength(2);
    expect(aiCalls).toHaveLength(2);

    // 再满 15s：第二次周期轮询，依然无循环。
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    expect(aiCalls).toHaveLength(3);
    await act(async () => {
      aiCalls[2].resolve(detailRes());
    });
    await flushMicrotasks();
    expect(detailCalls).toHaveLength(3);
    expect(aiCalls).toHaveLength(3);

    act(() => root.unmount());
  });

  it("onDetailChange 换身份但 nodeId 不变时不重建轮询；切换节点才重拉", async () => {
    const container = document.createElement("div");
    let root: Root | null = createRoot(container);
    const render = (onDetailChange: (detail: AINodeDetailResponse) => void) => {
      act(() => {
        root!.render(
          createElement(AIServicesView, { nodes: [nodeRecord()], nodeId: NODE_ID, onDetailChange })
        );
      });
    };

    render(() => undefined);
    expect(aiCalls).toHaveLength(1);
    await act(async () => {
      aiCalls[0].resolve(detailRes());
    });
    await flushMicrotasks();

    // 父组件以新身份重传同一回调（如 NodeWorkspace 重渲染）：不得立即重拉。
    render(() => undefined);
    await flushMicrotasks();
    expect(aiCalls).toHaveLength(1);

    // 切换节点：中止旧请求并以新 nodeId 重拉。
    act(() => {
      root!.render(
        createElement(AIServicesView, { nodes: [nodeRecord()], nodeId: "n2", onDetailChange: () => undefined })
      );
    });
    expect(aiCalls).toHaveLength(2);
    expect(aiCalls[1].url).toContain("/api/v1/nodes/n2/ai");
    expect(aiCalls[0].url).toContain(`/api/v1/nodes/${NODE_ID}/ai`);

    act(() => root?.unmount());
    root = null;
  });
});

describe("NodeWorkspace + AIServicesView 端到端轮询节奏", () => {
  it("AI 详情响应 presence 不变时不引发重渲染循环，轮询遵守 15s 间隔", async () => {
    // 选中 AI 标签页；topo 已带 AI 快照（跳过轻量探测，聚焦轮询路径）。
    window.history.replaceState(null, "", "/?tab=ai");
    const node = nodeRecord();
    const topo: NodeTopologyResponse = {
      node_id: NODE_ID,
      collected_at_unix: 1_700_000_000,
      topology_hash: "h1",
      graph: {} as NodeTopologyResponse["graph"],
      has_ai_services: true,
      ai_service_count: 1,
      ai_snapshot_ready: true,
    };

    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(
        createElement(NodeWorkspace, {
          node,
          topo,
          onBack: () => undefined,
          onSavedLayout: () => undefined,
        })
      );
    });
    // 冲刷 lazy() 动态 import 与 Suspense 挂载（含 ip-stats 等即决请求的 setState）。
    await flushMicrotasks();

    // AIServicesView 挂载后发起首次请求。
    expect(aiCalls).toHaveLength(1);

    // 首次响应：presence 与 topo 一致 → NodeWorkspace bail out，不重渲染循环。
    await act(async () => {
      aiCalls[0].resolve(detailRes());
    });
    await flushMicrotasks();
    expect(aiCalls).toHaveLength(1);

    // 15s 后才出现第二次请求。
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    expect(aiCalls).toHaveLength(2);
    await act(async () => {
      aiCalls[1].resolve(detailRes());
    });
    await flushMicrotasks();
    expect(aiCalls).toHaveLength(2);

    act(() => root.unmount());
  });
});
describe("AIServicesView AI 服务并排对比（F-05）", () => {
  function svcWith(partial: Partial<AIServiceRecord> & { id: string }): AIServiceRecord {
    return {
      name: partial.name ?? partial.id,
      node_id: "n1",
      hostname: "gpu-1",
      engine: "vllm",
      role: "inference",
      source: "docker",
      status: "running",
      capabilities: { can_stop: true, can_restart: true, can_logs: false, can_benchmark: false, can_manage_models: false },
      ...partial,
    };
  }

  function overviewPayload(): AIOverviewResponse {
    return {
      collected_at_unix: 1_700_000_000,
      summary: {
        total_services: 2,
        inference_services: 2,
        training_jobs: 0,
        healthy_services: 2,
        degraded_services: 0,
        loaded_models: 2,
        total_gpus: 2,
        gpu_util_avg_pct: 10,
        vram_used_mb: 1024,
        vram_total_mb: 8192,
        vram_util_pct: 12.5,
        gen_toks_per_sec: 50,
        prompt_toks_per_sec: 100,
        requests_running: 1,
        requests_waiting: 0,
        kv_cache_avg_pct: 5,
        nodes_with_ai: 1,
        online_nodes: 1,
      },
      services: [
        svcWith({
          id: "a",
          name: "alpha",
          metrics: {
            requests_running: 1,
            requests_waiting: 0,
            kv_cache_usage_pct: 10,
            prompt_toks_per_sec: 100,
            gen_toks_per_sec: 50,
            has_prometheus_metrics: true,
          },
        }),
        svcWith({ id: "b", name: "beta", engine: "ollama" }),
      ],
      nodes: [],
      trends: [],
      manual_endpoints: [],
    };
  }

  it("切换对比模式并选中 2 个服务后展示并排对比表", async () => {
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewPayload() });
    });
    await flushMicrotasks();

    // 切换对比模式
    const toggle = Array.from(container.querySelectorAll("button")).find((b) =>
      (b.textContent ?? "").startsWith("对比")
    );
    expect(toggle).toBeTruthy();
    act(() => toggle!.click());

    // 选中两个服务
    const boxes = Array.from(container.querySelectorAll<HTMLInputElement>('input[type="checkbox"]'));
    expect(boxes).toHaveLength(2);
    act(() => {
      boxes[0].click();
      boxes[1].click();
    });
    await flushMicrotasks();

    const text = container.textContent ?? "";
    expect(text).toContain("AI 服务并排对比");
    expect(text).toContain("alpha");
    expect(text).toContain("beta");
    expect(text).toContain("加入对比");

    act(() => root.unmount());
  });

  it("仅选中 1 个服务时给出指引", async () => {
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewPayload() });
    });
    await flushMicrotasks();

    const toggle = Array.from(container.querySelectorAll("button")).find((b) =>
      (b.textContent ?? "").startsWith("对比")
    );
    act(() => toggle!.click());
    const boxes = Array.from(container.querySelectorAll<HTMLInputElement>('input[type="checkbox"]'));
    act(() => boxes[0].click());
    await flushMicrotasks();

    expect(container.querySelector('[data-testid="compare-guidance"]')).not.toBeNull();
    expect(container.textContent ?? "").toContain("请至少选择 2 个");

    act(() => root.unmount());
  });

  it("已达 6 个上限后其余复选框禁用", async () => {
    const payload = overviewPayload();
    payload.services = [
      svcWith({ id: "s0", name: "svc-0" }),
      svcWith({ id: "s1", name: "svc-1" }),
      svcWith({ id: "s2", name: "svc-2" }),
      svcWith({ id: "s3", name: "svc-3" }),
      svcWith({ id: "s4", name: "svc-4" }),
      svcWith({ id: "s5", name: "svc-5" }),
      svcWith({ id: "s6", name: "svc-6" }),
    ];
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => payload });
    });
    await flushMicrotasks();

    const toggle = Array.from(container.querySelectorAll("button")).find((b) =>
      (b.textContent ?? "").startsWith("对比")
    );
    act(() => toggle!.click());
    const boxes = Array.from(container.querySelectorAll<HTMLInputElement>('input[type="checkbox"]'));
    expect(boxes).toHaveLength(7);
    act(() => {
      for (let i = 0; i < 6; i++) boxes[i].click();
    });
    await flushMicrotasks();
    expect(boxes[6].disabled).toBe(true);

    act(() => root.unmount());
  });
});

// ─────────────────────────── S5 · 网关监控与 IP 下钻 ───────────────────────────

function overviewWith(services: AIServiceRecord[]): AIOverviewResponse {
  return {
    collected_at_unix: 1_700_000_000,
    summary: {
      total_services: services.length,
      inference_services: services.length,
      training_jobs: 0,
      healthy_services: 0,
      degraded_services: services.length,
      loaded_models: 0,
      total_gpus: 0,
      gpu_util_avg_pct: 0,
      vram_used_mb: 0,
      vram_total_mb: 0,
      vram_util_pct: 0,
      gen_toks_per_sec: 0,
      prompt_toks_per_sec: 0,
      requests_running: 0,
      requests_waiting: 0,
      kv_cache_avg_pct: 0,
      nodes_with_ai: 1,
      online_nodes: 1,
    },
    services,
    nodes: [],
    trends: [],
    manual_endpoints: [],
  };
}

function detailWith(services: AIServiceRecord[]): AINodeDetailResponse {
  return {
    node_id: NODE_ID,
    hostname: "node-1",
    status: "online",
    collected_at_unix: 1_700_000_000,
    summary: summary(),
    services,
    trends: [],
    manual_endpoints: [],
  };
}

function ipStatsRes(payload: Record<string, unknown>, ok = true): FakeRes {
  return { ok, json: async () => ({ generated_unix: 1, total_ips: 1, total_requests: 25, stats: [], ...payload }) };
}

function clickIpButton(container: HTMLElement, ip: string) {
  const btn = Array.from(container.querySelectorAll("button")).find((b) =>
    (b.textContent ?? "").includes(ip)
  );
  expect(btn).toBeTruthy();
  act(() => btn!.click());
}

function setSelect(el: HTMLSelectElement, value: string) {
  const setter = Object.getOwnPropertyDescriptor(window.HTMLSelectElement.prototype, "value")!.set!;
  setter.call(el, value);
  el.dispatchEvent(new Event("change", { bubbles: true }));
}

function lastIpStatsUrl(): string {
  expect(ipStatsCalls.length).toBeGreaterThan(0);
  return ipStatsCalls[ipStatsCalls.length - 1].url;
}

describe("AIServicesView S5 网关监控与 IP 下钻", () => {
  it("集群视图渲染 vllm-pjh 网关监控（模式/就绪徽标/活跃数/降级状态）", async () => {
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewWith([gatewayService]) });
    });
    await flushMicrotasks();
    const text = container.textContent ?? "";
    expect(text).toContain("网关监控");
    expect(text).toContain("pd");
    expect(text).toContain("prefill:ready");
    expect(text).toContain("decode:not-ready");
    expect(text).toContain("活跃请求");
    expect(text).toContain("3");
    expect(text).toContain("降级");
    act(() => root.unmount());
  });

  it("节点视图渲染网关监控", async () => {
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()], nodeId: NODE_ID }));
    });
    await act(async () => {
      aiCalls[0].resolve({ ok: true, json: async () => detailWith([gatewayService]) });
    });
    await flushMicrotasks();
    const text = container.textContent ?? "";
    expect(text).toContain("网关监控");
    expect(text).toContain("prefill:ready");
    expect(text).toContain("decode:not-ready");
    act(() => root.unmount());
  });

  it("点击来源 IP 生成 node_id/service_id/ip/source 正确的 ip-stats 请求", async () => {
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewWith([gatewayService]) });
    });
    await flushMicrotasks();
    clickIpButton(container, "10.0.0.8");
    await flushMicrotasks();
    const url = lastIpStatsUrl();
    expect(url).toContain("node_id=node-a");
    expect(url).toContain("service_id=manual%3Agw-1");
    expect(url).toContain("ip=10.0.0.8");
    expect(url).toContain("group_by=ip_source");
    expect(url).toContain("window=all");
    act(() => root.unmount());
  });

  it("跨节点相同服务 ID 不串卡、无 duplicate-key 告警", async () => {
    const errorSpy = vi.spyOn(console, "error").mockImplementation(() => undefined);
    const other = { ...gatewayService, id: "manual:gw-1", node_id: "node-b", hostname: "gpu-2" };
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord(), { ...nodeRecord(), id: "n2" }] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewWith([gatewayService, other]) });
    });
    await flushMicrotasks();
    const text = container.textContent ?? "";
    expect(text).toContain("ascend-01");
    expect(text).toContain("gpu-2");
    expect((text.match(/网关监控/g) ?? []).length).toBe(2);
    const dup = errorSpy.mock.calls.filter((a) => String(a[0] ?? "").includes("same key"));
    expect(dup).toHaveLength(0);
    errorSpy.mockRestore();
    act(() => root.unmount());
  });

  it("来源与时间窗口选择触发带参数的重拉；清除过滤恢复默认", async () => {
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewWith([gatewayService]) });
    });
    await flushMicrotasks();
    // 先落地一次 ip-stats 数据让过滤器面板可见。
    await act(async () => {
      ipStatsCalls[0].resolve(ipStatsRes({ stats: [{ ip: "10.0.0.8", requests: 25, last_seen_unix: 1 }] }));
    });
    await flushMicrotasks();
    const filters = container.querySelector('[data-testid="ip-stats-filters"]');
    expect(filters).toBeTruthy();
    const selects = filters!.querySelectorAll("select");
    act(() => {
      setSelect(selects[0] as HTMLSelectElement, "gateway");
      setSelect(selects[1] as HTMLSelectElement, "30m");
    });
    await flushMicrotasks();
    const url = lastIpStatsUrl();
    expect(url).toContain("source=gateway");
    expect(url).toContain("window=30m");
    // 清除过滤：回到默认参数。
    const clearBtn = container.querySelector('[data-testid="ip-stats-clear-filters"]');
    expect(clearBtn).toBeTruthy();
    act(() => clearBtn!.dispatchEvent(new MouseEvent("click", { bubbles: true })));
    await flushMicrotasks();
    const cleared = lastIpStatsUrl();
    expect(cleared).toContain("window=all");
    expect(cleared).not.toContain("source=");
    act(() => root.unmount());
  });

  it("新选择后旧响应迟到：以最新选择的数据为准", async () => {
    ipStatsPending = true;
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({
        ok: true,
        json: async () =>
          overviewWith([
            {
              ...gatewayService,
              gateway: {
                ...gatewayService.gateway,
                client_ips: [
                  { ip: "10.0.0.8", requests: 25, errors: 2, last_seen_unix: 1 },
                  { ip: "10.0.0.9", requests: 9, errors: 0, last_seen_unix: 1 },
                ],
              },
            },
          ]),
      });
    });
    await flushMicrotasks();
    // 挂载即发的 ip-stats（挂起）。
    const mountCall = ipStatsCalls[ipStatsCalls.length - 1];
    clickIpButton(container, "10.0.0.9");
    await flushMicrotasks();
    const second = ipStatsCalls[ipStatsCalls.length - 1];
    expect(second.url).toContain("ip=10.0.0.9");
    // 先落地新选择（10.0.0.9），再落地迟到的旧响应（10.0.0.8）。
    await act(async () => {
      second.resolve(ipStatsRes({ stats: [{ ip: "10.0.0.9", requests: 9, last_seen_unix: 2 }], total_requests: 9 }));
    });
    await flushMicrotasks();
    await act(async () => {
      mountCall.resolve(ipStatsRes({ stats: [{ ip: "10.0.0.8", requests: 25, last_seen_unix: 1 }], total_requests: 25 }));
    });
    await flushMicrotasks();
    const text = container.textContent ?? "";
    expect(text).toContain("共 9 次观察");
    expect(text).not.toContain("共 25 次观察");
    act(() => root.unmount());
  });

  it("过滤后空结果给出可访问的清除过滤操作", async () => {
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewWith([gatewayService]) });
    });
    await flushMicrotasks();
    clickIpButton(container, "10.0.0.8");
    await flushMicrotasks();
    const call = ipStatsCalls[ipStatsCalls.length - 1];
    await act(async () => {
      call.resolve(ipStatsRes({ stats: [], total_ips: 0, total_requests: 0 }));
    });
    await flushMicrotasks();
    const text = container.textContent ?? "";
    expect(text).toContain("当前过滤条件下暂无客户端 IP 观察记录");
    expect(container.querySelector('[data-testid="ip-stats-clear-filters"]')).toBeTruthy();
    act(() => root.unmount());
  });

  it("proxy_enabled=false 时网关统计仍可见并给出说明", async () => {
    ipStatsPending = true;
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewWith([gatewayService]) });
    });
    await flushMicrotasks();
    const call = ipStatsCalls[ipStatsCalls.length - 1];
    await act(async () => {
      call.resolve(
        ipStatsRes({
          proxy_enabled: false,
          proxy_base: "",
          source: "gateway",
          stats: [{ ip: "10.0.0.8", requests: 25, last_seen_unix: 1, source: "gateway", errors: 2 }],
        })
      );
    });
    await flushMicrotasks();
    const text = container.textContent ?? "";
    expect(text).toContain("网关上报");
    expect(text).toContain("AI 反向代理已在系统设置中关闭");
    expect(text).not.toContain("代理入口");
    act(() => root.unmount());
  });

  it("ip-stats 403/500：面板与过滤控件保持挂载，错误单独显示，服务卡片不受影响", async () => {
    ipStatsPending = true;
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewWith([gatewayService]) });
    });
    await flushMicrotasks();
    const call = ipStatsCalls[ipStatsCalls.length - 1];
    await act(async () => {
      call.resolve(ipStatsRes({}, false));
    });
    await flushMicrotasks();
    expect(container.querySelector('[data-testid="ip-stats-panel"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="ip-stats-filters"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="ip-stats-error"]')).not.toBeNull();
    expect(container.textContent ?? "").toContain("网关监控");
    act(() => root.unmount());
  });

  it("半截 IP 草稿不触发查询；非法值内联校验，合法值 Enter 应用（P1-08）", async () => {
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()] }));
    });
    await act(async () => {
      overviewCalls[0].resolve({ ok: true, json: async () => overviewWith([gatewayService]) });
    });
    await flushMicrotasks();
    const input = container.querySelector('input[aria-label="精确 IP 过滤"]') as HTMLInputElement;
    expect(input).toBeTruthy();
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
    const before = ipStatsCalls.length;
    act(() => {
      setter.call(input, "10.0");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await flushMicrotasks();
    expect(ipStatsCalls.length).toBe(before); // 草稿输入不触发查询
    act(() => {
      input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    });
    await flushMicrotasks();
    expect(container.querySelector('[data-testid="ip-stats-ip-invalid"]')).not.toBeNull();
    expect(ipStatsCalls.length).toBe(before); // 非法值不发起请求（无 400）
    act(() => {
      setter.call(input, "10.0.0.8");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    act(() => {
      input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    });
    await flushMicrotasks();
    expect(ipStatsCalls.length).toBe(before + 1);
    expect(lastIpStatsUrl()).toContain("ip=10.0.0.8");
    act(() => root.unmount());
  });

  it("卸载后轮询取消：不再发起新的 ai/ip-stats 请求", async () => {
    const container = document.createElement("div");
    const root: Root = createRoot(container);
    act(() => {
      root.render(createElement(AIServicesView, { nodes: [nodeRecord()], nodeId: NODE_ID }));
    });
    await act(async () => {
      aiCalls[0].resolve({ ok: true, json: async () => detailWith([gatewayService]) });
    });
    await flushMicrotasks();
    const aiBefore = aiCalls.length;
    const ipBefore = ipStatsCalls.length;
    act(() => root.unmount());
    await act(async () => {
      await vi.advanceTimersByTimeAsync(35_000);
    });
    expect(aiCalls.length).toBe(aiBefore);
    expect(ipStatsCalls.length).toBe(ipBefore);
  });
});
