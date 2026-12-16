import clsx from "clsx";

// ---------------------------------------------------------------------------
// 加载骨架屏原语：用于视图首次加载（data 为 null/空且 loading 为 true）时
// 以固定尺寸占位，避免「转圈小面板 → 大面板」切换引起布局跳动（CLS）。
//
// 设计约束：
// - 统一 zinc-900/950 + zinc-800 边框的暗色主题；
// - 每个骨架块都有显式高度类（h-*），容器总高固定，切换真实内容不位移；
// - Tailwind animate-pulse 呼吸动效，纯 CSS 无 JS 定时器。
// ---------------------------------------------------------------------------

/** 单个矩形占位块；className 传尺寸类（如 h-4 w-24 / h-32），高度必须显式指定。 */
export function SkeletonBlock({ className }: { className?: string }) {
  return <div aria-hidden className={clsx("animate-pulse rounded-md bg-zinc-800", className)} />;
}

/** KPI/统计卡片骨架：模拟 icon 行 + 大数字 + 副文案三行结构。 */
export function SkeletonStatCard({ className }: { className?: string }) {
  return (
    <div className={clsx("rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-3.5", className)}>
      <SkeletonBlock className="h-4 w-1/2" />
      <SkeletonBlock className="mt-2.5 h-7 w-2/5" />
      <SkeletonBlock className="mt-2 h-3.5 w-4/5" />
    </div>
  );
}

/** 卡片网格骨架：colsClass 传响应式 grid 类（如 sm:grid-cols-3），rows 为占位卡数。 */
export function CardGridSkeleton({
  colsClass = "sm:grid-cols-3",
  rows = 4,
  cardClassName,
}: {
  colsClass?: string;
  rows?: number;
  /** 单卡骨架附加类（如固定高度 h-24），默认约 88px 高。 */
  cardClassName?: string;
}) {
  return (
    <div className={clsx("grid grid-cols-1 gap-3", colsClass)}>
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className={clsx("rounded-lg border border-zinc-800 bg-zinc-950 p-3", cardClassName)}>
          <div className="flex items-center justify-between gap-2">
            <SkeletonBlock className="h-4 w-2/5" />
            <SkeletonBlock className="h-5 w-14 rounded-full" />
          </div>
          <SkeletonBlock className="mt-2.5 h-3.5 w-4/5" />
          <SkeletonBlock className="mt-1.5 h-3.5 w-3/5" />
        </div>
      ))}
    </div>
  );
}

/** 表格骨架：表头 + rows 行等宽列占位，外层容器自带圆角边框与固定行高。 */
export function TableSkeleton({ rows = 6, cols = 6 }: { rows?: number; cols?: number }) {
  // 列宽近似表：首列略宽、末列略窄，营造真实表格密度感
  const widths = ["w-1/4", "w-1/5", "w-1/6", "w-1/6", "w-1/5", "w-1/6"];
  return (
    <div className="max-h-[30rem] overflow-hidden rounded-lg border border-zinc-800">
      <div className="flex items-center gap-2.5 border-b border-zinc-800 bg-zinc-950 px-2.5 py-2">
        {Array.from({ length: cols }, (_, c) => (
          <SkeletonBlock key={c} className={clsx("h-3.5", widths[c % widths.length])} />
        ))}
      </div>
      {Array.from({ length: rows }, (_, r) => (
        <div key={r} className="flex items-center gap-2.5 border-b border-zinc-800/60 px-2.5 py-2 last:border-b-0">
          {Array.from({ length: cols }, (_, c) => (
            <SkeletonBlock key={c} className={clsx("h-3.5", widths[c % widths.length])} />
          ))}
        </div>
      ))}
    </div>
  );
}

/** 图表/拓扑画布骨架：固定高度点阵背景 + 模拟折线走势的斜条块。 */
export function ChartSkeleton({
  className,
  heightClass = "h-80",
}: {
  className?: string;
  heightClass?: string;
}) {
  const bars = [
    "w-1/2 h-24 rotate-3",
    "w-2/5 h-16 -rotate-6",
    "w-1/2 h-28 rotate-2",
    "w-1/3 h-14 -rotate-3",
    "w-1/2 h-20 rotate-1",
  ];
  return (
    <div
      className={clsx(
        "relative overflow-hidden rounded-lg border border-zinc-800 bg-zinc-950",
        heightClass,
        className
      )}
      style={{
        backgroundImage: "radial-gradient(rgba(161, 161, 170, 0.10) 1px, transparent 1px)",
        backgroundSize: "20px 20px",
      }}
      aria-hidden
    >
      <div className="flex h-full items-end justify-around px-6 pb-6">
        {bars.map((b, i) => (
          <SkeletonBlock key={i} className={clsx("animate-pulse bg-zinc-800/80", b)} />
        ))}
      </div>
    </div>
  );
}

/** 通用整面板加载占位：固定高度（默认约 200px），带居中呼吸条。 */
export function PanelSkeleton({ className, heightClass = "min-h-[200px]" }: { className?: string; heightClass?: string }) {
  return (
    <div
      className={clsx(
        "flex items-center justify-center rounded-xl border border-zinc-800/80 bg-zinc-900/50 px-6",
        heightClass,
        className
      )}
    >
      <SkeletonBlock className="h-4 w-48 rounded-full" />
    </div>
  );
}