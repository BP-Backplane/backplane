import clsx from "clsx";
import { Boxes, Cpu, Flame, HardDrive, Network } from "lucide-react";
import type { GraphNode } from "../../types/backplane";
import { heatToColor } from "../../utils/thermal";
import type { PositionedNode } from "../../utils/layout";
import {
  compactDimmLabel,
  compactDimmSize,
  dimmTooltip,
  hccsBadgeText,
  hccsBadgeTitle,
  isHccsHealthy,
  isPersistentMemory,
} from "./helpers";

interface HardwareCardProps {
  item: PositionedNode;
  selected: boolean;
  editMode: boolean;
  showHeatmap: boolean;
  onSelect: () => void;
  onPointerDown: (e: React.PointerEvent) => void;
}

function iconForKind(n: GraphNode, heatColor: string) {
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
}

export function HardwareCard({ item, selected, editMode, showHeatmap, onSelect, onPointerDown }: HardwareCardProps) {
  const { node } = item;
  const isDIMM = node.kind === "DIMM_SLOT";
  const isEmptySlot = node.kind === "PCIE_SLOT";
  const isCPU = node.kind === "CPU_SOCKET";
  const heatColor = showHeatmap ? heatToColor(item.heatRatio) : "#3f3f46";

  if (isDIMM) {
    const populated = Boolean(node.metadata?.populated);
    const typeStr = String(node.metadata?.type ?? "");
    const isPMem = isPersistentMemory(node);
    const rawSize = String(node.metadata?.size ?? "");
    const compactSize = compactDimmSize(rawSize);
    const compactLabel = compactDimmLabel(item.displayLabel);
    const tooltip = dimmTooltip({
      displayLabel: item.displayLabel,
      populated,
      isPMem,
      rawSize,
      typeStr,
      speed: node.metadata?.speed,
    });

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
            populated ? (isPMem ? "bg-amber-400/80" : "bg-sky-400/80") : "bg-zinc-800"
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
            populated ? (isPMem ? "bg-amber-400/80" : "bg-sky-400/80") : "bg-zinc-800"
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
            {iconForKind(node, heatColor)}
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
          {iconForKind(node, heatColor)}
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
                isHccsHealthy(item.gpuMetric.hccs)
                  ? "border-emerald-500/35 bg-emerald-500/15 text-emerald-300"
                  : "border-amber-500/45 bg-amber-500/15 text-amber-300"
              )}
              title={hccsBadgeTitle(item.gpuMetric.hccs)}
            >
              {hccsBadgeText(item.gpuMetric.hccs)}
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