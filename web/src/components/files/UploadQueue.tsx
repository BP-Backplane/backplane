import { Check, X } from "lucide-react";
import { formatBytes } from "../../utils/thermal";
import type { UploadTask } from "./types";

export function UploadQueue({
  uploads,
  onAbort,
  onClearCompleted,
}: {
  uploads: UploadTask[];
  onAbort: (id: string) => void;
  onClearCompleted: () => void;
}) {
  if (uploads.length === 0) return null;
  return (
    <div className="space-y-1.5 rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-3">
      <div className="flex items-center justify-between text-xs font-medium text-zinc-300">
        <span>上传队列 ({uploads.filter((u) => u.status === "uploading").length} 进行中)</span>
        <button
          type="button"
          onClick={onClearCompleted}
          className="text-[13px] text-zinc-400 hover:text-zinc-200"
        >
          清除已完成
        </button>
      </div>
      {uploads.map((u) => {
        const pct = u.size > 0 ? Math.min(100, Math.round((u.loaded * 100) / u.size)) : u.status === "done" ? 100 : 0;
        return (
          <div key={u.id} className="rounded-lg border border-zinc-800 bg-zinc-950/70 px-3 py-2 text-xs">
            <div className="flex items-center justify-between gap-2">
              <span className="truncate font-mono text-zinc-200">{u.destPath}</span>
              <div className="flex shrink-0 items-center gap-2 tabular-nums">
                {u.status === "uploading" ? (
                  <>
                    <span className="text-sky-300">
                      {formatBytes(u.loaded)} / {formatBytes(u.size)} ({pct}%) · {formatBytes(u.speedBps)}/s
                    </span>
                    <button
                      type="button"
                      onClick={() => onAbort(u.id)}
                      className="text-zinc-500 hover:text-rose-400"
                      title="取消上传"
                    >
                      <X className="h-3.5 w-3.5" />
                    </button>
                  </>
                ) : u.status === "done" ? (
                  <span className="inline-flex items-center gap-1 text-emerald-400">
                    <Check className="h-3.5 w-3.5" />
                    已完成 ({formatBytes(u.size)})
                  </span>
                ) : (
                  <span className="text-rose-400">{u.error || "失败"}</span>
                )}
              </div>
            </div>
            {u.status === "uploading" && (
              <div className="mt-1.5 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                <div
                  className="h-full rounded-full bg-sky-400 transition-all"
                  style={{ width: `${pct}%` }}
                />
              </div>
            )}
          </div>
        );
      })}
    </div>
  );
}