import { useMemo, useState } from "react";
import clsx from "clsx";
import { ArrowDown, ArrowUp } from "lucide-react";
import type { AIServiceRecord } from "../../types/backplane";
import {
  COMPARE_METRICS,
  buildCompareSnapshots,
  compareBestWorst,
  formatCompareValue,
  selectionGuidance,
  serviceCompareKey,
  sortCompareSnapshots,
  type CompareSortKey,
} from "../../utils/aiCompare";

// ===========================================================================
// F-05：AI 推理服务并排对比面板。传入筛选后的服务列表与选中的服务 key
// （serviceCompareKey），内部按当前排序指标标注最优/最差值；缺失显示 —，
// 估算值（如 TPOT 近似）显示 ~ 并带"估算"徽标。
// ===========================================================================

interface AIComparePanelProps {
  services: AIServiceRecord[];
  selectedKeys: string[];
}

export function AIComparePanel({ services, selectedKeys }: AIComparePanelProps) {
  const selected = useMemo(
    () => services.filter((s) => selectedKeys.includes(serviceCompareKey(s))),
    [services, selectedKeys]
  );
  const guidance = selectionGuidance(selected.length);
  const snapshots = useMemo(() => {
    if (selected.length < 2) return [];
    try {
      return buildCompareSnapshots(selected);
    } catch {
      // 越界（如 >6）时由 guidance 负责提示
      return [];
    }
  }, [selected]);
  const [sort, setSort] = useState<{ key: CompareSortKey; dir: "asc" | "desc" }>({
    key: "name",
    dir: "asc",
  });
  const sorted = useMemo(() => sortCompareSnapshots(snapshots, sort), [snapshots, sort]);
  const highlight = useMemo(() => {
    if (sort.key === "name") return null;
    const def = COMPARE_METRICS.find((m) => m.key === sort.key);
    if (!def || def.direction === "neutral") return null;
    return compareBestWorst(snapshots, sort.key);
  }, [snapshots, sort]);

  const toggleSort = (key: CompareSortKey) => {
    setSort((prev) => (prev.key === key ? { key, dir: prev.dir === "asc" ? "desc" : "asc" } : { key, dir: "asc" }));
  };

  if (guidance) {
    return (
      <div
        data-testid="compare-guidance"
        className="rounded-xl border border-dashed border-amber-500/40 bg-amber-500/5 px-4 py-3 text-xs leading-relaxed text-amber-300"
      >
        {guidance}
      </div>
    );
  }

  return (
    <div
      data-testid="compare-panel"
      className="overflow-x-auto rounded-xl border border-zinc-800/90 bg-zinc-900/60"
    >
      <div className="flex items-center justify-between border-b border-zinc-800/80 px-4 py-2">
        <h3 className="text-sm font-semibold text-zinc-100">AI 服务并排对比</h3>
        <span className="text-xs tabular-nums text-zinc-500">{selected.length} 个服务</span>
      </div>
      <table className="w-full min-w-max text-xs tabular-nums">
        <thead>
          <tr className="border-b border-zinc-800/80 text-left text-zinc-400">
            <th className="px-4 py-2 font-medium">
              <SortButton label="服务" active={sort.key === "name"} dir={sort.dir} onClick={() => toggleSort("name")} />
            </th>
            <th className="px-3 py-2 font-medium">模型</th>
            <th className="px-3 py-2 font-medium">节点</th>
            {COMPARE_METRICS.map((m) => (
              <th key={m.key} className="px-3 py-2 font-medium">
                <SortButton
                  label={m.unit ? `${m.label} (${m.unit})` : m.label}
                  active={sort.key === m.key}
                  dir={sort.dir}
                  onClick={() => toggleSort(m.key)}
                />
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {sorted.map((snap) => (
            <tr key={snap.serviceKey} className="border-b border-zinc-800/50 last:border-b-0">
              <td className="px-4 py-2 font-medium text-zinc-200">{snap.name}</td>
              <td className="px-3 py-2 font-mono text-zinc-300">{snap.model ?? "—"}</td>
              <td className="px-3 py-2 text-zinc-300">{snap.node ?? "—"}</td>
              {COMPARE_METRICS.map((m) => {
                const f = formatCompareValue(snap, m.key);
                const isBest = highlight?.bestKey === snap.serviceKey;
                const isWorst = highlight?.worstKey === snap.serviceKey;
                return (
                  <td
                    key={m.key}
                    className={clsx(
                      "px-3 py-2",
                      isBest && "bg-emerald-500/10 font-semibold text-emerald-300",
                      isWorst && "bg-rose-500/10 font-semibold text-rose-300"
                    )}
                  >
                    <span title={f.estimated ? "估算值" : undefined}>{f.text}</span>
                    {f.estimated && (
                      <span className="ml-1 rounded border border-amber-500/40 bg-amber-500/10 px-1 py-px text-[10px] text-amber-300">
                        估算
                      </span>
                    )}
                  </td>
                );
              })}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function SortButton({
  label,
  active,
  dir,
  onClick,
}: {
  label: string;
  active: boolean;
  dir: "asc" | "desc";
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={clsx(
        "inline-flex items-center gap-1 rounded px-1 py-0.5 text-xs font-medium transition-colors hover:text-sky-300",
        active ? "text-sky-300" : "text-zinc-400"
      )}
    >
      {label}
      {active && (dir === "asc" ? <ArrowUp className="h-3 w-3" /> : <ArrowDown className="h-3 w-3" />)}
    </button>
  );
}