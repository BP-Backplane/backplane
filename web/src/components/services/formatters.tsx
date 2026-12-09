/**
 * 服务视图共享排序状态与展示格式化（从 NodeServicesView 拆解，纯函数无状态）。
 */
import clsx from "clsx";
import { ArrowDown, ArrowUp, ArrowUpDown } from "lucide-react";
import type { ServiceUnit } from "../../types/backplane";
import { formatBytes } from "../../utils/thermal";

export type ServicesSubTab = "services" | "resources" | "disk" | "network";
export type ServiceFilter = "all" | "active" | "inactive" | "failed" | "enabled";
export type LogLevelFilter = "all" | "critical" | "err" | "warn" | "notice" | "info" | "debug";
export type ProcessSortKey = "cpu" | "rss" | "io" | "net" | "pid" | "command" | "unit" | "stat";
export type ServiceSortKey = "default" | "name" | "state" | "autostart" | "memory" | "io_net";
export type DiskSortKey = "name" | "size" | "read_bps" | "write_bps" | "iops" | "await" | "util";
export type ServiceDiskSortKey = "name" | "pid" | "read" | "write" | "total" | "mem";
export type ServiceNetSortKey = "name" | "conns" | "rx" | "tx" | "total";
export type PortSortKey = "proto" | "port" | "address" | "pid" | "process" | "unit";
export type NetIfaceSortKey = "name" | "rx_bps" | "tx_bps" | "rx_bytes" | "tx_bytes" | "errors";
export type SortDir = "asc" | "desc";
export type ProtoFilter = "all" | "tcp" | "udp";

export interface SortState<K extends string> {
  key: K;
  dir: SortDir;
}

export function toggleSortState<K extends string>(
  prev: SortState<K>,
  key: K,
  defaultDir: SortDir = "desc"
): SortState<K> {
  if (prev.key === key) {
    return { key, dir: prev.dir === "desc" ? "asc" : "desc" };
  }
  return { key, dir: defaultDir };
}

export function SortableTh<K extends string>({
  label,
  sortKey,
  sort,
  onSort,
  defaultDir = "desc",
  className,
}: {
  label: string;
  sortKey: K;
  sort: SortState<K>;
  onSort: (key: K, defaultDir: SortDir) => void;
  defaultDir?: SortDir;
  className?: string;
}) {
  const active = sort.key === sortKey;
  return (
    <th className={clsx("px-2.5 py-2 font-medium select-none", className)}>
      <button
        type="button"
        onClick={() => onSort(sortKey, defaultDir)}
        className={clsx(
          "inline-flex items-center gap-1 rounded px-1 py-0.5 transition-colors hover:bg-zinc-800/80 hover:text-zinc-100",
          active ? "text-sky-300" : "text-zinc-400"
        )}
      >
        <span>{label}</span>
        {active ? (
          sort.dir === "asc" ? (
            <ArrowUp className="h-3 w-3 shrink-0" />
          ) : (
            <ArrowDown className="h-3 w-3 shrink-0" />
          )
        ) : (
          <ArrowUpDown className="h-2.5 w-2.5 shrink-0 opacity-45" />
        )}
      </button>
    </th>
  );
}

export const LOG_LEVEL_FILTERS: Array<{ id: LogLevelFilter; label: string }> = [
  { id: "all", label: "全部" },
  { id: "critical", label: "严重" },
  { id: "err", label: "err" },
  { id: "warn", label: "warn" },
  { id: "notice", label: "notice" },
  { id: "info", label: "info" },
  { id: "debug", label: "debug" },
];

export function formatRate(bps?: number): string {
  if (!bps || bps <= 0) return "0 B/s";
  return `${formatBytes(bps)}/s`;
}

export function formatCPUTime(nsec?: number): string {
  if (!nsec || nsec <= 0) return "-";
  const sec = nsec / 1e9;
  if (sec < 60) return `${sec.toFixed(1)}s`;
  const mins = Math.floor(sec / 60);
  if (mins < 60) return `${mins}m ${Math.floor(sec % 60)}s`;
  const hrs = Math.floor(mins / 60);
  return `${hrs}h ${mins % 60}m`;
}

export function serviceStateBadge(u: ServiceUnit): { label: string; cls: string } {
  if (u.active_state === "failed") {
    return {
      label: `failed (${u.sub_state || "failed"})`,
      cls: "border-red-500/40 bg-red-500/15 text-red-300",
    };
  }
  if (u.active_state === "active" && u.sub_state === "running") {
    return {
      label: "running",
      cls: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300",
    };
  }
  if (u.active_state === "active") {
    return {
      label: `active (${u.sub_state || "exited"})`,
      cls: "border-sky-500/40 bg-sky-500/15 text-sky-300",
    };
  }
  if (u.active_state === "activating" || u.active_state === "reloading") {
    return {
      label: u.active_state,
      cls: "border-amber-500/40 bg-amber-500/15 text-amber-300",
    };
  }
  return {
    label: u.sub_state || u.active_state || "inactive",
    cls: "border-zinc-700 bg-zinc-800/70 text-zinc-400",
  };
}