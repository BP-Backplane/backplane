import { Copy, X } from "lucide-react";

/** 远程内核硬件诊断日志弹窗 */
export function DiagLogModal({
  hostname,
  diagLog,
  onClose,
}: {
  hostname: string;
  diagLog: string;
  onClose: () => void;
}) {
  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4"
      onClick={onClose}
    >
      <div
        className="bp-modal w-full max-w-3xl rounded-xl border border-zinc-800 bg-zinc-900 p-5 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="flex items-center justify-between border-b border-zinc-800 pb-3">
          <h3 className="text-sm font-semibold text-zinc-100">
            远程内核硬件诊断日志 · {hostname}
          </h3>
          <button
            type="button"
            onClick={onClose}
            className="bp-btn rounded p-1 text-zinc-400 hover:bg-zinc-800"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
        <pre className="mt-3 max-h-96 overflow-auto rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-[13px] text-amber-200/90">
          {diagLog || "无异常日志"}
        </pre>
      </div>
    </div>
  );
}

/** 硬件蓝图适配 Issue 模板弹窗（已脱敏，可一键复制） */
export function IssueModal({
  markdown,
  onCopy,
  onClose,
}: {
  markdown: string;
  onCopy: () => void;
  onClose: () => void;
}) {
  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4"
      onClick={onClose}
    >
      <div
        className="bp-modal w-full max-w-2xl rounded-xl border border-zinc-800 bg-zinc-900 p-5 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-zinc-100">
            硬件蓝图适配 Issue 模板（已自动脱敏）
          </h3>
          <button
            type="button"
            onClick={onClose}
            className="bp-btn rounded p-1 text-zinc-400 hover:bg-zinc-800"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
        <pre className="mt-3 max-h-80 overflow-auto rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-xs text-zinc-300">
          {markdown}
        </pre>
        <div className="mt-4 flex justify-end gap-2">
          <button
            type="button"
            onClick={onCopy}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-blue-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-blue-500"
          >
            <Copy className="h-3.5 w-3.5" />
            复制到剪贴板
          </button>
        </div>
      </div>
    </div>
  );
}