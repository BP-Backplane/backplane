/**
 * 核心/受保护服务操作的确认弹窗（停止/禁用/重启）：确认后可执行控制命令。
 * 从 NodeServicesView 拆解，行为与样式与拆解前完全一致。
 */
import { AlertTriangle } from "lucide-react";

export interface ServiceControlConfirm {
  unit: string;
  operation: "stop" | "disable" | "restart";
  reason: string;
}

interface ServiceControlConfirmDialogProps {
  confirmAction: ServiceControlConfirm;
  onCancel: () => void;
  onConfirm: () => void;
}

export function ServiceControlConfirmDialog({
  confirmAction,
  onCancel,
  onConfirm,
}: ServiceControlConfirmDialogProps) {
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-xs">
      <div className="w-full max-w-md rounded-xl border border-zinc-700 bg-zinc-900 p-5 shadow-2xl">
        <div className="flex items-start gap-3">
          <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-amber-500/40 bg-amber-500/15 text-amber-300">
            <AlertTriangle className="h-5 w-5" />
          </div>
          <div>
            <h4 className="text-sm font-semibold text-zinc-100">
              确认执行 {confirmAction.operation} {confirmAction.unit}？
            </h4>
            <p className="mt-1.5 text-xs leading-relaxed text-zinc-400">
              {confirmAction.reason}
            </p>
          </div>
        </div>
        <div className="mt-5 flex justify-end gap-2">
          <button
            type="button"
            onClick={onCancel}
            className="bp-btn rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:border-zinc-600"
          >
            取消
          </button>
          <button
            type="button"
            onClick={onConfirm}
            className="bp-btn rounded-lg border border-amber-500/50 bg-amber-500/20 px-3 py-1.5 text-xs font-medium text-amber-200 hover:bg-amber-500/30"
          >
            确认执行
          </button>
        </div>
      </div>
    </div>
  );
}