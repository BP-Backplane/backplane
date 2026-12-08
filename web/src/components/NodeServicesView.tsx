import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Activity,
  AlertTriangle,
  ArrowDown,
  ArrowDownToLine,
  ArrowUp,
  ArrowUpDown,
  Copy,
  FileCode2,
  Gauge,
  HardDrive,
  Network,
  Pause,
  Play,
  Power,
  RefreshCw,
  RotateCw,
  Search,
  ServerCog,
  Square,
  Terminal,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type {
  DiskIOStat,
  HostMetricSample,
  NetInterfaceStat,
  NodeRecord,
  NodeTopologyResponse,
  PortBinding,
  ServiceLogEntry,
  ServiceUnit,
  ServicesSnapshot,
} from "../types/backplane";
import { copyTextToClipboard, formatBytes } from "../utils/thermal";
import { summarizeSaturatedDisks, DISK_SATURATION_LABELS } from "../utils/perf";
import {
  isBackplaneCoreUnit,
  isPlatformUnsupported,
  isProtectedCoreUnit,
  isStartEnabled,
  friendlyControlErrorMessage,
  launchdProtectionNotice,
  loadingHintText,
  logLevelBadgeTone,
  logSourceHint,
  matchesLogLevel,
  resolveCapabilities,
  resolveServiceManager,
  rowControlAccess,
  serviceDisplayTitle,
  serviceMatchesSearch,
  SERVICE_MANAGER_LABELS,
  startModeLabel,
  unsupportedBannerMessage,
} from "../utils/serviceManager";
import { MultiLineChart, type ChartDataPoint } from "./MultiLineChart";
import { SystemdUnitEditorModal } from "./SystemdUnitEditorModal";

interface NodeServicesViewProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
  /** 可选：一键跳转主机「性能分析」页（磁盘 IO 吃满告警条使用） */
  onOpenPerf?: () => void;
}

type ServicesSubTab = "services" | "resources" | "disk" | "network";
type ServiceFilter = "all" | "active" | "inactive" | "failed" | "enabled";
type LogLevelFilter = "all" | "critical" | "err" | "warn" | "notice" | "info" | "debug";
type ProcessSortKey = "cpu" | "rss" | "io" | "net" | "pid" | "command" | "unit" | "stat";
type ServiceSortKey = "default" | "name" | "state" | "autostart" | "memory" | "io_net";
type DiskSortKey = "name" | "size" | "read_bps" | "write_bps" | "iops" | "await" | "util";
type ServiceDiskSortKey = "name" | "pid" | "read" | "write" | "total" | "mem";
type ServiceNetSortKey = "name" | "conns" | "rx" | "tx" | "total";
type PortSortKey = "proto" | "port" | "address" | "pid" | "process" | "unit";
type NetIfaceSortKey = "name" | "rx_bps" | "tx_bps" | "rx_bytes" | "tx_bytes" | "errors";
type SortDir = "asc" | "desc";
type ProtoFilter = "all" | "tcp" | "udp";

interface SortState<K extends string> {
  key: K;
  dir: SortDir;
}

function toggleSortState<K extends string>(
  prev: SortState<K>,
  key: K,
  defaultDir: SortDir = "desc"
): SortState<K> {
  if (prev.key === key) {
    return { key, dir: prev.dir === "desc" ? "asc" : "desc" };
  }
  return { key, dir: defaultDir };
}

function SortableTh<K extends string>({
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

const LOG_LEVEL_FILTERS: Array<{ id: LogLevelFilter; label: string }> = [
  { id: "all", label: "全部" },
  { id: "critical", label: "严重" },
  { id: "err", label: "err" },
  { id: "warn", label: "warn" },
  { id: "notice", label: "notice" },
  { id: "info", label: "info" },
  { id: "debug", label: "debug" },
];

function formatRate(bps?: number): string {
  if (!bps || bps <= 0) return "0 B/s";
  return `${formatBytes(bps)}/s`;
}

function formatCPUTime(nsec?: number): string {
  if (!nsec || nsec <= 0) return "-";
  const sec = nsec / 1e9;
  if (sec < 60) return `${sec.toFixed(1)}s`;
  const mins = Math.floor(sec / 60);
  if (mins < 60) return `${mins}m ${Math.floor(sec % 60)}s`;
  const hrs = Math.floor(mins / 60);
  return `${hrs}h ${mins % 60}m`;
}

function serviceStateBadge(u: ServiceUnit): { label: string; cls: string } {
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

export function NodeServicesView({ node, topo, onOpenPerf }: NodeServicesViewProps) {
  const [subTab, setSubTab] = useState<ServicesSubTab>("services");
  const [snapshot, setSnapshot] = useState<ServicesSnapshot | null>(null);
  const [metricHistory, setMetricHistory] = useState<HostMetricSample[]>([]);
  const [snapLoading, setSnapLoading] = useState(false);
  const [snapError, setSnapError] = useState<string | null>(null);
  const [snapLiveRefresh, setSnapLiveRefresh] = useState(false);

  // Services filter & selection
  const [svcFilter, setSvcFilter] = useState<ServiceFilter>("all");
  const [svcSearch, setSvcSearch] = useState("");
  const [svcSort, setSvcSort] = useState<SortState<ServiceSortKey>>({ key: "default", dir: "asc" });
  const [selectedUnit, setSelectedUnit] = useState<string | null>(null);
  const [editingUnit, setEditingUnit] = useState<string | null>(null);
  const [controllingKey, setControllingKey] = useState<string | null>(null);
  const [confirmAction, setConfirmAction] = useState<{
    unit: string;
    operation: "stop" | "disable" | "restart";
    reason: string;
  } | null>(null);

  // Service logs pane
  const [logEntries, setLogEntries] = useState<ServiceLogEntry[]>([]);
  const [logsLoading, setLogsLoading] = useState(false);
  const [logsError, setLogsError] = useState<string | null>(null);
  const [logLines, setLogLines] = useState<100 | 200 | 500>(200);
  const [logLevel, setLogLevel] = useState<LogLevelFilter>("all");
  const [logSearch, setLogSearch] = useState("");
  const [logLiveRefresh, setLogLiveRefresh] = useState(false);
  const [logAutoScroll, setLogAutoScroll] = useState(true);
  const logContainerRef = useRef<HTMLDivElement | null>(null);
  const snapInFlightRef = useRef(false);
  const logsInFlightRef = useRef(false);

  // Resources sub-tab state
  const [procSort, setProcSort] = useState<SortState<ProcessSortKey>>({ key: "cpu", dir: "desc" });
  const [procSearch, setProcSearch] = useState("");

  // Disk IO sub-tab state
  const [diskSort, setDiskSort] = useState<SortState<DiskSortKey>>({ key: "read_bps", dir: "desc" });
  const [svcDiskSort, setSvcDiskSort] = useState<SortState<ServiceDiskSortKey>>({ key: "total", dir: "desc" });

  // Network/ports sub-tab state
  const [protoFilter, setProtoFilter] = useState<ProtoFilter>("all");
  const [portSearch, setPortSearch] = useState("");
  const [svcNetSort, setSvcNetSort] = useState<SortState<ServiceNetSortKey>>({ key: "total", dir: "desc" });
  const [portSort, setPortSort] = useState<SortState<PortSortKey>>({ key: "port", dir: "asc" });
  const [ifaceSort, setIfaceSort] = useState<SortState<NetIfaceSortKey>>({ key: "rx_bps", dir: "desc" });

  const fetchSnapshot = useCallback(
    async (quiet = false) => {
      if (quiet && (document.hidden || snapInFlightRef.current)) {
        return;
      }
      if (node.status !== "online") {
        setSnapError("主机当前离线，无法获取实时服务与性能指标（监听端口展示最近一次上报快照）");
        return;
      }
      snapInFlightRef.current = true;
      if (!quiet) setSnapLoading(true);
      setSnapError(null);
      try {
        const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ action: "services_snapshot" }),
        });
        const data = await resp.json();
        if (!resp.ok || !data.ok) {
          setSnapError(data.error || `采集服务快照失败 (HTTP ${resp.status})`);
          return;
        }
        const d = data.data ?? {};
        setSnapshot({
          services: Array.isArray(d.services) ? d.services : [],
          processes: Array.isArray(d.processes) ? d.processes : [],
          ports: Array.isArray(d.ports) ? d.ports : [],
          interfaces: Array.isArray(d.interfaces) ? d.interfaces : [],
          disks: Array.isArray(d.disks) ? d.disks : [],
          // 冻结跨平台契约：缺省时 service_manager 为 undefined，渲染层回退 systemd
          service_manager: typeof d.service_manager === "string" ? d.service_manager : undefined,
          platform_supported: typeof d.platform_supported === "boolean" ? d.platform_supported : undefined,
          capabilities:
            d.capabilities && typeof d.capabilities === "object"
              ? (d.capabilities as Record<string, boolean>)
              : undefined,
        });
      } catch (err) {
        setSnapError(`请求服务快照异常: ${String(err)}`);
      } finally {
        snapInFlightRef.current = false;
        if (!quiet) setSnapLoading(false);
      }
    },
    [node.id, node.status]
  );

  // Hydrate full 24h node CPU/mem/disk/net metrics history centrally from Master (works even if offline)
  useEffect(() => {
    let cancelled = false;
    setMetricHistory([]);
    fetch(`/api/v1/nodes/${node.id}/metrics/history`)
      .then((res) => (res.ok ? res.json() : null))
      .then((data) => {
        if (cancelled || !data || !Array.isArray(data.history)) return;
        const list = data.history as HostMetricSample[];
        const cutoff = Math.floor(Date.now() / 1000) - 24 * 3600;
        setMetricHistory((prev) => {
          const byTs = new Map<number, HostMetricSample>();
          for (const s of list) {
            if (s.ts >= cutoff) byTs.set(s.ts, s);
          }
          for (const s of prev) {
            if (s.ts >= cutoff) byTs.set(s.ts, s);
          }
          return Array.from(byTs.values())
            .sort((a, b) => a.ts - b.ts)
            .slice(-1700);
        });
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [node.id]);

  // Append incoming 5s WebSocket heartbeat metrics onto charts automatically
  useEffect(() => {
    const hb = node.last_heartbeat;
    if (!hb || !hb.timestamp_unix) return;
    const ts = hb.timestamp_unix;
    const memTotal = node.host.mem_total_bytes || 0;
    const memUsed = hb.mem_used_bytes || 0;
    const memPct = memTotal > 0 ? Math.round((memUsed / memTotal) * 1000) / 10 : 0;
    const sample: HostMetricSample = {
      ts,
      cpu_pct: Math.round((hb.cpu_usage_pct ?? 0) * 10) / 10,
      mem_used_pct: memPct,
      mem_used_bytes: memUsed,
      mem_total_bytes: memTotal,
      net_rx_bps: Math.max(0, Math.round(hb.net_rx_bps ?? 0)),
      net_tx_bps: Math.max(0, Math.round(hb.net_tx_bps ?? 0)),
      disk_read_bps: hb.disk_read_bps ?? 0,
      disk_write_bps: hb.disk_write_bps ?? 0,
      disk_iops: Math.round((hb.disk_iops ?? 0) * 10) / 10,
    };
    const cutoff = ts - 24 * 3600;
    setMetricHistory((prev) => {
      const last = prev[prev.length - 1];
      if (last && last.ts >= ts) return prev;
      return [...prev.filter((p) => p.ts >= cutoff), sample].slice(-1700);
    });
  }, [node.last_heartbeat, node.host.mem_total_bytes]);

  const fetchServiceLogs = useCallback(
    async (unit: string, quiet = false) => {
      if (quiet && (document.hidden || logsInFlightRef.current)) {
        return;
      }
      if (node.status !== "online") return;
      logsInFlightRef.current = true;
      if (!quiet) setLogsLoading(true);
      setLogsError(null);
      try {
        const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            action: "service_logs",
            params: { unit, lines: logLines },
          }),
        });
        const data = await resp.json();
        if (!resp.ok || !data.ok) {
          setLogsError(data.error || `读取 ${unit} 日志失败 (HTTP ${resp.status})`);
          return;
        }
        const list = Array.isArray(data.data?.entries) ? (data.data.entries as ServiceLogEntry[]) : [];
        setLogEntries(list);
      } catch (err) {
        setLogsError(`读取日志异常: ${String(err)}`);
      } finally {
        logsInFlightRef.current = false;
        if (!quiet) setLogsLoading(false);
      }
    },
    [logLines, node.id, node.status]
  );

  useEffect(() => {
    setSnapshot(null);
    setSelectedUnit(null);
    setEditingUnit(null);
    setLogEntries([]);
    setLogLiveRefresh(false);
    setSnapLiveRefresh(false);
    void fetchSnapshot(false);
  }, [fetchSnapshot]);

  useEffect(() => {
    if (!selectedUnit) return;
    void fetchServiceLogs(selectedUnit, false);
  }, [selectedUnit, logLines, fetchServiceLogs]);

  useEffect(() => {
    if (!logLiveRefresh || !selectedUnit || node.status !== "online") return;
    const timer = window.setInterval(() => {
      void fetchServiceLogs(selectedUnit, true);
    }, 3000);
    return () => window.clearInterval(timer);
  }, [logLiveRefresh, selectedUnit, node.status, fetchServiceLogs]);

  useEffect(() => {
    if (!snapLiveRefresh || node.status !== "online") return;
    const timer = window.setInterval(() => {
      void fetchSnapshot(true);
    }, 5000);
    return () => window.clearInterval(timer);
  }, [snapLiveRefresh, node.status, fetchSnapshot]);

  const executeServiceControl = async (
    unit: string,
    operation: "start" | "stop" | "restart" | "reload" | "enable" | "disable"
  ) => {
    setControllingKey(`${unit}:${operation}`);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "service_control",
          params: { unit, operation },
        }),
      });
      const data = await resp.json();
      if (!resp.ok || !data.ok) {
        // 路线 A：核心/受保护服务被后端策略拦截时改写为友好提示，不透传原始错误
        toast.error(friendlyControlErrorMessage(String(data.error ?? ""), unit) || String(data.error || `执行 ${operation} 失败`));
        return;
      }
      toast.success(data.output || `${unit} ${operation} 成功`);
      const updated = data.data?.service as ServiceUnit | undefined;
      if (updated && snapshot) {
        setSnapshot((prev) =>
          prev
            ? {
                ...prev,
                services: prev.services.map((s) => (s.name === updated.name ? updated : s)),
              }
            : prev
        );
      } else {
        window.setTimeout(() => {
          void fetchSnapshot(true);
        }, operation === "restart" && (unit === "bp-agent.service" || unit === "backplaned.service") ? 3500 : 300);
      }
      if (selectedUnit === unit) {
        window.setTimeout(() => {
          void fetchServiceLogs(unit, true);
        }, 400);
      }
    } catch (err) {
      toast.error(`执行控制命令异常: ${String(err)}`);
    } finally {
      setControllingKey(null);
    }
  };

  // 能力驱动的服务管理器解析（未收到快照时先按 node.host.os 推断，缺省回退 systemd 兼容旧版 Agent）
  const managerKind = useMemo(
    () => resolveServiceManager(snapshot, node.host?.os),
    [snapshot, node.host?.os]
  );
  const caps = useMemo(
    () => resolveCapabilities(snapshot ?? { services: [], processes: [], ports: [], interfaces: [], disks: [] }, managerKind),
    [snapshot, managerKind]
  );
  const platformUnsupported = useMemo(
    () => (snapshot ? isPlatformUnsupported(snapshot) : false),
    [snapshot]
  );
  const managerMeta = SERVICE_MANAGER_LABELS[managerKind];
  const online = node.status === "online";

  const handleControlClick = (
    unit: string,
    operation: "start" | "stop" | "restart" | "reload" | "enable" | "disable"
  ) => {
    if (managerKind === "launchd") {
      const notice = launchdProtectionNotice(unit);
      if (notice && operation !== "restart") {
        toast.error(notice);
        return;
      }
    }
    const core = isBackplaneCoreUnit(unit);
    if (core && (operation === "stop" || operation === "disable")) {
      toast.error(`禁止停止或禁用 Backplane 核心服务 (${unit})，仅允许重启`);
      return;
    }
    if (core && operation === "restart") {
      setConfirmAction({
        unit,
        operation,
        reason: `重启 ${unit} 会导致控制面或当前节点短暂断开数秒后自动恢复。`,
      });
      return;
    }
    if ((operation === "stop" || operation === "disable") && isProtectedCoreUnit(unit)) {
      setConfirmAction({
        unit,
        operation,
        reason: `${unit} 属于核心/关键基础服务，${operation === "stop" ? "停止" : "取消开机自启"}可能影响远程连接、网络或容器业务。`,
      });
      return;
    }
    void executeServiceControl(unit, operation);
  };

  const services = snapshot?.services ?? [];
  const processes = snapshot?.processes ?? [];
  const ports: PortBinding[] = snapshot?.ports ?? topo.listening_ports ?? [];
  const interfaces: NetInterfaceStat[] = snapshot?.interfaces ?? [];
  const disks: DiskIOStat[] = snapshot?.disks ?? [];

  const pidToUnit = useMemo(() => {
    const map = new Map<number, string>();
    for (const s of services) {
      if (s.main_pid && s.main_pid > 0) map.set(s.main_pid, s.name);
    }
    for (const p of processes) {
      if (p.unit && !map.has(p.pid)) map.set(p.pid, p.unit);
    }
    return map;
  }, [services, processes]);

  const svcCounts = useMemo(() => {
    let active = 0;
    let inactive = 0;
    let failed = 0;
    let enabled = 0;
    for (const s of services) {
      if (s.active_state === "active") active++;
      else if (s.active_state === "failed") failed++;
      else inactive++;
      if (isStartEnabled(s)) enabled++;
    }
    return { all: services.length, active, inactive, failed, enabled };
  }, [services]);

  const filteredServices = useMemo(() => {
    const kw = svcSearch.trim().toLowerCase();
    const list = services.filter((s) => {
      if (svcFilter === "active" && s.active_state !== "active") return false;
      if (svcFilter === "inactive" && (s.active_state === "active" || s.active_state === "failed")) return false;
      if (svcFilter === "failed" && s.active_state !== "failed") return false;
      if (svcFilter === "enabled" && !isStartEnabled(s)) return false;
      if (!kw) return true;
      return serviceMatchesSearch(s, kw);
    });
    if (svcSort.key === "default") return list;
    const mul = svcSort.dir === "asc" ? 1 : -1;
    const stateRank = (u: ServiceUnit) => {
      if (u.active_state === "failed") return 0;
      if (u.active_state === "active" && u.sub_state === "running") return 1;
      if (u.active_state === "active") return 2;
      return 3;
    };
    return list.slice().sort((a, b) => {
      switch (svcSort.key) {
        case "name":
          return mul * a.name.localeCompare(b.name);
        case "state":
          return mul * (stateRank(a) - stateRank(b) || a.name.localeCompare(b.name));
        case "autostart":
          return mul * (a.start_mode ?? a.unit_file_state ?? "").localeCompare(b.start_mode ?? b.unit_file_state ?? "");
        case "memory":
          return mul * (((a.memory_bytes ?? 0) - (b.memory_bytes ?? 0)) || ((a.main_pid ?? 0) - (b.main_pid ?? 0)));
        case "io_net": {
          const va = (a.disk_read_bps ?? 0) + (a.disk_write_bps ?? 0) + (a.net_rx_bps ?? 0) + (a.net_tx_bps ?? 0);
          const vb = (b.disk_read_bps ?? 0) + (b.disk_write_bps ?? 0) + (b.net_rx_bps ?? 0) + (b.net_tx_bps ?? 0);
          return mul * (va - vb);
        }
        default:
          return 0;
      }
    });
  }, [services, svcFilter, svcSearch, svcSort]);

  const selectedServiceObj = useMemo(
    () => services.find((s) => s.name === selectedUnit) ?? null,
    [services, selectedUnit]
  );

  const filteredLogs = useMemo(() => {
    const kw = logSearch.trim().toLowerCase();
    return logEntries.filter((e) => {
      if (!matchesLogLevel(e.level, logLevel)) return false;
      if (!kw) return true;
      return (
        e.message.toLowerCase().includes(kw) ||
        (e.identifier ?? "").toLowerCase().includes(kw) ||
        (e.time ?? "").toLowerCase().includes(kw)
      );
    });
  }, [logEntries, logLevel, logSearch]);

  useEffect(() => {
    if (!logAutoScroll || !logContainerRef.current) return;
    logContainerRef.current.scrollTop = logContainerRef.current.scrollHeight;
  }, [filteredLogs, logAutoScroll]);

  const sortedProcesses = useMemo(() => {
    const kw = procSearch.trim().toLowerCase();
    const list = processes.filter((p) => {
      if (!kw) return true;
      return (
        p.command.toLowerCase().includes(kw) ||
        (p.unit ?? "").toLowerCase().includes(kw) ||
        String(p.pid).includes(kw)
      );
    });
    const mul = procSort.dir === "asc" ? 1 : -1;
    return list.sort((a, b) => {
      switch (procSort.key) {
        case "rss":
          return mul * (a.rss_bytes - b.rss_bytes || a.cpu_pct - b.cpu_pct);
        case "io":
          return mul * (((a.disk_read_bps ?? 0) + (a.disk_write_bps ?? 0)) - ((b.disk_read_bps ?? 0) + (b.disk_write_bps ?? 0)));
        case "net":
          return mul * (((a.net_rx_bps ?? 0) + (a.net_tx_bps ?? 0)) - ((b.net_rx_bps ?? 0) + (b.net_tx_bps ?? 0)));
        case "pid":
          return mul * (a.pid - b.pid);
        case "command":
          return mul * a.command.localeCompare(b.command);
        case "unit":
          return mul * (a.unit ?? "").localeCompare(b.unit ?? "");
        case "stat":
          return mul * a.stat.localeCompare(b.stat);
        default:
          return mul * (a.cpu_pct - b.cpu_pct || a.rss_bytes - b.rss_bytes);
      }
    });
  }, [processes, procSearch, procSort]);

  const sortedDisks = useMemo(() => {
    const mul = diskSort.dir === "asc" ? 1 : -1;
    return disks.slice().sort((a, b) => {
      switch (diskSort.key) {
        case "name":
          return mul * a.name.localeCompare(b.name);
        case "size":
          return mul * ((a.size_bytes ?? 0) - (b.size_bytes ?? 0));
        case "read_bps":
          return mul * (a.read_bps - b.read_bps);
        case "write_bps":
          return mul * (a.write_bps - b.write_bps);
        case "iops":
          return mul * (a.read_iops + a.write_iops - (b.read_iops + b.write_iops));
        case "await":
          return mul * ((a.await_ms ?? 0) - (b.await_ms ?? 0));
        case "util":
          return mul * (a.util_pct - b.util_pct);
        default:
          return 0;
      }
    });
  }, [disks, diskSort]);

  const topMemServices = useMemo(() => {
    return services
      .filter((s) => (s.memory_bytes ?? 0) > 0)
      .slice()
      .sort((a, b) => (b.memory_bytes ?? 0) - (a.memory_bytes ?? 0))
      .slice(0, 6);
  }, [services]);

  const serviceDiskIOList = useMemo(() => {
    const mul = svcDiskSort.dir === "asc" ? 1 : -1;
    return services
      .filter((s) => s.active_state === "active" || (s.disk_read_bps ?? 0) + (s.disk_write_bps ?? 0) > 0)
      .slice()
      .sort((a, b) => {
        switch (svcDiskSort.key) {
          case "name":
            return mul * a.name.localeCompare(b.name);
          case "pid":
            return mul * ((a.main_pid ?? 0) - (b.main_pid ?? 0));
          case "read":
            return mul * ((a.disk_read_bps ?? 0) - (b.disk_read_bps ?? 0));
          case "write":
            return mul * ((a.disk_write_bps ?? 0) - (b.disk_write_bps ?? 0));
          case "mem":
            return mul * ((a.memory_bytes ?? 0) - (b.memory_bytes ?? 0));
          default:
            return (
              mul *
              ((a.disk_read_bps ?? 0) +
                (a.disk_write_bps ?? 0) -
                ((b.disk_read_bps ?? 0) + (b.disk_write_bps ?? 0))) ||
              (b.memory_bytes ?? 0) - (a.memory_bytes ?? 0)
            );
        }
      });
  }, [services, svcDiskSort]);

  const serviceNetList = useMemo(() => {
    const mul = svcNetSort.dir === "asc" ? 1 : -1;
    return services
      .filter((s) => (s.tcp_conns ?? 0) > 0 || (s.net_rx_bps ?? 0) + (s.net_tx_bps ?? 0) > 0)
      .slice()
      .sort((a, b) => {
        switch (svcNetSort.key) {
          case "name":
            return mul * a.name.localeCompare(b.name);
          case "conns":
            return mul * ((a.tcp_conns ?? 0) - (b.tcp_conns ?? 0));
          case "rx":
            return mul * ((a.net_rx_bps ?? 0) - (b.net_rx_bps ?? 0));
          case "tx":
            return mul * ((a.net_tx_bps ?? 0) - (b.net_tx_bps ?? 0));
          default:
            return (
              mul *
              ((a.net_rx_bps ?? 0) +
                (a.net_tx_bps ?? 0) -
                ((b.net_rx_bps ?? 0) + (b.net_tx_bps ?? 0))) ||
              (b.tcp_conns ?? 0) - (a.tcp_conns ?? 0)
            );
        }
      });
  }, [services, svcNetSort]);

  const filteredPorts = useMemo(() => {
    const kw = portSearch.trim().toLowerCase();
    const list = ports.filter((p) => {
      const proto = p.proto.toLowerCase();
      if (protoFilter === "tcp" && !proto.startsWith("tcp")) return false;
      if (protoFilter === "udp" && !proto.startsWith("udp")) return false;
      if (!kw) return true;
      const svc = p.pid ? pidToUnit.get(p.pid) ?? "" : "";
      return (
        String(p.port).includes(kw) ||
        p.address.toLowerCase().includes(kw) ||
        (p.process ?? "").toLowerCase().includes(kw) ||
        svc.toLowerCase().includes(kw) ||
        String(p.pid || "").includes(kw)
      );
    });
    const mul = portSort.dir === "asc" ? 1 : -1;
    return list.slice().sort((a, b) => {
      switch (portSort.key) {
        case "proto":
          return mul * (a.proto.localeCompare(b.proto) || a.port - b.port);
        case "address":
          return mul * a.address.localeCompare(b.address);
        case "pid":
          return mul * ((a.pid ?? 0) - (b.pid ?? 0));
        case "process":
          return mul * (a.process ?? "").localeCompare(b.process ?? "");
        case "unit":
          return mul * (a.pid ? pidToUnit.get(a.pid) ?? "" : "").localeCompare(b.pid ? pidToUnit.get(b.pid) ?? "" : "");
        default:
          return mul * (a.port - b.port || a.proto.localeCompare(b.proto));
      }
    });
  }, [ports, protoFilter, portSearch, pidToUnit, portSort]);

  const sortedInterfaces = useMemo(() => {
    const mul = ifaceSort.dir === "asc" ? 1 : -1;
    return interfaces.slice().sort((a, b) => {
      switch (ifaceSort.key) {
        case "name":
          return mul * a.name.localeCompare(b.name);
        case "rx_bps":
          return mul * ((a.rx_bps ?? 0) - (b.rx_bps ?? 0));
        case "tx_bps":
          return mul * ((a.tx_bps ?? 0) - (b.tx_bps ?? 0));
        case "rx_bytes":
          return mul * (a.rx_bytes - b.rx_bytes);
        case "tx_bytes":
          return mul * (a.tx_bytes - b.tx_bytes);
        case "errors":
          return mul * (a.rx_errs + a.rx_drop + a.tx_errs + a.tx_drop - (b.rx_errs + b.rx_drop + b.tx_errs + b.tx_drop));
        default:
          return 0;
      }
    });
  }, [interfaces, ifaceSort]);

  const resourceChartData = useMemo<ChartDataPoint[]>(() => {
    return metricHistory.map((m) => ({
      ts: m.ts,
      values: {
        cpu_pct: m.cpu_pct,
        mem_used_pct: m.mem_used_pct,
      },
      extra: `${formatBytes(m.mem_used_bytes)} / ${formatBytes(m.mem_total_bytes)}`,
    }));
  }, [metricHistory]);

  const diskChartData = useMemo<ChartDataPoint[]>(() => {
    return metricHistory.map((m) => ({
      ts: m.ts,
      values: {
        disk_read_bps: m.disk_read_bps,
        disk_write_bps: m.disk_write_bps,
      },
      extra: `IOPS ${m.disk_iops.toFixed(1)}`,
    }));
  }, [metricHistory]);

  // 磁盘 IO 吃满告警：复用 perf 工具集阈值判定，仅关注 high/critical 级块设备
  const saturatedDiskSummaries = useMemo(
    () => summarizeSaturatedDisks(disks).filter((s) => s.level !== "none"),
    [disks]
  );

  const netChartData = useMemo<ChartDataPoint[]>(() => {
    return metricHistory.map((m) => ({
      ts: m.ts,
      values: {
        net_rx_bps: m.net_rx_bps,
        net_tx_bps: m.net_tx_bps,
      },
    }));
  }, [metricHistory]);

  const copySelectedLogs = async () => {
    if (filteredLogs.length === 0) return;
    const text = filteredLogs
      .map((e) => `${e.time ? `[${e.time}] ` : ""}[${e.level}] ${e.identifier ?? ""} ${e.message}`)
      .join("\n");
    const ok = await copyTextToClipboard(text);
    if (ok) toast.success(`已复制 ${filteredLogs.length} 行服务日志`);
    else toast.error("复制失败");
  };

  return (
    <div className="space-y-4">
      {/* 4-way sub-tab bar */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-3.5 py-2.5">
        <div className="flex flex-wrap items-center gap-1.5">
          <button
            type="button"
            onClick={() => setSubTab("services")}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors",
              subTab === "services"
                ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
            )}
          >
            <ServerCog className="h-3.5 w-3.5" />
            <span>{managerMeta.tabTitle}</span>
            {snapshot && !platformUnsupported && (
              <span
                className={clsx(
                  "rounded border px-1.5 text-[10px] font-medium",
                  managerMeta.cls
                )}
                title={`服务管理器：${managerMeta.name}`}
              >
                {managerMeta.badge}
              </span>
            )}
            {services.length > 0 && (
              <span className="rounded bg-zinc-800/90 px-1.5 text-[10px] tabular-nums text-zinc-300">
                {svcCounts.active}/{services.length}
              </span>
            )}
          </button>

          <button
            type="button"
            onClick={() => setSubTab("resources")}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors",
              subTab === "resources"
                ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
            )}
          >
            <Activity className="h-3.5 w-3.5" />
            <span>资源占用</span>
            {processes.length > 0 && (
              <span className="rounded bg-zinc-800/90 px-1.5 text-[10px] tabular-nums text-zinc-300">
                Top {processes.length}
              </span>
            )}
          </button>

          <button
            type="button"
            onClick={() => setSubTab("disk")}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors",
              subTab === "disk"
                ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
            )}
          >
            <HardDrive className="h-3.5 w-3.5" />
            <span>硬盘 IO</span>
            {disks.length > 0 && (
              <span className="rounded bg-zinc-800/90 px-1.5 text-[10px] tabular-nums text-zinc-300">
                {disks.length}
              </span>
            )}
          </button>

          <button
            type="button"
            onClick={() => setSubTab("network")}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors",
              subTab === "network"
                ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
            )}
          >
            <Network className="h-3.5 w-3.5" />
            <span>网络与端口</span>
            <span className="rounded bg-zinc-800/90 px-1.5 text-[10px] tabular-nums text-zinc-300">
              {ports.length}
            </span>
          </button>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => setSnapLiveRefresh((v) => !v)}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs",
              snapLiveRefresh
                ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-zinc-700"
            )}
            title="每 5 秒自动刷新服务资源、硬盘 IO 与网络速率"
          >
            {snapLiveRefresh ? <Pause className="h-3.5 w-3.5" /> : <Play className="h-3.5 w-3.5" />}
            <span>实时刷新</span>
          </button>
          <button
            type="button"
            disabled={snapLoading || node.status !== "online"}
            onClick={() => fetchSnapshot(false)}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", snapLoading && "animate-spin")} />
            <span>{snapLoading ? "采集中..." : "刷新数据"}</span>
          </button>
        </div>
      </div>

      {snapError && (
        <div className="flex items-center gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-300">
          <AlertTriangle className="h-4 w-4 shrink-0" />
          <span>{snapError}</span>
        </div>
      )}

      {/* 磁盘 IO 吃满告警条：命中 high/critical 阈值时醒目提示，可一键跳转性能分析页 */}
      {saturatedDiskSummaries.length > 0 && (
        <div className="flex flex-wrap items-start justify-between gap-3 rounded-xl border border-red-500/40 bg-red-500/10 px-3.5 py-2.5">
          <div className="min-w-0 flex-1 space-y-1">
            <div className="flex items-center gap-2 text-xs font-semibold text-red-300">
              <AlertTriangle className="h-4 w-4 shrink-0" />
              <span>
                磁盘 IO 吃满告警：{saturatedDiskSummaries.length} 个块设备高压/饱和，可能拖慢整机与关联服务
              </span>
            </div>
            <div className="space-y-0.5">
              {saturatedDiskSummaries.map((s) => {
                const levelMeta = DISK_SATURATION_LABELS[s.level];
                const util = s.disk.util_pct ?? 0;
                const awaitMs = s.disk.await_ms ?? 0;
                const inFlight = s.disk.in_flight ?? 0;
                return (
                  <div key={s.disk.name} className="flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[11px] text-red-200/90">
                    <span className="font-mono font-medium text-red-200">{s.disk.name}</span>
                    <span
                      className={clsx(
                        "inline-block rounded border px-1 py-0.5 text-[10px] font-medium",
                        levelMeta.cls
                      )}
                    >
                    {levelMeta.label}
                    </span>
                    <span className="tabular-nums text-zinc-400">
                      util {util.toFixed(1)}% · await {awaitMs.toFixed(1)}ms · 队列 {Math.round(inFlight)}
                    </span>
                    {s.reasons.length > 0 && (
                      <span className="text-red-300/80">（{s.reasons.join("，")}）</span>
                    )}
                  </div>
                );
              })}
            </div>
          </div>
          {onOpenPerf && (
            <button
              type="button"
              onClick={onOpenPerf}
              title="跳转主机「性能分析」页查看磁盘 IO 诊断与归因"
              className="bp-btn inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-red-500/50 bg-red-500/15 px-2.5 py-1.5 text-xs font-medium text-red-200 hover:bg-red-500/25"
            >
              <Gauge className="h-3.5 w-3.5" />
              查看性能分析
            </button>
          )}
        </div>
      )}

      {/* 平台不支持横幅：service_manager === "unsupported" 且 platform_supported === false */}
      {platformUnsupported && (
        <div className="flex items-start gap-2 rounded-xl border border-red-500/35 bg-red-500/10 px-3.5 py-2.5 text-xs text-red-300">
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
          <div className="space-y-0.5">
            <div className="font-medium">{unsupportedBannerMessage(managerKind)}</div>
            <div className="text-[11px] text-red-300/80">
              支持的服务管理器：Linux systemd / OpenRC / Alpine rc、macOS launchd、Windows SCM。
              其余子页（资源占用 / 硬盘 IO / 网络）仍可展示通用主机指标。
            </div>
          </div>
        </div>
      )}

      {/* Sub-tab 1: Systemd Services + Journald Logs */}
      {subTab === "services" && (
        <div className={clsx("grid gap-4", selectedUnit ? "lg:grid-cols-12" : "grid-cols-1")}>
          <section
            className={clsx(
              "rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4",
              selectedUnit ? "lg:col-span-7" : ""
            )}
          >
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-3">
              <div className="flex flex-wrap items-center gap-1.5">
                {(
                  [
                    { id: "all", label: "全部", count: svcCounts.all },
                    { id: "active", label: "运行/激活", count: svcCounts.active },
                    { id: "failed", label: "异常 failed", count: svcCounts.failed },
                    { id: "inactive", label: "已停止", count: svcCounts.inactive },
                    { id: "enabled", label: "开机自启", count: svcCounts.enabled },
                  ] as const
                ).map((item) => (
                  <button
                    key={item.id}
                    type="button"
                    onClick={() => setSvcFilter(item.id)}
                    className={clsx(
                      "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs",
                      svcFilter === item.id
                        ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                        : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                    )}
                  >
                    <span>{item.label}</span>
                    <span className="tabular-nums text-[11px] opacity-75">{item.count}</span>
                  </button>
                ))}
              </div>

              <div className="relative">
                <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
                <input
                  type="text"
                  value={svcSearch}
                  onChange={(e) => setSvcSearch(e.target.value)}
                  placeholder="搜索服务名、描述、PID..."
                  className="w-52 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
                />
              </div>
            </div>

            <div className="max-h-[620px] overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
              {snapLoading && services.length === 0 ? (
                <div className="py-12 text-center text-xs text-zinc-500">{loadingHintText(managerKind)}</div>
              ) : platformUnsupported ? (
                <div className="py-12 text-center text-xs text-zinc-500">
                  当前平台/环境暂无受支持的服务管理器，无法展示服务列表
                </div>
              ) : filteredServices.length === 0 ? (
                <div className="py-12 text-center text-xs text-zinc-500">没有匹配的系统服务</div>
              ) : (
                <table className="w-full border-collapse text-left text-xs">
                  <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                    <tr>
                      <SortableTh
                        label={managerMeta.columnLabel}
                        sortKey="name"
                        sort={svcSort}
                        defaultDir="asc"
                        onSort={(k, d) => setSvcSort((p) => toggleSortState(p, k, d))}
                        className="px-3"
                      />
                      <SortableTh label="状态" sortKey="state" sort={svcSort} defaultDir="asc" onSort={(k, d) => setSvcSort((p) => toggleSortState(p, k, d))} />
                      <SortableTh
                        label={managerKind === "scm" ? "启动类型" : "开机自启"}
                        sortKey="autostart"
                        sort={svcSort}
                        defaultDir="desc"
                        onSort={(k, d) => setSvcSort((p) => toggleSortState(p, k, d))}
                      />
                      <SortableTh label="PID / 内存" sortKey="memory" sort={svcSort} defaultDir="desc" onSort={(k, d) => setSvcSort((p) => toggleSortState(p, k, d))} />
                      <SortableTh label="IO / 网络" sortKey="io_net" sort={svcSort} defaultDir="desc" onSort={(k, d) => setSvcSort((p) => toggleSortState(p, k, d))} />
                      <th className="px-3 py-2 text-right font-medium">操作</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-zinc-800/70">
                    {filteredServices.map((svc) => {
                      const badge = serviceStateBadge(svc);
                      const isActive = svc.active_state === "active";
                      const isEnabled = isStartEnabled(svc);
                      const access = rowControlAccess(svc, managerKind, caps, online);
                      const isProtected = access.isProtected;
                      const busy = controllingKey?.startsWith(svc.name + ":") ?? false;
                      const selected = selectedUnit === svc.name;
                      const hasIO = (svc.disk_read_bps ?? 0) + (svc.disk_write_bps ?? 0) > 0;
                      const hasNet = (svc.net_rx_bps ?? 0) + (svc.net_tx_bps ?? 0) > 0;
                      const titlePair = serviceDisplayTitle(managerKind, svc);

                      return (
                        <tr
                          key={svc.name}
                          onClick={() => setSelectedUnit(svc.name)}
                          className={clsx(
                            "cursor-pointer transition-colors hover:bg-zinc-900/80",
                            selected && "bg-blue-500/10"
                          )}
                        >
                          <td className="px-3 py-2">
                            <div className="flex items-center gap-1.5">
                              <span
                                className={clsx(
                                  "font-medium text-zinc-100",
                                  managerKind !== "scm" && !svc.display_name && "font-mono",
                                  managerKind !== "scm" && svc.display_name && titlePair.primary === svc.name && "font-mono"
                                )}
                              >
                                {titlePair.primary}
                              </span>
                              {isProtected && (
                                <span className="rounded border border-amber-500/30 bg-amber-500/10 px-1 text-[10px] text-amber-300">
                                  核心
                                </span>
                              )}
                            </div>
                            {titlePair.secondary && (
                              <div className="mt-0.5 line-clamp-1 font-mono text-[11px] text-zinc-400">
                                {titlePair.secondary}
                              </div>
                            )}
                            {svc.description && (
                              <div className="mt-0.5 line-clamp-1 text-[11px] text-zinc-500">
                                {svc.description}
                              </div>
                            )}
                            {access.protectionNotice && managerKind === "launchd" && (
                              <div className="mt-0.5 text-[10px] text-amber-400/80" title={access.protectionNotice}>
                                受保护：仅允许重启
                              </div>
                            )}
                          </td>

                          <td className="px-2.5 py-2 whitespace-nowrap">
                            <span
                              className={clsx(
                                "inline-block rounded border px-1.5 py-0.5 text-[11px] font-medium",
                                badge.cls
                              )}
                            >
                              {badge.label}
                            </span>
                          </td>

                          <td
                            className="px-2.5 py-2 whitespace-nowrap"
                            onClick={(e) => e.stopPropagation()}
                          >
                            {access.canToggleAutostart ? (
                              <button
                                type="button"
                                disabled={busy || !online}
                                onClick={() =>
                                  handleControlClick(svc.name, isEnabled ? "disable" : "enable")
                                }
                                title={
                                  isEnabled
                                    ? managerKind === "scm"
                                      ? "点击禁用服务自启 (Disabled)"
                                      : "点击禁用开机自启"
                                    : managerKind === "scm"
                                      ? "点击开启服务自启 (Auto)"
                                      : "点击开启开机自启"
                                }
                                className={clsx(
                                  "bp-btn inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-[11px] transition-colors disabled:opacity-45",
                                  isEnabled
                                    ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300 hover:bg-emerald-500/25"
                                    : "border-zinc-700 bg-zinc-900 text-zinc-400 hover:text-zinc-200"
                                )}
                              >
                                <Power className="h-3 w-3" />
                                <span>{isEnabled ? "已开启" : "未开启"}</span>
                              </button>
                            ) : (
                              <span
                                className="text-[11px] text-zinc-500"
                                title={startModeLabel(managerKind, svc).label}
                              >
                                {startModeLabel(managerKind, svc).label}
                              </span>
                            )}
                          </td>

                          <td className="px-2.5 py-2 whitespace-nowrap tabular-nums text-[11px] text-zinc-300">
                            <div>{svc.main_pid ? `PID ${svc.main_pid}` : "-"}</div>
                            <div className="text-zinc-500">
                              {svc.memory_bytes ? formatBytes(svc.memory_bytes) : "-"}
                            </div>
                          </td>

                          <td className="px-2.5 py-2 whitespace-nowrap tabular-nums text-[11px]">
                            <div className={hasIO ? "text-amber-300" : "text-zinc-500"}>
                              IO: {hasIO ? `R ${formatRate(svc.disk_read_bps)} / W ${formatRate(svc.disk_write_bps)}` : "-"}
                            </div>
                            <div className={hasNet ? "text-sky-300" : "text-zinc-500"}>
                              Net: {hasNet ? `↓ ${formatRate(svc.net_rx_bps)} / ↑ ${formatRate(svc.net_tx_bps)}` : svc.tcp_conns ? `${svc.tcp_conns} TCP` : "-"}
                            </div>
                          </td>

                          <td
                            className="px-3 py-2 text-right whitespace-nowrap"
                            onClick={(e) => e.stopPropagation()}
                          >
                            <div className="inline-flex items-center gap-1">
                              {!isActive ? (
                                access.canStart ? (
                                  <button
                                    type="button"
                                    disabled={busy || !online}
                                    onClick={() => handleControlClick(svc.name, "start")}
                                    title={
                                      managerKind === "launchd"
                                        ? "启动服务 (launchctl kickstart)"
                                        : "启动服务"
                                    }
                                    className="bp-btn inline-flex items-center gap-1 rounded border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-1 text-[11px] text-emerald-300 hover:bg-emerald-500/20 disabled:opacity-40"
                                  >
                                    <Play className="h-3 w-3" />
                                    启动
                                  </button>
                                ) : access.protectionNotice ? (
                                  <span
                                    title={access.protectionNotice}
                                    className="inline-flex items-center rounded border border-zinc-800 bg-zinc-950 px-1.5 py-1 text-[11px] text-zinc-500"
                                  >
                                    仅可重启
                                  </span>
                                ) : (
                                  <button
                                    type="button"
                                    disabled={busy || !online}
                                    onClick={() => handleControlClick(svc.name, "start")}
                                    title="启动服务"
                                    className="bp-btn inline-flex items-center gap-1 rounded border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-1 text-[11px] text-emerald-300 hover:bg-emerald-500/20 disabled:opacity-40"
                                  >
                                    <Play className="h-3 w-3" />
                                    启动
                                  </button>
                                )
                              ) : access.canStop ? (
                                <button
                                  type="button"
                                  disabled={busy || !online}
                                  onClick={() => handleControlClick(svc.name, "stop")}
                                  title={
                                    managerKind === "launchd"
                                      ? "停止服务 (launchctl bootout)"
                                      : "停止服务"
                                  }
                                  className="bp-btn inline-flex items-center gap-1 rounded border border-red-500/35 bg-red-500/10 px-1.5 py-1 text-[11px] text-red-300 hover:bg-red-500/20 disabled:opacity-35"
                                >
                                  <Square className="h-3 w-3" />
                                  停止
                                </button>
                              ) : (
                                <span
                                  title={access.protectionNotice ?? `禁止从控制台停止 ${svc.name}，仅允许重启`}
                                  className="inline-flex items-center rounded border border-zinc-800 bg-zinc-950 px-1.5 py-1 text-[11px] text-zinc-500"
                                >
                                  禁止关闭
                                </span>
                              )}
                              {access.canRestart && (
                                <button
                                  type="button"
                                  disabled={busy || !online}
                                  onClick={() => handleControlClick(svc.name, "restart")}
                                  title={
                                    managerKind === "launchd"
                                      ? "重启服务 (launchctl kickstart -k)"
                                      : "重启服务"
                                  }
                                  className="bp-btn inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-900 px-1.5 py-1 text-[11px] text-zinc-200 hover:border-zinc-600 disabled:opacity-40"
                                >
                                  <RotateCw className={clsx("h-3 w-3", busy && "animate-spin")} />
                                  重启
                                </button>
                              )}
                              {managerKind === "systemd" && caps.restart && (
                                <button
                                  type="button"
                                  disabled={busy || !online}
                                  onClick={() => handleControlClick(svc.name, "reload")}
                                  title="重载服务配置 (systemctl reload)"
                                  className="bp-btn inline-flex items-center gap-1 rounded border border-zinc-800 bg-zinc-950 px-1.5 py-1 text-[11px] text-zinc-400 hover:border-zinc-600 disabled:opacity-40"
                                >
                                  <RefreshCw className="h-3 w-3" />
                                  reload
                                </button>
                              )}
                              <button
                                type="button"
                                onClick={() => setSelectedUnit(svc.name)}
                                title="查看服务详情与日志"
                                className={clsx(
                                  "bp-btn inline-flex items-center gap-1 rounded border px-1.5 py-1 text-[11px]",
                                  selected
                                    ? "border-blue-500/50 bg-blue-500/20 text-blue-200"
                                    : "border-zinc-700 bg-zinc-900 text-zinc-300 hover:border-zinc-600"
                                )}
                              >
                                <Terminal className="h-3 w-3" />
                                日志
                              </button>
                              {caps.unitEditor && (
                                <button
                                  type="button"
                                  disabled={!online}
                                  onClick={() => setEditingUnit(svc.name)}
                                  title="编辑 systemd 服务文件"
                                  className="bp-btn inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-900 px-1.5 py-1 text-[11px] text-zinc-300 hover:border-zinc-600 disabled:opacity-40"
                                >
                                  <FileCode2 className="h-3 w-3" />
                                  编辑
                                </button>
                              )}
                            </div>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              )}
            </div>
          </section>

          {/* Service Detail & Journald Log Panel */}
          {selectedUnit && (
            <section className="lg:col-span-5 flex flex-col rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
              <div className="mb-3 flex items-start justify-between gap-2 border-b border-zinc-800/80 pb-3">
                <div className="min-w-0">
                  <div className="flex items-center gap-2">
                    <Terminal className="h-4 w-4 shrink-0 text-sky-400" />
                    <h3 className="truncate font-mono text-sm font-semibold text-zinc-100">
                      {selectedServiceObj
                        ? serviceDisplayTitle(managerKind, selectedServiceObj).primary
                        : selectedUnit}
                    </h3>
                  </div>
                  {selectedServiceObj &&
                    serviceDisplayTitle(managerKind, selectedServiceObj).secondary && (
                      <div className="mt-0.5 truncate font-mono text-[11px] text-zinc-400">
                        {serviceDisplayTitle(managerKind, selectedServiceObj).secondary}
                      </div>
                    )}
                  <div className="mt-1 text-[10px] text-zinc-500">{logSourceHint(managerKind)}</div>
                  {selectedServiceObj && (
                    <div className="mt-1.5 flex flex-wrap gap-x-3 gap-y-1 text-[11px] text-zinc-400 tabular-nums">
                      <span>CPU 累计：{formatCPUTime(selectedServiceObj.cpu_usage_nsec)}</span>
                      <span>内存：{selectedServiceObj.memory_bytes ? formatBytes(selectedServiceObj.memory_bytes) : "-"}</span>
                      <span>
                        磁盘 IO：R {formatRate(selectedServiceObj.disk_read_bps)} / W {formatRate(selectedServiceObj.disk_write_bps)}
                      </span>
                      <span>
                        网络：↓ {formatRate(selectedServiceObj.net_rx_bps)} / ↑ {formatRate(selectedServiceObj.net_tx_bps)}
                      </span>
                      <span>重启次数：{selectedServiceObj.restarts ?? 0}</span>
                    </div>
                  )}
                </div>
                <button
                  type="button"
                  onClick={() => {
                    setLogLiveRefresh(false);
                    setSelectedUnit(null);
                  }}
                  className="rounded-lg border border-zinc-800 bg-zinc-950 p-1 text-zinc-400 hover:text-zinc-200"
                  title="关闭日志面板"
                >
                  <X className="h-3.5 w-3.5" />
                </button>
              </div>

              <div className="mb-2.5 space-y-2">
                <div className="flex flex-wrap items-center gap-1">
                  {LOG_LEVEL_FILTERS.map((f) => (
                    <button
                      key={f.id}
                      type="button"
                      onClick={() => setLogLevel(f.id)}
                      className={clsx(
                        "bp-btn rounded border px-2 py-0.5 text-[11px]",
                        logLevel === f.id
                          ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                          : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                      )}
                    >
                      {f.label}
                    </button>
                  ))}
                  <select
                    value={logLines}
                    onChange={(e) => setLogLines(Number(e.target.value) as 100 | 200 | 500)}
                    className="ml-auto rounded border border-zinc-800 bg-zinc-950 px-2 py-0.5 text-[11px] text-zinc-300 focus:border-blue-500 focus:outline-none"
                    title="拉取日志行数"
                  >
                    <option value={100}>100 行</option>
                    <option value={200}>200 行</option>
                    <option value={500}>500 行</option>
                  </select>
                </div>

                <div className="flex flex-wrap items-center gap-1.5">
                  <div className="relative min-w-[140px] flex-1">
                    <Search className="pointer-events-none absolute left-2 top-1/2 h-3 w-3 -translate-y-1/2 text-zinc-500" />
                    <input
                      type="text"
                      value={logSearch}
                      onChange={(e) => setLogSearch(e.target.value)}
                      placeholder="过滤服务日志..."
                      className="w-full rounded-lg border border-zinc-800 bg-zinc-950 py-1 pl-7 pr-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
                    />
                  </div>

                  <button
                    type="button"
                    onClick={() => setLogLiveRefresh((v) => !v)}
                    className={clsx(
                      "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[11px]",
                      logLiveRefresh
                        ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
                        : "border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-zinc-700"
                    )}
                    title="每 3 秒实时刷新该服务日志"
                  >
                    {logLiveRefresh ? <Pause className="h-3 w-3" /> : <Play className="h-3 w-3" />}
                    <span>实时刷新</span>
                  </button>

                  <button
                    type="button"
                    onClick={() => setLogAutoScroll((v) => !v)}
                    className={clsx(
                      "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[11px]",
                      logAutoScroll
                        ? "border-sky-500/40 bg-sky-500/15 text-sky-300"
                        : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:border-zinc-700"
                    )}
                    title="新日志到达时自动滚动到底部"
                  >
                    <ArrowDownToLine className="h-3 w-3" />
                    <span>自动滚动</span>
                  </button>

                  <button
                    type="button"
                    disabled={logsLoading}
                    onClick={() => fetchServiceLogs(selectedUnit, false)}
                    className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[11px] text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
                    title="手动刷新日志"
                  >
                    <RefreshCw className={clsx("h-3 w-3", logsLoading && "animate-spin")} />
                  </button>

                  <button
                    type="button"
                    disabled={filteredLogs.length === 0}
                    onClick={copySelectedLogs}
                    className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[11px] text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
                    title="复制当前日志"
                  >
                    <Copy className="h-3 w-3" />
                  </button>
                </div>
              </div>

              {logsError && (
                <div className="mb-2 rounded-lg border border-red-500/35 bg-red-500/10 px-2.5 py-1.5 text-[11px] text-red-300">
                  {logsError}
                </div>
              )}

              <div
                ref={logContainerRef}
                className="h-[510px] overflow-y-auto rounded-lg border border-zinc-800/90 bg-zinc-950/95 p-2 font-mono text-[11px]"
              >
                {logsLoading && logEntries.length === 0 ? (
                  <div className="py-12 text-center text-zinc-500">
                    {managerKind === "scm"
                      ? "正在拉取 Windows EventLog 日志..."
                      : managerKind === "launchd"
                        ? "正在拉取 log show 日志..."
                        : "正在拉取 journalctl 日志..."}
                  </div>
                ) : filteredLogs.length === 0 ? (
                  <div className="py-12 text-center text-zinc-500">暂无匹配的服务日志</div>
                ) : (
                  <div className="space-y-1">
                    {filteredLogs.map((entry, idx) => (
                      <div
                        key={idx}
                        className="flex items-start gap-1.5 rounded px-1.5 py-0.5 hover:bg-zinc-900/75"
                      >
                        <span
                          className={clsx(
                            "mt-0.5 shrink-0 rounded border px-1 py-0.2 text-center text-[10px] uppercase",
                            entry.level.length > 6 ? "min-w-[52px]" : "w-12",
                            logLevelBadgeTone(entry.level)
                          )}
                        >
                          {entry.level}
                        </span>
                        {entry.time && (
                          <span className="shrink-0 text-zinc-500 tabular-nums">{entry.time}</span>
                        )}
                        <span className="min-w-0 flex-1 break-all text-zinc-200">
                          {entry.message}
                        </span>
                      </div>
                    ))}
                  </div>
                )}
              </div>
            </section>
          )}
        </div>
      )}

      {/* Sub-tab 2: Resource Usage + CPU/Mem Trend Chart */}
      {subTab === "resources" && (
        <div className="space-y-4">
          <MultiLineChart
            title="整机 CPU 与内存使用率趋势"
            subtitle="近 24 小时历史 · 支持时间段切换与滚轮缩放"
            series={[
              { key: "cpu_pct", label: "CPU 使用率", color: "#38bdf8" },
              { key: "mem_used_pct", label: "内存占用率", color: "#f59e0b" },
            ]}
            data={resourceChartData}
            minY={0}
            maxY={100}
            formatValue={(v) => `${v.toFixed(1)}%`}
          />

          {topMemServices.length > 0 && (
            <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
              <div className="mb-2.5 text-xs font-semibold text-zinc-200">
                {managerKind === "systemd" ? "Systemd 服务内存占用排行（MemoryCurrent）" : `${managerMeta.tabTitle}内存占用排行`}
              </div>
              <div className="grid gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
                {topMemServices.map((s) => (
                  <button
                    key={s.name}
                    type="button"
                    onClick={() => {
                      setSelectedUnit(s.name);
                      setSubTab("services");
                    }}
                    className="flex items-center justify-between rounded-lg border border-zinc-800 bg-zinc-950/80 px-3 py-2 text-left text-xs hover:border-zinc-700"
                  >
                    <div className="min-w-0 pr-2">
                      <div className="truncate font-mono font-medium text-zinc-200">{s.name}</div>
                      <div className="mt-0.5 text-[11px] text-zinc-500">
                        CPU 累计：{formatCPUTime(s.cpu_usage_nsec)} · PID {s.main_pid || "-"}
                      </div>
                    </div>
                    <span className="shrink-0 font-mono font-semibold text-sky-300 tabular-nums">
                      {formatBytes(s.memory_bytes ?? 0)}
                    </span>
                  </button>
                ))}
              </div>
            </section>
          )}

          <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-3">
              <div className="flex flex-wrap items-center gap-1.5 text-xs">
                <span className="mr-1 text-zinc-400">排序：</span>
                {(
                  [
                    { id: "cpu", label: "CPU%" },
                    { id: "rss", label: "RSS 内存" },
                    { id: "io", label: "硬盘 IO" },
                    { id: "net", label: "网络速率" },
                    { id: "pid", label: "PID" },
                  ] as const
                ).map((s) => (
                  <button
                    key={s.id}
                    type="button"
                    onClick={() => setProcSort((p) => toggleSortState(p, s.id, s.id === "pid" ? "asc" : "desc"))}
                    className={clsx(
                      "bp-btn rounded-lg border px-2.5 py-1 text-xs",
                      procSort.key === s.id
                        ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                        : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                    )}
                  >
                    {s.label}
                  </button>
                ))}
              </div>

              <div className="relative">
                <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
                <input
                  type="text"
                  value={procSearch}
                  onChange={(e) => setProcSearch(e.target.value)}
                  placeholder="搜索进程名、PID、归属服务..."
                  className="w-56 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
                />
              </div>
            </div>

            <div className="max-h-[540px] overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
              {sortedProcesses.length === 0 ? (
                <div className="py-12 text-center text-xs text-zinc-500">
                  {snapLoading ? "正在采集进程资源占用..." : "暂无匹配进程"}
                </div>
              ) : (
                <table className="w-full border-collapse text-left text-xs">
                  <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                    <tr>
                      <SortableTh label="PID / PPID" sortKey="pid" sort={procSort} defaultDir="asc" onSort={(k, d) => setProcSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="进程命令" sortKey="command" sort={procSort} defaultDir="asc" onSort={(k, d) => setProcSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="归属服务" sortKey="unit" sort={procSort} defaultDir="asc" onSort={(k, d) => setProcSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="CPU%" sortKey="cpu" sort={procSort} defaultDir="desc" onSort={(k, d) => setProcSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="RSS / MEM%" sortKey="rss" sort={procSort} defaultDir="desc" onSort={(k, d) => setProcSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="硬盘 IO (读/写)" sortKey="io" sort={procSort} defaultDir="desc" onSort={(k, d) => setProcSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="网络 (收/发)" sortKey="net" sort={procSort} defaultDir="desc" onSort={(k, d) => setProcSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="STAT" sortKey="stat" sort={procSort} defaultDir="asc" onSort={(k, d) => setProcSort((p) => toggleSortState(p, k, d))} className="px-3" />
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-zinc-800/70 tabular-nums">
                    {sortedProcesses.map((p) => (
                      <tr key={p.pid} className="hover:bg-zinc-900/70">
                        <td className="px-3 py-2 font-mono text-zinc-300">
                          {p.pid}
                          <span className="ml-1 text-[10px] text-zinc-500">/ {p.ppid}</span>
                        </td>
                        <td className="px-3 py-2 font-mono font-medium text-zinc-100">
                          {p.command}
                        </td>
                        <td className="px-3 py-2">
                          {p.unit ? (
                            <button
                              type="button"
                              onClick={() => {
                                setSelectedUnit(p.unit!);
                                setSubTab("services");
                              }}
                              className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 font-mono text-[11px] text-sky-300 hover:bg-sky-500/20"
                            >
                              {p.unit}
                            </button>
                          ) : (
                            <span className="text-zinc-500">-</span>
                          )}
                        </td>
                        <td className="px-3 py-2 font-mono text-zinc-200 whitespace-nowrap">
                          {p.cpu_pct.toFixed(1)}%
                        </td>
                        <td className="px-3 py-2 font-mono text-zinc-200 whitespace-nowrap">
                          {formatBytes(p.rss_bytes)}
                          <span className="ml-1.5 text-[11px] text-zinc-500">
                            ({p.mem_pct.toFixed(1)}%)
                          </span>
                        </td>
                        <td className="px-3 py-2 font-mono text-[11px] text-zinc-300 whitespace-nowrap">
                          {formatRate(p.disk_read_bps)} / {formatRate(p.disk_write_bps)}
                        </td>
                        <td className="px-3 py-2 font-mono text-[11px] text-zinc-300 whitespace-nowrap">
                          {formatRate(p.net_rx_bps)} / {formatRate(p.net_tx_bps)}
                        </td>
                        <td className="px-3 py-2 font-mono text-[11px] text-zinc-400">{p.stat}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              )}
            </div>
          </section>
        </div>
      )}

      {/* Sub-tab 3: Disk IO Status + Trend Chart + Per-Service Disk IO */}
      {subTab === "disk" && (
        <div className="space-y-4">
          {saturatedDiskSummaries.length > 0 && (
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-red-500/35 bg-red-500/10 px-3.5 py-2 text-[11px] text-red-300">
              <span className="inline-flex items-center gap-1.5">
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                检测到 {saturatedDiskSummaries.length} 个块设备 IO 吃满：
                {saturatedDiskSummaries.map((s) => `${s.disk.name}（${DISK_SATURATION_LABELS[s.level].label}）`).join("、")}
              </span>
              {onOpenPerf && (
                <button
                  type="button"
                  onClick={onOpenPerf}
                  className="bp-btn inline-flex items-center gap-1 rounded-lg border border-red-500/45 bg-red-500/15 px-2 py-1 text-[11px] text-red-200 hover:bg-red-500/25"
                >
                  <Gauge className="h-3 w-3" />
                  查看性能分析
                </button>
              )}
            </div>
          )}
          <MultiLineChart
            title="物理磁盘总读写吞吐趋势"
            subtitle="近 24 小时历史 · 支持时间段切换与滚轮缩放"
            series={[
              { key: "disk_read_bps", label: "读取速率", color: "#10b981" },
              { key: "disk_write_bps", label: "写入速率", color: "#f59e0b" },
            ]}
            data={diskChartData}
            formatValue={(v) => formatRate(v)}
          />

          <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
            <div className="mb-2.5 flex items-center justify-between text-xs font-semibold text-zinc-200">
              <span>块设备与阵列实时硬盘 IO 状态（/proc/diskstats）</span>
              <span className="font-normal text-[11px] text-zinc-500">
                共 {disks.length} 个设备
              </span>
            </div>
            <div className="max-h-[380px] overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
              {disks.length === 0 ? (
                <div className="py-10 text-center text-xs text-zinc-500">暂无磁盘 IO 数据</div>
              ) : (
                <table className="w-full border-collapse text-left text-xs tabular-nums">
                  <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                    <tr>
                      <SortableTh label="设备" sortKey="name" sort={diskSort} defaultDir="asc" onSort={(k, d) => setDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="型号 / 容量" sortKey="size" sort={diskSort} defaultDir="desc" onSort={(k, d) => setDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="读取速率" sortKey="read_bps" sort={diskSort} defaultDir="desc" onSort={(k, d) => setDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="写入速率" sortKey="write_bps" sort={diskSort} defaultDir="desc" onSort={(k, d) => setDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="读 / 写 IOPS" sortKey="iops" sort={diskSort} defaultDir="desc" onSort={(k, d) => setDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="队列 / Await" sortKey="await" sort={diskSort} defaultDir="desc" onSort={(k, d) => setDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="忙碌率 %util" sortKey="util" sort={diskSort} defaultDir="desc" onSort={(k, d) => setDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-zinc-800/70">
                    {sortedDisks.map((d) => (
                      <tr key={d.name} className="hover:bg-zinc-900/70">
                        <td className="px-3 py-2 font-mono font-medium text-zinc-100">
                          <span>{d.name}</span>
                          {d.kind === "raid" && (
                            <span className="ml-1.5 rounded border border-sky-500/35 bg-sky-500/15 px-1 text-[10px] text-sky-300">
                              RAID
                            </span>
                          )}
                        </td>
                        <td className="px-3 py-2 text-zinc-400">
                          {d.model || "-"}
                          {d.size_bytes ? ` · ${formatBytes(d.size_bytes)}` : ""}
                        </td>
                        <td className="px-3 py-2 font-mono text-emerald-300">
                          {formatRate(d.read_bps)}
                        </td>
                        <td className="px-3 py-2 font-mono text-amber-300">
                          {formatRate(d.write_bps)}
                        </td>
                        <td className="px-3 py-2 font-mono text-zinc-300">
                          {d.read_iops.toFixed(1)} / {d.write_iops.toFixed(1)}
                        </td>
                        <td className="px-3 py-2 font-mono text-zinc-400">
                          Q={d.in_flight} · {d.await_ms ? `${d.await_ms.toFixed(1)}ms` : "-"}
                        </td>
                        <td className="px-3 py-2 w-36">
                          <div className="flex items-center gap-2">
                            <span className="w-11 font-mono text-zinc-200">{d.util_pct.toFixed(1)}%</span>
                            <div className="h-1.5 flex-1 overflow-hidden rounded-full bg-zinc-800">
                              <div
                                className={clsx(
                                  "h-full rounded-full",
                                  d.util_pct > 80
                                    ? "bg-red-400"
                                    : d.util_pct > 45
                                      ? "bg-amber-400"
                                      : "bg-emerald-400"
                                )}
                                style={{ width: `${Math.min(100, d.util_pct)}%` }}
                              />
                            </div>
                          </div>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              )}
            </div>
          </section>

          <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
            <div className="mb-2.5 flex items-center justify-between text-xs font-semibold text-zinc-200">
              <span>
                {managerKind === "systemd"
                  ? "各服务硬盘 IO 占用（按 /proc/<pid>/io 聚合 cgroup 服务）"
                  : `${managerMeta.tabTitle}硬盘 IO 占用`}
              </span>
              <span className="font-normal text-[11px] text-zinc-500">点击服务可查看日志</span>
            </div>
            <div className="max-h-[420px] overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
              {serviceDiskIOList.length === 0 ? (
                <div className="py-10 text-center text-xs text-zinc-500">暂无活跃服务 IO 数据</div>
              ) : (
                <table className="w-full border-collapse text-left text-xs tabular-nums">
                  <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                    <tr>
                      <SortableTh label={managerMeta.unitTerm} sortKey="name" sort={svcDiskSort} defaultDir="asc" onSort={(k, d) => setSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="PID" sortKey="pid" sort={svcDiskSort} defaultDir="asc" onSort={(k, d) => setSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="读取速率" sortKey="read" sort={svcDiskSort} defaultDir="desc" onSort={(k, d) => setSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="写入速率" sortKey="write" sort={svcDiskSort} defaultDir="desc" onSort={(k, d) => setSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="总硬盘吞吐" sortKey="total" sort={svcDiskSort} defaultDir="desc" onSort={(k, d) => setSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="内存占用" sortKey="mem" sort={svcDiskSort} defaultDir="desc" onSort={(k, d) => setSvcDiskSort((p) => toggleSortState(p, k, d))} className="px-3" />
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-zinc-800/70">
                    {serviceDiskIOList.map((s) => {
                      const totalIO = (s.disk_read_bps ?? 0) + (s.disk_write_bps ?? 0);
                      return (
                        <tr
                          key={s.name}
                          onClick={() => {
                            setSelectedUnit(s.name);
                            setSubTab("services");
                          }}
                          className="cursor-pointer hover:bg-zinc-900/70"
                        >
                          <td className="px-3 py-2 font-mono font-medium text-sky-300">
                            {s.name}
                          </td>
                          <td className="px-3 py-2 font-mono text-zinc-400">{s.main_pid || "-"}</td>
                          <td className="px-3 py-2 font-mono text-emerald-300">
                            {formatRate(s.disk_read_bps)}
                          </td>
                          <td className="px-3 py-2 font-mono text-amber-300">
                            {formatRate(s.disk_write_bps)}
                          </td>
                          <td
                            className={clsx(
                              "px-3 py-2 font-mono font-semibold",
                              totalIO > 0 ? "text-zinc-100" : "text-zinc-500"
                            )}
                          >
                            {formatRate(totalIO)}
                          </td>
                          <td className="px-3 py-2 font-mono text-zinc-400">
                            {s.memory_bytes ? formatBytes(s.memory_bytes) : "-"}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              )}
            </div>
          </section>
        </div>
      )}

      {/* Sub-tab 4: Network Trend Chart + Per-Service Net IO + Ports + NICs */}
      {subTab === "network" && (
        <div className="space-y-4">
          <MultiLineChart
            title="整机网络上下行总吞吐趋势"
            subtitle="近 24 小时历史 · 支持时间段切换与滚轮缩放"
            series={[
              { key: "net_rx_bps", label: "总下行 RX", color: "#10b981" },
              { key: "net_tx_bps", label: "总上行 TX", color: "#38bdf8" },
            ]}
            data={netChartData}
            formatValue={(v) => formatRate(v)}
          />

          <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
            <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2 text-xs font-semibold text-zinc-200">
              <span>各服务网络上下行速率（按活跃 TCP 套接字归属服务实时统计）</span>
              <span className="font-normal text-[11px] text-zinc-500">
                共 {serviceNetList.length} 个有活跃连接的服务
              </span>
            </div>
            <div className="max-h-72 overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
              {serviceNetList.length === 0 ? (
                <div className="py-8 text-center text-xs text-zinc-500">
                  暂无关联到系统服务的活跃 TCP 套接字流量
                </div>
              ) : (
                <table className="w-full border-collapse text-left text-xs tabular-nums">
                  <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                    <tr>
                      <SortableTh label={managerMeta.unitTerm} sortKey="name" sort={svcNetSort} defaultDir="asc" onSort={(k, d) => setSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="活跃 TCP 连接" sortKey="conns" sort={svcNetSort} defaultDir="desc" onSort={(k, d) => setSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="下行速率 RX" sortKey="rx" sort={svcNetSort} defaultDir="desc" onSort={(k, d) => setSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="上行速率 TX" sortKey="tx" sort={svcNetSort} defaultDir="desc" onSort={(k, d) => setSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="总速率" sortKey="total" sort={svcNetSort} defaultDir="desc" onSort={(k, d) => setSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-zinc-800/70">
                    {serviceNetList.map((s) => {
                      const totalNet = (s.net_rx_bps ?? 0) + (s.net_tx_bps ?? 0);
                      return (
                        <tr
                          key={s.name}
                          onClick={() => {
                            setSelectedUnit(s.name);
                            setSubTab("services");
                          }}
                          className="cursor-pointer hover:bg-zinc-900/70"
                        >
                          <td className="px-3 py-2 font-mono font-medium text-sky-300">
                            {s.name}
                          </td>
                          <td className="px-3 py-2 font-mono text-zinc-300">{s.tcp_conns ?? 0}</td>
                          <td className="px-3 py-2 font-mono text-emerald-300">
                            {formatRate(s.net_rx_bps)}
                          </td>
                          <td className="px-3 py-2 font-mono text-sky-300">
                            {formatRate(s.net_tx_bps)}
                          </td>
                          <td
                            className={clsx(
                              "px-3 py-2 font-mono font-semibold",
                              totalNet > 0 ? "text-zinc-100" : "text-zinc-500"
                            )}
                          >
                            {formatRate(totalNet)}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              )}
            </div>
          </section>

          <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-3">
              <div className="flex items-center gap-1.5">
                {(
                  [
                    { id: "all", label: "全部协议" },
                    { id: "tcp", label: "TCP" },
                    { id: "udp", label: "UDP" },
                  ] as const
                ).map((f) => (
                  <button
                    key={f.id}
                    type="button"
                    onClick={() => setProtoFilter(f.id)}
                    className={clsx(
                      "bp-btn rounded-lg border px-2.5 py-1 text-xs",
                      protoFilter === f.id
                        ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                        : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                    )}
                  >
                    {f.label}
                  </button>
                ))}
              </div>

              <div className="relative">
                <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
                <input
                  type="text"
                  value={portSearch}
                  onChange={(e) => setPortSearch(e.target.value)}
                  placeholder="搜索端口、监听地址、进程..."
                  className="w-56 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
                />
              </div>
            </div>

            <div className="max-h-[420px] overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
              {filteredPorts.length === 0 ? (
                <div className="py-10 text-center text-xs text-zinc-500">暂无匹配的监听端口</div>
              ) : (
                <table className="w-full border-collapse text-left text-xs">
                  <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                    <tr>
                      <SortableTh label="协议" sortKey="proto" sort={portSort} defaultDir="asc" onSort={(k, d) => setPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="端口" sortKey="port" sort={portSort} defaultDir="asc" onSort={(k, d) => setPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="监听地址" sortKey="address" sort={portSort} defaultDir="asc" onSort={(k, d) => setPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="PID" sortKey="pid" sort={portSort} defaultDir="asc" onSort={(k, d) => setPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="进程" sortKey="process" sort={portSort} defaultDir="asc" onSort={(k, d) => setPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="关联服务" sortKey="unit" sort={portSort} defaultDir="asc" onSort={(k, d) => setPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-zinc-800/70 tabular-nums">
                    {filteredPorts.map((p, idx) => {
                      const isWildcard = p.address === "0.0.0.0" || p.address === "::" || p.address === "*";
                      const unit = p.pid ? pidToUnit.get(p.pid) : undefined;
                      return (
                        <tr
                          key={`${p.proto}-${p.address}-${p.port}-${idx}`}
                          className="hover:bg-zinc-900/70"
                        >
                          <td className="px-3 py-2 font-mono uppercase text-zinc-300">{p.proto}</td>
                          <td className="px-3 py-2 font-mono font-semibold text-emerald-300">
                            {p.port}
                          </td>
                          <td className="px-3 py-2 font-mono">
                            <span
                              className={clsx(
                                "rounded border px-1.5 py-0.5 text-[11px]",
                                isWildcard
                                  ? "border-amber-500/35 bg-amber-500/10 text-amber-300"
                                  : "border-zinc-700 bg-zinc-900 text-zinc-300"
                              )}
                            >
                              {p.address}
                            </span>
                          </td>
                          <td className="px-3 py-2 font-mono text-zinc-400">{p.pid || "-"}</td>
                          <td className="px-3 py-2 font-mono text-zinc-200">{p.process || "-"}</td>
                          <td className="px-3 py-2">
                            {unit ? (
                              <button
                                type="button"
                                onClick={() => {
                                  setSelectedUnit(unit);
                                  setSubTab("services");
                                }}
                                className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 font-mono text-[11px] text-sky-300 hover:bg-sky-500/20"
                              >
                                {unit}
                              </button>
                            ) : (
                              <span className="text-zinc-500">-</span>
                            )}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              )}
            </div>
          </section>

          {interfaces.length > 0 && (
            <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
              <div className="mb-2.5 text-xs font-semibold text-zinc-200">
                网卡接口实时速率与累计流量（/proc/net/dev）
              </div>
              <div className="max-h-72 overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
                <table className="w-full border-collapse text-left text-xs tabular-nums">
                  <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
                    <tr>
                      <SortableTh label="接口" sortKey="name" sort={ifaceSort} defaultDir="asc" onSort={(k, d) => setIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="实时下行 RX" sortKey="rx_bps" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => setIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="实时上行 TX" sortKey="tx_bps" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => setIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="累计 RX" sortKey="rx_bytes" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => setIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="累计 TX" sortKey="tx_bytes" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => setIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                      <SortableTh label="错包 / 丢包" sortKey="errors" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => setIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-zinc-800/70">
                    {sortedInterfaces.map((iface) => {
                      const hasDrops = iface.rx_errs + iface.rx_drop + iface.tx_errs + iface.tx_drop > 0;
                      return (
                        <tr key={iface.name} className="hover:bg-zinc-900/70">
                          <td className="px-3 py-2 font-mono font-medium text-zinc-200">
                            {iface.name}
                          </td>
                          <td className="px-3 py-2 font-mono text-emerald-300">
                            {formatRate(iface.rx_bps)}
                          </td>
                          <td className="px-3 py-2 font-mono text-sky-300">
                            {formatRate(iface.tx_bps)}
                          </td>
                          <td className="px-3 py-2 font-mono text-zinc-400">
                            {formatBytes(iface.rx_bytes)}
                          </td>
                          <td className="px-3 py-2 font-mono text-zinc-400">
                            {formatBytes(iface.tx_bytes)}
                          </td>
                          <td
                            className={clsx(
                              "px-3 py-2 font-mono",
                              hasDrops ? "text-amber-300" : "text-zinc-500"
                            )}
                          >
                            RX {iface.rx_errs}/{iface.rx_drop} · TX {iface.tx_errs}/{iface.tx_drop}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            </section>
          )}
        </div>
      )}

      {/* Confirmation dialog for protected core services / bp-agent restart */}
      {confirmAction && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-xs">
          <div className="w-full max-w-md rounded-xl border border-zinc-700 bg-zinc-900 p-5 shadow-2xl">
            <div className="flex items-start gap-3">
              <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-amber-500/40 bg-amber-500/15 text-amber-300">
                <AlertTriangle className="h-5 w-5" />
              </div>
              <div>
                <h4 className="text-sm font-semibold text-zinc-100">
                  确认执行 {confirmAction.operation} {confirmAction.unit}？
                </h4>
                <p className="mt-1.5 text-xs leading-relaxed text-zinc-400">
                  {confirmAction.reason}
                </p>
              </div>
            </div>
            <div className="mt-5 flex justify-end gap-2">
              <button
                type="button"
                onClick={() => setConfirmAction(null)}
                className="bp-btn rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:border-zinc-600"
              >
                取消
              </button>
              <button
                type="button"
                onClick={() => {
                  const target = confirmAction;
                  setConfirmAction(null);
                  void executeServiceControl(target.unit, target.operation);
                }}
                className="bp-btn rounded-lg border border-amber-500/50 bg-amber-500/20 px-3 py-1.5 text-xs font-medium text-amber-200 hover:bg-amber-500/30"
              >
                确认执行
              </button>
            </div>
          </div>
        </div>
      )}

      {editingUnit && (
        <SystemdUnitEditorModal
          node={node}
          unit={editingUnit}
          onClose={() => setEditingUnit(null)}
          onSaved={() => {
            window.setTimeout(() => {
              void fetchSnapshot(true);
            }, 600);
          }}
        />
      )}
    </div>
  );
}
