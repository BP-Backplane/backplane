import { clsx } from "clsx";
import { toast } from "sonner";
import { Copy, Terminal, X } from "lucide-react";
import { copyTextToClipboard } from "../../utils/thermal";
import type { CommandLogState } from "./types";

interface CmdLogPanelProps {
  cmdLog: CommandLogState;
  onClose: () => void;
}

/** Bottom command output log panel (mirror apply / pkg update / file save). */
export function CmdLogPanel({ cmdLog, onClose }: CmdLogPanelProps) {
  return (
    <section className="space-y-2 rounded-xl border border-zinc-800/90 bg-zinc-950 p-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2 text-xs font-semibold">
          <Terminal className={clsx("h-4 w-4", cmdLog.ok ? "text-emerald-400" : "text-red-400")} />
          <span className={cmdLog.ok ? "text-emerald-300" : "text-red-300"}>{cmdLog.title}</span>
          {cmdLog.durationMs !== undefined && (
            <span className="rounded bg-zinc-900 px-1.5 py-0.5 font-mono text-xs tabular-nums text-zinc-400">
              {(cmdLog.durationMs / 1000).toFixed(1)}s
            </span>
          )}
        </div>
        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={async () => {
              const ok = await copyTextToClipboard(cmdLog.text);
              if (ok) toast.success("已复制命令输出");
            }}
            className="inline-flex items-center gap-1 rounded border border-zinc-800 px-2 py-1 text-[13px] text-zinc-400 hover:text-zinc-200"
          >
            <Copy className="h-3 w-3" />
            复制
          </button>
          <button
            type="button"
            onClick={onClose}
            className="rounded p-1 text-zinc-500 hover:text-zinc-200"
            title="关闭日志"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      </div>
      <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-words rounded-lg border border-zinc-800/80 bg-black/50 p-3 font-mono text-[13px] leading-relaxed text-zinc-300">
        {cmdLog.text || "(无输出)"}
      </pre>
    </section>
  );
}