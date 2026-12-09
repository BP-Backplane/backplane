import clsx from "clsx";

// KPI 指标卡（自 AIServicesView 拆出，行为与 Props 签名 100% 不变）
export function KpiCard({
  icon,
  label,
  value,
  sub,
  badge,
  progressPct,
  progressColor,
}: {
  icon: React.ReactNode;
  label: string;
  value: string;
  sub: string;
  badge?: { text: string; tone: "emerald" | "rose" };
  progressPct?: number;
  progressColor?: string;
}) {
  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-3.5">
      <div className="flex items-center justify-between gap-2">
        <span className="inline-flex items-center gap-1.5 text-xs text-zinc-400">
          {icon}
          {label}
        </span>
        {badge && (
          <span
            className={clsx(
              "rounded-full px-1.5 py-0.5 text-[10px] font-medium",
              badge.tone === "emerald"
                ? "bg-emerald-500/15 text-emerald-300"
                : "bg-rose-500/15 text-rose-300"
            )}
          >
            {badge.text}
          </span>
        )}
      </div>
      <div className="mt-2 text-xl font-semibold tracking-tight text-zinc-100 tabular-nums">{value}</div>
      {typeof progressPct === "number" && (
        <div className="mt-2 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
          <div
            className={clsx("h-full rounded-full transition-all", progressColor || "bg-sky-400")}
            style={{ width: `${Math.min(100, Math.max(0, progressPct))}%` }}
          />
        </div>
      )}
      <div className="mt-1.5 truncate text-[11px] tabular-nums text-zinc-400">{sub}</div>
    </div>
  );
}
