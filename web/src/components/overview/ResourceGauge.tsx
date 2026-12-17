// 资源仪表盘（CPU / 内存 / 存储半环表，自 ClusterOverview 拆出，行为 100% 不变）
export function ResourceGauge({
  title,
  percent,
  subtitle,
}: {
  title: string;
  percent: number | null;
  subtitle: string;
}) {
  // percent 为 null 表示未采集（如在线节点尚无有效心跳内存采样），渲染 "—" 而非 0%。
  const unavailable = percent === null;
  const clamped = unavailable ? 0 : Math.max(0, Math.min(100, Number.isFinite(percent) ? percent : 0));
  const r = 68;
  const cx = 90;
  const cy = 86;
  const circumference = Math.PI * r;
  const dashOffset = circumference * (1 - clamped / 100);
  const strokeColor = clamped >= 90 ? "#ef4444" : clamped >= 75 ? "#f59e0b" : "#0284c7";

  return (
    <div className="flex flex-col items-center justify-center py-1">
      <div className="mb-1 text-sm font-semibold text-zinc-200">{title}</div>
      <div className="relative flex flex-col items-center">
        <svg viewBox="0 0 180 100" className="h-28 w-48 overflow-visible" aria-label={`${title} ${unavailable ? "未采集" : `${clamped.toFixed(0)}%`}`}>
          {/* Track */}
          <path
            d={`M ${cx - r} ${cy} A ${r} ${r} 0 0 1 ${cx + r} ${cy}`}
            fill="none"
            stroke="#27272a"
            strokeWidth={13}
            strokeLinecap="butt"
          />
          {/* Value arc */}
          <path
            d={`M ${cx - r} ${cy} A ${r} ${r} 0 0 1 ${cx + r} ${cy}`}
            fill="none"
            stroke={strokeColor}
            strokeWidth={13}
            strokeLinecap="butt"
            strokeDasharray={circumference}
            strokeDashoffset={dashOffset}
            className="transition-[stroke-dashoffset,stroke] duration-500 ease-out"
          />
          <text
            x={cx}
            y={cy - 10}
            textAnchor="middle"
            className="fill-zinc-100 text-2xl font-semibold tabular-nums"
          >
            {unavailable ? "—" : clamped >= 10 || clamped === 0 ? `${Math.round(clamped)}%` : `${clamped.toFixed(1)}%`}
          </text>
        </svg>
      </div>
      <div className="mt-1 text-center text-xs text-zinc-400 tabular-nums">{subtitle}</div>
    </div>
  );
}
