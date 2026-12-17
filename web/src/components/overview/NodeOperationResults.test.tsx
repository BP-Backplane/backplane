// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { NodeOperationResults } from "./NodeOperationResults";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

let containers: Root[] = [];

beforeEach(() => {
  const host = document.createElement("div");
  document.body.append(host);
  containers.push(createRoot(host));
});

afterEach(() => {
  containers.forEach((container) => act(() => container.unmount()));
  containers = [];
  document.body.innerHTML = "";
});

describe("NodeOperationResults", () => {
  it("sorts anomaly/anomaly results before ok and offline", () => {
    act(() => {
      containers[0].render(createElement(NodeOperationResults, {
        total: 3,
        running: false,
        error: "",
        run: async () => {},
        cancel: () => {},
        results: [
          { node_id: "n1", name: "节点一", status: "success" },
          { node_id: "n2", name: "节点二", status: "offline", severity: "offline", message: "节点离线" },
          { node_id: "n3", name: "节点三", status: "success", severity: "critical", message: "BUG: soft lockup", findings: [{ check: "kernel", severity: "critical", summary: "发现内核错误日志", detail: "BUG: soft lockup" }] },
        ],
      }));
    });
    expect([...document.querySelectorAll("details")].map((d) => d.querySelector("summary")?.textContent)).toEqual([
      "节点三完成严重",
      "节点一完成",
      "节点二离线离线",
    ]);
    const list = document.querySelectorAll("details")[0].querySelectorAll("li");
    expect(list).toHaveLength(1);
    expect(list[0].textContent).toContain("发现内核错误日志");
    expect(list[0].textContent).toContain("BUG: soft lockup");
  });

  it("shows the received count and an alert on error", () => {
    act(() => {
      containers[0].render(createElement(NodeOperationResults, {
        total: 2,
        running: true,
        error: "已停止等待结果",
        run: async () => {},
        cancel: () => {},
        results: [{ node_id: "n1", name: "节点一", status: "failed", severity: "error", message: "boom" }],
      }));
    });
    expect(document.querySelector('[role="alert"]')?.textContent).toBe("已停止等待结果");
    expect(document.body.textContent).toContain("已收到 1/2 台结果");
  });
});