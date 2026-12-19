// @vitest-environment jsdom
// S5 · AIServiceCard vllm-pjh 网关监控渲染测试（jsdom + React act/createRoot，
// 与 AIServicesView.test 同约定，无额外测试依赖）。
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AIServiceRecord } from "../../types/backplane";
import { AIServiceCard } from "./AIServiceCard";
import { cardDefaults, gatewayService, plainService } from "./aiGatewayFixtures";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

let container: HTMLDivElement;
let root: Root;

function renderCard(svc: AIServiceRecord, props: Partial<Parameters<typeof AIServiceCard>[0]> = {}) {
  act(() => {
    root.render(createElement(AIServiceCard, { ...cardDefaults(props), svc }));
  });
  return container.textContent ?? "";
}

beforeEach(() => {
  container = document.createElement("div");
  root = createRoot(container);
});

afterEach(() => {
  act(() => root.unmount());
});

describe("AIServiceCard 网关监控（vllm-pjh）", () => {
  it("PD 模式：网关监控标题、PD 徽标与活跃请求数渲染", () => {
    const text = renderCard(gatewayService);
    expect(text).toContain("网关监控");
    expect(text).toContain("pd");
    expect(text).toContain("活跃请求");
    expect(text).toContain("3");
  });

  it("后端就绪状态：prefill ready 与 decode not-ready 可区分", () => {
    const text = renderCard(gatewayService);
    expect(text).toContain("prefill:ready");
    expect(text).toContain("decode:not-ready");
  });

  it("无活跃请求：显式 0 正常显示", () => {
    const svc = { ...gatewayService, gateway: { ...gatewayService.gateway, active_count: 0 } };
    const text = renderCard(svc);
    expect(text).toContain("活跃请求");
    expect(text).toContain("0");
    expect(text).not.toContain("NaN");
    expect(text).not.toContain("undefined");
  });

  it("客户端 IP 列表：Top IP 与请求数渲染", () => {
    const text = renderCard(gatewayService);
    expect(text).toContain("来源 IP 1 个");
    expect(text).toContain("10.0.0.8");
    expect(text).toContain("25 次");
  });

  it("IP 按钮：回调收到原始服务与精确 IP", () => {
    const seen: Array<{ svc: AIServiceRecord; ip: string }> = [];
    renderCard(gatewayService, {
      onIPClick: (svc, ip) => seen.push({ svc, ip }),
    });
    const btn = Array.from(container.querySelectorAll("button")).find((b) =>
      (b.textContent ?? "").includes("10.0.0.8")
    );
    expect(btn).toBeTruthy();
    act(() => btn!.click());
    expect(seen).toHaveLength(1);
    expect(seen[0].ip).toBe("10.0.0.8");
    expect(seen[0].svc.id).toBe(gatewayService.id);
    expect(seen[0].svc.node_id).toBe("node-a");
  });

  it("最近请求：HTTP 状态、耗时与 TTFT 渲染", () => {
    const svc = {
      ...gatewayService,
      gateway: {
        ...gatewayService.gateway,
        recent_requests: [
          { request_id: "r-ok", status: 200, client_ip: "10.0.0.9", elapsed_ms: 1500, ttft_ms: 120 },
        ],
      },
    };
    const text = renderCard(svc);
    expect(text).toContain("200");
    expect(text).toContain("1.50s");
    expect(text).toContain("TTFT 120ms");
  });

  it("失败请求：错误码与延迟摘要渲染", () => {
    const text = renderCard(gatewayService);
    expect(text).toContain("503");
    expect(text).toContain("backend_unavailable");
    expect(text).toContain("0.42s");
  });

  it("展示上限外的失败请求仍可见", () => {
    const recent = Array.from({ length: 7 }, (_, i) => ({
      request_id: `r${i}`,
      status: i < 6 ? 500 : 200,
      error_code: i < 6 ? "backend_unavailable" : undefined,
    }));
    const svc = { ...gatewayService, gateway: { ...gatewayService.gateway, recent_requests: recent } };
    const text = renderCard(svc);
    // 前 5 条渲染；第 6 条失败未展示 → 汇总提示。
    expect(text).toContain("另有 1 条失败请求未展示");
  });

  it("缺失字段：无 NaN / undefined / 捏造耗时", () => {
    const svc = {
      ...gatewayService,
      gateway: {
        mode: "pd",
        recent_requests: [{ request_id: "r-missing", status: 0 }],
      },
    };
    const text = renderCard(svc);
    expect(text).not.toContain("NaN");
    expect(text).not.toContain("undefined");
    expect(text).not.toContain(".00s");
    expect(text).toContain("网关监控");
  });

  it("空 gateway：不抛异常且无误导性错误摘要", () => {
    const svc = { ...gatewayService, gateway: {} };
    const text = renderCard(svc);
    expect(text).toContain("网关监控");
    expect(text).toContain("活跃请求");
    expect(text).toContain("0");
    expect(text).not.toContain("undefined");
    expect(text).not.toContain("NaN");
  });

  it("旧版 Agent：缺失 gateway 子字段时保持既有行为", () => {
    const svc = {
      ...gatewayService,
      gateway: { mode: "", active_count: 0, recent_requests: undefined, client_ips: undefined },
    };
    const text = renderCard(svc);
    expect(text).toContain("网关监控");
    expect(text).toContain("活跃请求");
    expect(text).not.toContain("来源 IP");
    expect(text).not.toContain("ready");
  });

  it("非网关服务：无网关监控区块", () => {
    const text = renderCard(plainService);
    expect(text).not.toContain("网关监控");
  });

  it("重复/缺失 ID：无 duplicate-key React 告警", () => {
    const errorSpy = vi.spyOn(console, "error").mockImplementation(() => undefined);
    const svc = {
      ...gatewayService,
      gateway: {
        ...gatewayService.gateway,
        recent_requests: [
          { request_id: "dup", status: 200 },
          { request_id: "dup", status: 500 },
          { request_id: "", status: 200 },
        ],
      },
    };
    renderCard(svc);
    const dupWarnings = errorSpy.mock.calls.filter((args) =>
      String(args[0] ?? "").includes("same key")
    );
    expect(dupWarnings).toHaveLength(0);
    errorSpy.mockRestore();
  });
});