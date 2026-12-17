// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AIMetricsSnapshot, AIServiceRecord } from "../../types/backplane";
import { AIComparePanel } from "./AIComparePanel";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function svc(partial: Partial<AIServiceRecord> & { id: string }): AIServiceRecord {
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

function metrics(p: Partial<AIMetricsSnapshot>): AIMetricsSnapshot {
  return {
    requests_running: 0,
    requests_waiting: 0,
    kv_cache_usage_pct: 0,
    prompt_toks_per_sec: 0,
    gen_toks_per_sec: 0,
    has_prometheus_metrics: true,
    ...p,
  };
}

const A = svc({ id: "a", name: "alpha", metrics: metrics({ gen_toks_per_sec: 50, avg_ttft_ms: 40 }) });
const B = svc({ id: "b", name: "beta", metrics: metrics({ gen_toks_per_sec: 10 }) });
const C = svc({ id: "c", name: "gamma-no-metrics" });

function renderPanel(selected: AIServiceRecord[], services = [A, B, C]) {
  const container = document.createElement("div");
  const root: Root = createRoot(container);
  const keys = selected.map((s) => `${s.node_id ?? ""}:${s.id}`);
  act(() => {
    root.render(createElement(AIComparePanel, { services, selectedKeys: keys }));
  });
  return { container, root };
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

describe("AIComparePanel", () => {
  it("选中 2 个服务时渲染并排对比表，无指标服务显示 —", () => {
    const { container, root } = renderPanel([A, B]);
    expect(container.querySelector('[data-testid="compare-panel"]')).not.toBeNull();
    const text = container.textContent ?? "";
    expect(text).toContain("alpha");
    expect(text).toContain("beta");
    expect(text).toContain("2 个服务");
    // alpha 的 TTFT 50ms 出现在表格中
    expect(text).toContain("50");
    expect(text).not.toContain("gamma-no-metrics");
    act(() => root.unmount());
  });

  it("无指标服务选中时遥测列显示 —", () => {
    const { container, root } = renderPanel([A, C]);
    const text = container.textContent ?? "";
    expect(text).toContain("gamma-no-metrics");
    expect(text).toContain("—");
    act(() => root.unmount());
  });

  it("选中少于 2 个时给出指引", () => {
    const { container, root } = renderPanel([A]);
    expect(container.querySelector('[data-testid="compare-guidance"]')).not.toBeNull();
    expect(container.textContent ?? "").toContain("请至少选择 2 个");
    act(() => root.unmount());
  });

  it("选中超过 6 个时给出移除指引", () => {
    const many = Array.from({ length: 7 }, (_, i) =>
      svc({ id: `s${i}`, name: `svc-${i}`, metrics: metrics({ gen_toks_per_sec: i }) })
    );
    const { container, root } = renderPanel(many, many);
    expect(container.textContent ?? "").toContain("最多支持 6 个");
    act(() => root.unmount());
  });

  it("估算值带 ~ 与估算徽标", () => {
    const T = svc({ id: "t", name: "tpot-est", metrics: metrics({ avg_tpot_ms: 8.8, tpot_approx: true }) });
    const { container, root } = renderPanel([T, A], [T, A]);
    const text = container.textContent ?? "";
    expect(text).toContain("~8.8 ms");
    expect(text).toContain("估算");
    act(() => root.unmount());
  });

  it("点击指标列头切换排序方向并改变行顺序", () => {
    const { container, root } = renderPanel([A, B]);
    const rowNames = () =>
      Array.from(container.querySelectorAll("tbody tr td:first-child")).map((td) => td.textContent);
    // 默认按名称升序：alpha, beta
    expect(rowNames()).toEqual(["alpha", "beta"]);
    // 点击 Decode 吞吐列头：第一次 asc（beta 10 < alpha 50），第二次 desc（alpha, beta）
    const headers = Array.from(container.querySelectorAll("thead th button"));
    const decodeHeader = headers.find((b) => (b.textContent ?? "").includes("Decode")) as HTMLButtonElement | undefined;
    expect(decodeHeader).toBeTruthy();
    act(() => decodeHeader!.click());
    expect(rowNames()).toEqual(["beta", "alpha"]);
    act(() => decodeHeader!.click());
    expect(rowNames()).toEqual(["alpha", "beta"]);
    act(() => root.unmount());
  });
});