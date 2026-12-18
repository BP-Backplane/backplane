// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AIRegressionsResponse } from "../../types/backplane";
import { AIRegressionPanel } from "./AIRegressionPanel";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function jsonResponse(status: number, body: unknown) {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
  } as Response;
}

function baseResp(partial: Partial<AIRegressionsResponse> = {}): AIRegressionsResponse {
  return {
    window: "1h",
    baseline: "previous",
    generated_unix: 0,
    findings: [],
    ...partial,
  };
}

let root: Root | null = null;
let container: HTMLElement;
let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  fetchMock = vi.fn(async () => jsonResponse(200, baseResp()));
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  act(() => root?.unmount());
  root = null;
  container.remove();
  vi.unstubAllGlobals();
});

async function renderPanel() {
  await act(async () => {
    root!.render(createElement(AIRegressionPanel, { nodeId: "n1" }));
  });
}

describe("AIRegressionPanel states", () => {
  it("403 shows forbidden, never healthy", async () => {
    fetchMock.mockResolvedValue(jsonResponse(403, { error: "forbidden" }));
    await renderPanel();
    expect(container.textContent).toContain("403");
    expect(container.textContent).not.toContain("未发现回归");
  });

  it("500 shows unavailable, never healthy", async () => {
    fetchMock.mockResolvedValue(jsonResponse(500, { error: "boom" }));
    await renderPanel();
    expect(container.textContent).toContain("暂不可用");
    expect(container.textContent).not.toContain("未发现回归");
  });

  it("insufficient_data shows the insufficient message", async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, baseResp({ insufficient_data: true, message: "样本不足" })));
    await renderPanel();
    expect(container.textContent).toContain("样本不足");
    expect(container.textContent).not.toContain("未发现回归");
  });

  it("empty findings with sufficient data shows healthy", async () => {
    await renderPanel();
    expect(container.textContent).toContain("未发现回归");
  });

  it("renders findings and passes scoped service keys on click", async () => {
    let clicked: string | undefined;
    fetchMock.mockResolvedValue(
      jsonResponse(
        200,
        baseResp({
          findings: [
            {
              service_id: "docker:vllm",
              service_name: "vllm",
              node_id: "n2",
              metric: "ttft",
              severity: "critical",
              current: 200,
              baseline: 100,
              change_pct: 100,
              message: "TTFT 恶化 100%",
              current_coverage_pct: 100,
              baseline_coverage_pct: 100,
            },
          ],
        })
      )
    );
    await act(async () => {
      root!.render(
        createElement(AIRegressionPanel, {
          nodeId: "n1",
          onSelectService: (f) => {
            clicked = `${f.node_id}|${f.service_id}`;
          },
        })
      );
    });
    expect(container.textContent).toContain("TTFT");
    const btn = Array.from(container.querySelectorAll("button")).find((b) =>
      (b.textContent ?? "").includes("vllm")
    );
    expect(btn).toBeDefined();
    act(() => btn!.click());
    expect(clicked).toBe("n2|docker:vllm");
  });
});