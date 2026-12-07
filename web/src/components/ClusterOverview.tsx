import clsx from "clsx";
import { Cpu, HardDrive, MemoryStick, Network, Server, Sparkles } from "lucide-react";
import type { NodeRecord } from "../types/backplane";
import { computeNodeHeatScore, formatBytes, formatUptime, heatToColor } from "../utils/thermal";

interface ClusterOverviewProps {
  nodes: NodeRecord[];
  onSelectNode: (nodeId: string) => void;
}

export function ClusterOverview({ nodes, onSelectNode }: ClusterOverviewProps) {
  const onlineCount = nodes.filter((n) => n.status === "online").length;
  const totalCores = nodes.reduce((sum, n) => sum + (n.host.cpu_cores || 0), 0);
  const totalMem = nodes.reduce((sum, n) => sum + (n.host.mem_total_bytes || 0), 0);
  const usedMem = nodes.reduce(
    (sum, n) => sum + (n.last_heartbeat?.mem_used_bytes ?? n.host.mem_used_bytes ?? 0),
    0
  );

  return (
    <div className="space-y-6">
      {/* KPI summary strip */}
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <StatCard
          icon={<Server className="h-4 w-4 text-zinc-400" />}
          label="集群节点"
          value={`${onlineCount} / ${nodes.length}`}
          sub={onlineCount === nodes.length ? "全部在线" : `${nodes.length - onlineCount} 离线`}
        />
        <StatCard
          icon={<Cpu className="h-4 w-4 text-zinc-400" />}
          label="总逻辑核心"
          value={`${totalCores}`}
          sub={`${nodes.filter((n) => n.host.arch === "arm64").length} 台 ARM64`}
        />
        <StatCard
          icon={<MemoryStick className="h-4 w-4 text-zinc-400" />}
          label="总内存使用"
          value={formatBytes(usedMem)}
          sub={`共 ${formatBytes(totalMem)}`}
        />
        <StatCard
          icon={<Sparkles className="h-4 w-4 text-zinc-400" />}
          label="虚拟化平台"
          value={`${nodes.filter((n) => n.host.virtualization?.platform === "pve").length} PVE`}
          sub="支持物理/虚拟同图"
        />
      </div>

      {/* Node grid */}
      <div className="grid grid-cols-1 gap-3 md:grid-cols-2 xl:grid-cols-3">
        {nodes.map((node) => {
          const isOnline = node.status === "online";
          const memTotal = node.host.mem_total_bytes || 1;
          const memUsed = node.last_heartbeat?.mem_used_bytes ?? node.host.mem_used_bytes ?? 0;
          const memPct = Math.min(100, Math.round((memUsed / memTotal) * 100));
          const heat = computeNodeHeatScore(node);
          const heatColor = isOnline ? heatToColor(heat) : "#52525b";
          const load1 = node.last_heartbeat?.load1 ?? 0;
          const dmiName = [node.host.dmi?.sys_vendor, node.host.dmi?.product_name]
            .filter(Boolean)
            .join(" ");

          return (
            <button
              key={node.id}
              type="button"
              onClick={() => onSelectNode(node.id)}
              className={clsx(
                "bp-btn group relative flex flex-col justify-between rounded-xl border bg-zinc-900/70 p-4 text-left",
                "border-zinc-800/90 hover:border-zinc-600/80 hover:bg-zinc-900"
              )}
            >
              <div>
                <div className="flex items-start justify-between gap-2">
                  <div className="min-w-0">
                    <div className="flex items-center gap-2">
                      <span
                        className="inline-block h-2 w-2 shrink-0 rounded-full"
                        style={{ backgroundColor: isOnline ? "#10b981" : "#71717a" }}
                      />
                      <span className="truncate text-sm font-semibold text-zinc-100">
                        {node.host.hostname || node.id}
                      </span>
                      <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-[10px] font-medium text-zinc-300">
                        {node.host.arch}
                      </span>
                      {node.host.virtualization?.platform === "pve" && (
                        <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-300">
                          PVE
                        </span>
                      )}
                    </div>
                    <p className="mt-1 truncate text-xs text-zinc-400">
                      {dmiName || node.host.os_pretty || node.host.os}
                    </p>
                  </div>

                  <span
                    className="shrink-0 rounded-md px-2 py-0.5 text-[11px] font-medium tabular-nums"
                    style={{
                      backgroundColor: isOnline ? `${heatColor}22` : "rgba(63,63,70,0.4)",
                      color: isOnline ? heatColor : "#a1a1aa",
                    }}
                  >
                    Load {load1.toFixed(2)}
                  </span>
                </div>

                <div className="mt-3 space-y-1.5 text-xs text-zinc-400">
                  <div className="flex items-center justify-between">
                    <span className="truncate pr-2">{node.host.cpu_model || "CPU"}</span>
                    <span className="shrink-0 tabular-nums text-zinc-300">{node.host.cpu_cores}C</span>
                  </div>

                  {/* Memory bar */}
                  <div>
                    <div className="flex items-center justify-between text-[11px]">
                      <span>内存 {formatBytes(memUsed)} / {formatBytes(memTotal)}</span>
                      <span className="tabular-nums text-zinc-300">{memPct}%</span>
                    </div>
                    <div className="mt-1 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                      <div
                        className="h-full rounded-full transition-[width] duration-300"
                        style={{
                          width: `${memPct}%`,
                          backgroundColor: heatColor,
                        }}
                      />
                    </div>
                  </div>
                </div>
              </div>

              <div className="mt-3 flex items-center justify-between border-t border-zinc-800/80 pt-2.5 text-[11px] text-zinc-400">
                <span className="flex items-center gap-1 truncate tabular-nums">
                  <Network className="h-3 w-3 shrink-0" />
                  {(node.host.primary_ips ?? []).join(", ") || "无物理 IP"}
                </span>
                <span className="flex shrink-0 items-center gap-1 tabular-nums text-zinc-500 group-hover:text-zinc-300">
                  <HardDrive className="h-3 w-3" />
                  {formatUptime(node.last_heartbeat?.uptime_sec ?? node.host.uptime_sec)}
                </span>
              </div>
            </button>
          );
        })}
      </div>
    </div>
  );
}

function StatCard({
  icon,
  label,
  value,
  sub,
}: {
  icon: React.ReactNode;
  label: string;
  value: string;
  sub: string;
}) {
  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 px-4 py-3">
      <div className="flex items-center justify-between text-xs text-zinc-400">
        <span>{label}</span>
        {icon}
      </div>
      <div className="mt-1.5 text-xl font-semibold tracking-tight text-zinc-100 tabular-nums">{value}</div>
      <div className="mt-0.5 text-[11px] text-zinc-500">{sub}</div>
    </div>
  );
}
