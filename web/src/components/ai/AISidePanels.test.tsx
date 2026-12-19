// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AIIPStatsResponse } from "../../types/backplane";
import { AIPStatsPanel, AI_IP_STATS_DEFAULT_FILTER, type AIIPStatsFilter } from "./AISidePanels";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function statsResp(partial: Partial<AIIPStatsResponse>): AIIPStatsResponse {
  return {
    generated_unix: 1760000000,
    total_ips: 2,
    total_requests: 120,
    stats: [],
    ...partial,
  };
}

function render(props: {
  ipStats: AIIPStatsResponse | null;
  ipStatsLoading?: boolean;
  ipStatsError?: string | null;
  filter?: AIIPStatsFilter;
  onFilterChange?: (f: AIIPStatsFilter) => void;
  onClearFilters?: () => void;
}) {
  const container = document.createElement("div");
  const root: Root = createRoot(container);
  act(() => {
    root.render(createElement(AIPStatsPanel, { ipStatsLoading: false, ...props }));
  });
  return { container, root };
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

describe("AIPStatsPanel (S2)", () => {
  it("ipStats 为 null 时面板与过滤控件仍挂载（P1-08）", () => {
    const onFilterChange = vi.fn();
    const { container, root } = render({ ipStats: null, onFilterChange });
    expect(container.querySelector('[data-testid="ip-stats-panel"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="ip-stats-filters"]')).not.toBeNull();
    expect(container.querySelector('input[aria-label="精确 IP 过滤"]')).not.toBeNull();
    expect(container.textContent ?? "").toContain("客户端 IP 请求量");
    act(() => root.unmount());
  });

  it("非法 IP 草稿内联校验且不触发回调；合法 IP Enter 应用", () => {
    const onFilterChange = vi.fn();
    const { container, root } = render({ ipStats: null, onFilterChange });
    const input = container.querySelector('input[aria-label="精确 IP 过滤"]') as HTMLInputElement;
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
    act(() => {
      setter.call(input, "10.0");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    act(() => {
      input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    });
    expect(onFilterChange).not.toHaveBeenCalled();
    expect(container.querySelector('[data-testid="ip-stats-ip-invalid"]')).not.toBeNull();
    act(() => {
      setter.call(input, "10.0.0.1");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    act(() => {
      input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    });
    expect(onFilterChange).toHaveBeenCalledWith({ ...AI_IP_STATS_DEFAULT_FILTER, ip: "10.0.0.1" });
    act(() => root.unmount());
  });

  it("请求错误单独显示且保留最后一次成功结果（P1-08）", () => {
    const { container, root } = render({
      ipStats: statsResp({ stats: [{ ip: "10.0.0.1", requests: 5, last_seen_unix: 1 }] }),
      ipStatsError: "HTTP 400",
    });
    const text = container.textContent ?? "";
    expect(text).toContain("IP 统计请求失败");
    expect(text).toContain("HTTP 400");
    expect(text).toContain("10.0.0.1");
    act(() => root.unmount());
  });

  it("同址双来源渲染两行并带来源徽标，key 为 source:ip 复合键", () => {
    const { container, root } = render({
      ipStats: statsResp({
        total_ips: 1,
        total_requests: 194,
        stats: [
          { ip: "10.1.1.10", requests: 100, last_seen_unix: 1760000000, source: "proxy" },
          { ip: "10.1.1.10", requests: 94, last_seen_unix: 1759999990, source: "gateway", errors: 3, prompt_tokens: 1000, completion_tokens: 200 },
        ],
      }),
    });
    const rows = container.querySelectorAll("tbody tr");
    expect(rows.length).toBe(2);
    const text = container.textContent ?? "";
    expect(text).toContain("反向代理");
    expect(text).toContain("网关上报");
    expect(text).toContain("10.1.1.10");
    // 错误与 token 列出现
    expect(text).toContain("错误");
    expect(text).toContain("Tokens");
    act(() => root.unmount());
  });

  it("合并行显示「合并」徽标且不指定来源", () => {
    const { container, root } = render({
      ipStats: statsResp({ total_ips: 1, total_requests: 5, stats: [{ ip: "10.0.0.1", requests: 5, last_seen_unix: 1 }] }),
    });
    expect(container.textContent ?? "").toContain("合并");
    act(() => root.unmount());
  });

  it("估算与不完整历史提示", () => {
    const { container, root } = render({
      ipStats: statsResp({
        partial: true,
        stats: [{ ip: "10.0.0.1", requests: 5, last_seen_unix: 1, source: "gateway", approximate: true }],
      }),
    });
    const text = container.textContent ?? "";
    expect(text).toContain("估算");
    expect(text).toContain("窗口历史不完整");
    act(() => root.unmount());
  });

  it("代理关闭提示说明网关与历史统计仍可用", () => {
    const { container, root } = render({
      ipStats: statsResp({ proxy_enabled: false, stats: [] }),
    });
    const text = container.textContent ?? "";
    expect(text).toContain("网关上报统计与历史统计仍然可用");
    act(() => root.unmount());
  });

  it("过滤器变更回调与清除按钮", () => {
    const onFilterChange = vi.fn();
    const onClearFilters = vi.fn();
    const { container, root } = render({
      ipStats: statsResp({ stats: [{ ip: "10.0.0.1", requests: 1, last_seen_unix: 1, source: "proxy" }] }),
      filter: { source: "gateway", window: "1h", ip: "10.0.0.1" },
      onFilterChange,
      onClearFilters,
    });
    const clearBtn = container.querySelector('[data-testid="ip-stats-clear-filters"]');
    expect(clearBtn).not.toBeNull();
    act(() => {
      (clearBtn as HTMLElement).click();
    });
    expect(onClearFilters).toHaveBeenCalledOnce();

    const selects = container.querySelectorAll("select");
    expect(selects.length).toBe(2);
    act(() => {
      // 触发来源切换
      const setter = Object.getOwnPropertyDescriptor(window.HTMLSelectElement.prototype, "value")?.set;
      setter?.call(selects[0], "proxy");
      selects[0].dispatchEvent(new Event("change", { bubbles: true }));
    });
    expect(onFilterChange).toHaveBeenCalledWith({ ...AI_IP_STATS_DEFAULT_FILTER, source: "proxy", window: "1h", ip: "10.0.0.1" });
    act(() => root.unmount());
  });

  it("空结果给出提示文案", () => {
    const { container, root } = render({ ipStats: statsResp({ stats: [] }) });
    expect(container.textContent ?? "").toContain("暂无客户端 IP 观察记录");
    act(() => root.unmount());
  });
});