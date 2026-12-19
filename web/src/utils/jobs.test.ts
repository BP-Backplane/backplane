import { describe, expect, it } from "vitest";
import {
  JOB_TYPES,
  buildJobCreateBody,
  formatDurationMs,
  groupTargetPreview,
  isJobActive,
  jobElapsedMs,
  jobProgressText,
  type JobCreateFormState,
} from "./jobs";
import type { BatchJob, NodeRecord } from "../types/backplane";

const baseForm: JobCreateFormState = {
  type: "hardware_snapshot",
  group: "prod",
  unit: "",
  operation: "restart",
  manager: "apt",
  concurrency: 6,
  timeoutSec: 60,
};

describe("jobs utils", () => {
  it("builds service_control body with confirm for destructive ops", () => {
    expect(buildJobCreateBody({ ...baseForm, type: "service_control", unit: "vllm.service", operation: "restart" })).toEqual({
      type: "service_control",
      group: "prod",
      params: { unit: "vllm.service", operation: "restart" },
      confirm: true,
      concurrency: 6,
      timeout_sec: 60,
    });
    expect(buildJobCreateBody({ ...baseForm, type: "service_control", unit: "vllm.service", operation: "start" })).toEqual({
      type: "service_control",
      group: "prod",
      params: { unit: "vllm.service", operation: "start" },
      concurrency: 6,
      timeout_sec: 60,
    });
  });

  it("builds package_check body with manager and omits empty fields", () => {
    expect(buildJobCreateBody({ ...baseForm, type: "package_check", manager: "dnf", concurrency: 0, timeoutSec: 0 })).toEqual({
      type: "package_check",
      group: "prod",
      params: { manager: "dnf" },
    });
    expect(buildJobCreateBody({ ...baseForm, type: "package_check", manager: "" })).toEqual({
      type: "package_check",
      group: "prod",
      concurrency: 6,
      timeout_sec: 60,
    });
  });

  it("job types cover the four supported kinds", () => {
    expect(JOB_TYPES.map((t) => t.value)).toEqual(["service_control", "hardware_snapshot", "ai_snapshot", "package_check"]);
  });

  it("isJobActive tracks non-terminal statuses", () => {
    const mk = (status: BatchJob["status"]): BatchJob => ({
      id: "job_1", type: "hardware_snapshot", group: "prod", status,
      created_by: "admin", created_at_unix: 1, concurrency: 6, timeout_sec: 60,
      params: {}, progress: { total: 1, pending: 0, running: 0, succeeded: 1, failed: 0, completed: 1 },
    });
    expect(isJobActive(mk("queued"))).toBe(true);
    expect(isJobActive(mk("running"))).toBe(true);
    expect(isJobActive(mk("cancelling"))).toBe(true);
    expect(isJobActive(mk("succeeded"))).toBe(false);
    expect(isJobActive(mk("partial"))).toBe(false);
    expect(isJobActive(mk("cancelled"))).toBe(false);
    expect(isJobActive(mk("interrupted"))).toBe(false);
  });

  it("computes elapsed and formats durations", () => {
    const job: BatchJob = {
      id: "job_1", type: "hardware_snapshot", group: "prod", status: "running",
      created_by: "admin", created_at_unix: 100, started_at_unix: 110, concurrency: 6, timeout_sec: 60,
      params: {}, progress: { total: 1, pending: 0, running: 1, succeeded: 0, failed: 0, completed: 0 },
    };
    expect(jobElapsedMs(job, 120)).toBe(10_000);
    expect(formatDurationMs(999)).toBe("999ms");
    expect(formatDurationMs(1500)).toBe("1.5s");
    expect(formatDurationMs(90_000)).toBe("1m30s");
  });

  it("previews group targets counting offline nodes", () => {
    const nodes = [
      { id: "n1", status: "online", meta: { group: "prod" } },
      { id: "n2", status: "offline", meta: { group: "prod" } },
      { id: "n3", status: "online", meta: { group: "dev" } },
    ] as NodeRecord[];
    expect(groupTargetPreview(nodes, "prod")).toEqual({ total: 2, offline: 1 });
    expect(groupTargetPreview(nodes, "nosuch")).toEqual({ total: 0, offline: 0 });
  });

  it("formats progress text", () => {
    const job: BatchJob = {
      id: "job_1", type: "hardware_snapshot", group: "prod", status: "partial",
      created_by: "admin", created_at_unix: 1, concurrency: 6, timeout_sec: 60,
      params: {}, progress: { total: 5, pending: 0, running: 0, succeeded: 3, failed: 2, completed: 5 },
    };
    expect(jobProgressText(job)).toBe("完成 5/5 · 成功 3 · 失败 2");
  });
});