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
  Loader2,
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
import { AIServicesView } from "./AIServicesView";
import { useConsoleRole } from "./ConsoleAuth";
import { HardwareTwinCanvas } from "./HardwareTwinCanvas";
import { ErrorBoundary } from "./ErrorBoundary";
import { NodePkgSourcesView } from "./NodePkgSourcesView";
import { NodeDisksView } from "./NodeDisksView";
import { NodeFilesView } from "./NodeFilesView";
import { NodeKernelLogsView } from "./NodeKernelLogsView";
import { NodeNetworkView } from "./NodeNetworkView";
import { NodePerfAnalysisView } from "./NodePerfAnalysisView";
import { NodeRuntimeView } from "./NodeRuntimeView";
import { NodeSensorsView } from "./NodeSensorsView";
import { NodeServicesView } from "./NodeServicesView";
import { NodeWebServicesView } from "./NodeWebServicesView";

const LazyNodeTerminalView = lazy(() =>
  import("./NodeTerminalView").then((m) => ({ default: m.NodeTerminalView }))
);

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

  return (
    <div className="space-y-4">
      {/* Shared Host Header + Sub-Nav */}
      <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-4 pt-3">
        <div className="flex flex-wrap items-center justify-between gap-3 pb-3">
          <div className="flex items-center gap-3">
            <button
              type="button"
              onClick={onBack}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100"
            >
              <ArrowLeft className="h-3.5 w-3.5" />
              返回概览
            </button>
            <div>
              <div className="flex flex-wrap items-center gap-2 text-sm font-semibold text-zinc-100">
                <span>{node.host.hostname}</span>
                {(node.host.dmi?.sys_vendor || node.host.dmi?.product_name) && (
                  <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-[10px] text-zinc-300">
                    {node.host.dmi?.sys_vendor} {node.host.dmi?.product_name}
                  </span>
                )}
                {node.host.bmc?.ip && (
                  <a
                    href={`/bmc?node=${encodeURIComponent(node.id)}&ip=${encodeURIComponent(node.host.bmc.ip)}`}
                    className="rounded border border-rose-500/35 bg-rose-500/10 px-1.5 py-0.5 font-mono text-[10px] text-rose-300 hover:bg-rose-500/20"
                    title={`本机带外 BMC (${node.host.bmc.mac || "ipmitool"})，点击跳转 BMC 管理页并自动定位`}
                  >
                    BMC {node.host.bmc.ip}
                  </a>
                )}
              </div>
              <p className="text-[11px] text-zinc-400 tabular-nums">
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
        <nav className="-mb-px flex items-center gap-1 overflow-x-auto border-t border-zinc-800/80 pt-1.5" aria-label="主机视图导航">
          <TabButton
            active={effectiveTab === "topology"}
            icon={<Cpu className="h-3.5 w-3.5" />}
            label="硬件拓扑"
            onClick={() => switchTab("topology")}
          />
          {hasAIServices && (
            <TabButton
              active={effectiveTab === "ai"}
              icon={<Sparkles className="h-3.5 w-3.5" />}
              label="AI 服务"
              badge={aiServiceCount > 0 ? String(aiServiceCount) : undefined}
              onClick={() => switchTab("ai")}
            />
          )}
          {role === "admin" && <>
          <TabButton
            active={effectiveTab === "terminal"}
            icon={<Terminal className="h-3.5 w-3.5" />}
            label="运维终端"
            onClick={() => switchTab("terminal")}
          />
          <TabButton
            active={effectiveTab === "files"}
            icon={<FolderOpen className="h-3.5 w-3.5" />}
            label="文件管理"
            onClick={() => switchTab("files")}
          />
          </>}
          <TabButton
            active={effectiveTab === "sensors"}
            icon={<Thermometer className="h-3.5 w-3.5" />}
            label="传感器"
            badge={sensorCount > 0 ? String(sensorCount) : undefined}
            onClick={() => switchTab("sensors")}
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
          />
          <TabButton
            active={effectiveTab === "services"}
            icon={<ServerCog className="h-3.5 w-3.5" />}
            label="服务与端口"
            badge={systemdServiceCount > 0 ? String(systemdServiceCount) : undefined}
            onClick={() => switchTab("services")}
          />
          <TabButton
            active={effectiveTab === "webservices"}
            icon={<Activity className="h-3.5 w-3.5" />}
            label="Web 服务"
            onClick={() => switchTab("webservices")}
          />
          <TabButton
            active={effectiveTab === "perf"}
            icon={<Cpu className="h-3.5 w-3.5" />}
            label="性能分析"
            onClick={() => switchTab("perf")}
          />
          <TabButton
            active={effectiveTab === "kernel"}
            icon={<ScrollText className="h-3.5 w-3.5" />}
            label="内核日志"
            badge={kernelAlertCount > 0 ? String(kernelAlertCount) : undefined}
            badgeTone="amber"
            onClick={() => switchTab("kernel")}
          />
          <TabButton
            active={effectiveTab === "network"}
            icon={<Network className="h-3.5 w-3.5" />}
            label="网络诊断"
            onClick={() => switchTab("network")}
          />
          <TabButton
            active={effectiveTab === "runtime"}
            icon={<Boxes className="h-3.5 w-3.5" />}
            label="容器与 VM"
            onClick={() => switchTab("runtime")}
          />
          <TabButton
            active={effectiveTab === "pkg"}
            icon={<Package className="h-3.5 w-3.5" />}
            label="软件源"
            onClick={() => switchTab("pkg")}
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
        {effectiveTab === "ai" ? (
          <AIServicesView
            nodes={[node]}
            nodeId={node.id}
            onDetailChange={(detail) =>
              setAiOverride({
                nodeId: node.id,
                presence: {
                  hasAI: detailHasAIServices(detail),
                  serviceCount: detail.services?.length ?? 0,
                },
              })
            }
          />
        ) : effectiveTab === "terminal" ? (
          <Suspense
            fallback={
              <div className="flex h-[560px] items-center justify-center rounded-xl border border-zinc-800/90 bg-zinc-900/60 text-xs text-zinc-400">
                <Loader2 className="mr-2 h-4 w-4 animate-spin text-sky-400" />
                正在加载运维终端...
              </div>
            }
          >
            <LazyNodeTerminalView node={node} />
          </Suspense>
        ) : effectiveTab === "files" ? (
          <NodeFilesView node={node} />
        ) : effectiveTab === "sensors" ? (
          <NodeSensorsView topo={topo} />
        ) : effectiveTab === "disks" ? (
          <NodeDisksView node={node} topo={topo} />
        ) : effectiveTab === "services" ? (
          <NodeServicesView node={node} topo={topo} onOpenPerf={() => switchTab("perf")} />
        ) : effectiveTab === "webservices" ? (
          <NodeWebServicesView node={node} topo={topo} />
        ) : effectiveTab === "perf" ? (
          <NodePerfAnalysisView node={node} topo={topo} />
        ) : effectiveTab === "kernel" ? (
          <NodeKernelLogsView node={node} topo={topo} />
        ) : effectiveTab === "network" ? (
          <NodeNetworkView node={node} topo={topo} />
        ) : effectiveTab === "runtime" ? (
          <NodeRuntimeView node={node} topo={topo} />
        ) : effectiveTab === "pkg" ? (
          <NodePkgSourcesView node={node} />
        ) : (
          <HardwareTwinCanvas
            node={node}
            topo={topo}
            embedded
            onBack={onBack}
            onSavedLayout={onSavedLayout}
          />
        )}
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
}: {
  active: boolean;
  icon: React.ReactNode;
  label: string;
  badge?: string;
  badgeTone?: "zinc" | "amber";
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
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
            "rounded px-1.5 py-0.2 text-[10px] tabular-nums",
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
