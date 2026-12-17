/**
 * NodeServicesView 协调者：负责数据拉取（服务快照 / 指标历史 / 日志）、跨面板状态编排与
 * 服务控制/确认/编辑弹窗调度；四大子页签的展示分别委托给 services/ 下单一职责子组件。
 */
import { HOST_METRIC_SPAN_SEC } from "../utils/chartTime";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Activity,
  AlertTriangle,
  HardDrive,
  Network,
  Pause,
  Play,
  RefreshCw,
  ServerCog,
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
import { summarizeSaturatedDisks } from "../utils/perf";
import { isAbortError } from "../utils/api";
import { usePolling } from "../utils/usePolling";
import {
  isBackplaneCoreUnit,
  isPlatformUnsupported,
  isProtectedCoreUnit,
  isStartEnabled,
  friendlyControlErrorMessage,
  launchdProtectionNotice,
  matchesLogLevel,
  resolveCapabilities,
  resolveServiceManager,
  serviceMatchesSearch,
  SERVICE_MANAGER_LABELS,
  unsupportedBannerMessage,
  type ServiceControlOp,
} from "../utils/serviceManager";
import type { ChartDataPoint } from "./MultiLineChart";
import { SystemdUnitEditorModal } from "./SystemdUnitEditorModal";
import {
  type DiskSortKey,
  type LogLevelFilter,
  type NetIfaceSortKey,
  type PortSortKey,
  type ProcessSortKey,
  type ProtoFilter,
  type ServiceDiskSortKey,
  type ServiceFilter,
  type ServiceNetSortKey,
  type ServicesSubTab,
  type ServiceSortKey,
  type SortState,
} from "./services/formatters";
import { DiskSaturationAlertBar } from "./services/DiskSaturationAlertBar";
import { ServiceControlConfirmDialog, type ServiceControlConfirm } from "./services/ServiceControlConfirmDialog";
import { ServiceUnitsPanel } from "./services/ServiceUnitsPanel";
import { ServiceLogsPanel } from "./services/ServiceLogsPanel";
import { ProcessListPanel } from "./services/ProcessListPanel";
import { DiskIOTabPanel } from "./services/DiskIOTabPanel";
import { NetworkIOTabPanel } from "./services/NetworkIOTabPanel";

interface NodeServicesViewProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
  /** 可选：一键跳转主机「性能分析」页（磁盘 IO 吃满告警条使用） */
  onOpenPerf?: () => void;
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
  const [confirmAction, setConfirmAction] = useState<ServiceControlConfirm | null>(null);

  // Service logs pane
  const [logEntries, setLogEntries] = useState<ServiceLogEntry[]>([]);
  const [logsLoading, setLogsLoading] = useState(false);
  const [logsError, setLogsError] = useState<string | null>(null);
  const [logLines, setLogLines] = useState<100 | 200 | 500>(200);
  const [logLevel, setLogLevel] = useState<LogLevelFilter>("all");
  const [logSearch, setLogSearch] = useState("");
  const [logLiveRefresh, setLogLiveRefresh] = useState(false);
  const [logAutoScroll, setLogAutoScroll] = useState(true);
  const snapInFlightRef = useRef(false);
  const logsInFlightRef = useRef(false);
  // 始终指向最新的 fetchSnapshot：节点切换重置 effect 只依赖 node.id，
  // 通过 ref 调用，避免 fetchSnapshot 因连通性切换换身份而触发重置、卸载编辑器弹窗。
  const fetchSnapshotRef = useRef<(quiet?: boolean, signal?: AbortSignal) => Promise<void>>(
    async () => {}
  );
  // 服务快照 latest-wins 防护：单调递增序号标识最新一次请求；controller 中止上一次在途请求
  const snapReqSeqRef = useRef(0);
  const snapAbortRef = useRef<AbortController | null>(null);
  // 服务日志 latest-wins 防护：单调递增序号标识最新一次请求；controller 中止上一次在途请求
  const logsReqSeqRef = useRef(0);
  const logsAbortRef = useRef<AbortController | null>(null);
  // 当前生效的 (node.id, selectedUnit) 作用域快照：控制操作后的延迟刷新回调触发时用它校验最新值，防止串号
  const activeScopeRef = useRef({ nodeId: node.id, unit: selectedUnit });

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
    async (quiet = false, signal?: AbortSignal) => {
      if (quiet && snapInFlightRef.current) {
        return;
      }
      if (node.status !== "online") {
        setSnapError("主机当前离线，无法获取实时服务与性能指标（监听端口展示最近一次上报快照）");
        return;
      }
      if (signal?.aborted) return;
      // latest-wins：新请求取更大序号并中止上一次在途请求；切换节点/卸载时旧请求作废，
      // 迟到响应先比对序号，避免慢速旧节点的快照覆盖新节点。
      const seq = ++snapReqSeqRef.current;
      snapAbortRef.current?.abort();
      const controller = new AbortController();
      snapAbortRef.current = controller;
      if (signal) {
        signal.addEventListener("abort", () => controller.abort(), { once: true });
      }
      snapInFlightRef.current = true;
      if (!quiet) setSnapLoading(true);
      setSnapError(null);
      try {
        const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ action: "services_snapshot" }),
          signal: controller.signal,
        });
        const data = await resp.json();
        if (seq !== snapReqSeqRef.current) return;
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
        if (seq !== snapReqSeqRef.current) return;
        if (!isAbortError(err)) setSnapError(`请求服务快照异常: ${String(err)}`);
      } finally {
        // 仅最新请求清理在途标记与 loading，旧请求的 finally 不得干扰新节点的加载状态
        if (seq === snapReqSeqRef.current) {
          snapInFlightRef.current = false;
          if (!quiet) setSnapLoading(false);
        }
      }
    },
    [node.id, node.status]
  );
  fetchSnapshotRef.current = fetchSnapshot;

  // 指标历史：每 5 分钟拉取一次，切换节点（deps 变化）时中止旧请求
  useEffect(() => {
    setMetricHistory([]);
  }, [node.id]);
  usePolling(
    async (signal) => {
      try {
        const response = await fetch(`/api/v1/nodes/${node.id}/metrics/history`, { signal });
        if (!response.ok) return;
        const data = await response.json();
        if (signal.aborted || !Array.isArray(data.history)) return;
        const history = data.history as HostMetricSample[];
        const cutoff = Math.floor(Date.now() / 1000) - HOST_METRIC_SPAN_SEC;
        const latest = history[history.length - 1]?.ts ?? cutoff;
        setMetricHistory((prev) => [...history, ...prev.filter((sample) => sample.ts > latest)]);
      } catch {
        // Leave the last loaded history visible while the connection is unavailable.
      }
    },
    { intervalMs: 5 * 60 * 1000, deps: [node.id] }
  );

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
    const cutoff = ts - HOST_METRIC_SPAN_SEC;
    setMetricHistory((prev) => {
      const last = prev[prev.length - 1];
      if (last && last.ts >= ts) return prev;
      return [...prev.filter((p) => p.ts >= cutoff), sample];
    });
  }, [node.last_heartbeat, node.host.mem_total_bytes]);

  const fetchServiceLogs = useCallback(
    async (unit: string, quiet = false, externalSignal?: AbortSignal) => {
      if (quiet && logsInFlightRef.current) {
        return;
      }
      if (node.status !== "online") return;
      if (externalSignal?.aborted) return;
      // latest-wins：新请求取更大序号并中止上一次在途请求；迟到响应回来先比对序号，
      // 避免慢速旧服务的响应覆盖新服务的日志。
      const seq = ++logsReqSeqRef.current;
      logsAbortRef.current?.abort();
      const controller = new AbortController();
      logsAbortRef.current = controller;
      if (externalSignal) {
        externalSignal.addEventListener("abort", () => controller.abort(), { once: true });
      }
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
          signal: controller.signal,
        });
        const data = await resp.json();
        if (seq !== logsReqSeqRef.current) return;
        if (!resp.ok || !data.ok) {
          setLogsError(data.error || `读取 ${unit} 日志失败 (HTTP ${resp.status})`);
          return;
        }
        const list = Array.isArray(data.data?.entries) ? (data.data.entries as ServiceLogEntry[]) : [];
        setLogEntries(list);
      } catch (err) {
        if (seq !== logsReqSeqRef.current) return;
        if (!isAbortError(err)) setLogsError(`读取日志异常: ${String(err)}`);
      } finally {
        if (seq === logsReqSeqRef.current) {
          logsInFlightRef.current = false;
          if (!quiet) setLogsLoading(false);
        }
      }
    },
    [logLines, node.id, node.status]
  );

  // 节点切换/卸载时重置全部面板状态并拉取新快照；只依赖 node.id，
  // 同节点连通性切换（瞬断）不重置 editingUnit 与未保存草稿。
  useEffect(() => {
    setSnapshot(null);
    setSelectedUnit(null);
    setEditingUnit(null);
    setLogEntries([]);
    setLogLiveRefresh(false);
    setSnapLiveRefresh(false);
    void fetchSnapshotRef.current(false);
  }, [node.id]);

  // 连通性切换（同节点）：中止在途快照/日志请求并作废旧序号，防止迟到的离线期响应
  // 覆盖当前快照状态；重连后立即刷新快照。
  const statusRef = useRef(node.status);
  useEffect(() => {
    if (node.status === statusRef.current) return;
    statusRef.current = node.status;
    snapAbortRef.current?.abort();
    snapAbortRef.current = null;
    snapReqSeqRef.current += 1;
    logsAbortRef.current?.abort();
    logsAbortRef.current = null;
    logsReqSeqRef.current += 1;
    // 离线时 fetchSnapshot 仅写入离线提示，不触碰快照
    void fetchSnapshot(false);
  }, [node.status, fetchSnapshot]);

  // 切换节点或卸载时中止在途快照请求，并作废旧序号，防止迟到响应写入状态
  useEffect(() => {
    return () => {
      snapAbortRef.current?.abort();
      snapAbortRef.current = null;
      snapReqSeqRef.current += 1;
    };
  }, [node.id]);

  // 同步生效作用域快照，供控制操作后的延迟刷新回调在触发时校验
  useEffect(() => {
    activeScopeRef.current = { nodeId: node.id, unit: selectedUnit };
  }, [node.id, selectedUnit]);

  // 切换节点/服务/行数或卸载时中止在途日志请求，并作废旧序号，防止迟到响应写入状态
  useEffect(() => {
    return () => {
      logsAbortRef.current?.abort();
      logsAbortRef.current = null;
      logsReqSeqRef.current += 1;
    };
  }, [node.id, selectedUnit, logLines]);

  // 切换服务时清空上一服务的日志与错误，避免加载期间旧日志残留在新服务表头下
  useEffect(() => {
    setLogEntries([]);
    setLogsError(null);
  }, [selectedUnit]);

  useEffect(() => {
    if (!selectedUnit) return;
    void fetchServiceLogs(selectedUnit, false);
  }, [selectedUnit, logLines, fetchServiceLogs]);

  // 实时刷新开关（手动开启后由 usePolling 周期拉取；hidden 期间跳过，回到前台自动补跑）
  usePolling(
    async (signal) => {
      if (!selectedUnit) return;
      await fetchServiceLogs(selectedUnit, true, signal);
    },
    { intervalMs: 3000, enabled: logLiveRefresh && Boolean(selectedUnit) && node.status === "online", deps: [node.id, selectedUnit] }
  );

  usePolling(
    async (signal) => {
      await fetchSnapshot(true, signal);
    },
    { intervalMs: 5000, enabled: snapLiveRefresh && node.status === "online", deps: [node.id] }
  );

  const executeServiceControl = async (unit: string, operation: ServiceControlOp) => {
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
      const nodeIdAtSchedule = node.id;
      if (updated && snapshot) {
        setSnapshot((prev) =>
          prev
            ? {
                ...prev,
                services: (prev.services ?? []).map((s) => (s.name === updated.name ? updated : s)),
              }
            : prev
        );
      } else {
        window.setTimeout(() => {
          // 触发时校验节点未切换，防止旧节点的延迟刷新串到新节点
          if (activeScopeRef.current.nodeId !== nodeIdAtSchedule) return;
          void fetchSnapshot(true);
        }, operation === "restart" && (unit === "bp-agent.service" || unit === "backplaned.service") ? 3500 : 300);
      }
      if (selectedUnit === unit) {
        window.setTimeout(() => {
          // 触发时按当前 (node.id, selectedUnit) 校验：期间已切换节点或服务则跳过，防止旧单元刷新串号
          const scope = activeScopeRef.current;
          if (scope.nodeId !== nodeIdAtSchedule || scope.unit !== unit) return;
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

  const handleControlClick = (unit: string, operation: ServiceControlOp) => {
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

  // 跨页签联动：从资源/磁盘/网络面板点击服务名 → 选中服务并跳回服务页签
  const openServiceLogs = useCallback((unit: string) => {
    setSelectedUnit(unit);
    setSubTab("services");
  }, []);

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
      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2.5 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-3 py-2.5 sm:px-3.5">
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1.5">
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
                  "rounded border px-1.5 text-xs font-medium",
                  managerMeta.cls
                )}
                title={`服务管理器：${managerMeta.name}`}
              >
                {managerMeta.badge}
              </span>
            )}
            {services.length > 0 && (
              <span className="rounded bg-zinc-800/90 px-1.5 text-xs tabular-nums text-zinc-300">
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
              <span className="rounded bg-zinc-800/90 px-1.5 text-xs tabular-nums text-zinc-300">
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
              <span className="rounded bg-zinc-800/90 px-1.5 text-xs tabular-nums text-zinc-300">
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
            <span className="rounded bg-zinc-800/90 px-1.5 text-xs tabular-nums text-zinc-300">
              {ports.length}
            </span>
          </button>
        </div>

        <div className="flex flex-wrap items-center gap-2">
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
        <DiskSaturationAlertBar saturatedDiskSummaries={saturatedDiskSummaries} onOpenPerf={onOpenPerf} />
      )}

      {/* 平台不支持横幅：service_manager === "unsupported" 且 platform_supported === false */}
      {platformUnsupported && (
        <div className="flex items-start gap-2 rounded-xl border border-red-500/35 bg-red-500/10 px-3.5 py-2.5 text-xs text-red-300">
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
          <div className="space-y-0.5">
            <div className="font-medium">{unsupportedBannerMessage(managerKind)}</div>
            <div className="text-[13px] text-red-300/80">
              支持的服务管理器：Linux systemd / OpenRC / Alpine rc、macOS launchd、Windows SCM。
              其余子页（资源占用 / 硬盘 IO / 网络）仍可展示通用主机指标。
            </div>
          </div>
        </div>
      )}

      {/* Sub-tab 1: Systemd Services + Journald Logs */}
      {subTab === "services" && (
        <div className={clsx("grid gap-4", selectedUnit ? "lg:grid-cols-12" : "grid-cols-1")}>
          <ServiceUnitsPanel
            managerKind={managerKind}
            managerMeta={managerMeta}
            caps={caps}
            online={online}
            snapLoading={snapLoading}
            platformUnsupported={platformUnsupported}
            services={services}
            filteredServices={filteredServices}
            svcCounts={svcCounts}
            svcFilter={svcFilter}
            setSvcFilter={setSvcFilter}
            svcSearch={svcSearch}
            setSvcSearch={setSvcSearch}
            svcSort={svcSort}
            onSort={setSvcSort}
            selectedUnit={selectedUnit}
            setSelectedUnit={setSelectedUnit}
            setEditingUnit={setEditingUnit}
            controllingKey={controllingKey}
            handleControlClick={handleControlClick}
          />

          {/* Service Detail & Journald Log Panel */}
          {selectedUnit && (
            <ServiceLogsPanel
              managerKind={managerKind}
              selectedUnit={selectedUnit}
              selectedServiceObj={selectedServiceObj}
              logEntries={logEntries}
              filteredLogs={filteredLogs}
              logsLoading={logsLoading}
              logsError={logsError}
              logLines={logLines}
              setLogLines={setLogLines}
              logLevel={logLevel}
              setLogLevel={setLogLevel}
              logSearch={logSearch}
              setLogSearch={setLogSearch}
              logLiveRefresh={logLiveRefresh}
              setLogLiveRefresh={setLogLiveRefresh}
              logAutoScroll={logAutoScroll}
              setLogAutoScroll={setLogAutoScroll}
              fetchServiceLogs={fetchServiceLogs}
              copySelectedLogs={copySelectedLogs}
              onClose={() => {
                setLogLiveRefresh(false);
                setSelectedUnit(null);
              }}
            />
          )}
        </div>
      )}

      {/* Sub-tab 2: Resource Usage + CPU/Mem Trend Chart */}
      {subTab === "resources" && (
        <ProcessListPanel
          managerKind={managerKind}
          managerMeta={managerMeta}
          resourceChartData={resourceChartData}
          topMemServices={topMemServices}
          sortedProcesses={sortedProcesses}
          procSort={procSort}
          onSort={setProcSort}
          procSearch={procSearch}
          setProcSearch={setProcSearch}
          snapLoading={snapLoading}
          onOpenService={openServiceLogs}
        />
      )}

      {/* Sub-tab 3: Disk IO Status + Trend Chart + Per-Service Disk IO */}
      {subTab === "disk" && (
        <DiskIOTabPanel
          managerKind={managerKind}
          managerMeta={managerMeta}
          saturatedDiskSummaries={saturatedDiskSummaries}
          onOpenPerf={onOpenPerf}
          diskChartData={diskChartData}
          disks={disks}
          sortedDisks={sortedDisks}
          diskSort={diskSort}
          onDiskSort={setDiskSort}
          serviceDiskIOList={serviceDiskIOList}
          svcDiskSort={svcDiskSort}
          onSvcDiskSort={setSvcDiskSort}
          onOpenService={openServiceLogs}
        />
      )}

      {/* Sub-tab 4: Network Trend Chart + Per-Service Net IO + Ports + NICs */}
      {subTab === "network" && (
        <NetworkIOTabPanel
          managerMeta={managerMeta}
          netChartData={netChartData}
          serviceNetList={serviceNetList}
          svcNetSort={svcNetSort}
          onSvcNetSort={setSvcNetSort}
          filteredPorts={filteredPorts}
          protoFilter={protoFilter}
          setProtoFilter={setProtoFilter}
          portSearch={portSearch}
          setPortSearch={setPortSearch}
          portSort={portSort}
          onPortSort={setPortSort}
          pidToUnit={pidToUnit}
          interfaces={interfaces}
          sortedInterfaces={sortedInterfaces}
          ifaceSort={ifaceSort}
          onIfaceSort={setIfaceSort}
          onOpenService={openServiceLogs}
        />
      )}

      {/* Confirmation dialog for protected core services / bp-agent restart */}
      {confirmAction && (
        <ServiceControlConfirmDialog
          confirmAction={confirmAction}
          onCancel={() => setConfirmAction(null)}
          onConfirm={() => {
            const target = confirmAction;
            setConfirmAction(null);
            void executeServiceControl(target.unit, target.operation);
          }}
        />
      )}

      {editingUnit && (
        <SystemdUnitEditorModal
          node={node}
          unit={editingUnit}
          isOnline={online}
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