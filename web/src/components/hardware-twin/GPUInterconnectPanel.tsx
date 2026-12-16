import clsx from "clsx";
import { useMemo } from "react";
import type { NodeTopologyResponse } from "../../types/backplane";
import type { PositionedNode } from "../../utils/layout";
import { formatBytes } from "../../utils/thermal";
import {
  buildFabricLinkMap,
  cardLinkHealth,
  detectFabricTypes,
  fabricPanelTitle,
  interconnectUnitLabel,
  linkUnitNameFor,
  showCumulativeTraffic,
  showLiveTraffic,
  sortGpuNodes,
  uniquePeerEdges,
} from "./helpers";

interface GPUInterconnectPanelProps {
  topo: NodeTopologyResponse;
  layoutItems: PositionedNode[];
  selectedId: string | null;
  onSelectNode: (id: string) => void;
}

/** 通用 GPU/NPU 互联矩阵与链路健康面板（HCCS / NVLink / MetaXLink / xGMI / PCIe P2P） */
export function GPUInterconnectPanel({
  topo,
  layoutItems,
  selectedId,
  onSelectNode,
}: GPUInterconnectPanelProps) {
  const gpuNodes = useMemo(() => sortGpuNodes(layoutItems), [layoutItems]);

  const linkMap = useMemo(() => buildFabricLinkMap(topo.graph.edges ?? []), [topo.graph.edges]);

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

  const peerEdges = uniquePeerEdges(
    (topo.graph.edges ?? []).filter((e) => e.relation === "PEER_LINK")
  );

  const gpuMetrics = gpuNodes.map((n) => n.gpuMetric).filter((m): m is NonNullable<typeof m> => Boolean(m));
  const { hasHCCS, hasNVLink, hasMetaXLink, hasXGMI } = detectFabricTypes(topo.graph.edges ?? [], gpuMetrics);

  const fabricTitle = fabricPanelTitle({ hasHCCS, hasNVLink, hasMetaXLink, isMetaX, hasXGMI, isNvidia });

  const unitLabel = interconnectUnitLabel(isHuawei);
  const linkUnitName = linkUnitNameFor({ hasHCCS, hasNVLink, hasMetaXLink, hasXGMI });
  const cumulativeTraffic = showCumulativeTraffic(gpuNodes);
  const liveTraffic = showLiveTraffic(gpuNodes, isMetaX);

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
                  {cumulativeTraffic ? "累计 TX / RX" : liveTraffic ? "实时 TX / RX" : "互联协议"}
                </th>
                <th className="py-1.5 text-right font-medium">重试 / 错误</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/60">
              {gpuNodes.map((it) => {
                const idx = it.gpuMetric?.index ?? it.node.metadata?.gpu_index ?? "?";
                const h = it.gpuMetric?.hccs;
                const ic = it.gpuMetric?.interconnect;
                const { health, activeLinks, totalLinks, retries, errs, ok, speedGbps, uniGBs, bidiGBs } =
                  cardLinkHealth({
                    h,
                    ic,
                    eccCorrected: it.gpuMetric?.ecc_corrected,
                    eccUncorrected: it.gpuMetric?.ecc_uncorrected,
                  });
                const isSelected = selectedId === it.node.id;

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
                        : liveTraffic && ic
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