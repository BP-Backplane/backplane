import clsx from "clsx";
import { ArrowUp, ChevronRight, Eye, EyeOff, Search } from "lucide-react";

export function PathBar({
  canGoUp,
  loading,
  onGoUp,
  pathInput,
  onPathChange,
  onSubmitPath,
  filterText,
  onFilterChange,
  showHidden,
  onToggleHidden,
}: {
  canGoUp: boolean;
  loading: boolean;
  onGoUp: () => void;
  pathInput: string;
  onPathChange: (val: string) => void;
  onSubmitPath: () => void;
  filterText: string;
  onFilterChange: (val: string) => void;
  showHidden: boolean;
  onToggleHidden: () => void;
}) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-zinc-800/80 bg-zinc-900/50 px-3 py-2">
      <div className="flex min-w-0 flex-1 items-center gap-1.5">
        <button
          type="button"
          disabled={!canGoUp || loading}
          onClick={onGoUp}
          title="返回上一级"
          className="bp-btn inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-md border border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-zinc-700 disabled:opacity-35"
        >
          <ArrowUp className="h-3.5 w-3.5" />
        </button>

        <form
          onSubmit={(e) => {
            e.preventDefault();
            onSubmitPath();
          }}
          className="flex min-w-[200px] flex-1 items-center gap-1.5"
        >
          <input
            type="text"
            value={pathInput}
            onChange={(e) => onPathChange(e.target.value)}
            placeholder="输入绝对路径并回车..."
            className="w-full rounded-md border border-zinc-800 bg-zinc-950 px-2.5 py-1 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-sky-500/50"
          />
        </form>
      </div>

      <div className="flex items-center gap-2">
        <div className="relative w-44 sm:w-52">
          <Search className="pointer-events-none absolute left-2 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
          <input
            type="text"
            value={filterText}
            onChange={(e) => onFilterChange(e.target.value)}
            placeholder="过滤当前目录..."
            className="w-full rounded-md border border-zinc-800 bg-zinc-950 py-1 pl-7 pr-2 text-xs text-zinc-200 placeholder-zinc-500 outline-none focus:border-sky-500/50"
          />
        </div>
        <button
          type="button"
          onClick={onToggleHidden}
          className={clsx(
            "inline-flex items-center gap-1 rounded-md border px-2 py-1 text-[13px]",
            showHidden
              ? "border-sky-500/35 bg-sky-500/10 text-sky-300"
              : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
          )}
          title="显示/隐藏以 . 开头的隐藏文件"
        >
          {showHidden ? <Eye className="h-3 w-3" /> : <EyeOff className="h-3 w-3" />}
          隐藏文件
        </button>
      </div>
    </div>
  );
}

export function Breadcrumbs({
  crumbs,
  onNavigate,
}: {
  crumbs: Array<{ label: string; path: string }>;
  onNavigate: (path: string) => void;
}) {
  if (crumbs.length === 0) return null;
  return (
    <div className="flex flex-wrap items-center gap-0.5 px-1 text-xs">
      {crumbs.map((b, idx) => (
        <span key={b.path} className="inline-flex items-center gap-0.5">
          {idx > 0 && <ChevronRight className="h-3.5 w-3.5 text-zinc-600" />}
          <button
            type="button"
            onClick={() => onNavigate(b.path)}
            className={clsx(
              "rounded px-1.5 py-0.5 font-mono transition-colors",
              idx === crumbs.length - 1
                ? "bg-zinc-800 text-zinc-100"
                : "text-zinc-400 hover:bg-zinc-800/70 hover:text-zinc-200"
            )}
          >
            {b.label}
          </button>
        </span>
      ))}
    </div>
  );
}