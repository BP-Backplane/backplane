// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { JobCenter } from "./JobCenter";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

vi.mock("../CustomSelect", () => ({
  CustomSelect: ({ value, options, onChange, ariaLabel }: {
    value: string;
    options: { value: string; label: string }[];
    onChange: (value: string) => void;
    ariaLabel?: string;
  }) => createElement(
    "select",
    { value, "aria-label": ariaLabel, onChange: (e: Event) => onChange((e.target as HTMLSelectElement).value) },
    options.map((option) => createElement("option", { key: option.value, value: option.value }, option.label)),
  ),
}));

interface CapturedCall {
  url: string;
  method: string;
  body: Record<string, unknown> | null;
}

let calls: CapturedCall[] = [];
let containers: Root[] = [];
let jobsPayload: unknown = { jobs: [], count: 0 };

function jsonRes(payload: unknown): Response {
  return new Response(JSON.stringify(payload), { status: 200, headers: { "Content-Type": "application/json" } });
}

function setup(): void {
  calls = [];
  const host = document.createElement("div");
  document.body.append(host);
  containers.push(createRoot(host));
}

function render(node: Parameters<typeof JobCenter>[0]): void {
  act(() => {
    containers.at(-1)?.render(createElement(JobCenter, node));
  });
}

function buttonByText(text: string): HTMLButtonElement {
  const found = [...document.querySelectorAll("button")].find((b) => b.textContent === text) as HTMLButtonElement | undefined;
  if (!found) throw new Error(`button not found: ${text}`);
  return found;
}

beforeEach(() => {
  jobsPayload = { jobs: [], count: 0 };
  vi.stubGlobal("fetch", vi.fn(async (url: string, init: RequestInit) => {
    const method = (init.method ?? "GET").toUpperCase();
    calls.push({ url, method, body: init.body ? JSON.parse(String(init.body)) : null });
    if (url === "/api/v1/jobs" && method === "POST") {
      return jsonRes({ job: { id: "job_new1", type: "hardware_snapshot", group: "prod", status: "queued", created_by: "admin", created_at_unix: 1, concurrency: 6, timeout_sec: 60, params: {}, progress: { total: 1, pending: 1, running: 0, succeeded: 0, failed: 0, completed: 0 } } });
    }
    if (url === "/api/v1/jobs/job_new1" && method === "GET") {
      return jsonRes({ id: "job_new1", type: "hardware_snapshot", group: "prod", status: "queued", created_by: "admin", created_at_unix: 1, concurrency: 6, timeout_sec: 60, params: {}, progress: { total: 1, pending: 1, running: 0, succeeded: 0, failed: 0, completed: 0 }, results: [] });
    }
    if (url === "/api/v1/jobs/job_new1/cancel" && method === "POST") {
      return jsonRes({ job: { id: "job_new1", status: "cancelling" } });
    }
    return jsonRes(jobsPayload);
  }));
});

afterEach(() => {
  vi.unstubAllGlobals();
  containers.forEach((container) => act(() => container.unmount()));
  containers = [];
  document.body.innerHTML = "";
});

describe("JobCenter", () => {
  it("renders the job list from GET /api/v1/jobs", async () => {
    jobsPayload = {
      jobs: [{
        id: "job_a1", type: "package_check", group: "prod", status: "running",
        created_by: "admin", created_at_unix: 100, concurrency: 6, timeout_sec: 60, params: {},
        progress: { total: 2, pending: 1, running: 1, succeeded: 0, failed: 0, completed: 0 },
      }],
      count: 1,
    };
    setup();
    await act(async () => {
      render({ groups: ["prod"], initialGroup: "prod", nodes: [], onClose: () => {} });
    });
    expect(calls.some((c) => c.url === "/api/v1/jobs" && c.method === "GET")).toBe(true);
    expect(document.body.textContent).toContain("job_a1");
    expect(document.body.textContent).toContain("执行中");
    expect(buttonByText("取消")).toBeDefined();
  });

  it("creates a job via the form with the chosen group and type", async () => {
    setup();
    await act(async () => {
      render({ groups: ["prod"], initialGroup: "prod", nodes: [], onClose: () => {} });
    });
    act(() => {
      buttonByText("新建任务").click();
    });
    expect(document.body.textContent).toContain("任务类型");
    act(() => {
      const typeSel = document.querySelector('select[aria-label="任务类型"]') as HTMLSelectElement;
      typeSel.value = "package_check";
      typeSel.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await act(async () => {
      buttonByText("创建任务").click();
    });
    const post = calls.find((c) => c.url === "/api/v1/jobs" && c.method === "POST");
    expect(post).toBeDefined();
    expect(post?.body).toMatchObject({ type: "package_check", group: "prod" });
  });

  it("cancels an active job", async () => {
    jobsPayload = {
      jobs: [{
        id: "job_new1", type: "hardware_snapshot", group: "prod", status: "queued",
        created_by: "admin", created_at_unix: 100, concurrency: 6, timeout_sec: 60, params: {},
        progress: { total: 1, pending: 1, running: 0, succeeded: 0, failed: 0, completed: 0 },
      }],
      count: 1,
    };
    setup();
    await act(async () => {
      render({ groups: ["prod"], initialGroup: "prod", nodes: [], onClose: () => {} });
    });
    await act(async () => {
      buttonByText("取消").click();
    });
    expect(calls.some((c) => c.url === "/api/v1/jobs/job_new1/cancel" && c.method === "POST")).toBe(true);
  });
});