import { useCallback, useEffect, useMemo, useState } from "react";
import { Check, RefreshCw, Server } from "lucide-react";
import { toast } from "sonner";
import clsx from "clsx";
import { useConsoleRole } from "./ConsoleAuth";

interface VersionObservation {
  node_id: string;
  node_name: string;
  online: boolean;
  kind: "bios" | "bmc" | "gpu_driver";
  model: string;
  device?: string;
  version: string;
  source?: string;
  baseline: string;
  key: string;
}

const KIND_LABEL: Record<VersionObservation["kind"], string> = {
  bios: "BIOS",
  bmc: "BMC 固件",
  gpu_driver: "GPU 驱动",
};

export function VersionBaselineView() {
  const role = useConsoleRole();
  const [observations, setObservations] = useState<VersionObservation[]>([]);
  const [loading, setLoading] = useState(true);
  const [savingKey, setSavingKey] = useState<string | null>(null);

  const refresh = useCallback(async () => {
    setLoading(true);
    try {
      const response = await fetch("/api/v1/versions/inventory");
      const data = await response.json();
      if (!response.ok) throw new Error(data.error || `HTTP ${response.status}`);
      setObservations(Array.isArray(data.observations) ? data.observations : []);
    } catch (error) {
      toast.error(`读取硬件版本失败：${String(error)}`);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => { void refresh(); }, [refresh]);

  const setBaseline = async (row: VersionObservation) => {
    setSavingKey(row.key);
    try {
      const response = await fetch("/api/v1/versions/baseline", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ key: row.key, version: row.version === row.baseline ? "" : row.version }),
      });
      const data = await response.json();
      if (!response.ok) throw new Error(data.error || `HTTP ${response.status}`);
      toast.success(row.version === row.baseline ? "已取消此硬件版本基线" : "已将当前版本设为基线");
      await refresh();
    } catch (error) {
      toast.error(`更新版本基线失败：${String(error)}`);
    } finally {
      setSavingKey(null);
    }
  };

  const groups = useMemo(() => {
    const values = new Map<string, VersionObservation[]>();
    for (const row of observations) {
      const group = values.get(row.kind) ?? [];
      group.push(row);
      values.set(row.kind, group);
    }
    return values;
  }, [observations]);

  return (
    <div className="mx-auto flex w-full max-w-6xl flex-col gap-4 p-4 sm:p-6">
      <section className="rounded-xl border border-zinc-800 bg-zinc-900/60 p-4">
        <div className="flex items-center justify-between gap-3">
          <div>
            <h2 className="text-sm font-semibold text-zinc-100">固件与驱动版本</h2>
            <p className="mt-1 text-xs text-zinc-500">查看各节点 BIOS、BMC 固件和 GPU 驱动版本，并为同型号设备设定基线。</p>
          </div>
          <button type="button" disabled={loading} onClick={() => void refresh()} className="bp-btn inline-flex items-center gap-2 rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-xs text-zinc-300 disabled:opacity-50">
            <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />刷新
          </button>
        </div>
      </section>
      {(["bios", "bmc", "gpu_driver"] as const).map((kind) => {
        const rows = groups.get(kind) ?? [];
        return (
          <section key={kind} className="overflow-hidden rounded-xl border border-zinc-800 bg-zinc-900/50">
            <h3 className="border-b border-zinc-800 px-4 py-3 text-xs font-semibold text-zinc-200">{KIND_LABEL[kind]} <span className="ml-1 text-zinc-500">{rows.length}</span></h3>
            {rows.length === 0 ? <p className="px-4 py-6 text-center text-xs text-zinc-500">暂无已采集的版本信息</p> : (
              <div className="overflow-x-auto">
                <table className="w-full min-w-[700px] text-left text-xs">
                  <thead className="bg-zinc-950/70 text-[11px] text-zinc-500"><tr><th className="px-4 py-2">节点</th><th className="px-4 py-2">硬件型号</th><th className="px-4 py-2">设备</th><th className="px-4 py-2">当前版本</th><th className="px-4 py-2">版本基线</th>{role === "admin" && <th className="px-4 py-2">操作</th>}</tr></thead>
                  <tbody className="divide-y divide-zinc-800/70">
                    {rows.map((row, index) => {
                      const canSet = row.online && Boolean(row.version);
                      const canClear = Boolean(row.baseline) && row.version === row.baseline;
                      const drift = Boolean(row.baseline && row.version && row.version !== row.baseline);
                      return <tr key={`${row.node_id}:${row.key}:${row.device}:${index}`}>
                        <td className="px-4 py-2.5"><span className="flex items-center gap-2 text-zinc-200"><Server className="h-3.5 w-3.5 text-zinc-500" />{row.node_name}<span className={clsx("rounded px-1.5 py-0.5 text-[10px]", row.online ? "bg-emerald-500/10 text-emerald-400" : "bg-zinc-800 text-zinc-500")}>{row.online ? "在线" : "离线"}</span></span></td>
                        <td className="px-4 py-2.5 text-zinc-400">{row.model || "型号未上报"}</td>
                        <td className="px-4 py-2.5 font-mono text-zinc-500">{row.device || "-"}</td>
                        <td className={clsx("px-4 py-2.5 font-mono", drift ? "text-amber-300" : "text-zinc-200")}>{row.version || "未采集"}{row.source && <span className="ml-2 text-[10px] text-zinc-600">{row.source}</span>}</td>
                        <td className="px-4 py-2.5 font-mono text-zinc-400">{row.baseline || "-"}{drift && <span className="ml-2 text-[10px] text-amber-400">与基线不一致</span>}</td>
                        {role === "admin" && <td className="px-4 py-2.5">{row.key && (canSet || canClear) && <button type="button" disabled={savingKey !== null} onClick={() => void setBaseline(row)} className="inline-flex items-center gap-1.5 rounded border border-zinc-700 px-2 py-1 text-[11px] text-zinc-300 hover:border-zinc-500 disabled:opacity-40"><Check className="h-3 w-3" />{row.version === row.baseline ? "取消基线" : "设为基线"}</button>}</td>}
                      </tr>;
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </section>
        );
      })}
    </div>
  );
}
