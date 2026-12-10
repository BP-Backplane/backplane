import clsx from "clsx";
import type { ModelInventoryItem } from "../../types/backplane";

// 型号分布表（GPU / CPU 盘点，自 ClusterOverview 拆出，行为 100% 不变）
export function InventoryTable({
  title,
  icon,
  totalLabel,
  items,
  countLabel,
  emptyText,
  showVendor,
  showCores,
  accentClass,
}: {
  title: string;
  icon: React.ReactNode;
  totalLabel: string;
  items: ModelInventoryItem[];
  countLabel: string;
  emptyText: string;
  showVendor?: boolean;
  showCores?: boolean;
  accentClass: string;
}) {
  const maxCount = items.reduce((m, it) => Math.max(m, it.count), 1);

  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-3 flex items-center justify-between gap-2 border-b border-zinc-800/80 pb-2.5">
        <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
          {icon}
          <span>{title}</span>
        </div>
        <span className="text-xs font-medium tabular-nums text-zinc-400">{totalLabel}</span>
      </div>

      {items.length === 0 ? (
        <div className="py-6 text-center text-xs text-zinc-500">{emptyText}</div>
      ) : (
        <div className="overflow-x-auto">
          <table className="w-full text-left text-xs">
            <thead>
              <tr className="border-b border-zinc-800/70 text-[13px] font-medium text-zinc-500">
                <th className="pb-2 pr-3">型号</th>
                {showVendor && <th className="pb-2 pr-3">厂商</th>}
                <th className="pb-2 pr-3 text-right">节点</th>
                {showCores && <th className="pb-2 pr-3 text-right">核心</th>}
                <th className="pb-2 text-right">数量</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/50">
              {items.map((item) => {
                const barPct = Math.max(6, Math.round((item.count / maxCount) * 100));
                return (
                  <tr key={item.model} className="hover:bg-zinc-800/30">
                    <td className="py-2 pr-3">
                      <div className="font-medium text-zinc-200">{item.model}</div>
                      <div className="mt-1 h-1 w-full max-w-[180px] overflow-hidden rounded-full bg-zinc-800">
                        <div className={clsx("h-full rounded-full", accentClass)} style={{ width: `${barPct}%` }} />
                      </div>
                    </td>
                    {showVendor && (
                      <td className="py-2 pr-3 uppercase text-zinc-400">{item.vendor || "-"}</td>
                    )}
                    <td className="py-2 pr-3 text-right tabular-nums text-zinc-300">{item.nodes}</td>
                    {showCores && (
                      <td className="py-2 pr-3 text-right tabular-nums text-zinc-300">{item.cores ?? 0}</td>
                    )}
                    <td className="py-2 text-right font-semibold tabular-nums text-zinc-100">
                      {item.count > 0 ? `${item.count} ${countLabel}` : "待上报"}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}
