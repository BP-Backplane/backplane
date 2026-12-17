import type { DmesgEntry } from "../types/backplane";

// ---------------------------------------------------------------------------
// Cross-platform kernel/system log helpers (T-KLOG task 12).
//
// Backend `source` contract (frozen in pkg/protocol + internal/agent):
//   Linux  : "dmesg" | "journal-k" (legacy agents may emit "" -> treated as dmesg)
//   macOS  : "macos-log"
//   Windows: "windows-eventlog"
// ---------------------------------------------------------------------------

export type KernelLogFamily = "linux" | "darwin" | "windows";

/** Normalized canonical severity bucket. "all"/"unknown" never come out of this. */
export type CanonicalLevel = "critical" | "err" | "warn" | "notice" | "info" | "debug";

/** UI filter ids (kept compatible with the original NodeKernelLogsView filter set). */
export type LevelFilterId = "all" | "critical" | "err" | "warn" | "notice" | "info" | "debug";

export const LEVEL_FILTERS: Array<{ id: LevelFilterId; label: string }> = [
  { id: "all", label: "全部" },
  { id: "critical", label: "严重 (emerg/crit)" },
  { id: "err", label: "err" },
  { id: "warn", label: "warn" },
  { id: "notice", label: "notice" },
  { id: "info", label: "info" },
  { id: "debug", label: "debug" },
];

/**
 * Detect the kernel-log family from the node's reported OS string.
 * Tolerant: matches common values ("linux", "darwin", "macos", "windows",
 * "Microsoft Windows 11 Pro", ...) with priority on source-prefix hints.
 */
export function detectKernelLogFamily(osRaw?: string | null): KernelLogFamily | "unknown" {
  // The agent reports runtime.GOOS ("linux"/"darwin"/"windows"); distro-name
  // fallbacks below only cover hand-crafted or proxied OS strings.
  const s = (osRaw ?? "").toLowerCase().trim();
  if (!s) return "unknown";
  if (s === "linux" || s === "darwin" || s === "windows") {
    return s as KernelLogFamily;
  }
  // Note: no bare "win" hint — "darwin" contains "win"; "windows" is already
  // matched above and no linux distro name needs a "win" hint.
  if (s.includes("windows") || s.includes("winnt")) return "windows";
  if (s.includes("mac") || s.includes("darwin") || s.includes("osx")) return "darwin";
  if (
    s.includes("linux") ||
    s.includes("ubuntu") ||
    s.includes("debian") ||
    s.includes("centos") ||
    s.includes("fedora") ||
    s.includes("suse") ||
    s.includes("alpine") ||
    s.includes("arch") ||
    s.includes("android") ||
    s.includes("chrome")
  )
    return "linux";
  return "unknown";
}

/**
 * Resolve the source string of a single log entry into a family.
 * Handles legacy empty/unknown sources via a `defaultFamily` fallback.
 */
export function resolveEntrySourceFamily(
  entry: Pick<DmesgEntry, "source">,
  defaultFamily: KernelLogFamily
): KernelLogFamily {
  const src = (entry.source ?? "").toLowerCase().trim();
  if (src === "dmesg" || src === "journal-k" || src === "journal" || src === "kmsg") return "linux";
  if (src === "macos-log" || src.startsWith("macos") || src === "unified-log") return "darwin";
  if (src === "windows-eventlog" || src.startsWith("windows") || src === "eventlog") return "windows";
  return defaultFamily;
}

/** Human-readable platform origin description for the header banner. */
export function platformOriginLabel(
  family: KernelLogFamily,
  entry?: Pick<DmesgEntry, "source">,
  defaultFamily?: KernelLogFamily
): string {
  if (!entry) {
    if (family === "windows") return "当前展示 System 事件日志中的内核与核心硬件/驱动事件";
    if (family === "darwin") return "来源：macOS Unified Kernel Log（log stream 内核子系统）";
    return "来源：dmesg / journalctl -k";
  }
  const s = (entry.source ?? "").toLowerCase().trim();
  const resolved = resolveEntrySourceFamily(entry, defaultFamily ?? family);
  if (resolved === "windows") return "当前展示 System 事件日志中的内核与核心硬件/驱动事件";
  if (resolved === "darwin") return "来源：macOS Unified Kernel Log（log stream 内核子系统）";
  if (s === "journal-k" || s === "journal") return "来源：journalctl -k（dmesg 不可用时的回退）";
  if (s === "kmsg") return "来源：/dev/kmsg";
  return "来源：dmesg（dmesg -T -x）";
}

/**
 * Map any backend/legacy level spelling to a canonical bucket.
 * Covers syslog (emerg..debug), Windows LevelDisplayName (error/warning/
 * information/verbose/critical), macOS (fault/default), and numeric levels.
 * Unknown/missing levels map to "info" so they stay visible under the
 * "info" filter (nothing silently disappears from the "all" view).
 */
export function canonicalizeLevel(levelRaw?: string | null): CanonicalLevel {
  const l = (levelRaw ?? "").toLowerCase().trim();
  if (!l) return "info";
  switch (l) {
    // critical bucket (emerg / alert / crit / critical / emergency)
    case "emerg":
    case "emergency":
    case "alert":
    case "crit":
    case "critical":
    case "fault":
    case "1":
      return "critical";
    // err bucket (incl. numeric 1, Windows "error", "audit failure")
    case "err":
    case "error":
    case "audit failure":
    case "2":
      return "err";
    case "warn":
    case "warning":
    case "3":
      return "warn";
    case "notice":
    case "default":
      return "notice";
    case "info":
    case "information":
    case "successaudit":
    case "informational":
    case "4":
      return "info";
    case "debug":
    case "verbose":
    case "5":
      return "debug";
    default:
      // Unrecognized spellings fall into the info bucket so they stay visible
      // under the "info" filter and counts never under-report.
      return "info";
  }
}

/** Badge short label for rendering (uppercase-ish, compact). */
export function levelBadgeText(levelRaw?: string | null): string {
  const l = (levelRaw ?? "").toLowerCase().trim();
  return l === "" ? "info" : l;
}

/** Tailwind tone classes for a level badge. */
export function levelBadgeTone(levelRaw?: string | null): string {
  switch (canonicalizeLevel(levelRaw)) {
    case "critical":
      return "border-rose-500/40 bg-rose-500/20 text-rose-300";
    case "err":
      return "border-red-500/40 bg-red-500/15 text-red-300";
    case "warn":
      return "border-amber-500/40 bg-amber-500/15 text-amber-300";
    case "notice":
      return "border-cyan-500/35 bg-cyan-500/10 text-cyan-300";
    case "debug":
      return "border-zinc-700 bg-zinc-800/60 text-zinc-400";
    default:
      return "border-sky-500/30 bg-sky-500/10 text-sky-300";
  }
}

export type LevelCounts = Record<LevelFilterId, number>;

/** Counts entries per filter bucket (all = total). Uses canonical levels. */
export function countByLevel(entries: DmesgEntry[]): LevelCounts {
  const map: LevelCounts = {
    all: entries.length,
    critical: 0,
    err: 0,
    warn: 0,
    notice: 0,
    info: 0,
    debug: 0,
  };
  for (const e of entries) {
    map[canonicalizeLevel(e.level)]++;
  }
  return map;
}

/** Whether an entry's level passes the given filter (canonical comparison). */
export function matchesLevelFilter(levelRaw: string | undefined, filter: LevelFilterId): boolean {
  if (filter === "all") return true;
  return canonicalizeLevel(levelRaw) === filter;
}

/** Per-entry source badge text; empty for legacy/untagged entries. */
export function sourceBadgeText(entry: Pick<DmesgEntry, "source">): string {
  const s = (entry.source ?? "").trim();
  if (s === "dmesg") return "dmesg";
  if (s === "journal-k") return "journalctl -k";
  if (s === "macos-log") return "macos-log";
  if (s === "windows-eventlog") return "eventlog";
  if (!s) return ""; // legacy agent: no badge, header explains default source
  return s;
}

// ---------------------------------------------------------------------------
// Archive cursor / resync helpers (P1-11).
//
// Master keeps at most `retention.kernel_lines` (default 100000) merged kernel
// log entries per node; once the archive is full, every new entry evicts the
// oldest one and `total` stops advancing. Delta requests are answered with
// `merged[since_idx:]`, so once the view cursor catches up with a full archive
// (since_idx >= total) the delta stays empty forever and live refresh silently
// stalls. Detect that state and re-sync the whole (bounded) archive instead.
// ---------------------------------------------------------------------------

/** Default Master-side kernel log archive cap (settings.retention.kernel_lines). */
export const KERNEL_LOG_RETENTION_CAP = 100000;

export interface KernelLogResyncCheck {
  /** Cursor sent as `since_idx` (= number of entries the view currently holds). */
  sinceIdx: number;
  /** Archive size reported by Master in the dmesg_logs response (`total`). */
  total: number;
  /** Configured retention cap; defaults to KERNEL_LOG_RETENTION_CAP. */
  retentionCap?: number;
}

/**
 * Whether the incremental cursor has stalled and a bounded full resync
 * (`since_idx = 0`; Master then returns the whole archive trimmed to the cap)
 * is required:
 * - `total` unknown/empty (legacy Master, or empty archive): keep the legacy
 *   behavior, no resync.
 * - `sinceIdx > total`: the cursor is past the archive (old entries were
 *   evicted or the archive was reset); stored indices are stale.
 * - `total >= cap`: the archive sits at the retention cap, so eviction is in
 *   effect and the delta window stays empty once caught up; resync to keep
 *   new entries flowing and expired ones gone.
 */
export function needsKernelLogResync(check: KernelLogResyncCheck): boolean {
  const cap = check.retentionCap ?? KERNEL_LOG_RETENTION_CAP;
  if (!Number.isFinite(check.total) || check.total <= 0) return false;
  if (check.sinceIdx > check.total) return true;
  return check.total >= cap;
}
