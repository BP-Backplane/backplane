import { Suspense, lazy, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  AlertTriangle,
  ArrowLeft,
  Box,
  Boxes,
  Copy,
  Cpu,
  FileCode2,
  Flame,
  HardDrive,
  LayoutGrid,
  Lightbulb,
  Loader2,
  Network,
  Pencil,
  RefreshCw,
  Save,
  Terminal,
  Thermometer,
  Undo2,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type {
  GraphNode,
  HCCSCardStatus,
  NodeLayoutOverride,
  NodeRecord,
  NodeTopologyResponse,
} from "../types/backplane";
import { computeHardwareTwinLayout, type PCBZone, type PositionedNode, type SemanticLinkKind } from "../utils/layout";
import { copyTextToClipboard, formatBytes, generateBlueprintIssueMarkdown, heatToColor } from "../utils/thermal";
import { useDragScroll } from "../utils/useDragScroll";
import { GpuMetricsInspectorCard } from "./GpuMetricsInspectorCard";

const LazyHardwareTwin3D = lazy(() =>
  import("./HardwareTwin3D").then((m) => ({ default: m.HardwareTwin3D }))
);

interface HardwareTwinCanvasProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
  embedded?: boolean;
  onBack: () => void;
  onSavedLayout: (layout: Record<string, NodeLayoutOverride>) => void;
}

export function HardwareTwinCanvas({
  node,
  topo,
  embedded = false,
  onBack,
  onSavedLayout,
}: HardwareTwinCanvasProps) {
  const [editMode, setEditMode] = useState(false);
  const [showHeatmap, setShowHeatmap] = useState(true);
  const [showPeerLinks, setShowPeerLinks] = useState(true);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [showIssueModal, setShowIssueModal] = useState(false);
  const [diagLog, setDiagLog] = useState<string | null>(null);
  const [runningAction, setRunningAction] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [uidActive, setUidActive] = useState(false);
  const [topoMode, setTopoMode] = useState<"2d" | "3d">(() =>
    new URLSearchParams(window.location.search).get("view") === "3d" ? "3d" : "2d"
  );

  const switchTopoMode = (mode: "2d" | "3d") => {
    setTopoMode(mode);
    const url = new URL(window.location.href);
    if (mode === "3d") {
      url.searchParams.set("view", "3d");
      setEditMode(false);
    } else {
      url.searchParams.delete("view");
    }
    window.history.replaceState(null, "", url.toString());
  };

  const [draftOverrides, setDraftOverrides] = useState<Record<string, NodeLayoutOverride>>(
    () => topo.layout ?? {}
  );
  const [undoStack, setUndoStack] = useState<Array<Record<string, NodeLayoutOverride>>>([]);
  const editModeRef = useRef(editMode);
  editModeRef.current = editMode;

  useEffect(() => {
    if (editModeRef.current) return;
    setDraftOverrides(topo.layout ?? {});
    setUndoStack([]);
  }, [topo.node_id, topo.layout]);

  useEffect(() => {
    setSelectedId(null);
    setEditMode(false);
    setDraftOverrides(topo.layout ?? {});
    setUndoStack([]);
  }, [topo.node_id]);

  const effectiveTopo = useMemo<NodeTopologyResponse>(
    () => ({ ...topo, layout: draftOverrides }),
    [topo, draftOverrides]
  );

  const layout = useMemo(() => computeHardwareTwinLayout(effectiveTopo), [effectiveTopo]);

  const groupedPorts = useMemo(() => {
    const map = new Map<
      string,
      { proto: string; port: number; process: string; pid?: number; addresses: string[] }
    >();
    for (const p of topo.listening_ports ?? []) {
      const proc = p.process || (p.pid ? `pid ${p.pid}` : "-");
      const key = `${p.proto}|${p.port}|${proc}`;
      const cleanAddr = (p.address || "*").replace(/%[a-zA-Z0-9_.-]+$/, "");
      const existing = map.get(key);
      if (existing) {
        if (!existing.addresses.includes(cleanAddr)) {
          existing.addresses.push(cleanAddr);
        }
      } else {
        map.set(key, {
          proto: p.proto,
          port: p.port,
          process: proc,
          pid: p.pid,
          addresses: [cleanAddr],
        });
      }
    }
    return Array.from(map.values());
  }, [topo.listening_ports]);

  const selectedItem = selectedId ? layout.byId[selectedId] : undefined;

  // Dragging state in Edit Mode
  const dragRef = useRef<{
    id: string;
    startX: number;
    startY: number;
    origX: number;
    origY: number;
    prevSnapshot: Record<string, NodeLayoutOverride>;
  } | null>(null);

  const [inspectorOffset, setInspectorOffset] = useState<{ x: number; y: number }>({ x: 0, y: 0 });
  const inspectorDragRef = useRef<{
    startX: number;
    startY: number;
    origX: number;
    origY: number;
  } | null>(null);
  const inspectorCleanupRef = useRef<(() => void) | null>(null);

  useEffect(() => {
    return () => {
      inspectorCleanupRef.current?.();
      inspectorCleanupRef.current = null;
    };
  }, []);

  const handleInspectorPointerDown = (e: React.PointerEvent) => {
    if ((e.target as HTMLElement).closest("button")) return;
    e.preventDefault();
    e.stopPropagation();
    inspectorCleanupRef.current?.();
    inspectorDragRef.current = {
      startX: e.clientX,
      startY: e.clientY,
      origX: inspectorOffset.x,
      origY: inspectorOffset.y,
    };

    const onMove = (ev: PointerEvent) => {
      const drag = inspectorDragRef.current;
      if (!drag) return;
      setInspectorOffset({
        x: drag.origX + (ev.clientX - drag.startX),
        y: drag.origY + (ev.clientY - drag.startY),
      });
    };

    const cleanup = () => {
      inspectorDragRef.current = null;
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", cleanup);
      window.removeEventListener("pointercancel", cleanup);
      if (inspectorCleanupRef.current === cleanup) {
        inspectorCleanupRef.current = null;
      }
    };

    inspectorCleanupRef.current = cleanup;
    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", cleanup);
    window.addEventListener("pointercancel", cleanup);
  };

  const justDraggedRef = useRef(false);
  const { containerRef: canvasRef, isDragging: isPanning, dragHandlers: canvasDragHandlers } =
    useDragScroll<HTMLDivElement>(true);

  const cancelEdit = () => {
    setEditMode(false);
    setDraftOverrides(topo.layout ?? {});
    setUndoStack([]);
  };

  const undoLastMove = () => {
    setUndoStack((prev) => {
      if (prev.length === 0) return prev;
      const last = prev[prev.length - 1];
      setDraftOverrides(last);
      return prev.slice(0, -1);
    });
  };

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        setSelectedId(null);
        if (editMode) {
          setEditMode(false);
          setDraftOverrides(topo.layout ?? {});
          setUndoStack([]);
        }
        return;
      }
      if (editMode && (e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "z" && !e.shiftKey) {
        e.preventDefault();
        undoLastMove();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [editMode, topo.layout]);

  const handleBlankClick = () => {
    if (justDraggedRef.current) return;
    setSelectedId(null);
    if (editMode) {
      cancelEdit();
    }
  };

  const handlePointerDown = (e: React.PointerEvent, item: PositionedNode) => {
    if (!editMode) {
      return;
    }
    e.stopPropagation();
    (e.currentTarget as HTMLElement).setPointerCapture(e.pointerId);
    justDraggedRef.current = false;
    dragRef.current = {
      id: item.node.id,
      startX: e.clientX,
      startY: e.clientY,
      origX: item.x,
      origY: item.y,
      prevSnapshot: { ...draftOverrides },
    };
  };

  const handlePointerMove = (e: React.PointerEvent) => {
    const drag = dragRef.current;
    if (!drag || !editMode) return;
    const dx = e.clientX - drag.startX;
    const dy = e.clientY - drag.startY;
    if (Math.hypot(dx, dy) > 3) {
      justDraggedRef.current = true;
    }
    setDraftOverrides((prev) => ({
      ...prev,
      [drag.id]: {
        ...prev[drag.id],
        x: Math.max(8, Math.round(drag.origX + dx)),
        y: Math.max(8, Math.round(drag.origY + dy)),
      },
    }));
  };

  const handlePointerUp = () => {
    const drag = dragRef.current;
    dragRef.current = null;
    if (editMode && drag && justDraggedRef.current) {
      setUndoStack((prev) => [...prev, drag.prevSnapshot]);
    }
    if (justDraggedRef.current) {
      setTimeout(() => {
        justDraggedRef.current = false;
      }, 0);
    }
  };

  const saveLayout = async () => {
    setSaving(true);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/topology/layout`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(draftOverrides),
      });
      if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
      onSavedLayout(draftOverrides);
      toast.success("拓扑布局与丝印标注已保存");
      setEditMode(false);
    } catch (err) {
      toast.error(`保存失败: ${String(err)}`);
    } finally {
      setSaving(false);
    }
  };

  const issueMarkdown = useMemo(
    () => generateBlueprintIssueMarkdown(node, topo),
    [node, topo]
  );

  const copyIssue = async () => {
    const ok = await copyTextToClipboard(issueMarkdown);
    if (ok) {
      toast.success("已复制硬件蓝图 Issue 模板");
    } else {
      toast.error("复制失败，请手动选中文本复制");
    }
  };

  const runRemoteCommand = async (action: string, params?: Record<string, unknown>) => {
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
      if (action === "dmesg_errors") {
        setDiagLog(data.output || "未发现级别 >= err 的内核错误日志");
      } else {
        toast.success(data.output || "指令执行成功");
        if (action === "chassis_identify") {
          setUidActive(true);
          window.setTimeout(() => setUidActive(false), 15000);
        }
      }
    } catch (err) {
      toast.error(`远程执行异常: ${String(err)}`);
    } finally {
      setRunningAction(null);
    }
  };

  return (
    <div className="space-y-4" onClick={handleBlankClick}>
      {/* Toolbar */}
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
              onClick={() => switchTopoMode("2d")}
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
              onClick={() => switchTopoMode("3d")}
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
                onClick={() => setShowHeatmap((v) => !v)}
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
                onClick={() => setShowPeerLinks((v) => !v)}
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
                onClick={() => runRemoteCommand("chassis_identify", { seconds: 15 })}
                title="调用 ipmitool 点亮服务器面板 UID 定位灯 15 秒"
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-amber-500/50 hover:text-amber-300 disabled:opacity-40"
              >
                <Lightbulb className="h-3.5 w-3.5 text-amber-400" />
                {runningAction === "chassis_identify" ? "点亮中..." : "点亮定位灯"}
              </button>

              <button
                type="button"
                disabled={node.status !== "online" || runningAction !== null}
                onClick={() => runRemoteCommand("self_refresh")}
                title="远程通知节点立即采集最新硬件遥测"
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
              >
                <RefreshCw className={clsx("h-3.5 w-3.5", runningAction === "self_refresh" && "animate-spin")} />
                立即采集
              </button>

              <button
                type="button"
                disabled={node.status !== "online" || runningAction !== null}
                onClick={() => runRemoteCommand("dmesg_errors")}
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
            onClick={() => setShowIssueModal(true)}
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
                disabled={undoStack.length === 0 || saving}
                onClick={undoLastMove}
                className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800 disabled:opacity-40"
              >
                <Undo2 className="h-3.5 w-3.5" />
                撤回一步
              </button>
              <button
                type="button"
                disabled={saving}
                onClick={cancelEdit}
                className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800 disabled:opacity-50"
              >
                <X className="h-3.5 w-3.5" />
                取消
              </button>
              <button
                type="button"
                disabled={saving}
                onClick={saveLayout}
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-blue-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-blue-500 disabled:opacity-50"
              >
                <Save className="h-3.5 w-3.5" />
                {saving ? "保存中..." : "保存布局"}
              </button>
            </div>
          ) : (
            <button
              type="button"
              onClick={() => {
                setSelectedId(null);
                setUndoStack([]);
                setEditMode(true);
              }}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700"
            >
              <Pencil className="h-3.5 w-3.5" />
              编辑拓扑
            </button>
          ))}
        </div>
      </div>

      {topoMode === "3d" ? (
        <Suspense
          fallback={
            <div className="flex h-[580px] items-center justify-center rounded-xl border border-zinc-800/90 bg-zinc-950 text-xs text-zinc-400">
              <Loader2 className="mr-2 h-4 w-4 animate-spin text-sky-400" />
              正在加载 3D 硬件蓝图引擎...
            </div>
          }
        >
          <LazyHardwareTwin3D
            node={node}
            topo={effectiveTopo}
            showHeatmap={showHeatmap}
            showPeerLinks={showPeerLinks}
            uidActive={uidActive}
            onToggleHeatmap={() => setShowHeatmap((v) => !v)}
            onTogglePeerLinks={() => setShowPeerLinks((v) => !v)}
            onOpenIssueModal={() => setShowIssueModal(true)}
            onSwitchTo2D={() => switchTopoMode("2d")}
          />
        </Suspense>
      ) : (
        <>
      {/* Legend strip */}
      <div className="flex flex-wrap items-center justify-between gap-2 px-1 text-[13px] text-zinc-400">
        {layout.architectureMode === "apple_soc" ? (
          <div className="flex flex-wrap items-center gap-4">
            <LegendItem color="#f59e0b" label="Apple Fabric NVMe / 外部存储" />
            <LegendItem color="#38bdf8" label="网络 / 雷雳 / 无线接口" />
            {layout.links.some((l) => l.kind === "virt") && (
              <LegendItem color="#14b8a6" dashed label="虚拟化 (VM/LXC)" />
            )}
          </div>
        ) : (
          <div className="flex flex-wrap items-center gap-4">
            <LegendItem color="#38bdf8" label="PCIe 总线" />
            {layout.links.some((l) => l.kind === "upi") && (
              <LegendItem color="#64748b" label="CPU 互联" />
            )}
            <LegendItem color="#10b981" label="卡间直连 (NVLink / HCCS / MetaXLink / xGMI)" />
            <LegendItem color="#a855f7" label="PCIe P2P (PIX/PXB)" />
            <LegendItem color="#14b8a6" dashed label="虚拟化 (VM/LXC)" />
          </div>
        )}
        {selectedId && (
          <span className="text-zinc-500">已高亮选中设备通路 · 点击空白处取消</span>
        )}
      </div>

      {/* Main canvas + optional inspector drawer */}
      <div className="relative flex gap-4">
        <div
          ref={canvasRef}
          {...canvasDragHandlers}
          onClick={handleBlankClick}
          className={clsx(
            "relative flex-1 overflow-auto rounded-xl border border-zinc-800/90 bg-zinc-950",
            isPanning ? "cursor-grabbing select-none" : "cursor-grab"
          )}
          style={{
            backgroundImage:
              "radial-gradient(rgba(161, 161, 170, 0.14) 1px, transparent 1px)",
            backgroundSize: "20px 20px",
            minHeight: "560px",
          }}
        >
          <div
            className="relative mx-auto"
            style={{ width: layout.width, height: layout.height }}
            onPointerMove={handlePointerMove}
            onPointerUp={handlePointerUp}
          >
            {/* PCB Zone Frames (System Board / GPU Baseboard / I/O Riser / Hypervisor) */}
            {layout.zones.map((zone) => (
              <ZoneFrame key={zone.id} zone={zone} />
            ))}

            {/* SVG 45° Mitered PCB Trace Layer */}
            <svg
              className="pointer-events-none absolute inset-0"
              width={layout.width}
              height={layout.height}
            >
              {layout.links.map((link) => {
                const isPeer = link.kind === "nvlink" || link.kind === "p2p";
                if (isPeer && !showPeerLinks) return null;

                const isConnectedToSelected =
                  selectedId !== null &&
                  (link.from.node.id === selectedId || link.to.node.id === selectedId);
                const isHCCSMeshTrace =
                  Boolean(layout.hccsFabricBus) &&
                  String(link.edge.metadata?.link_type ?? "").toUpperCase().startsWith("HCCS");

                const baseColor = linkColorForKind(link.kind);
                const heat = Math.max(link.from.heatRatio, link.to.heatRatio);
                const stroke =
                  showHeatmap && link.kind === "pcie" && heat > 0.45
                    ? heatToColor(heat)
                    : baseColor;

                const opacity = selectedId
                  ? isConnectedToSelected
                    ? 0.95
                    : 0.12
                  : isHCCSMeshTrace
                    ? 0.1
                    : isPeer
                      ? 0.8
                      : 0.6;

                return (
                  <g key={link.id} opacity={opacity}>
                    <path
                      d={link.path}
                      fill="none"
                      stroke={stroke}
                      strokeWidth={isConnectedToSelected ? 2.5 : isPeer ? 1.85 : 1.5}
                      strokeDasharray={link.kind === "virt" ? "4 3" : undefined}
                      strokeLinecap="round"
                      strokeLinejoin="round"
                    />
                    {link.startDot && (
                      <circle cx={link.startDot.x} cy={link.startDot.y} r={2.5} fill={stroke} />
                    )}
                    {link.endDot && (
                      <circle cx={link.endDot.x} cy={link.endDot.y} r={2.5} fill={stroke} />
                    )}
                  </g>
                );
              })}

              {/* Clean HCCS Full-Mesh Fabric Spine when >= 12 HCCS links span the 2-row baseboard */}
              {showPeerLinks && layout.hccsFabricBus && (
                <g opacity={selectedId ? 0.25 : 0.92}>
                  {layout.hccsFabricBus.drops.map((d) => {
                    const dropColor = d.healthy ? "#10b981" : "#f59e0b";
                    return (
                      <g key={`hccs-drop:${d.nodeId}`}>
                        <line
                          x1={d.x}
                          y1={d.yFrom}
                          x2={d.x}
                          y2={d.yTo}
                          stroke={dropColor}
                          strokeWidth={2.2}
                          strokeLinecap="round"
                        />
                        <circle cx={d.x} cy={d.yFrom} r={3} fill={dropColor} />
                        <circle cx={d.x} cy={d.yTo} r={3} fill={dropColor} />
                      </g>
                    );
                  })}
                  <line
                    x1={layout.hccsFabricBus.x1}
                    y1={layout.hccsFabricBus.y}
                    x2={layout.hccsFabricBus.x2}
                    y2={layout.hccsFabricBus.y}
                    stroke={layout.hccsFabricBus.healthy ? "#10b981" : "#f59e0b"}
                    strokeWidth={4}
                    strokeLinecap="round"
                  />
                </g>
              )}
            </svg>

            {/* Centered HCCS Full-Mesh Spine Pill */}
            {showPeerLinks && layout.hccsFabricBus && (
              <div
                style={{
                  left: (layout.hccsFabricBus.x1 + layout.hccsFabricBus.x2) / 2,
                  top: layout.hccsFabricBus.y,
                  transform: "translate(-50%, -50%)",
                }}
                className={clsx(
                  "pointer-events-none absolute z-10 flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 font-mono text-xs font-medium shadow-lg backdrop-blur-sm transition-opacity",
                  selectedId ? "opacity-35" : "opacity-100",
                  layout.hccsFabricBus.healthy
                    ? "border-emerald-500/45 bg-zinc-950/95 text-emerald-300"
                    : "border-amber-500/50 bg-zinc-950/95 text-amber-300"
                )}
              >
                <span
                  className={clsx(
                    "h-1.5 w-1.5 rounded-full",
                    layout.hccsFabricBus.healthy ? "bg-emerald-400" : "bg-amber-400"
                  )}
                />
                <span>{layout.hccsFabricBus.label}</span>
              </div>
            )}

            {/* Zone title badges rendered above traces so wires never slice through letters */}
            {layout.zones.map((zone) => (
              <ZoneBadge key={`${zone.id}:label`} zone={zone} />
            ))}

            {/* Hardware & Virtualization Node Cards */}
            {layout.items.map((item) => (
              <HardwareCard
                key={item.node.id}
                item={item}
                selected={selectedId === item.node.id}
                editMode={editMode}
                showHeatmap={showHeatmap}
                onSelect={() => setSelectedId((prev) => (prev === item.node.id ? null : item.node.id))}
                onPointerDown={(e) => handlePointerDown(e, item)}
              />
            ))}
          </div>
        </div>

        {/* Floating, Draggable, Content-Sized Inspector Window */}
        {selectedItem && (
          <aside
            onClick={(e) => e.stopPropagation()}
            style={{
              top: 96 + inspectorOffset.y,
              right: 24 - inspectorOffset.x,
            }}
            className="bp-drawer fixed z-40 h-fit max-h-[75vh] w-fit min-w-[230px] max-w-[380px] overflow-y-auto rounded-xl border border-zinc-700/80 bg-zinc-900/95 p-3.5 shadow-2xl backdrop-blur-md"
          >
            <div
              onPointerDown={handleInspectorPointerDown}
              className="flex touch-none cursor-grab items-start justify-between gap-4 border-b border-zinc-800 pb-2.5 select-none active:cursor-grabbing"
            >
              <div className="min-w-0">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs font-medium text-zinc-300">
                    {selectedItem.node.kind}
                  </span>
                  {selectedItem.node.kind === "DIMM_SLOT" &&
                    (Boolean(selectedItem.node.metadata?.is_pmem) ||
                      /non-volatile|persistent|nvdimm/i.test(
                        String(selectedItem.node.metadata?.type ?? "") +
                          " " +
                          String(selectedItem.node.metadata?.memory_technology ?? "")
                      )) && (
                      <span className="rounded border border-amber-500/40 bg-amber-500/15 px-1.5 py-0.5 text-xs font-medium text-amber-300">
                        {/optane/i.test(
                          String(selectedItem.node.metadata?.manufacturer ?? "") +
                            " " +
                            String(selectedItem.node.metadata?.part_number ?? "") +
                            " " +
                            selectedItem.node.name
                        )
                          ? "持久内存 (Optane PMem)"
                          : "持久内存 (NVDIMM / PMem)"}
                      </span>
                    )}
                </div>
                <h3 className="mt-1 text-sm font-semibold text-zinc-100">
                  {selectedItem.displayLabel}
                </h3>
              </div>
              <button
                type="button"
                onClick={() => setSelectedId(null)}
                className="bp-btn shrink-0 rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-100"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            {editMode && (
              <div className="mt-3 space-y-1.5 border-b border-zinc-800 pb-3">
                <label className="block text-[13px] text-zinc-400">自定义丝印 / 显示名称</label>
                <input
                  type="text"
                  value={draftOverrides[selectedItem.node.id]?.label ?? selectedItem.displayLabel}
                  onChange={(e) => {
                    const val = e.target.value;
                    setDraftOverrides((prev) => ({
                      ...prev,
                      [selectedItem.node.id]: {
                        x: selectedItem.x,
                        y: selectedItem.y,
                        label: val,
                      },
                    }));
                  }}
                  className="w-full rounded-lg border border-zinc-700 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                />
              </div>
            )}

            <div className="mt-3 space-y-2 text-xs">
              {selectedItem.node.kind === "CPU_SOCKET" &&
                Boolean(selectedItem.node.metadata?.is_soc) &&
                typeof selectedItem.node.metadata?.soc === "object" &&
                selectedItem.node.metadata?.soc !== null && (
                  <AppleSocInspectorSection
                    soc={selectedItem.node.metadata.soc as Record<string, unknown>}
                  />
                )}
              {selectedItem.gpuMetric && (
                <GpuMetricsInspectorCard metric={selectedItem.gpuMetric} />
              )}

              {selectedItem.gpuMetric?.hccs ? (
                <HCCSInspectorSection
                  hccs={selectedItem.gpuMetric.hccs}
                  peerLabels={layout.links
                    .filter(
                      (l) =>
                        String(l.edge.metadata?.link_type ?? "").toUpperCase().startsWith("HCCS") &&
                        (l.from.node.id === selectedItem.node.id || l.to.node.id === selectedItem.node.id)
                    )
                    .map((l) => {
                      const peer = l.from.node.id === selectedItem.node.id ? l.to : l.from;
                      const idx = peer.gpuMetric?.index ?? peer.node.metadata?.gpu_index;
                      return idx !== undefined ? `NPU#${String(idx)}` : peer.displayLabel;
                    })}
                />
              ) : selectedItem.gpuMetric?.interconnect ? (
                <div className="space-y-1.5 rounded-lg border border-zinc-800 bg-zinc-950/70 p-2.5 text-xs tabular-nums">
                  <div className="flex items-center justify-between gap-3">
                    <span className="font-medium text-emerald-300">
                      {selectedItem.gpuMetric.interconnect.protocol} 链路状态
                    </span>
                    <span className="font-mono text-[13px] text-zinc-300">
                      {selectedItem.gpuMetric.interconnect.health_status || "OK"}
                    </span>
                  </div>
                  <div className="flex items-center justify-between gap-3">
                    <span className="text-zinc-400">活跃链路</span>
                    <span className="font-mono text-zinc-100">
                      {selectedItem.gpuMetric.interconnect.active_links}/
                      {selectedItem.gpuMetric.interconnect.total_links}
                    </span>
                  </div>
                  {selectedItem.gpuMetric.interconnect.link_detail && (
                    <div className="flex items-center justify-between gap-3">
                      <span className="text-zinc-400">链路规格</span>
                      <span className="font-mono text-zinc-100">
                        {selectedItem.gpuMetric.interconnect.link_detail}
                      </span>
                    </div>
                  )}
                  {(selectedItem.gpuMetric.interconnect.bandwidth_uni_gbs ?? 0) > 0 && (
                    <div className="flex items-center justify-between gap-3">
                      <span className="text-zinc-400">理论单向带宽</span>
                      <span className="font-mono text-zinc-100">
                        {selectedItem.gpuMetric.interconnect.bandwidth_uni_gbs} GB/s
                      </span>
                    </div>
                  )}
                  {(selectedItem.gpuMetric.interconnect.bandwidth_bidi_gbs ?? 0) > 0 && (
                    <div className="flex items-center justify-between gap-3">
                      <span className="text-zinc-400">理论双向带宽</span>
                      <span className="font-mono text-zinc-100">
                        {selectedItem.gpuMetric.interconnect.bandwidth_bidi_gbs} GB/s
                      </span>
                    </div>
                  )}
                  <div className="flex items-center justify-between gap-3">
                    <span className="text-zinc-400">传输重试</span>
                    <span className="font-mono text-emerald-400">
                      {selectedItem.gpuMetric.interconnect.total_retries ?? 0}
                    </span>
                  </div>
                  <div className="flex items-center justify-between gap-3">
                    <span className="text-zinc-400">链路错误</span>
                    <span
                      className={clsx(
                        "font-mono",
                        (selectedItem.gpuMetric.interconnect.total_errors ?? 0) > 0
                          ? "text-rose-400"
                          : "text-emerald-400"
                      )}
                    >
                      {selectedItem.gpuMetric.interconnect.total_errors ?? 0}
                    </span>
                  </div>
                </div>
              ) : null}

              {selectedItem.attachedChildren.length > 0 && (
                <div className="space-y-1">
                  <div className="text-[13px] font-medium text-zinc-400">挂载物理磁盘</div>
                  {selectedItem.attachedChildren.map((d) => (
                    <div
                      key={d.id}
                      className="flex items-center justify-between rounded border border-zinc-800 bg-zinc-950/60 px-2 py-1 text-[13px]"
                    >
                      <span className="font-mono text-zinc-200">{d.name}</span>
                      <span className="text-zinc-400">{String(d.metadata?.size ?? "")}</span>
                    </div>
                  ))}
                </div>
              )}

              <div className="space-y-1 pt-1">
                <div className="text-[13px] font-medium text-zinc-400">硬件元数据</div>
                {Object.entries(selectedItem.node.metadata ?? {}).map(([k, v]) => {
                  const text = typeof v === "object" ? JSON.stringify(v) : String(v);
                  return (
                    <div key={k} className="flex items-baseline justify-between gap-5 border-b border-zinc-800/50 py-1 text-[13px]">
                      <span className="shrink-0 text-zinc-500">{k}</span>
                      <span title={text} className="max-w-[230px] truncate font-mono text-zinc-200">
                        {text}
                      </span>
                    </div>
                  );
                })}
              </div>
            </div>
          </aside>
        )}
      </div>
        </>
      )}

      {/* Universal GPU/NPU Interconnect Matrix & Link Health Panel (HCCS / NVLink / MetaXLink / xGMI / PCIe P2P) */}
      <GPUInterconnectPanel
        topo={topo}
        layoutItems={layout.items}
        selectedId={selectedId}
        onSelectNode={(id) => setSelectedId((prev) => (prev === id ? null : id))}
      />

      {/* Sensors, Listening Ports & Kernel Alerts (standalone fallback only) */}
      {!embedded && (
        <div className="grid grid-cols-1 gap-4 lg:grid-cols-3">
          <PanelCard
            title={`传感器 (${topo.sensors?.length ?? 0})`}
            icon={<Thermometer className="h-3.5 w-3.5 text-zinc-400" />}
          >
            <div className="max-h-48 space-y-1 overflow-y-auto text-xs tabular-nums">
              {(topo.sensors ?? []).slice(0, 24).map((s, idx) => (
                <div key={idx} className="flex justify-between border-b border-zinc-800/40 py-1">
                  <span className="truncate pr-2 text-zinc-400">{s.name}</span>
                  <span className="shrink-0 font-mono text-zinc-200">
                    {s.value.toFixed(1)} {s.unit}
                  </span>
                </div>
              ))}
            </div>
          </PanelCard>

          <PanelCard
            title={`监听端口与服务 (${groupedPorts.length})`}
            icon={<Network className="h-3.5 w-3.5 text-zinc-400" />}
          >
            <div className="max-h-48 space-y-1 overflow-y-auto text-xs tabular-nums">
              {groupedPorts.slice(0, 30).map((p) => (
                <div
                  key={`${p.proto}:${p.port}:${p.process}`}
                  className="flex items-center justify-between gap-2 border-b border-zinc-800/40 py-1"
                >
                  <div className="flex min-w-0 items-center gap-2">
                    <span className="shrink-0 font-mono text-zinc-300">
                      {p.proto}:{p.port}
                    </span>
                    <span className="truncate font-mono text-[13px] text-zinc-500" title={p.addresses.join(", ")}>
                      {p.addresses.join(", ")}
                    </span>
                  </div>
                  <span className="shrink-0 truncate text-zinc-400">{p.process}</span>
                </div>
              ))}
            </div>
          </PanelCard>

          <PanelCard
            title={`内核告警 (${topo.kernel_alerts?.length ?? 0})`}
            icon={<AlertTriangle className="h-3.5 w-3.5 text-zinc-400" />}
          >
            {(topo.kernel_alerts?.length ?? 0) === 0 ? (
              <p className="text-xs text-emerald-400/90">未检测到 Xid / PCIe 硬件告警日志</p>
            ) : (
              <div className="max-h-48 space-y-1 overflow-y-auto font-mono text-[13px] text-amber-300">
                {topo.kernel_alerts!.map((line, i) => (
                  <div key={i} className="border-b border-zinc-800/40 py-1">
                    {line}
                  </div>
                ))}
              </div>
            )}
          </PanelCard>
        </div>
      )}

      {/* Kernel Diagnostics Modal */}
      {diagLog !== null && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4"
          onClick={() => setDiagLog(null)}
        >
          <div
            className="bp-modal w-full max-w-3xl rounded-xl border border-zinc-800 bg-zinc-900 p-5 shadow-2xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="flex items-center justify-between border-b border-zinc-800 pb-3">
              <h3 className="text-sm font-semibold text-zinc-100">
                远程内核硬件诊断日志 · {node.host.hostname}
              </h3>
              <button
                type="button"
                onClick={() => setDiagLog(null)}
                className="bp-btn rounded p-1 text-zinc-400 hover:bg-zinc-800"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <pre className="mt-3 max-h-96 overflow-auto rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-[13px] text-amber-200/90">
              {diagLog || "无异常日志"}
            </pre>
          </div>
        </div>
      )}

      {/* Blueprint Issue Modal */}
      {showIssueModal && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4"
          onClick={() => setShowIssueModal(false)}
        >
          <div
            className="bp-modal w-full max-w-2xl rounded-xl border border-zinc-800 bg-zinc-900 p-5 shadow-2xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="flex items-center justify-between">
              <h3 className="text-sm font-semibold text-zinc-100">
                硬件蓝图适配 Issue 模板（已自动脱敏）
              </h3>
              <button
                type="button"
                onClick={() => setShowIssueModal(false)}
                className="bp-btn rounded p-1 text-zinc-400 hover:bg-zinc-800"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <pre className="mt-3 max-h-80 overflow-auto rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-xs text-zinc-300">
              {issueMarkdown}
            </pre>
            <div className="mt-4 flex justify-end gap-2">
              <button
                type="button"
                onClick={copyIssue}
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-blue-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-blue-500"
              >
                <Copy className="h-3.5 w-3.5" />
                复制到剪贴板
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

function HardwareCard({
  item,
  selected,
  editMode,
  showHeatmap,
  onSelect,
  onPointerDown,
}: {
  item: PositionedNode;
  selected: boolean;
  editMode: boolean;
  showHeatmap: boolean;
  onSelect: () => void;
  onPointerDown: (e: React.PointerEvent) => void;
}) {
  const { node } = item;
  const isDIMM = node.kind === "DIMM_SLOT";
  const isEmptySlot = node.kind === "PCIE_SLOT";
  const isCPU = node.kind === "CPU_SOCKET";
  const heatColor = showHeatmap ? heatToColor(item.heatRatio) : "#3f3f46";

  const iconForKind = (n: GraphNode) => {
    switch (n.kind) {
      case "CPU_SOCKET":
        return <Cpu className="h-3.5 w-3.5 text-zinc-300" />;
      case "PCIE_SWITCH":
        return <Cpu className="h-3.5 w-3.5 text-sky-400" />;
      case "NVSWITCH":
        return <Cpu className="h-3.5 w-3.5 text-emerald-400" />;
      case "GPU":
        return <Flame className="h-3.5 w-3.5" style={{ color: heatColor }} />;
      case "NIC":
        return <Network className="h-3.5 w-3.5 text-cyan-400" />;
      case "STORAGE_CONTROLLER":
      case "DRIVE":
        return <HardDrive className="h-3.5 w-3.5 text-amber-400" />;
      case "VM":
      case "LXC":
        return <Boxes className="h-3.5 w-3.5 text-emerald-400" />;
      default:
        return null;
    }
  };

  if (isDIMM) {
    const populated = Boolean(node.metadata?.populated);
    const typeStr = String(node.metadata?.type ?? "");
    const techStr = String(node.metadata?.memory_technology ?? "");
    const isPMem =
      Boolean(node.metadata?.is_pmem) ||
      /non-volatile|persistent|nvdimm/i.test(`${typeStr} ${techStr}`);
    const rawSize = String(node.metadata?.size ?? "");
    const mbMatch = rawSize.match(/^(\d+)\s*MB$/i);
    const compactSize =
      mbMatch && Number(mbMatch[1]) >= 1024
        ? `${Math.round(Number(mbMatch[1]) / 1024)}G`
        : rawSize.replace(/\s*GB/i, "G").replace(/\s*MB/i, "M");
    const compactLabel = item.displayLabel
      .replace(/^DIMM[_-]?/i, "")
      .replace(/^CPU\d+[_-]?/i, "")
      .replace(/^P\d+[_-]?/i, "");
    const tooltip = populated
      ? `${item.displayLabel}${isPMem ? " [持久内存 PMem]" : ""} · ${rawSize || "Populated"} ${typeStr} ${String(node.metadata?.speed ?? "")}`.trim()
      : `${item.displayLabel} · 空插槽`;

    return (
      <div
        title={tooltip}
        onClick={(e) => {
          e.stopPropagation();
          if (!editMode) onSelect();
        }}
        onPointerDown={onPointerDown}
        style={{ left: item.x, top: item.y, width: item.w, height: item.h }}
        className={clsx(
          "bp-btn absolute flex flex-col items-center justify-between rounded-[3px] border py-1 select-none overflow-hidden",
          editMode ? "cursor-grab active:cursor-grabbing" : "cursor-pointer",
          populated
            ? isPMem
              ? "border-amber-500/60 bg-amber-500/15 text-amber-100 hover:border-amber-400"
              : "border-sky-500/60 bg-sky-500/15 text-sky-100 hover:border-sky-400"
            : "border-zinc-800/90 bg-zinc-950/70 text-zinc-600 hover:border-zinc-700",
          selected && "ring-1 ring-blue-400"
        )}
      >
        {/* Top retention latch */}
        <span
          className={clsx(
            "h-1 w-2.5 rounded-[1px]",
            populated
              ? isPMem
                ? "bg-amber-400/80"
                : "bg-sky-400/80"
              : "bg-zinc-800"
          )}
        />
        {/* Vertical PCB silkscreen label */}
        <div
          style={{ writingMode: "vertical-rl" }}
          className="flex rotate-180 items-center gap-1 overflow-hidden font-mono text-xs leading-none tracking-tight whitespace-nowrap"
        >
          <span className="truncate max-h-[54px]">{compactLabel}</span>
          {populated && compactSize && (
            <span
              className={clsx(
                "text-xs font-semibold",
                isPMem ? "text-amber-300" : "text-sky-300"
              )}
            >
              {compactSize}
            </span>
          )}
        </div>
        {/* Bottom retention latch */}
        <span
          className={clsx(
            "h-1 w-2.5 rounded-[1px]",
            populated
              ? isPMem
                ? "bg-amber-400/80"
                : "bg-sky-400/80"
              : "bg-zinc-800"
          )}
        />
      </div>
    );
  }

  if (isCPU && Boolean(node.metadata?.is_soc)) {
    const soc = (node.metadata?.soc ?? {}) as Record<string, unknown>;
    const chipName = String(soc.chip_name ?? node.metadata?.model ?? item.displayLabel);
    const totalCores = Number(soc.total_cores ?? node.metadata?.cores ?? 0);
    const pCores = Number(soc.performance_cores ?? 0);
    const eCores = Number(soc.efficiency_cores ?? 0);
    const gpuCores = Number(soc.gpu_cores ?? 0);
    const metalVer = String(soc.metal_version ?? "Metal");
    const memSize = String(soc.unified_memory_size ?? "");
    const memType = String(soc.unified_memory_type ?? "LPDDR");
    const storageCtrl = String(soc.storage_controller ?? "Apple Fabric NVMe");

    return (
      <div
        onClick={(e) => {
          e.stopPropagation();
          if (!editMode) onSelect();
        }}
        onPointerDown={onPointerDown}
        style={{
          left: item.x,
          top: item.y,
          width: item.w,
          height: item.h,
          borderColor: selected ? "#60a5fa" : "#3f3f46",
        }}
        className={clsx(
          "bp-btn absolute flex flex-col justify-between rounded-xl border bg-gradient-to-br from-zinc-900 via-zinc-900 to-slate-950 p-3 text-zinc-100 select-none shadow-lg",
          editMode ? "cursor-grab active:cursor-grabbing" : "cursor-pointer",
          selected && "ring-2 ring-blue-400/80 shadow-[0_0_20px_rgba(96,165,250,0.25)]"
        )}
      >
        <div className="flex items-center justify-between gap-2 border-b border-zinc-800/80 pb-2">
          <div className="flex items-center gap-2">
            <Cpu className="h-4 w-4 text-sky-400" />
            <span className="text-sm font-semibold tracking-tight text-zinc-100">{chipName}</span>
          </div>
          <span className="rounded border border-sky-500/30 bg-sky-500/10 px-2 py-0.5 font-mono text-xs text-sky-300">
            Unified SoC Package
          </span>
        </div>

        <div className="grid grid-cols-2 gap-2 py-1.5 sm:grid-cols-4">
          <div className="rounded-lg border border-zinc-800 bg-zinc-950/80 p-2">
            <div className="text-xs text-zinc-400">CPU 簇</div>
            <div className="mt-0.5 font-mono text-xs font-semibold text-zinc-100 tabular-nums">
              {totalCores > 0 ? `${totalCores} Cores` : "ARM64 CPU"}
            </div>
            <div className="mt-0.5 truncate font-mono text-[11px] text-zinc-500">
              {pCores > 0 || eCores > 0 ? `${pCores}P + ${eCores}E` : "片上异构多核"}
            </div>
          </div>

          <div className="rounded-lg border border-emerald-500/25 bg-emerald-950/15 p-2">
            <div className="text-xs text-emerald-400">片上 GPU</div>
            <div className="mt-0.5 font-mono text-xs font-semibold text-emerald-200 tabular-nums">
              {gpuCores > 0 ? `${gpuCores}-Core GPU` : "Integrated GPU"}
            </div>
            <div className="mt-0.5 truncate font-mono text-[11px] text-emerald-400/75">
              {metalVer} · 共享内存
            </div>
          </div>

          <div className="rounded-lg border border-sky-500/25 bg-sky-950/15 p-2">
            <div className="text-xs text-sky-400">统一内存封装</div>
            <div className="mt-0.5 font-mono text-xs font-semibold text-sky-200 tabular-nums">
              {memSize || "Unified RAM"}
            </div>
            <div className="mt-0.5 truncate font-mono text-[11px] text-sky-400/75">
              {memType} · 无插槽直连
            </div>
          </div>

          <div className="rounded-lg border border-amber-500/25 bg-amber-950/15 p-2">
            <div className="text-xs text-amber-400">片上 I/O 与存储</div>
            <div className="mt-0.5 truncate font-mono text-xs font-semibold text-amber-200">
              Apple Fabric
            </div>
            <div className="mt-0.5 truncate font-mono text-[11px] text-amber-400/75">
              {storageCtrl}
            </div>
          </div>
        </div>

        <div className="flex items-center justify-between border-t border-zinc-800/70 pt-1.5 font-mono text-[11px] text-zinc-500">
          <span>CPU / GPU / NPU / 内存同片互联（Co-Packaged Substrate）</span>
          <span>点击查看详情</span>
        </div>
      </div>
    );
  }

  if (isCPU) {
    const modelText = String(node.metadata?.model ?? node.metadata?.architecture ?? "");
    const cores = node.metadata?.cores ?? node.metadata?.vcpus;
    return (
      <div
        onClick={(e) => {
          e.stopPropagation();
          if (!editMode) onSelect();
        }}
        onPointerDown={onPointerDown}
        style={{
          left: item.x,
          top: item.y,
          width: item.w,
          height: item.h,
          borderColor: selected ? "#60a5fa" : "#52525b",
        }}
        className={clsx(
          "bp-btn absolute flex flex-col justify-between rounded-lg border bg-zinc-900 p-2 text-zinc-100 select-none",
          editMode ? "cursor-grab active:cursor-grabbing" : "cursor-pointer"
        )}
      >
        {/* Pin-1 socket corner marker */}
        <span className="absolute top-1 left-1 h-0 w-0 border-t-[6px] border-r-[6px] border-t-amber-400/80 border-r-transparent" />
        <div className="flex items-center justify-between gap-1 pl-2">
          <div className="flex min-w-0 items-center gap-1">
            <Cpu className="h-3.5 w-3.5 shrink-0 text-zinc-300" />
            <span className="truncate text-xs font-semibold">{item.displayLabel}</span>
          </div>
        </div>
        <div className="rounded border border-zinc-800/90 bg-zinc-950/60 px-1.5 py-1 text-center">
          <div className="truncate font-mono text-xs text-zinc-300">
            {modelText || "CPU SOCKET"}
          </div>
          {cores !== undefined && (
            <div className="mt-0.5 font-mono text-xs text-zinc-500 tabular-nums">
              {String(cores)} Cores
            </div>
          )}
        </div>
      </div>
    );
  }

  if (node.kind === "PCIE_SWITCH") {
    return (
      <div
        onClick={(e) => {
          e.stopPropagation();
          if (!editMode) onSelect();
        }}
        onPointerDown={onPointerDown}
        style={{
          left: item.x,
          top: item.y,
          width: item.w,
          height: item.h,
          borderColor: selected ? "#60a5fa" : "",
        }}
        className={clsx(
          "bp-btn absolute flex flex-col justify-between rounded-lg border border-zinc-800 bg-zinc-900/90 px-3 py-2 text-zinc-100 select-none hover:border-zinc-600",
          editMode ? "cursor-grab active:cursor-grabbing" : "cursor-pointer",
          selected && "ring-2 ring-blue-400/80 shadow-[0_0_16px_rgba(96,165,250,0.28)]"
        )}
      >
        <div className="flex items-center justify-between gap-2">
          <div className="flex min-w-0 items-center gap-1.5" title={item.displayLabel}>
            {iconForKind(node)}
            <span className="truncate text-xs font-medium">{item.displayLabel}</span>
          </div>
          <span className="shrink-0 font-mono text-xs text-zinc-400">
            {String(node.metadata?.bdf ?? node.kind)}
          </span>
        </div>
        <div className="truncate rounded border border-zinc-800/80 bg-zinc-950/60 px-2 py-0.5 text-center font-mono text-[11px] leading-4 text-zinc-300 tabular-nums">
          PCIe x{String(node.metadata?.current_width ?? "?")} · {String(node.metadata?.max_gbps ?? 0)} GB/s
        </div>
      </div>
    );
  }

  return (
    <div
      onClick={(e) => {
        e.stopPropagation();
        if (!editMode) onSelect();
      }}
      onPointerDown={onPointerDown}
      style={{
        left: item.x,
        top: item.y,
        width: item.w,
        height: item.h,
        borderColor: selected
          ? "#60a5fa"
          : showHeatmap && item.gpuMetric
            ? heatColor
            : "",
      }}
      className={clsx(
        "bp-btn absolute flex flex-col justify-between rounded-lg border px-3 py-2 select-none",
        editMode ? "cursor-grab active:cursor-grabbing" : "cursor-pointer",
        isEmptySlot
          ? "border-dashed border-zinc-800 bg-zinc-900/30 text-zinc-500"
          : "border-zinc-800 bg-zinc-900/90 text-zinc-100 hover:border-zinc-600",
        selected && "ring-2 ring-blue-400/80 shadow-[0_0_16px_rgba(96,165,250,0.28)]"
      )}
    >
      <div className="flex items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-1.5">
          {iconForKind(node)}
          <span className="truncate text-xs font-medium">{item.displayLabel}</span>
        </div>
        <span className="shrink-0 font-mono text-xs text-zinc-400">
          {item.gpuMetric
            ? `${item.gpuMetric.util_gpu_pct}%`
            : String(node.metadata?.bdf ?? node.metadata?.vmid ?? node.kind)}
        </span>
      </div>

      {!isEmptySlot && (
        <div className="flex items-center justify-between text-xs text-zinc-400 tabular-nums">
          <span className="truncate">
            {item.gpuMetric
              ? `${item.gpuMetric.temp_c}°C · ${item.gpuMetric.power_w}W`
              : node.kind === "NVSWITCH"
                ? "NVSwitch Fabric"
                : node.kind === "NIC"
                  ? node.metadata?.speed_mbps && Number(node.metadata.speed_mbps) > 0
                    ? `${String(node.metadata.speed_mbps)} Mbps`
                    : String(node.metadata?.bridge || node.metadata?.oper_state || "NIC")
                  : node.kind === "DRIVE"
                    ? [String(node.metadata?.model ?? ""), String(node.metadata?.size ?? "")]
                        .filter(Boolean)
                        .join(" · ")
                    : node.kind === "VM" || node.kind === "LXC"
                      ? `${node.status} · ${String(node.metadata?.mem_mb ?? 0)} MB`
                      : String(node.metadata?.model ?? node.metadata?.driver ?? "")}
          </span>
          {item.gpuMetric?.hccs && (
            <span
              className={clsx(
                "shrink-0 rounded border px-1 font-mono text-xs font-medium",
                (!item.gpuMetric.hccs.health_status ||
                  item.gpuMetric.hccs.health_status.toUpperCase() === "OK") &&
                  (item.gpuMetric.hccs.total_errors ?? 0) === 0 &&
                  item.gpuMetric.hccs.active_links >= item.gpuMetric.hccs.total_links
                  ? "border-emerald-500/35 bg-emerald-500/15 text-emerald-300"
                  : "border-amber-500/45 bg-amber-500/15 text-amber-300"
              )}
              title={`HCCS ${item.gpuMetric.hccs.active_links}/${item.gpuMetric.hccs.total_links} Active · ${item.gpuMetric.hccs.total_speed_gbps} Gbps (${item.gpuMetric.hccs.health_status || "OK"})`}
            >
              HCCS {item.gpuMetric.hccs.active_links}×
              {item.gpuMetric.hccs.speed_per_link_gbps ||
                Math.round(
                  item.gpuMetric.hccs.total_speed_gbps / Math.max(1, item.gpuMetric.hccs.active_links)
                )}
              G
            </span>
          )}
          {item.attachedChildren.length > 0 && (
            <span className="shrink-0 rounded bg-zinc-800 px-1 text-zinc-300">
              {item.attachedChildren.length} 盘
            </span>
          )}
        </div>
      )}
    </div>
  );
}

function linkColorForKind(kind: SemanticLinkKind): string {
  switch (kind) {
    case "pcie":
      return "#38bdf8";
    case "upi":
      return "#64748b";
    case "nvlink":
      return "#10b981";
    case "p2p":
      return "#a855f7";
    case "storage":
      return "#f59e0b";
    case "virt":
      return "#14b8a6";
  }
}

function ZoneFrame({ zone }: { zone: PCBZone }) {
  const toneClass =
    zone.tone === "baseboard"
      ? "border-emerald-500/25 bg-emerald-950/15"
      : zone.tone === "virt"
        ? "border-teal-500/20 bg-teal-950/10"
        : "border-zinc-800/80 bg-zinc-900/25";

  return (
    <div
      style={{ left: zone.x, top: zone.y, width: zone.w, height: zone.h }}
      className={clsx("pointer-events-none absolute rounded-xl border", toneClass)}
    />
  );
}

function ZoneBadge({ zone }: { zone: PCBZone }) {
  const badgeClass =
    zone.tone === "baseboard"
      ? "border-emerald-500/35 bg-zinc-950/95 text-emerald-400"
      : zone.tone === "virt"
        ? "border-teal-500/30 bg-zinc-950/95 text-teal-400"
        : "border-zinc-800 bg-zinc-950/95 text-zinc-400";

  return (
    <div
      style={{ left: zone.x + 12, top: zone.y - 9 }}
      className={clsx(
        "pointer-events-none absolute rounded border px-2 py-0.5 text-xs font-medium tracking-wide",
        badgeClass
      )}
    >
      {zone.label}
    </div>
  );
}

function LegendItem({
  color,
  label,
  dashed = false,
}: {
  color: string;
  label: string;
  dashed?: boolean;
}) {
  return (
    <span className="inline-flex items-center gap-1.5">
      <svg width="18" height="6" className="shrink-0">
        <line
          x1="0"
          y1="3"
          x2="18"
          y2="3"
          stroke={color}
          strokeWidth="2"
          strokeDasharray={dashed ? "4 2" : undefined}
        />
      </svg>
      <span>{label}</span>
    </span>
  );
}

function PanelCard({
  title,
  icon,
  children,
}: {
  title: string;
  icon: React.ReactNode;
  children: React.ReactNode;
}) {
  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-2.5 flex items-center justify-between">
        <h4 className="text-xs font-semibold text-zinc-200">{title}</h4>
        {icon}
      </div>
      {children}
    </div>
  );
}

function AppleSocInspectorSection({ soc }: { soc: Record<string, unknown> }) {
  const total = Number(soc.total_cores ?? 0);
  const p = Number(soc.performance_cores ?? 0);
  const e = Number(soc.efficiency_cores ?? 0);
  const gpuCores = Number(soc.gpu_cores ?? 0);
  const metal = String(soc.metal_version ?? "");
  const memSize = String(soc.unified_memory_size ?? "");
  const memType = String(soc.unified_memory_type ?? "");
  const memVendor = String(soc.unified_memory_vendor ?? "");
  const storageCtrl = String(soc.storage_controller ?? "");

  return (
    <div className="space-y-1.5 rounded-lg border border-sky-500/25 bg-zinc-950/75 p-2.5 tabular-nums">
      <div className="flex items-center justify-between gap-2">
        <span className="text-[13px] font-semibold text-sky-300">Apple Silicon 统一芯片架构</span>
        <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 font-mono text-xs text-sky-300">
          SoC
        </span>
      </div>
      <div className="flex justify-between gap-2">
        <span className="text-zinc-400">CPU 核数</span>
        <span className="font-mono text-zinc-100">
          {total > 0 ? `${total}C` : "-"}
          {p > 0 || e > 0 ? ` (${p}P + ${e}E)` : ""}
        </span>
      </div>
      <div className="flex justify-between gap-2">
        <span className="text-zinc-400">片上集成 GPU</span>
        <span className="font-mono text-zinc-100">
          {gpuCores > 0 ? `${gpuCores}-Core` : "Apple GPU"}
          {metal ? ` · ${metal}` : ""}
        </span>
      </div>
      {(memSize || memType) && (
        <div className="flex justify-between gap-2">
          <span className="text-zinc-400">片上统一内存</span>
          <span className="font-mono text-zinc-100">
            {[memSize, memType, memVendor].filter(Boolean).join(" · ")}
          </span>
        </div>
      )}
      {storageCtrl && (
        <div className="flex justify-between gap-2">
          <span className="text-zinc-400">片上存储控制</span>
          <span className="font-mono text-zinc-100">{storageCtrl}</span>
        </div>
      )}
    </div>
  );
}

function HCCSInspectorSection({
  hccs,
  peerLabels,
}: {
  hccs: HCCSCardStatus;
  peerLabels: string[];
}) {
  const isHealthy =
    (!hccs.health_status || hccs.health_status.toUpperCase() === "OK") &&
    (hccs.total_errors ?? 0) === 0 &&
    hccs.active_links >= hccs.total_links;
  const uniGBs = hccs.total_speed_gbps / 8;
  const biGBs = uniGBs * 2;

  return (
    <div className="space-y-2 rounded-lg border border-emerald-500/25 bg-zinc-950/75 p-2.5 tabular-nums">
      <div className="flex items-center justify-between gap-2">
        <span className="text-[13px] font-semibold text-emerald-300">HCCS 卡间互联</span>
        <span
          className={clsx(
            "rounded-full border px-1.5 py-0.5 text-xs font-medium",
            isHealthy
              ? "border-emerald-500/35 bg-emerald-500/15 text-emerald-300"
              : "border-amber-500/45 bg-amber-500/15 text-amber-300"
          )}
        >
          {hccs.health_status || (isHealthy ? "OK" : "告警")}
        </span>
      </div>

      <div className="space-y-1 text-[13px]">
        <div className="flex justify-between gap-2">
          <span className="text-zinc-400">活跃链路 / 通道</span>
          <span className="font-mono text-zinc-100">
            {hccs.active_links}/{hccs.total_links}
            {hccs.lane_mode ? ` · ${hccs.lane_mode}L` : ""}
            {hccs.speed_per_link_gbps ? ` · ${hccs.speed_per_link_gbps}G` : ""}
          </span>
        </div>
        {hccs.total_speed_gbps > 0 && (
          <div className="flex justify-between gap-2">
            <span className="text-zinc-400">聚合带宽</span>
            <span className="font-mono text-zinc-100">
              {hccs.total_speed_gbps} Gbps ({uniGBs.toFixed(0)}/{biGBs.toFixed(0)} GB/s)
            </span>
          </div>
        )}
        <div className="flex justify-between gap-2">
          <span className="text-zinc-400">累计 TX / RX</span>
          <span className="font-mono text-zinc-100">
            {formatBytes(hccs.total_tx_bytes ?? 0)} / {formatBytes(hccs.total_rx_bytes ?? 0)}
          </span>
        </div>
        <div className="flex justify-between gap-2">
          <span className="text-zinc-400">重试 / 错误</span>
          <span
            className={clsx(
              "font-mono",
              (hccs.total_errors ?? 0) > 0
                ? "text-rose-400"
                : (hccs.total_retries ?? 0) > 0
                  ? "text-amber-300"
                  : "text-emerald-400"
            )}
          >
            {hccs.total_retries ?? 0} / {hccs.total_errors ?? 0}
          </span>
        </div>
      </div>

      {peerLabels.length > 0 && (
        <div className="pt-0.5">
          <div className="mb-1 text-xs text-zinc-400">HCCS 直连对端 ({peerLabels.length})</div>
          <div className="flex flex-wrap gap-1">
            {peerLabels.map((p) => (
              <span
                key={p}
                className="rounded border border-emerald-500/25 bg-emerald-500/10 px-1.5 py-0.5 font-mono text-xs text-emerald-200"
              >
                {p}
              </span>
            ))}
          </div>
        </div>
      )}

      {hccs.links && hccs.links.length > 0 && (
        <div className="pt-1">
          <div className="mb-1 text-xs text-zinc-400">端口明细</div>
          <div className="max-h-40 overflow-y-auto rounded border border-zinc-800/80 bg-zinc-900/60">
            <table className="w-full text-left font-mono text-xs">
              <thead className="border-b border-zinc-800 text-zinc-500">
                <tr>
                  <th className="px-1.5 py-1 font-normal">口</th>
                  <th className="px-1.5 py-1 font-normal">通道</th>
                  <th className="px-1.5 py-1 font-normal">速率</th>
                  <th className="px-1.5 py-1 font-normal">TX / RX</th>
                  <th className="px-1.5 py-1 text-right font-normal">错</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-zinc-800/60 text-zinc-300">
                {hccs.links.map((lk) => {
                  const degraded = lk.lane_mode && lk.active_lanes < lk.lane_mode;
                  return (
                    <tr key={lk.port_index}>
                      <td className="px-1.5 py-1 text-zinc-400">P{lk.port_index}</td>
                      <td className={clsx("px-1.5 py-1", degraded ? "text-amber-300" : "text-emerald-300")}>
                        {lk.link_lane_mask || `${lk.active_lanes}L`}
                      </td>
                      <td className="px-1.5 py-1">{lk.speed_gbps}G</td>
                      <td className="px-1.5 py-1 text-zinc-400">
                        {formatBytes(lk.tx_bytes ?? 0)} / {formatBytes(lk.rx_bytes ?? 0)}
                      </td>
                      <td
                        className={clsx(
                          "px-1.5 py-1 text-right",
                          (lk.error_count ?? 0) > 0 ? "text-rose-400" : "text-zinc-500"
                        )}
                      >
                        {lk.error_count ?? 0}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}
    </div>
  );
}

function GPUInterconnectPanel({
  topo,
  layoutItems,
  selectedId,
  onSelectNode,
}: {
  topo: NodeTopologyResponse;
  layoutItems: PositionedNode[];
  selectedId: string | null;
  onSelectNode: (id: string) => void;
}) {
  const gpuNodes = useMemo(() => {
    return layoutItems
      .filter((it) => it.node.kind === "GPU")
      .sort(
        (a, b) =>
          Number(a.gpuMetric?.index ?? a.node.metadata?.gpu_index ?? 999) -
          Number(b.gpuMetric?.index ?? b.node.metadata?.gpu_index ?? 999)
      );
  }, [layoutItems]);

  const linkMap = useMemo(() => {
    const map = new Map<string, { type: string; speed: number }>();
    for (const e of topo.graph.edges ?? []) {
      if (e.relation !== "PEER_LINK") continue;
      const lt = String(e.metadata?.link_type ?? "").toUpperCase();
      const speed = Number(e.metadata?.speed_gbps ?? 0);
      map.set(`${e.from}|${e.to}`, { type: lt, speed });
      map.set(`${e.to}|${e.from}`, { type: lt, speed });
    }
    return map;
  }, [topo.graph.edges]);

  const hasTelemetry = useMemo(
    () => gpuNodes.some((n) => Boolean(n.gpuMetric?.hccs || n.gpuMetric?.interconnect)),
    [gpuNodes]
  );

  // Render whenever a host has >=2 GPUs/NPUs or any card reporting fabric/interconnect telemetry
  if (gpuNodes.length === 0 || (gpuNodes.length < 2 && !hasTelemetry && linkMap.size === 0)) {
    return null;
  }

  const allVendors = new Set(
    gpuNodes.map((n) => String(n.gpuMetric?.vendor ?? n.node.metadata?.vendor ?? "").toLowerCase())
  );
  const isHuawei = allVendors.has("huawei") || gpuNodes.some((n) => Boolean(n.gpuMetric?.hccs));
  const isNvidia = allVendors.has("nvidia");
  const isMetaX = allVendors.has("metax");

  const peerEdges = Array.from(
    new Map(
      (topo.graph.edges ?? [])
        .filter((e) => e.relation === "PEER_LINK")
        .map((e) => [e.id, e])
    ).values()
  );

  const linkTypes = new Set(peerEdges.map((e) => String(e.metadata?.link_type ?? "").toUpperCase()));
  const hasHCCS = Array.from(linkTypes).some((t) => t.startsWith("HCCS")) || gpuNodes.some((n) => Boolean(n.gpuMetric?.hccs));
  const hasNVLink = Array.from(linkTypes).some((t) => t.startsWith("NV")) || gpuNodes.some((n) => n.gpuMetric?.interconnect?.protocol === "NVLink");
  const hasMetaXLink = Array.from(linkTypes).some((t) => t.startsWith("MX")) || gpuNodes.some((n) => n.gpuMetric?.interconnect?.protocol === "MetaXLink");
  const hasXGMI = Array.from(linkTypes).some((t) => t.startsWith("XGMI"));

  const fabricTitle = hasHCCS
    ? "HCCS 卡间互联矩阵与链路健康"
    : hasNVLink
      ? "NVLink 卡间互联矩阵与链路健康"
      : hasMetaXLink
        ? "MetaXLink 卡间互联矩阵与链路健康"
        : isMetaX
          ? "MetaX PCIe / 卡间互联矩阵与链路健康"
          : hasXGMI
            ? "xGMI 卡间互联矩阵与链路健康"
            : isNvidia
              ? "NVIDIA 卡间互联矩阵与链路健康"
              : "加速卡互联矩阵与链路健康";

  const unitLabel = isHuawei ? "NPU" : "GPU";
  const linkUnitName = hasHCCS
    ? "HCCS"
    : hasNVLink
      ? "NVLink"
      : hasMetaXLink
        ? "MetaXLink"
        : hasXGMI
          ? "xGMI"
          : "P2P/PIX";
  const showCumulativeTraffic = gpuNodes.some((n) => Boolean(n.gpuMetric?.hccs));
  const showLiveTraffic = !showCumulativeTraffic && gpuNodes.some((n) => n.gpuMetric?.interconnect && (n.gpuMetric.interconnect.live_tx_mbs !== undefined || n.gpuMetric.interconnect.live_rx_mbs !== undefined) && isMetaX);

  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 pb-2.5">
        <div className="flex items-center gap-2">
          <span className="inline-block h-2 w-2 rounded-full bg-emerald-400" />
          <h3 className="text-sm font-semibold text-zinc-100">{fabricTitle}</h3>
          <span className="rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 font-mono text-xs text-emerald-300">
            {gpuNodes.length} {unitLabel} · {peerEdges.length} 条 {linkUnitName} 链路
          </span>
        </div>
        <span className="text-[13px] text-zinc-500">
          点击任意 {unitLabel} 行可高亮画布中该卡的全部互联通路
        </span>
      </div>

      <div className="grid grid-cols-1 gap-4 xl:grid-cols-12">
        {/* N×N Interconnect Matrix */}
        <div className="overflow-x-auto xl:col-span-5">
          <table className="w-full border-collapse text-center font-mono text-[13px]">
            <thead>
              <tr>
                <th className="p-1 text-left text-zinc-500">{unitLabel}</th>
                {gpuNodes.map((col) => {
                  const idx = col.gpuMetric?.index ?? col.node.metadata?.gpu_index ?? "?";
                  return (
                    <th key={col.node.id} className="p-1 font-medium text-zinc-400">
                      #{String(idx)}
                    </th>
                  );
                })}
              </tr>
            </thead>
            <tbody>
              {gpuNodes.map((row) => {
                const rIdx = row.gpuMetric?.index ?? row.node.metadata?.gpu_index ?? "?";
                const isSelected = selectedId === row.node.id;
                return (
                  <tr
                    key={row.node.id}
                    onClick={() => onSelectNode(row.node.id)}
                    className={clsx(
                      "cursor-pointer transition-colors",
                      isSelected ? "bg-sky-500/10" : "hover:bg-white/[0.03]"
                    )}
                  >
                    <td
                      className={clsx(
                        "p-1 text-left font-semibold",
                        isSelected ? "text-sky-300" : "text-zinc-300"
                      )}
                    >
                      {unitLabel}#{String(rIdx)}
                    </td>
                    {gpuNodes.map((col) => {
                      if (row.node.id === col.node.id) {
                        return (
                          <td key={col.node.id} className="p-1 text-zinc-600">
                            ×
                          </td>
                        );
                      }
                      const lk = linkMap.get(`${row.node.id}|${col.node.id}`);
                      const isDirectFabric =
                        lk &&
                        (lk.type.startsWith("HCCS") ||
                          lk.type.startsWith("NV") ||
                          lk.type.startsWith("MX") ||
                          lk.type.startsWith("XGMI"));
                      return (
                        <td key={col.node.id} className="p-0.5">
                          {lk ? (
                            <span
                              className={clsx(
                                "inline-block w-full rounded px-1 py-0.5 text-xs",
                                isDirectFabric
                                  ? "border border-emerald-500/25 bg-emerald-500/15 text-emerald-300"
                                  : "border border-purple-500/25 bg-purple-500/15 text-purple-300"
                              )}
                              title={lk.speed > 0 ? `${lk.type} · ${lk.speed} Gbps` : lk.type}
                            >
                              {lk.type}
                            </span>
                          ) : (
                            <span
                              className="inline-block w-full rounded border border-zinc-800/80 bg-zinc-950/60 px-1 py-0.5 text-xs text-zinc-600"
                              title="跨 NUMA / SYS PCIe 通路"
                            >
                              SYS
                            </span>
                          )}
                        </td>
                      );
                    })}
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>

        {/* Per-Card Link Health & Bandwidth Table */}
        <div className="overflow-x-auto xl:col-span-7">
          <table className="w-full text-left text-xs tabular-nums">
            <thead className="border-b border-zinc-800 text-[13px] text-zinc-400">
              <tr>
                <th className="py-1.5 pr-3 font-medium">{unitLabel}</th>
                <th className="py-1.5 pr-3 font-medium">健康状态</th>
                <th className="py-1.5 pr-3 font-medium">活跃链路</th>
                <th className="py-1.5 pr-3 font-medium">总带宽 (单/双)</th>
                <th className="py-1.5 pr-3 font-medium">
                  {showCumulativeTraffic ? "累计 TX / RX" : showLiveTraffic ? "实时 TX / RX" : "互联协议"}
                </th>
                <th className="py-1.5 text-right font-medium">重试 / 错误</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/60">
              {gpuNodes.map((it) => {
                const idx = it.gpuMetric?.index ?? it.node.metadata?.gpu_index ?? "?";
                const h = it.gpuMetric?.hccs;
                const ic = it.gpuMetric?.interconnect;
                const health = h?.health_status || ic?.health_status || "OK";
                const activeLinks = h ? h.active_links : ic ? ic.active_links : 0;
                const totalLinks = h ? h.total_links : ic ? ic.total_links : 0;
                const retries = h ? (h.total_retries ?? 0) : (ic?.total_retries ?? it.gpuMetric?.ecc_corrected ?? 0);
                const errs = h ? (h.total_errors ?? 0) : (ic?.total_errors ?? it.gpuMetric?.ecc_uncorrected ?? 0);
                const ok =
                  health.toUpperCase() === "OK" &&
                  errs === 0 &&
                  (totalLinks === 0 || activeLinks >= totalLinks);
                const isSelected = selectedId === it.node.id;

                const speedGbps = h ? h.total_speed_gbps : (ic?.speed_gbps ?? 0);
                const uniGBs = h ? h.total_speed_gbps / 8 : (ic?.bandwidth_uni_gbs ?? 0);
                const bidiGBs = h ? (h.total_speed_gbps / 8) * 2 : (ic?.bandwidth_bidi_gbs ?? uniGBs * 2);

                return (
                  <tr
                    key={it.node.id}
                    onClick={() => onSelectNode(it.node.id)}
                    className={clsx(
                      "cursor-pointer transition-colors",
                      isSelected ? "bg-sky-500/10" : "hover:bg-white/[0.03]"
                    )}
                  >
                    <td className="py-1.5 pr-3 font-mono font-medium text-zinc-100">
                      {unitLabel}#{String(idx)}{" "}
                      <span className="text-xs text-zinc-500">
                        {String(it.gpuMetric?.bdf || it.node.metadata?.bdf || "")}
                      </span>
                    </td>
                    <td className="py-1.5 pr-3">
                      <span
                        className={clsx(
                          "inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-xs",
                          ok
                            ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-300"
                            : "border-amber-500/40 bg-amber-500/10 text-amber-300"
                        )}
                      >
                        <span className={clsx("h-1.5 w-1.5 rounded-full", ok ? "bg-emerald-400" : "bg-amber-400")} />
                        {health}
                      </span>
                    </td>
                    <td className="py-1.5 pr-3 font-mono text-zinc-200">
                      {totalLinks > 0 ? `${activeLinks}/${totalLinks}` : "-"}
                      {h?.lane_mode ? (
                        <span className="ml-1 text-zinc-500">({h.lane_mode}L)</span>
                      ) : ic?.link_detail ? (
                        <span className="ml-1 text-zinc-500">({ic.link_detail})</span>
                      ) : null}
                    </td>
                    <td className="py-1.5 pr-3 font-mono text-zinc-200">
                      {uniGBs > 0
                        ? `${speedGbps > 0 ? `${speedGbps}G ` : ""}(${Number.isInteger(uniGBs) ? uniGBs : uniGBs.toFixed(1)}/${Number.isInteger(bidiGBs) ? bidiGBs : bidiGBs.toFixed(1)} GB/s)`
                        : "-"}
                    </td>
                    <td className="py-1.5 pr-3 font-mono text-[13px] text-zinc-300">
                      {h
                        ? `${formatBytes(h.total_tx_bytes ?? 0)} / ${formatBytes(h.total_rx_bytes ?? 0)}`
                        : showLiveTraffic && ic
                          ? `${(ic.live_tx_mbs ?? 0).toFixed(1)} / ${(ic.live_rx_mbs ?? 0).toFixed(1)} MB/s`
                          : ic?.protocol || linkUnitName}
                    </td>
                    <td
                      className={clsx(
                        "py-1.5 text-right font-mono",
                        errs > 0 ? "text-rose-400" : retries > 0 ? "text-amber-300" : "text-emerald-400"
                      )}
                    >
                      {`${retries} / ${errs}`}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </div>
    </section>
  );
}
