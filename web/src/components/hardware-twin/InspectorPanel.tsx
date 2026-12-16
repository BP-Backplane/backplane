import clsx from "clsx";
import { X } from "lucide-react";
import type { GPUInterconnectStatus, HCCSCardStatus, NodeLayoutOverride } from "../../types/backplane";
import type { PositionedNode, RoutedLink } from "../../utils/layout";
import { formatBytes } from "../../utils/thermal";
import { GpuMetricsInspectorCard } from "../GpuMetricsInspectorCard";
import { hccsPeerLabels, persistentMemoryBadgeLabel } from "./helpers";

interface InspectorPanelProps {
  item: PositionedNode;
  links: RoutedLink[];
  editMode: boolean;
  offset: { x: number; y: number };
  draftOverrides: Record<string, NodeLayoutOverride>;
  onSetDraftOverrides: React.Dispatch<React.SetStateAction<Record<string, NodeLayoutOverride>>>;
  onClose: () => void;
  onHeaderPointerDown: (e: React.PointerEvent) => void;
}

/** 浮动、可拖拽、内容自适应的选中设备检查器抽屉 */
export function InspectorPanel({
  item: selectedItem,
  links,
  editMode,
  offset,
  draftOverrides,
  onSetDraftOverrides,
  onClose,
  onHeaderPointerDown,
}: InspectorPanelProps) {
  const pmemBadge =
    selectedItem.node.kind === "DIMM_SLOT" ? persistentMemoryBadgeLabel(selectedItem.node) : null;

  return (
    <aside
      onClick={(e) => e.stopPropagation()}
      style={{
        top: 96 + offset.y,
        right: 24 - offset.x,
      }}
      className="bp-drawer fixed z-40 h-fit max-h-[75vh] w-fit min-w-[230px] max-w-[380px] overflow-y-auto rounded-xl border border-zinc-700/80 bg-zinc-900/95 p-3.5 shadow-2xl backdrop-blur-md"
    >
      <div
        onPointerDown={onHeaderPointerDown}
        className="flex touch-none cursor-grab items-start justify-between gap-4 border-b border-zinc-800 pb-2.5 select-none active:cursor-grabbing"
      >
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs font-medium text-zinc-300">
              {selectedItem.node.kind}
            </span>
            {pmemBadge && (
              <span className="rounded border border-amber-500/40 bg-amber-500/15 px-1.5 py-0.5 text-xs font-medium text-amber-300">
                {pmemBadge}
              </span>
            )}
          </div>
          <h3 className="mt-1 text-sm font-semibold text-zinc-100">
            {selectedItem.displayLabel}
          </h3>
        </div>
        <button
          type="button"
          onClick={onClose}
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
              onSetDraftOverrides((prev) => ({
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
            peerLabels={hccsPeerLabels(links, selectedItem.node.id)}
          />
        ) : selectedItem.gpuMetric?.interconnect ? (
          <InterconnectInspectorSection interconnect={selectedItem.gpuMetric.interconnect} />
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
  );
}

function InterconnectInspectorSection({
  interconnect,
}: {
  interconnect: GPUInterconnectStatus;
}) {
  return (
    <div className="space-y-1.5 rounded-lg border border-zinc-800 bg-zinc-950/70 p-2.5 text-xs tabular-nums">
      <div className="flex items-center justify-between gap-3">
        <span className="font-medium text-emerald-300">
          {interconnect.protocol} 链路状态
        </span>
        <span className="font-mono text-[13px] text-zinc-300">
          {interconnect.health_status || "OK"}
        </span>
      </div>
      <div className="flex items-center justify-between gap-3">
        <span className="text-zinc-400">活跃链路</span>
        <span className="font-mono text-zinc-100">
          {interconnect.active_links}/
          {interconnect.total_links}
        </span>
      </div>
      {interconnect.link_detail && (
        <div className="flex items-center justify-between gap-3">
          <span className="text-zinc-400">链路规格</span>
          <span className="font-mono text-zinc-100">
            {interconnect.link_detail}
          </span>
        </div>
      )}
      {(interconnect.bandwidth_uni_gbs ?? 0) > 0 && (
        <div className="flex items-center justify-between gap-3">
          <span className="text-zinc-400">理论单向带宽</span>
          <span className="font-mono text-zinc-100">
            {interconnect.bandwidth_uni_gbs} GB/s
          </span>
        </div>
      )}
      {(interconnect.bandwidth_bidi_gbs ?? 0) > 0 && (
        <div className="flex items-center justify-between gap-3">
          <span className="text-zinc-400">理论双向带宽</span>
          <span className="font-mono text-zinc-100">
            {interconnect.bandwidth_bidi_gbs} GB/s
          </span>
        </div>
      )}
      <div className="flex items-center justify-between gap-3">
        <span className="text-zinc-400">传输重试</span>
        <span className="font-mono text-emerald-400">
          {interconnect.total_retries ?? 0}
        </span>
      </div>
      <div className="flex items-center justify-between gap-3">
        <span className="text-zinc-400">链路错误</span>
        <span
          className={clsx(
            "font-mono",
            (interconnect.total_errors ?? 0) > 0
              ? "text-rose-400"
              : "text-emerald-400"
          )}
        >
          {interconnect.total_errors ?? 0}
        </span>
      </div>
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