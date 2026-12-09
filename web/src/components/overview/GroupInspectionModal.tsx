import { useState } from "react";
import { X } from "lucide-react";
import { CustomSelect } from "../CustomSelect";
import { NodeOperationResults, useNodeOperation } from "./NodeOperationResults";

const CHECKS = [
  { value: "services", label: "系统服务" },
  { value: "disks", label: "磁盘与 S.M.A.R.T." },
  { value: "kernel", label: "内核错误日志" },
];

export function GroupInspectionModal({ groups, initialGroup, onClose }: {
  groups: string[];
  initialGroup: string;
  onClose: () => void;
}) {
  const [group, setGroup] = useState(groups.includes(initialGroup) ? initialGroup : groups[0] ?? "");
  const [check, setCheck] = useState(CHECKS[0].value);
  const operation = useNodeOperation();
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <section role="dialog" aria-modal="true" aria-labelledby="inspection-title" className="max-h-[90vh] w-full max-w-xl space-y-4 overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5">
        <div className="flex items-center justify-between">
          <h3 id="inspection-title" className="text-sm font-semibold text-zinc-100">分组巡检</h3>
          <button type="button" aria-label="关闭" onClick={onClose} className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200">
            <X className="h-4 w-4" />
          </button>
        </div>
        <div className="grid grid-cols-2 gap-2">
          <CustomSelect value={group} onChange={setGroup} options={groups.map((name) => ({ value: name, label: name }))} ariaLabel="巡检分组" />
          <CustomSelect value={check} onChange={setCheck} options={CHECKS} ariaLabel="巡检项目" />
        </div>
        <NodeOperationResults {...operation} />
        <div className="flex justify-end">
          {operation.running ? (
            <button type="button" onClick={operation.cancel} className="bp-btn rounded-lg border border-zinc-700 px-3 py-1.5 text-xs text-zinc-300">停止等待</button>
          ) : (
            <button type="button" onClick={() => void operation.run("/api/v1/inspections", { group, check })} disabled={!group} className="bp-btn rounded-lg bg-sky-600 px-3 py-1.5 text-xs text-white disabled:opacity-50">开始巡检</button>
          )}
        </div>
      </section>
    </div>
  );
}
