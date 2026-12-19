// JobDetail：单任务详情（节点结果表 + 类型化数据摘要）。活动任务 2s 轮询。
import { useState } from "react";
import type { BatchJob, JobNodeResult } from "../../types/backplane";
import { usePolling } from "../../utils/usePolling";
import {
  JOB_NODE_STATUS_LABELS,
  JOB_STATUS_LABELS,
  formatDurationMs,
  formatUnix,
  isJobActive,
  jobElapsedMs,
  jobProgressText,
} from "../../utils/jobs";

function NodeRow({ result }: { result: JobNodeResult }) {
  const [open, setOpen] = useState(false);
  const pkg = result.data?.package;
  return (
    <tr className="border-t border-zinc-800 align-top text-xs">
      <td className="px-2 py-1.5 font-mono text-zinc-300">{result.node_id}</td>
      <td className="px-2 py-1.5 text-zinc-400">{result.hostname ?? "—"}</td>
      <td className="px-2 py-1.5 text-zinc-300">{JOB_NODE_STATUS_LABELS[result.status] ?? result.status}</td>
      <td className="px-2 py-1.5 text-zinc-400">{result.duration_ms !== undefined ? formatDurationMs(result.duration_ms) : "—"}</td>
      <td className="max-w-[24rem] px-2 py-1.5 text-zinc-400">
        {result.error ? <span className="text-rose-400">{result.error}</span> : (result.output ?? "—")}
        {pkg && pkg.supported && (
          <span className="ml-1 text-zinc-500">
            （{pkg.truncated ? "至少" : ""}可升级 {pkg.available_count} 个包{pkg.list_truncated ? "，列表已截断" : ""}）
          </span>
        )}
        {(result.output || result.error || pkg?.packages?.length) && (
          <button type="button" className="ml-2 text-sky-400" onClick={() => setOpen(!open)}>
            {open ? "收起" : "详情"}
          </button>
        )}
        {open && (
          <pre className="mt-1 max-h-40 overflow-y-auto whitespace-pre-wrap rounded bg-zinc-950 p-2 text-[11px] text-zinc-400">
            {pkg?.packages?.map((p) => `${p.name} ${p.installed_version ?? ""} → ${p.new_version ?? ""}`).join("\n") || result.output || result.error}
          </pre>
        )}
      </td>
    </tr>
  );
}

export function JobDetail({ jobId, onBack }: { jobId: string; onBack: () => void }) {
  const [job, setJob] = useState<BatchJob | null>(null);
  const [error, setError] = useState<string | null>(null);
  usePolling(
    async (signal) => {
      const res = await fetch(`/api/v1/jobs/${encodeURIComponent(jobId)}`, { signal });
      if (!res.ok) throw new Error(`任务详情请求失败：${res.status}`);
      const data = (await res.json()) as BatchJob;
      setJob(data);
      setError(null);
    },
    { intervalMs: 2000, deps: [jobId] },
  );
  if (error) return <p className="text-xs text-rose-400">{error}</p>;
  if (!job) return <p className="text-xs text-zinc-500">加载中…</p>;
  const active = isJobActive(job);
  return (
    <div className="space-y-3">
      <div className="flex items-center justify-between">
        <button type="button" onClick={onBack} className="text-xs text-sky-400">← 返回列表</button>
        <span className="font-mono text-xs text-zinc-400">{job.id}</span>
      </div>
      <div className="grid grid-cols-2 gap-2 text-xs text-zinc-400 sm:grid-cols-4">
        <span>类型：{job.type}</span>
        <span>分组：{job.group}</span>
        <span>状态：{JOB_STATUS_LABELS[job.status] ?? job.status}</span>
        <span>进度：{jobProgressText(job)}</span>
        <span>创建：{formatUnix(job.created_at_unix)}（{job.created_by}）</span>
        <span>耗时：{formatDurationMs(jobElapsedMs(job, Math.floor(Date.now() / 1000)))}</span>
        {active && <span className="text-amber-300">执行中，每 2s 刷新</span>}
      </div>
      <table className="w-full text-left">
        <thead>
          <tr className="text-[11px] uppercase text-zinc-500">
            <th className="px-2 py-1">节点</th>
            <th className="px-2 py-1">主机名</th>
            <th className="px-2 py-1">状态</th>
            <th className="px-2 py-1">耗时</th>
            <th className="px-2 py-1">输出 / 错误</th>
          </tr>
        </thead>
        <tbody>
          {(job.results ?? []).map((r) => <NodeRow key={r.node_id} result={r} />)}
        </tbody>
      </table>
    </div>
  );
}