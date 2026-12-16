import { Suspense, lazy, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import { AlertTriangle, Loader2, Network, Thermometer } from "lucide-react";
import { toast } from "sonner";
import type { NodeLayoutOverride, NodeRecord, NodeTopologyResponse } from "../types/backplane";
import { computeHardwareTwinLayout } from "../utils/layout";
import { copyTextToClipboard, generateBlueprintIssueMarkdown, heatToColor } from "../utils/thermal";
import { useDragScroll } from "../utils/useDragScroll";
import { GPUInterconnectPanel } from "./hardware-twin/GPUInterconnectPanel";
import { HardwareCard } from "./hardware-twin/HardwareCard";
import { groupListeningPorts, linkColorForKind } from "./hardware-twin/helpers";
import { InspectorPanel } from "./hardware-twin/InspectorPanel";
import { DiagLogModal, IssueModal } from "./hardware-twin/modals";
import { LegendItem, PanelCard, ZoneBadge, ZoneFrame } from "./hardware-twin/zones";
import { TwinToolbar } from "./hardware-twin/TwinToolbar";
import { useLayoutEdit } from "./hardware-twin/useLayoutEdit";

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
  const [showHeatmap, setShowHeatmap] = useState(true);
  const [showPeerLinks, setShowPeerLinks] = useState(true);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [showIssueModal, setShowIssueModal] = useState(false);
  const [diagLog, setDiagLog] = useState<string | null>(null);
  const [runningAction, setRunningAction] = useState<string | null>(null);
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

  const {
    editMode,
    setEditMode,
    draftOverrides,
    setDraftOverrides,
    undoStack,
    setUndoStack,
    saving,
    justDraggedRef,
    cancelEdit,
    undoLastMove,
    handlePointerDown,
    handlePointerMove,
    handlePointerUp,
    saveLayout,
  } = useLayoutEdit({ nodeId: topo.node_id, topoLayout: topo.layout, onSavedLayout });

  useEffect(() => {
    setSelectedId(null);
  }, [topo.node_id]);

  const effectiveTopo = useMemo<NodeTopologyResponse>(
    () => ({ ...topo, layout: draftOverrides }),
    [topo, draftOverrides]
  );

  const layout = useMemo(() => computeHardwareTwinLayout(effectiveTopo), [effectiveTopo]);

  const groupedPorts = useMemo(() => groupListeningPorts(topo.listening_ports), [topo.listening_ports]);

  const selectedItem = selectedId ? layout.byId[selectedId] : undefined;

  // Floating inspector drawer drag state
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

  const { containerRef: canvasRef, isDragging: isPanning, dragHandlers: canvasDragHandlers } =
    useDragScroll<HTMLDivElement>(true);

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
      <TwinToolbar
        node={node}
        topo={topo}
        embedded={embedded}
        topoMode={topoMode}
        onSwitchTopoMode={switchTopoMode}
        showHeatmap={showHeatmap}
        onToggleHeatmap={() => setShowHeatmap((v) => !v)}
        showPeerLinks={showPeerLinks}
        onTogglePeerLinks={() => setShowPeerLinks((v) => !v)}
        runningAction={runningAction}
        onRunRemoteCommand={runRemoteCommand}
        onOpenIssueModal={() => setShowIssueModal(true)}
        editMode={editMode}
        undoCount={undoStack.length}
        saving={saving}
        onUndo={undoLastMove}
        onCancelEdit={cancelEdit}
        onSaveLayout={saveLayout}
        onEnterEdit={() => {
          setSelectedId(null);
          setUndoStack([]);
          setEditMode(true);
        }}
        onBack={onBack}
      />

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
              <InspectorPanel
                item={selectedItem}
                links={layout.links}
                editMode={editMode}
                offset={inspectorOffset}
                draftOverrides={draftOverrides}
                onSetDraftOverrides={setDraftOverrides}
                onClose={() => setSelectedId(null)}
                onHeaderPointerDown={handleInspectorPointerDown}
              />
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
        <DiagLogModal
          hostname={node.host.hostname}
          diagLog={diagLog}
          onClose={() => setDiagLog(null)}
        />
      )}

      {/* Blueprint Issue Modal */}
      {showIssueModal && (
        <IssueModal
          markdown={issueMarkdown}
          onCopy={copyIssue}
          onClose={() => setShowIssueModal(false)}
        />
      )}
    </div>
  );
}