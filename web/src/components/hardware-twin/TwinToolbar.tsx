import clsx from "clsx";
import {
  ArrowLeft,
  Box,
  FileCode2,
  Flame,
  LayoutGrid,
  Lightbulb,
  Network,
  Pencil,
  RefreshCw,
  Save,
  Terminal,
  Undo2,
  X,
} from "lucide-react";
import type { NodeRecord, NodeTopologyResponse } from "../../types/backplane";
import { formatBytes } from "../../utils/thermal";

interface TwinToolbarProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
  embedded: boolean;
  topoMode: "2d" | "3d";
  onSwitchTopoMode: (mode: "2d" | "3d") => void;
  showHeatmap: boolean;
  onToggleHeatmap: () => void;
  showPeerLinks: boolean;
  onTogglePeerLinks: () => void;
  runningAction: string | null;
  onRunRemoteCommand: (action: string, params?: Record<string, unknown>) => void;
  onOpenIssueModal: () => void;
  editMode: boolean;
  undoCount: number;
  saving: boolean;
  onUndo: () => void;
  onCancelEdit: () => void;
  onSaveLayout: () => void;
  onEnterEdit: () => void;
  onBack: () => void;
}

/** 顶部工具栏：返回/节点信息、2D/3D 切换、视图开关、远程 BMC 操作与编辑控制 */
export function TwinToolbar({
  node,
  topo,
  embedded,
  topoMode,
  onSwitchTopoMode,
  showHeatmap,
  onToggleHeatmap,
  showPeerLinks,
  onTogglePeerLinks,
  runningAction,
  onRunRemoteCommand,
  onOpenIssueModal,
  editMode,
  undoCount,
  saving,
  onUndo,
  onCancelEdit,
  onSaveLayout,
  onEnterEdit,
  onBack,
}: TwinToolbarProps) {
  return (
    <div
      onClick={(e) => e.stopPropagation()}
      className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-4 py-2.5"
    >
      {!embedded ? (
        <div className="flex items-center gap-3">
          <button
            type="button"
            onClick={onBack}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100"
          >
            <ArrowLeft className="h-3.5 w-3.5" />
            返回集群
          </button>
          <div>
            <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
              <span>{node.host.hostname}</span>
              <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs text-zinc-300">
                {node.host.dmi?.sys_vendor} {node.host.dmi?.product_name}
              </span>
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
      ) : (
        <div className="flex items-center gap-2 text-xs text-zinc-400">
          <span>{topoMode === "3d" ? "服务器 3D 硬件蓝图视图" : "硬件空间平面拓扑视图"}</span>
        </div>
      )}

      <div className="flex flex-wrap items-center gap-2">
        <div className="flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-xs">
          <button
            type="button"
            onClick={() => onSwitchTopoMode("2d")}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 font-medium transition-colors",
              topoMode === "2d"
                ? "bg-sky-500/20 text-sky-300"
                : "text-zinc-400 hover:text-zinc-200"
            )}
          >
            <LayoutGrid className="h-3.5 w-3.5" />
            平面拓扑
          </button>
          <button
            type="button"
            onClick={() => onSwitchTopoMode("3d")}
            className={clsx(
              "bp-btn inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 font-medium transition-colors",
              topoMode === "3d"
                ? "bg-sky-500/20 text-sky-300"
                : "text-zinc-400 hover:text-zinc-200"
            )}
          >
            <Box className="h-3.5 w-3.5" />
            3D 拓扑图
          </button>
        </div>

        {topoMode === "2d" && (
          <>
            <button
              type="button"
              onClick={onToggleHeatmap}
              className={clsx(
                "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs",
                showHeatmap
                  ? "border-amber-500/40 bg-amber-500/10 text-amber-300"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400"
              )}
            >
              <Flame className="h-3.5 w-3.5" />
              总线热力
            </button>

            <button
              type="button"
              onClick={onTogglePeerLinks}
              className={clsx(
                "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs",
                showPeerLinks
                  ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-300"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400"
              )}
            >
              <Network className="h-3.5 w-3.5" />
              卡间互联
            </button>
          </>
        )}

        {!embedded && (
          <>
            <button
              type="button"
              disabled={node.status !== "online" || runningAction !== null}
              onClick={() => onRunRemoteCommand("chassis_identify", { seconds: 15 })}
              title="调用 ipmitool 点亮服务器面板 UID 定位灯 15 秒"
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-amber-500/50 hover:text-amber-300 disabled:opacity-40"
            >
              <Lightbulb className="h-3.5 w-3.5 text-amber-400" />
              {runningAction === "chassis_identify" ? "点亮中..." : "点亮定位灯"}
            </button>

            <button
              type="button"
              disabled={node.status !== "online" || runningAction !== null}
              onClick={() => onRunRemoteCommand("self_refresh")}
              title="远程通知节点立即采集最新硬件遥测"
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            >
              <RefreshCw className={clsx("h-3.5 w-3.5", runningAction === "self_refresh" && "animate-spin")} />
              立即采集
            </button>

            <button
              type="button"
              disabled={node.status !== "online" || runningAction !== null}
              onClick={() => onRunRemoteCommand("dmesg_errors")}
              title="远程拉取最近内核硬件错误日志 (dmesg err+)"
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
            >
              <Terminal className="h-3.5 w-3.5" />
              内核诊断
            </button>
          </>
        )}

        <button
          type="button"
          onClick={onOpenIssueModal}
          className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700"
        >
          <FileCode2 className="h-3.5 w-3.5" />
          生成蓝图 Issue
        </button>

        {topoMode === "2d" && (editMode ? (
          <div className="flex items-center gap-2">
            <button
              type="button"
              title="撤回上一步拖动 (Ctrl+Z / Cmd+Z)"
              disabled={undoCount === 0 || saving}
              onClick={onUndo}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800 disabled:opacity-40"
            >
              <Undo2 className="h-3.5 w-3.5" />
              撤回一步
            </button>
            <button
              type="button"
              disabled={saving}
              onClick={onCancelEdit}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800 disabled:opacity-50"
            >
              <X className="h-3.5 w-3.5" />
              取消
            </button>
            <button
              type="button"
              disabled={saving}
              onClick={onSaveLayout}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-blue-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-blue-500 disabled:opacity-50"
            >
              <Save className="h-3.5 w-3.5" />
              {saving ? "保存中..." : "保存布局"}
            </button>
          </div>
        ) : (
          <button
            type="button"
            onClick={onEnterEdit}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700"
          >
            <Pencil className="h-3.5 w-3.5" />
            编辑拓扑
          </button>
        ))}
      </div>
    </div>
  );
}