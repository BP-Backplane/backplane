import clsx from "clsx";
import { ArrowDown, ArrowUp, ArrowUpDown } from "lucide-react";
import type { FileSortDir, FileSortKey } from "../../utils/fileSort";

export function SortableHeader({
  label,
  colKey,
  activeKey,
  dir,
  onSort,
  className,
}: {
  label: string;
  colKey: FileSortKey;
  activeKey: FileSortKey;
  dir: FileSortDir;
  onSort: (key: FileSortKey) => void;
  className?: string;
}) {
  const active = activeKey === colKey;
  return (
    <th className={clsx("font-medium", className)}>
      <button
        type="button"
        onClick={() => onSort(colKey)}
        className={clsx(
          "inline-flex items-center gap-1 rounded px-1 py-0.5 transition-colors select-none",
          active ? "text-sky-300" : "text-zinc-400 hover:bg-zinc-800/70 hover:text-zinc-200"
        )}
      >
        <span>{label}</span>
        {active ? (
          dir === "asc" ? (
            <ArrowUp className="h-3 w-3 text-sky-400" />
          ) : (
            <ArrowDown className="h-3 w-3 text-sky-400" />
          )
        ) : (
          <ArrowUpDown className="h-3 w-3 text-zinc-600" />
        )}
      </button>
    </th>
  );
}