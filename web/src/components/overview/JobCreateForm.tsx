// JobCreateForm：任务创建表单（分组/类型/单元/操作/并发/超时 + 目标预览 + 破坏性确认）。
import { useMemo, useState } from "react";
import type { JobType, NodeRecord } from "../../types/backplane";
import { CustomSelect } from "../CustomSelect";
import { JOB_TYPES, buildJobCreateBody, groupTargetPreview, type JobCreateFormState } from "../../utils/jobs";

const OPERATIONS = [
  { value: "restart", label: "重启 restart" },
  { value: "stop", label: "停止 stop" },
  { value: "start", label: "启动 start" },
];

const MANAGERS = ["apt", "dnf", "pacman", "apk", "zypper", "brew"];

export function JobCreateForm({ groups, nodes, initialGroup, onSubmit, onCancel }: {
  groups: string[];
  nodes: NodeRecord[];
  initialGroup: string;
  onSubmit: (body: Record<string, unknown>) => Promise<void>;
  onCancel: () => void;
}) {
  const [form, setForm] = useState<JobCreateFormState>({
    type: "hardware_snapshot",
    group: groups.includes(initialGroup) ? initialGroup : groups[0] ?? "",
    unit: "",
    operation: "restart",
    manager: "apt",
    concurrency: 6,
    timeoutSec: 60,
  });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const preview = useMemo(() => groupTargetPreview(nodes, form.group), [nodes, form.group]);
  const destructive = form.type === "service_control" && (form.operation === "stop" || form.operation === "restart");

  const submit = async () => {
    setBusy(true);
    setError(null);
    try {
      await onSubmit(buildJobCreateBody(form));
    } catch (err) {
      setError((err as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <form
      className="space-y-3 rounded-xl border border-zinc-800 bg-zinc-950/60 p-4"
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      <div className="grid grid-cols-2 gap-3">
        <label className="space-y-1 text-xs text-zinc-400">
          <span>分组</span>
          <CustomSelect
            value={form.group}
            onChange={(v: string) => setForm({ ...form, group: v })}
            ariaLabel="任务分组"
            options={groups.map((g) => ({ value: g, label: g }))}
          />
        </label>
        <label className="space-y-1 text-xs text-zinc-400">
          <span>任务类型</span>
          <CustomSelect
            value={form.type}
            onChange={(v: string) => setForm({ ...form, type: v as JobType })}
            ariaLabel="任务类型"
            options={JOB_TYPES.map((t) => ({ value: t.value, label: t.label }))}
          />
        </label>
      </div>
      {form.type === "service_control" && (
        <div className="grid grid-cols-2 gap-3">
          <label className="space-y-1 text-xs text-zinc-400">
            <span>服务单元</span>
            <input
              value={form.unit}
              onChange={(e) => setForm({ ...form, unit: e.target.value })}
              placeholder="vllm.service"
              className="w-full rounded-lg border border-zinc-700 bg-zinc-950 px-2 py-1.5 text-xs text-zinc-200"
            />
          </label>
          <label className="space-y-1 text-xs text-zinc-400">
            <span>操作</span>
            <CustomSelect
              value={form.operation}
              onChange={(v: string) => setForm({ ...form, operation: v })}
              ariaLabel="服务操作"
              options={OPERATIONS}
            />
          </label>
        </div>
      )}
      {form.type === "package_check" && (
        <label className="block space-y-1 text-xs text-zinc-400">
          <span>包管理器（可选）</span>
          <CustomSelect
            value={form.manager}
            onChange={(v: string) => setForm({ ...form, manager: v })}
            ariaLabel="包管理器"
            options={MANAGERS.map((m) => ({ value: m, label: m }))}
          />
        </label>
      )}
      <div className="grid grid-cols-2 gap-3">
        <label className="space-y-1 text-xs text-zinc-400">
          <span>并发（1-16）</span>
          <input
            type="number"
            min={1}
            max={16}
            value={form.concurrency}
            onChange={(e) => setForm({ ...form, concurrency: Number(e.target.value) })}
            className="w-full rounded-lg border border-zinc-700 bg-zinc-950 px-2 py-1.5 text-xs text-zinc-200"
          />
        </label>
        <label className="space-y-1 text-xs text-zinc-400">
          <span>单节点超时（秒，5-300）</span>
          <input
            type="number"
            min={5}
            max={300}
            value={form.timeoutSec}
            onChange={(e) => setForm({ ...form, timeoutSec: Number(e.target.value) })}
            className="w-full rounded-lg border border-zinc-700 bg-zinc-950 px-2 py-1.5 text-xs text-zinc-200"
          />
        </label>
      </div>
      <p className="text-xs text-zinc-500">
        目标节点 {preview.total} 台{preview.offline > 0 ? `（离线 ${preview.offline} 台）` : ""}
        {destructive ? ` · 将对 ${preview.total} 台执行 ${form.operation} ${form.unit || "<unit>"}` : ""}
      </p>
      {destructive && (
        <p className="rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-300">
          破坏性操作：提交即对分组 {form.group} 的 {preview.total} 台节点执行 {form.operation} {form.unit || "<unit>"}（confirm=true）。
        </p>
      )}
      {error && <p className="text-xs text-rose-400">{error}</p>}
      <div className="flex justify-end gap-2">
        <button type="button" onClick={onCancel} className="bp-btn rounded-lg border border-zinc-700 px-3 py-1.5 text-xs text-zinc-300">
          取消
        </button>
        <button
          type="submit"
          disabled={busy || !form.group || (form.type === "service_control" && !form.unit)}
          className="bp-btn rounded-lg border border-sky-600 bg-sky-600/20 px-3 py-1.5 text-xs text-sky-200 disabled:opacity-50"
        >
          {busy ? "提交中…" : destructive ? "确认执行" : "创建任务"}
        </button>
      </div>
    </form>
  );
}