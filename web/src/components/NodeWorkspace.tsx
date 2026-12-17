import { Suspense, lazy, useCallback, useEffect, useState } from "react";
import clsx from "clsx";
import {
  Activity,
  ArrowLeft,
  Boxes,
  Cpu,
  Disc3,
  FolderOpen,
  Lightbulb,
  Network,
  Package,
  RefreshCw,
  ScrollText,
  ServerCog,
  Sparkles,
  Terminal,
  Thermometer,
} from "lucide-react";
import { toast } from "sonner";
import type { AINodeDetailResponse, NodeLayoutOverride, NodeRecord, NodeTopologyResponse } from "../types/backplane";
import { detailHasAIServices, resolveEffectiveNodeTab, resolveNodeAIPresence, type NodeAIPresence } from "../utils/aiPresence";
import { formatBytes } from "../utils/thermal";
import { useConsoleRole } from "./ConsoleAuth";
import { ErrorBoundary } from "./ErrorBoundary";

export type NodeTab =
  | "topology"
  | "ai"
  | "terminal"
  | "files"
  | "sensors"
  | "disks"
  | "services"
  | "webservices"
  | "perf"
  | "kernel"
  | "network"
  | "runtime"
  | "pkg";

// 各标签页视图的动态导入工厂（唯一来源）：lazy() 组件与 hover/focus 预取共用，
// 保证一个标签页只对应一个 chunk，且预取与渲染命中同一条 chunk 路径。
const tabImportFactories = {
  topology: () => import("./HardwareTwinCanvas").then((m) => ({ default: m.HardwareTwinCanvas })),
  ai: () => import("./AIServicesView").then((m) => ({ default: m.AIServicesView })),
  terminal: () => import("./NodeTerminalView").then((m) => ({ default: m.NodeTerminalView })),
  files: () => import("./NodeFilesView").then((m) => ({ default: m.NodeFilesView })),
  sensors: () => import("./NodeSensorsView").then((m) => ({ default: m.NodeSensorsView })),
  disks: () => import("./NodeDisksView").then((m) => ({ default: m.NodeDisksView })),
  services: () => import("./NodeServicesView").then((m) => ({ default: m.NodeServicesView })),
  webservices: () => import("./NodeWebServicesView").then((m) => ({ default: m.NodeWebServicesView })),
  perf: () => import("./NodePerfAnalysisView").then((m) => ({ default: m.NodePerfAnalysisView })),
  kernel: () => import("./NodeKernelLogsView").then((m) => ({ default: m.NodeKernelLogsView })),
  network: () => import("./NodeNetworkView").then((m) => ({ default: m.NodeNetworkView })),
  runtime: () => import("./NodeRuntimeView").then((m) => ({ default: m.NodeRuntimeView })),
  pkg: () => import("./NodePkgSourcesView").then((m) => ({ default: m.NodePkgSourcesView })),
};

const LazyHardwareTwinCanvas = lazy(tabImportFactories.topology);
const LazyAIServicesView = lazy(tabImportFactories.ai);
const LazyNodeTerminalView = lazy(tabImportFactories.terminal);
const LazyNodeFilesView = lazy(tabImportFactories.files);
const LazyNodeSensorsView = lazy(tabImportFactories.sensors);
const LazyNodeDisksView = lazy(tabImportFactories.disks);
const LazyNodeServicesView = lazy(tabImportFactories.services);
const LazyNodeWebServicesView = lazy(tabImportFactories.webservices);
const LazyNodePerfAnalysisView = lazy(tabImportFactories.perf);
const LazyNodeKernelLogsView = lazy(tabImportFactories.kernel);
const LazyNodeNetworkView = lazy(tabImportFactories.network);
const LazyNodeRuntimeView = lazy(tabImportFactories.runtime);
const LazyNodePkgSourcesView = lazy(tabImportFactories.pkg);

// 固定高度占位符：避免标签页切换时布局跳动（不用 spinner）。
const tabFallback = (
  <div className="flex h-[560px] items-center justify-center rounded-xl border border-zinc-800/90 bg-zinc-900/60 text-xs text-zinc-400">
    正在加载视图...
  </div>
);

function prefetchNodeTab(tab: NodeTab): void {
  // 预取失败（如网络抖动）静默忽略：真正渲染时 lazy() 会再次加载并由 ErrorBoundary 兜底
  tabImportFactories[tab]().catch(() => undefined);
}

interface NodeWorkspaceProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
  onBack: () => void;
  onSavedLayout: (layout: Record<string, NodeLayoutOverride>) => void;
}

function readTabFromURL(): NodeTab {
  const t = new URLSearchParams(window.location.search).get("tab");
  if (t === "disks" || t === "raid") {
    return "disks";
  }
  if (t === "pkg" || t === "apt") {
    return "pkg";
  }
  if (
    t === "ai" ||
    t === "terminal" ||
    t === "files" ||
    t === "sensors" ||
    t === "services" ||
    t === "webservices" ||
    t === "perf" ||
    t === "kernel" ||
    t === "network" ||
    t === "runtime" ||
    t === "topology"
  ) {
    return t;
  }
  return "topology";
}

export function NodeWorkspace({ node, topo, onBack, onSavedLayout }: NodeWorkspaceProps) {
  const role = useConsoleRole();
  const [activeTab, setActiveTab] = useState<NodeTab>(() => readTabFromURL());
  const [runningAction, setRunningAction] = useState<string | null>(null);
  const [aiOverride, setAiOverride] = useState<{ nodeId: string; presence: NodeAIPresence } | null>(null);

  useEffect(() => {
    setActiveTab(readTabFromURL());
  }, [node.id]);

  useEffect(() => {
    if (topo.ai_snapshot_ready) {
      setAiOverride(null);
    }
  }, [node.id, topo.ai_snapshot_ready, topo.has_ai_services, topo.ai_service_count]);

  // 当拓扑尚未携带 AI 快照（例如 Master 刚启动）或节点重新上线时，轻量探测一次节点 AI 状态。
  useEffect(() => {
    if (node.status !== "online" || topo.ai_snapshot_ready) {
      return;
    }
    let cancelled = false;
    void (async () => {
      try {
        const res = await fetch(`/api/v1/nodes/${encodeURIComponent(node.id)}/ai`);
        if (!res.ok || cancelled) return;
        const detail: AINodeDetailResponse = await res.json();
        if (cancelled) return;
        setAiOverride({
          nodeId: node.id,
          presence: {
            hasAI: detailHasAIServices(detail),
            serviceCount: detail.services?.length ?? 0,
          },
        });
      } catch {
        // ignore transient errors
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [node.id, node.status, topo.ai_snapshot_ready]);

  useEffect(() => {
    const onPopState = () => {
      setActiveTab(readTabFromURL());
    };
    window.addEventListener("popstate", onPopState);
    return () => window.removeEventListener("popstate", onPopState);
  }, []);

  const switchTab = useCallback((tab: NodeTab) => {
    setActiveTab(tab);
    const url = new URL(window.location.href);
    if (tab === "topology") {
      url.searchParams.delete("tab");
    } else {
      url.searchParams.set("tab", tab);
    }
    window.history.pushState(null, "", url.toString());
  }, []);

  // AIServicesView 的 onDetailChange：回调本身用 useCallback 稳定身份，且 presence
  // 未变化时保留原 state 引用（返回 prev 让 React 跳过重渲染），避免每次轮询响应都
  // 触发本组件重渲染并生成新回调，进而打断 AIServicesView 的 15s 轮询节奏。
  const handleAIDetailChange = useCallback(
    (detail: AINodeDetailResponse) => {
      const presence: NodeAIPresence = {
        hasAI: detailHasAIServices(detail),
        serviceCount: detail.services?.length ?? 0,
      };
      setAiOverride((prev) =>
        prev &&
        prev.nodeId === node.id &&
        prev.presence.hasAI === presence.hasAI &&
        prev.presence.serviceCount === presence.serviceCount
          ? prev
          : { nodeId: node.id, presence }
      );
    },
    [node.id]
  );

  const runQuickCommand = async (action: string, params?: Record<string, unknown>) => {
    setRunningAction(action);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ action, params }),
      });
      const data = await resp.json();
      if (!resp.ok || !data.ok) {
        toast.error(data.error || `指令失败 (HTTP ${resp.status})`);
        return;
      }
      toast.success(data.output || "指令执行成功");
    } catch (err) {
      toast.error(`远程执行异常: ${String(err)}`);
    } finally {
      setRunningAction(null);
    }
  };

  const sensorCount = (topo.sensors?.length ?? 0) + (topo.gpu_metrics?.length ?? 0);
  const raidArrays = topo.raid_arrays ?? [];
  const partitionCount =
    (node.last_heartbeat?.storage_partitions ?? node.host.storage_partitions)?.length ?? 0;
  const systemdServiceCount = topo.systemd_service_count ?? 0;
  const kernelAlertCount = topo.kernel_alerts?.length ?? 0;
  const currentOverride = aiOverride?.nodeId === node.id ? aiOverride.presence : null;
  const { hasAI: hasAIServices, serviceCount: aiServiceCount } = resolveNodeAIPresence(topo, currentOverride);
  const aiKnown = Boolean(topo.ai_snapshot_ready) || currentOverride !== null || node.status !== "online";
  const effectiveTab = resolveEffectiveNodeTab({
    activeTab,
    role,
    hasAIServices,
    aiKnown,
  });

  // 预取当前有效标签页（初始 URL 标签、以及无权限/无 AI 时的回退默认页）的 chunk。
  useEffect(() => {
    prefetchNodeTab(effectiveTab);
  }, [effectiveTab]);

  return (
    <div className="space-y-4">
      {/* Shared Host Header + Sub-Nav */}
      <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-3 pt-3 sm:px-4">
        <div className="flex flex-wrap items-center justify-between gap-3 pb-3">
          <div className="flex min-w-0 max-w-full items-center gap-3">
            <button
              type="button"
              onClick={onBack}
              className="bp-btn inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100"
            >
              <ArrowLeft className="h-3.5 w-3.5" />
              返回概览
            </button>
            <div className="min-w-0">
              <div className="flex flex-wrap items-center gap-2 text-sm font-semibold text-zinc-100">
                <span className="min-w-0 break-all">{node.host.hostname}</span>
                {(node.host.dmi?.sys_vendor || node.host.dmi?.product_name) && (
                  <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs text-zinc-300">
                    {node.host.dmi?.sys_vendor} {node.host.dmi?.product_name}
                  </span>
                )}
                {node.host.bmc?.ip && (
                  <a
                    href={`/bmc?node=${encodeURIComponent(node.id)}&ip=${encodeURIComponent(node.host.bmc.ip)}`}
                    className="rounded border border-rose-500/35 bg-rose-500/10 px-1.5 py-0.5 font-mono text-xs text-rose-300 hover:bg-rose-500/20"
                    title={`本机带外 BMC (${node.host.bmc.mac || "ipmitool"})，点击跳转 BMC 管理页并自动定位`}
                  >
                    BMC {node.host.bmc.ip}
                  </a>
                )}
              </div>
              <p className="text-[13px] text-zinc-400 tabular-nums">
                {node.host.cpu_model} · {node.host.cpu_cores}C ·{" "}
                {formatBytes(node.last_heartbeat?.mem_used_bytes ?? node.host.mem_used_bytes)}/
                {formatBytes(node.host.mem_total_bytes)}
                {node.last_heartbeat && ` · Load ${node.last_heartbeat.load1.toFixed(2)}`} · 采集{" "}
                {new Date(topo.collected_at_unix * 1000).toLocaleTimeString([], { hour12: false })}
              </p>
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            {role === "admin" && <button
              type="button"
              disabled={node.status !== "online" || runningAction !== null}
              onClick={() => runQuickCommand("chassis_identify", { seconds: 15 })}
              title="调用 ipmitool 点亮服务器面板 UID 定位灯 15 秒"
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-amber-500/50 hover:text-amber-300 disabled:opacity-40"
            >
              <Lightbulb className="h-3.5 w-3.5 text-amber-400" />
              {runningAction === "chassis_identify" ? "点亮中..." : "点亮定位灯"}
            </button>}

            {role !== "viewer" && <button
              type="button"
              disabled={node.status !== "online" || runningAction !== null}
              onClick={() => runQuickCommand("self_refresh")}
              title="远程通知节点立即采集最新硬件遥测"
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            >
              <RefreshCw className={clsx("h-3.5 w-3.5", runningAction === "self_refresh" && "animate-spin")} />
              立即采集
            </button>}
          </div>
        </div>

        {/* Sub-view navigation bar */}
        <nav
          className="-mb-px flex items-center gap-1 overflow-x-auto border-t border-zinc-800/80 pt-1.5 [-webkit-overflow-scrolling:touch] [scrollbar-width:thin] [scrollbar-color:rgba(113,113,122,0.5)_transparent]"
          aria-label="主机视图导航"
        >
          <TabButton
            active={effectiveTab === "topology"}
            icon={<Cpu className="h-3.5 w-3.5" />}
            label="硬件拓扑"
            onClick={() => switchTab("topology")}
            onPrefetch={() => prefetchNodeTab("topology")}
          />
          {hasAIServices && (
            <TabButton
              active={effectiveTab === "ai"}
              icon={<Sparkles className="h-3.5 w-3.5" />}
              label="AI 服务"
              badge={aiServiceCount > 0 ? String(aiServiceCount) : undefined}
              onClick={() => switchTab("ai")}
              onPrefetch={() => prefetchNodeTab("ai")}
            />
          )}
          {role === "admin" && <>
          <TabButton
            active={effectiveTab === "terminal"}
            icon={<Terminal className="h-3.5 w-3.5" />}
            label="运维终端"
            onClick={() => switchTab("terminal")}
            onPrefetch={() => prefetchNodeTab("terminal")}
          />
          <TabButton
            active={effectiveTab === "files"}
            icon={<FolderOpen className="h-3.5 w-3.5" />}
            label="文件管理"
            onClick={() => switchTab("files")}
            onPrefetch={() => prefetchNodeTab("files")}
          />
          </>}
          <TabButton
            active={effectiveTab === "sensors"}
            icon={<Thermometer className="h-3.5 w-3.5" />}
            label="传感器"
            badge={sensorCount > 0 ? String(sensorCount) : undefined}
            onClick={() => switchTab("sensors")}
            onPrefetch={() => prefetchNodeTab("sensors")}
          />
          <TabButton
            active={effectiveTab === "disks"}
            icon={<Disc3 className="h-3.5 w-3.5" />}
            label="磁盘管理"
            badge={
              raidArrays.length > 0
                ? `${raidArrays.length} RAID`
                : partitionCount > 0
                  ? String(partitionCount)
                  : undefined
            }
            onClick={() => switchTab("disks")}
            onPrefetch={() => prefetchNodeTab("disks")}
          />
          <TabButton
            active={effectiveTab === "services"}
            icon={<ServerCog className="h-3.5 w-3.5" />}
            label="服务与端口"
            badge={systemdServiceCount > 0 ? String(systemdServiceCount) : undefined}
            onClick={() => switchTab("services")}
            onPrefetch={() => prefetchNodeTab("services")}
          />
          <TabButton
            active={effectiveTab === "webservices"}
            icon={<Activity className="h-3.5 w-3.5" />}
            label="Web 服务"
            onClick={() => switchTab("webservices")}
            onPrefetch={() => prefetchNodeTab("webservices")}
          />
          <TabButton
            active={effectiveTab === "perf"}
            icon={<Cpu className="h-3.5 w-3.5" />}
            label="性能分析"
            onClick={() => switchTab("perf")}
            onPrefetch={() => prefetchNodeTab("perf")}
          />
          <TabButton
            active={effectiveTab === "kernel"}
            icon={<ScrollText className="h-3.5 w-3.5" />}
            label="内核日志"
            badge={kernelAlertCount > 0 ? String(kernelAlertCount) : undefined}
            badgeTone="amber"
            onClick={() => switchTab("kernel")}
            onPrefetch={() => prefetchNodeTab("kernel")}
          />
          <TabButton
            active={effectiveTab === "network"}
            icon={<Network className="h-3.5 w-3.5" />}
            label="网络诊断"
            onClick={() => switchTab("network")}
            onPrefetch={() => prefetchNodeTab("network")}
          />
          <TabButton
            active={effectiveTab === "runtime"}
            icon={<Boxes className="h-3.5 w-3.5" />}
            label="容器与 VM"
            onClick={() => switchTab("runtime")}
            onPrefetch={() => prefetchNodeTab("runtime")}
          />
          <TabButton
            active={effectiveTab === "pkg"}
            icon={<Package className="h-3.5 w-3.5" />}
            label="软件源"
            onClick={() => switchTab("pkg")}
            onPrefetch={() => prefetchNodeTab("pkg")}
          />
        </nav>
      </div>

      {/* Active sub-view */}
      <ErrorBoundary
        key={`${node.id}:${effectiveTab}`}
        title="当前主机子页面渲染异常"
        onBack={() => switchTab("topology")}
        backLabel="切回硬件拓扑"
      >
        <Suspense fallback={tabFallback}>
          {effectiveTab === "ai" ? (
            <LazyAIServicesView
              nodes={[node]}
              nodeId={node.id}
              onDetailChange={handleAIDetailChange}
            />
          ) : effectiveTab === "terminal" ? (
            <LazyNodeTerminalView node={node} />
          ) : effectiveTab === "files" ? (
            <LazyNodeFilesView node={node} />
          ) : effectiveTab === "sensors" ? (
            <LazyNodeSensorsView topo={topo} />
          ) : effectiveTab === "disks" ? (
            <LazyNodeDisksView node={node} topo={topo} />
          ) : effectiveTab === "services" ? (
            <LazyNodeServicesView node={node} topo={topo} onOpenPerf={() => switchTab("perf")} />
          ) : effectiveTab === "webservices" ? (
            <LazyNodeWebServicesView node={node} topo={topo} />
          ) : effectiveTab === "perf" ? (
            <LazyNodePerfAnalysisView node={node} topo={topo} />
          ) : effectiveTab === "kernel" ? (
            <LazyNodeKernelLogsView node={node} topo={topo} />
          ) : effectiveTab === "network" ? (
            <LazyNodeNetworkView node={node} topo={topo} />
          ) : effectiveTab === "runtime" ? (
            <LazyNodeRuntimeView node={node} topo={topo} />
          ) : effectiveTab === "pkg" ? (
            <LazyNodePkgSourcesView node={node} />
          ) : (
            <LazyHardwareTwinCanvas
              node={node}
              topo={topo}
              embedded
              onBack={onBack}
              onSavedLayout={onSavedLayout}
            />
          )}
        </Suspense>
      </ErrorBoundary>
    </div>
  );
}

function TabButton({
  active,
  icon,
  label,
  badge,
  badgeTone = "zinc",
  onClick,
  onPrefetch,
}: {
  active: boolean;
  icon: React.ReactNode;
  label: string;
  badge?: string;
  badgeTone?: "zinc" | "amber";
  onClick: () => void;
  onPrefetch?: () => void;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      onMouseEnter={onPrefetch}
      onFocus={onPrefetch}
      className={clsx(
        "inline-flex shrink-0 items-center gap-1.5 border-b-2 px-3 py-2 text-xs font-medium transition-colors",
        active
          ? "border-blue-500 text-zinc-100"
          : "border-transparent text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
      )}
    >
      {icon}
      <span>{label}</span>
      {badge && (
        <span
          className={clsx(
            "rounded px-1.5 py-0.2 text-xs tabular-nums",
            badgeTone === "amber"
              ? "bg-amber-500/20 text-amber-300"
              : "bg-zinc-800 text-zinc-300"
          )}
        >
          {badge}
        </span>
      )}
    </button>
  );
}
