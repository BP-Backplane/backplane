// JobCenter：任务中心弹窗（任务列表 + 创建表单 + 详情）。
import { useState } from "react";
import { X } from "lucide-react";
import type { BatchJob, NodeRecord } from "../../types/backplane";
import { useJobs } from "../../hooks/useJobs";
import { JOB_STATUS_LABELS, formatUnix, isJobActive, jobProgressText } from "../../utils/jobs";
import { JobCreateForm } from "./JobCreateForm";
import { JobDetail } from "./JobDetail";

export function JobCenter({ groups, initialGroup, nodes, onClose }: {
  groups: string[];
  initialGroup: string;
  nodes: NodeRecord[];
  onClose: () => void;
}) {
  const { jobs, loading, error, createJob, cancelJob } = useJobs();
  const [creating, setCreating] = useState(false);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);

  const submitCreate = async (body: Record<string, unknown>) => {
    setActionError(null);
    const job = await createJob(body);
    setCreating(false);
    setSelectedId(job.id);
  };

  const exportJob = (job: BatchJob, format: "json" | "csv") => {
    const url = `/api/v1/jobs/${encodeURIComponent(job.id)}/export?format=${format}`;
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = `job_${job.id}.${format}`;
    anchor.click();
  };

  if (selectedId) {
    return (
      <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
        <section role="dialog" aria-modal="true" aria-labelledby="job-detail-title" className="max-h-[90vh] w-full max-w-3xl space-y-4 overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5">
          <div className="flex items-center justify-between">
            <h3 id="job-detail-title" className="text-sm font-semibold text-zinc-100">任务详情</h3>
            <button type="button" aria-label="关闭" onClick={onClose} className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200">
              <X className="h-4 w-4" />
            </button>
          </div>
          <JobDetail jobId={selectedId} onBack={() => setSelectedId(null)} />
        </section>
      </div>
    );
  }

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <section role="dialog" aria-modal="true" aria-labelledby="job-center-title" className="max-h-[90vh] w-full max-w-3xl space-y-4 overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5">
        <div className="flex items-center justify-between">
          <h3 id="job-center-title" className="text-sm font-semibold text-zinc-100">任务中心</h3>
          <div className="flex items-center gap-2">
            <button type="button" onClick={() => setCreating(!creating)} className="bp-btn rounded-lg border border-sky-600 bg-sky-600/20 px-3 py-1.5 text-xs text-sky-200">
              {creating ? "收起表单" : "新建任务"}
            </button>
            <button type="button" aria-label="关闭" onClick={onClose} className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200">
              <X className="h-4 w-4" />
            </button>
          </div>
        </div>
        {creating && (
          <JobCreateForm
            groups={groups}
            nodes={nodes}
            initialGroup={initialGroup}
            onSubmit={submitCreate}
            onCancel={() => setCreating(false)}
          />
        )}
        {actionError && <p className="text-xs text-rose-400">{actionError}</p>}
        {error && <p className="text-xs text-rose-400">{error}</p>}
        {loading && <p className="text-xs text-zinc-500">加载中…</p>}
        {!loading && jobs.length === 0 && <p className="text-xs text-zinc-500">暂无任务</p>}
        {jobs.length > 0 && (
          <table className="w-full text-left text-xs">
            <thead>
              <tr className="text-[11px] uppercase text-zinc-500">
                <th className="px-2 py-1">任务</th>
                <th className="px-2 py-1">类型</th>
                <th className="px-2 py-1">分组</th>
                <th className="px-2 py-1">状态</th>
                <th className="px-2 py-1">进度</th>
                <th className="px-2 py-1">创建时间</th>
                <th className="px-2 py-1">操作</th>
              </tr>
            </thead>
            <tbody>
              {jobs.map((job) => (
                <tr key={job.id} className="border-t border-zinc-800">
                  <td className="px-2 py-1.5">
                    <button type="button" className="font-mono text-sky-400" onClick={() => setSelectedId(job.id)}>
                      {job.id}
                    </button>
                  </td>
                  <td className="px-2 py-1.5 text-zinc-400">{job.type}</td>
                  <td className="px-2 py-1.5 text-zinc-400">{job.group}</td>
                  <td className="px-2 py-1.5 text-zinc-300">{JOB_STATUS_LABELS[job.status] ?? job.status}</td>
                  <td className="px-2 py-1.5 text-zinc-400">{jobProgressText(job)}</td>
                  <td className="px-2 py-1.5 text-zinc-500">{formatUnix(job.created_at_unix)}</td>
                  <td className="px-2 py-1.5">
                    <div className="flex gap-2">
                      {isJobActive(job) && (
                        <button
                          type="button"
                          className="text-rose-400"
                          onClick={async () => {
                            setActionError(null);
                            try {
                              await cancelJob(job.id);
                            } catch (err) {
                              setActionError((err as Error).message);
                            }
                          }}
                        >
                          取消
                        </button>
                      )}
                      <button type="button" className="text-zinc-400" onClick={() => exportJob(job, "json")}>JSON</button>
                      <button type="button" className="text-zinc-400" onClick={() => exportJob(job, "csv")}>CSV</button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </section>
    </div>
  );
}