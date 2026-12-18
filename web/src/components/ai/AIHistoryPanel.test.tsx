// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AIServiceRecord } from "../../types/backplane";
import { AIHistoryPanel } from "./AIHistoryPanel";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function svc(nodeId: string, id: string, name: string): AIServiceRecord {
  return {
    id,
    node_id: nodeId,
    name,
    engine: "vllm",
    role: "inference",
    source: "docker",
    status: "running",
    capabilities: { can_stop: false, can_restart: false, can_logs: false, can_benchmark: false, can_manage_models: false },
  };
}

let root: Root | null = null;
let container: HTMLElement;
let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  fetchMock = vi.fn(async () => ({
    ok: true,
    status: 200,
    json: async () => ({ range: "30m", step_sec: 15, generated_unix: 0, points: [] }),
  }));
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  act(() => root?.unmount());
  root = null;
  container.remove();
  vi.unstubAllGlobals();
});

describe("AIHistoryPanel service selector", () => {
  it("scopes identical service ids on different nodes and queries with the scoped node", async () => {
    const services = [svc("n1", "docker:vllm", "vllm"), svc("n2", "docker:vllm", "vllm")];
    let selected = "";
    await act(async () => {
      root!.render(
        createElement(AIHistoryPanel, {
          latencyTrendPoints: [],
          throughputTrendPoints: [],
          queueTrendPoints: [],
          cacheTrendPoints: [],
          counterTrendPoints: [],
          historyRows: [],
          resetKey: "k",
          services,
          selectedServiceId: selected,
          onSelectService: (v: string) => {
            selected = v;
          },
        })
      );
    });
    const select = container.querySelector("select");
    expect(select).not.toBeNull();
    const options = Array.from(select!.querySelectorAll("option")).map((o) => (o as HTMLOptionElement).value);
    // 两个节点的同 ID 服务必须生成不同的选项值。
    expect(options).toContain("n1|docker:vllm");
    expect(options).toContain("n2|docker:vllm");
    expect(new Set(options).size).toBe(options.length);

    // 选择 n2 的服务后重渲染，查询串必须带 node_id=n2。
    await act(async () => {
      root!.render(
        createElement(AIHistoryPanel, {
          latencyTrendPoints: [],
          throughputTrendPoints: [],
          queueTrendPoints: [],
          cacheTrendPoints: [],
          counterTrendPoints: [],
          historyRows: [],
          resetKey: "k",
          services,
          selectedServiceId: "n2|docker:vllm",
          onSelectService: () => {},
        })
      );
    });
    expect(fetchMock).toHaveBeenCalled();
    const url = String(fetchMock.mock.calls.at(-1)?.[0]);
    expect(url).toContain("node_id=n2");
    expect(url).toContain("service_id=docker%3Avllm");
  });
});