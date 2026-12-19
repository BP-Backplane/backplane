// S3 任务中心纯函数：状态标签、活跃判定、进度汇总、创建请求体构造与预览统计。
import type { BatchJob, JobNodeResult, JobStatus, JobType, NodeRecord } from "../types/backplane";

export const JOB_TYPES: { value: JobType; label: string }[] = [
  { value: "service_control", label: "服务启停/重启" },
  { value: "hardware_snapshot", label: "硬件健康快照" },
  { value: "ai_snapshot", label: "AI 服务快照" },
  { value: "package_check", label: "可升级包检查" },
];

export const JOB_STATUS_LABELS: Record<JobStatus, string> = {
  queued: "排队中",
  running: "执行中",
  succeeded: "成功",
  partial: "部分成功",
  failed: "失败",
  cancelling: "取消中",
  cancelled: "已取消",
  interrupted: "已中断",
};

export const JOB_NODE_STATUS_LABELS: Record<string, string> = {
  pending: "等待中",
  running: "执行中",
  succeeded: "成功",
  failed: "失败",
  timed_out: "超时",
  offline: "离线",
  unsupported: "不支持",
  cancelled: "已取消",
  interrupted: "已中断",
};

/** 非终态任务（UI 需要继续轮询）。 */
export function isJobActive(job: BatchJob): boolean {
  return job.status === "queued" || job.status === "running" || job.status === "cancelling";
}

export function jobListHasActive(jobs: BatchJob[]): boolean {
  return jobs.some(isJobActive);
}

/** 任务耗时（毫秒）：未结束用 now，结束用 finished_at。 */
export function jobElapsedMs(job: BatchJob, nowUnix: number): number {
  const start = job.started_at_unix ?? job.created_at_unix;
  const end = job.finished_at_unix ?? nowUnix;
  return Math.max(0, (end - start) * 1000);
}

export function formatDurationMs(ms: number): string {
  if (ms < 1000) return `${ms}ms`;
  const sec = ms / 1000;
  if (sec < 60) return `${sec.toFixed(1)}s`;
  const min = Math.floor(sec / 60);
  return `${min}m${Math.round(sec % 60)}s`;
}

export function formatUnix(sec?: number): string {
  if (!sec) return "—";
  return new Date(sec * 1000).toLocaleString();
}

/** 节点结果摘要行（详情表用）。 */
export function jobNodeSummary(result: JobNodeResult): string {
  if (result.error) return result.error;
  if (result.output) return result.output.split("\n")[0];
  return JOB_NODE_STATUS_LABELS[result.status] ?? result.status;
}

export interface JobCreateFormState {
  type: JobType;
  group: string;
  unit: string;
  operation: string;
  manager: string;
  concurrency: number;
  timeoutSec: number;
}

/** 构造 POST /api/v1/jobs 请求体（省略空字段）。 */
export function buildJobCreateBody(form: JobCreateFormState): Record<string, unknown> {
  const body: Record<string, unknown> = { type: form.type, group: form.group };
  if (form.type === "service_control") {
    body.params = { unit: form.unit, operation: form.operation };
    if (form.operation === "stop" || form.operation === "restart") body.confirm = true;
  }
  if (form.type === "package_check" && form.manager) {
    body.params = { manager: form.manager };
  }
  if (form.concurrency > 0) body.concurrency = form.concurrency;
  if (form.timeoutSec > 0) body.timeout_sec = form.timeoutSec;
  return body;
}

/** 分组内目标节点预览统计（合格数 / 离线数）。 */
export function groupTargetPreview(nodes: NodeRecord[], group: string): { total: number; offline: number } {
  let total = 0;
  let offline = 0;
  for (const node of nodes) {
    if ((node.meta?.group ?? "") !== group) continue;
    total++;
    if (node.status !== "online") offline++;
  }
  return { total, offline };
}

/** 任务行进度文案：完成 X/Y 成功 A 失败 B。 */
export function jobProgressText(job: BatchJob): string {
  const p = job.progress ?? { total: 0, pending: 0, running: 0, succeeded: 0, failed: 0, completed: 0 };
  return `完成 ${p.completed}/${p.total} · 成功 ${p.succeeded} · 失败 ${p.failed}`;
}