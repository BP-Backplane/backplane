import { Loader2 } from "lucide-react";
import type { FileEntry } from "../../types/backplane";

export function ConfirmDeleteModal({
  entry,
  busy,
  onCancel,
  onConfirm,
}: {
  entry: FileEntry;
  busy: boolean;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="w-full max-w-md rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
        <h3 className="text-sm font-semibold text-zinc-100">确认删除</h3>
        <p className="mt-2 text-xs leading-relaxed text-zinc-400">
          确定要永久删除{entry.is_dir ? "目录及其全部内容" : "文件"}：
        </p>
        <p className="mt-1.5 break-all rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-rose-300">
          {entry.path}
        </p>
        <div className="mt-5 flex justify-end gap-2">
          <button
            type="button"
            disabled={busy}
            onClick={onCancel}
            className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
          >
            取消
          </button>
          <button
            type="button"
            disabled={busy}
            onClick={onConfirm}
            className="inline-flex items-center gap-1.5 rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-50"
          >
            {busy && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            确认删除
          </button>
        </div>
      </div>
    </div>
  );
}