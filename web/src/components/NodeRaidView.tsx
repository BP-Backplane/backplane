import clsx from "clsx";
import { Disc3, HardDrive, ShieldAlert, ShieldCheck } from "lucide-react";
import type { RAIDArray } from "../types/backplane";

interface NodeRaidViewProps {
  arrays: RAIDArray[];
}

function arrayTone(state: string): { badge: string; healthy: boolean } {
  const s = state.toLowerCase();
  if (s.includes("degraded") || s.includes("fault") || s.includes("fail") || s.includes("offline")) {
    return { badge: "border-red-500/40 bg-red-500/15 text-red-300", healthy: false };
  }
  if (s.includes("recover") || s.includes("resync") || s.includes("rebuild") || s.includes("check")) {
    return { badge: "border-amber-500/40 bg-amber-500/15 text-amber-300", healthy: false };
  }
  return { badge: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300", healthy: true };
}

function memberTone(state: string): string {
  const s = state.toLowerCase();
  if (s.includes("fault") || s.includes("fail") || s.includes("removed")) {
    return "border-red-500/40 bg-red-500/15 text-red-300";
  }
  if (s.includes("rebuild") || s.includes("spare")) {
    return "border-amber-500/40 bg-amber-500/15 text-amber-300";
  }
  return "border-emerald-500/35 bg-emerald-500/10 text-emerald-300";
}

export function NodeRaidView({ arrays }: NodeRaidViewProps) {
  if (arrays.length === 0) {
    return (
      <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 py-12 text-center text-xs text-zinc-500">
        当前主机未检测到 RAID 阵列
      </div>
    );
  }

  return (
    <div className="space-y-4">
      {arrays.map((arr) => {
        const tone = arrayTone(arr.state);
        return (
          <section
            key={arr.device}
            className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4 sm:p-5"
          >
            {/* Header */}
            <div className="flex flex-wrap items-start justify-between gap-3 border-b border-zinc-800/80 pb-3">
              <div className="flex items-start gap-3">
                <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-zinc-700/80 bg-zinc-800/80 text-sky-400">
                  <Disc3 className="h-5 w-5" />
                </div>
                <div>
                  <div className="flex flex-wrap items-center gap-2">
                    <h3 className="text-sm font-semibold text-zinc-100">
                      {arr.name || arr.device}
                    </h3>
                    <span className="rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-[11px] text-zinc-300">
                      {arr.device}
                    </span>
                    <span className="rounded border border-sky-500/35 bg-sky-500/15 px-1.5 py-0.5 text-[11px] font-medium uppercase text-sky-300">
                      {arr.level}
                    </span>
                    <span className="rounded border border-zinc-700 bg-zinc-800/80 px-1.5 py-0.5 text-[10px] uppercase text-zinc-400">
                      {arr.kind}
                    </span>
                  </div>
                  <div className="mt-1 flex flex-wrap gap-x-4 gap-y-1 text-xs text-zinc-400 tabular-nums">
                    {arr.size_text && <span>容量：{arr.size_text}</span>}
                    {arr.used_text && <span>已用：{arr.used_text}</span>}
                    {arr.chunk_size && (
                      <span>
                        Chunk：{arr.chunk_size.replace(/^(\d+)K$/i, "$1.00 KiB")}
                      </span>
                    )}
                    {arr.layout && <span>布局/控制器：{arr.layout}</span>}
                    {arr.uuid && <span className="font-mono text-[11px] text-zinc-500">UUID {arr.uuid}</span>}
                  </div>
                </div>
              </div>

              <div className="flex items-center gap-2">
                <span
                  className={clsx(
                    "inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs font-medium",
                    tone.badge
                  )}
                >
                  {tone.healthy ? (
                    <ShieldCheck className="h-3.5 w-3.5" />
                  ) : (
                    <ShieldAlert className="h-3.5 w-3.5" />
                  )}
                  <span>{arr.state || "unknown"}</span>
                </span>
              </div>
            </div>

            {/* Disk count summary + optional rebuild progress */}
            <div className="mt-3 flex flex-wrap items-center gap-4 text-xs tabular-nums">
              {arr.total_disks > 0 ? (
                <span className="text-zinc-300">
                  在线盘：<strong className="text-emerald-400">{arr.active_disks}</strong> / {arr.total_disks}
                </span>
              ) : (
                <span className="text-zinc-400">
                  逻辑卷由硬件RAID管理，无法获取明细信息
                </span>
              )}
              {arr.failed_disks !== undefined && arr.failed_disks > 0 && (
                <span className="text-red-400">故障盘：{arr.failed_disks}</span>
              )}
              {arr.spare_disks !== undefined && arr.spare_disks > 0 && (
                <span className="text-amber-300">热备盘：{arr.spare_disks}</span>
              )}
              {arr.sync_action && (
                <div className="flex min-w-[220px] flex-1 items-center gap-2">
                  <span className="shrink-0 text-amber-300">
                    {arr.sync_action}: {arr.sync_progress?.toFixed(1)}%
                  </span>
                  <div className="h-1.5 flex-1 overflow-hidden rounded-full bg-zinc-800">
                    <div
                      className="h-full rounded-full bg-amber-400"
                      style={{ width: `${Math.min(100, arr.sync_progress ?? 0)}%` }}
                    />
                  </div>
                </div>
              )}
            </div>

            {/* Member disks */}
            {arr.members && arr.members.length > 0 && (() => {
              const hasRichMeta = arr.members.some((m) => m.model || m.serial || m.size_text || m.protocol);
              return (
                <div className="mt-4 overflow-x-auto rounded-lg border border-zinc-800/80 bg-zinc-950/50">
                  <table className="w-full text-left text-xs">
                    <thead>
                      <tr className="border-b border-zinc-800/80 text-[11px] text-zinc-500">
                        <th className="px-3 py-2">成员序号 / 槽位</th>
                        <th className="px-3 py-2">{hasRichMeta ? "物理硬盘" : "块设备"}</th>
                        {hasRichMeta && <th className="px-3 py-2">序列号 / 规格</th>}
                        {hasRichMeta && <th className="px-3 py-2">容量 / 温度</th>}
                        <th className="px-3 py-2">状态</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-zinc-800/50">
                      {arr.members.map((m, idx) => {
                        const slotLabel =
                          m.slot !== undefined && m.slot !== ""
                            ? /^\d+$/.test(m.slot)
                              ? `#${m.slot}`
                              : m.slot
                            : `#${idx}`;
                        return (
                          <tr key={`${m.device}-${m.serial ?? ""}-${idx}`} className="hover:bg-zinc-900/60">
                            <td className="px-3 py-2 font-mono text-zinc-400 tabular-nums whitespace-nowrap">
                              {slotLabel}
                            </td>
                            <td className="px-3 py-2 font-mono text-zinc-200">
                              <span className="inline-flex flex-wrap items-center gap-1.5">
                                <HardDrive className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
                                <span>{m.model || m.device}</span>
                                {m.model && m.device.startsWith("/dev/") && (
                                  <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 text-[10px] text-zinc-400">
                                    {m.device}
                                  </span>
                                )}
                              </span>
                            </td>
                            {hasRichMeta && (
                              <td className="px-3 py-2 text-zinc-300">
                                <div className="flex flex-wrap items-center gap-2">
                                  {m.serial ? (
                                    <span className="font-mono text-zinc-200">{m.serial}</span>
                                  ) : (
                                    <span className="text-zinc-500">-</span>
                                  )}
                                  {m.protocol && (
                                    <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 text-[10px] text-zinc-400">
                                      {m.protocol}
                                    </span>
                                  )}
                                </div>
                              </td>
                            )}
                            {hasRichMeta && (
                              <td className="px-3 py-2 text-zinc-300 tabular-nums whitespace-nowrap">
                                <span>{m.size_text || "-"}</span>
                                {m.temp_c !== undefined && m.temp_c > 0 && (
                                  <span className="ml-2 text-amber-300">{m.temp_c}°C</span>
                                )}
                                {m.power_on_hours !== undefined && m.power_on_hours > 0 && (
                                  <span className="ml-2 text-[11px] text-zinc-500">通电 {m.power_on_hours}h</span>
                                )}
                              </td>
                            )}
                            <td className="px-3 py-2">
                              <span
                                className={clsx(
                                  "inline-block rounded border px-2 py-0.5 text-[11px] font-medium",
                                  memberTone(m.state)
                                )}
                              >
                                {m.state}
                              </span>
                            </td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </div>
              );
            })()}
          </section>
        );
      })}
    </div>
  );
}
