import clsx from "clsx";
import type { PkgSourceEntry } from "../../types/backplane";

interface PkgEntriesTableProps {
  entries: PkgSourceEntry[];
  hasSectionOrName: boolean;
}

/** Structured (parsed entries) view of a source file. */
export function PkgEntriesTable({ entries, hasSectionOrName }: PkgEntriesTableProps) {
  return (
    <div className="overflow-x-auto rounded-lg border border-zinc-800/90">
      <table className="w-full text-left text-xs">
        <thead className="border-b border-zinc-800 bg-zinc-950/70 text-[13px] text-zinc-400">
          <tr>
            <th className="px-3 py-2 font-medium">状态</th>
            {hasSectionOrName && (
              <th className="px-3 py-2 font-medium">仓库 Section / 名称</th>
            )}
            <th className="px-3 py-2 font-medium">类型</th>
            <th className="px-3 py-2 font-medium">镜像地址 (URI)</th>
            <th className="px-3 py-2 font-medium">发行版 / 仓库</th>
            <th className="px-3 py-2 font-medium">组件 / 标签</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-zinc-800/70">
          {entries.map((entry, idx) => (
            <tr
              key={`${entry.line}-${idx}`}
              className={clsx(
                "hover:bg-zinc-900/80",
                !entry.enabled && "opacity-55"
              )}
            >
              <td className="whitespace-nowrap px-3 py-2">
                {entry.enabled ? (
                  <span className="inline-flex items-center gap-1 rounded border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-0.5 text-xs text-emerald-300">
                    启用
                  </span>
                ) : (
                  <span className="inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-800 px-1.5 py-0.5 text-xs text-zinc-400">
                    禁用
                  </span>
                )}
              </td>
              {hasSectionOrName && (
                <td className="px-3 py-2">
                  {entry.section && (
                    <div className="font-mono text-[13px] font-medium text-zinc-200">
                      [{entry.section}]
                    </div>
                  )}
                  {entry.name && (
                    <div className="mt-0.5 text-xs text-zinc-400">{entry.name}</div>
                  )}
                  {!entry.section && !entry.name && (
                    <span className="text-zinc-500">-</span>
                  )}
                </td>
              )}
              <td className="whitespace-nowrap px-3 py-2 font-mono text-[13px] text-sky-300">
                {entry.types?.length ? entry.types.join(" ") : entry.format || "-"}
              </td>
              <td className="break-all px-3 py-2 font-mono text-[13px] text-zinc-200">
                {entry.uris?.length ? entry.uris.join(", ") : "-"}
                {entry.signed_by && (
                  <div className="mt-0.5 text-xs text-zinc-500">
                    key: {entry.signed_by}
                  </div>
                )}
                {entry.options && (
                  <div className="mt-0.5 text-xs text-zinc-500">
                    options: {entry.options}
                  </div>
                )}
              </td>
              <td className="px-3 py-2 font-mono text-[13px] text-zinc-300">
                {entry.suites?.length ? entry.suites.join(" ") : "-"}
              </td>
              <td className="px-3 py-2 font-mono text-[13px] text-zinc-400">
                {entry.components?.length ? entry.components.join(" ") : "-"}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}