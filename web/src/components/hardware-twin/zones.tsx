import clsx from "clsx";
import type { PCBZone } from "../../utils/layout";

/** PCB 分区边框（主板 / GPU 基板 / IO 提升卡 / 虚拟化） */
export function ZoneFrame({ zone }: { zone: PCBZone }) {
  const toneClass =
    zone.tone === "baseboard"
      ? "border-emerald-500/25 bg-emerald-950/15"
      : zone.tone === "virt"
        ? "border-teal-500/20 bg-teal-950/10"
        : "border-zinc-800/80 bg-zinc-900/25";

  return (
    <div
      style={{ left: zone.x, top: zone.y, width: zone.w, height: zone.h }}
      className={clsx("pointer-events-none absolute rounded-xl border", toneClass)}
    />
  );
}

/** PCB 分区标题徽标（渲染在连线之上，避免线穿过文字） */
export function ZoneBadge({ zone }: { zone: PCBZone }) {
  const badgeClass =
    zone.tone === "baseboard"
      ? "border-emerald-500/35 bg-zinc-950/95 text-emerald-400"
      : zone.tone === "virt"
        ? "border-teal-500/30 bg-zinc-950/95 text-teal-400"
        : "border-zinc-800 bg-zinc-950/95 text-zinc-400";

  return (
    <div
      style={{ left: zone.x + 12, top: zone.y - 9 }}
      className={clsx(
        "pointer-events-none absolute rounded border px-2 py-0.5 text-xs font-medium tracking-wide",
        badgeClass
      )}
    >
      {zone.label}
    </div>
  );
}

/** 图例条目（色块 + 文字） */
export function LegendItem({
  color,
  label,
  dashed = false,
}: {
  color: string;
  label: string;
  dashed?: boolean;
}) {
  return (
    <span className="inline-flex items-center gap-1.5">
      <svg width="18" height="6" className="shrink-0">
        <line
          x1="0"
          y1="3"
          x2="18"
          y2="3"
          stroke={color}
          strokeWidth="2"
          strokeDasharray={dashed ? "4 2" : undefined}
        />
      </svg>
      <span>{label}</span>
    </span>
  );
}

/** 底部信息面板卡片（标题 + 图标 + 内容区） */
export function PanelCard({
  title,
  icon,
  children,
}: {
  title: string;
  icon: React.ReactNode;
  children: React.ReactNode;
}) {
  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-2.5 flex items-center justify-between">
        <h4 className="text-xs font-semibold text-zinc-200">{title}</h4>
        {icon}
      </div>
      {children}
    </div>
  );
}