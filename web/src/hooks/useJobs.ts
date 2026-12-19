// useJobs：任务中心数据 hook。活动任务存在时每 2s 轮询一次任务列表；
// 全部终态后停止轮询。关闭 UI 不影响服务器侧任务继续执行。
import { useCallback, useState } from "react";
import type { BatchJob } from "../types/backplane";
import { usePolling } from "../utils/usePolling";
import { jobListHasActive } from "../utils/jobs";

interface JobsResponse {
  jobs: BatchJob[];
  count: number;
}

async function fetchJobs(signal: AbortSignal): Promise<BatchJob[]> {
  const res = await fetch("/api/v1/jobs", { signal });
  if (!res.ok) throw new Error(`任务列表请求失败：${res.status}`);
  const data = (await res.json()) as JobsResponse;
  return data.jobs ?? [];
}

export interface UseJobsResult {
  jobs: BatchJob[];
  loading: boolean;
  error: string | null;
  refresh: () => void;
  createJob: (body: Record<string, unknown>) => Promise<BatchJob>;
  cancelJob: (id: string) => Promise<void>;
}

export function useJobs(): UseJobsResult {
  const [jobs, setJobs] = useState<BatchJob[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  const hasActive = jobListHasActive(jobs);
  const { refresh } = usePolling(
    async (signal) => {
      try {
        const next = await fetchJobs(signal);
        setJobs(next);
        setError(null);
      } catch (err) {
        if ((err as Error)?.name === "AbortError") return;
        setError((err as Error).message);
      } finally {
        setLoading(false);
      }
    },
    { intervalMs: 2000, enabled: true, deps: [hasActive] },
  );

  const createJob = useCallback(async (body: Record<string, unknown>) => {
    const res = await fetch("/api/v1/jobs", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error((data as { error?: string }).error ?? `创建任务失败：${res.status}`);
    refresh();
    return (data as { job: BatchJob }).job;
  }, [refresh]);

  const cancelJob = useCallback(async (id: string) => {
    const res = await fetch(`/api/v1/jobs/${encodeURIComponent(id)}/cancel`, { method: "POST" });
    if (!res.ok) {
      const data = await res.json().catch(() => ({}));
      throw new Error((data as { error?: string }).error ?? `取消任务失败：${res.status}`);
    }
    refresh();
  }, [refresh]);

  return { jobs, loading, error, refresh, createJob, cancelJob };
}