/**
 * 网络与端口面板（Sub-tab 4）：吞吐趋势图 + 各服务网络速率 + 监听端口表 + 网卡接口表。
 * 行为与样式与拆解前完全一致，仅做结构内聚。
 */
import clsx from "clsx";
import { Search } from "lucide-react";
import type {
  NetInterfaceStat,
  PortBinding,
  ServiceUnit,
} from "../../types/backplane";
import { formatBytes } from "../../utils/thermal";
import { MultiLineChart, type ChartDataPoint } from "../MultiLineChart";
import {
  formatRate,
  SortableTh,
  toggleSortState,
  type NetIfaceSortKey,
  type PortSortKey,
  type ProtoFilter,
  type ServiceNetSortKey,
  type SortState,
} from "./formatters";

interface NetworkIOTabPanelProps {
  managerMeta: { tabTitle: string; unitTerm: string };
  netChartData: ChartDataPoint[];
  serviceNetList: ServiceUnit[];
  svcNetSort: SortState<ServiceNetSortKey>;
  onSvcNetSort: (updater: (prev: SortState<ServiceNetSortKey>) => SortState<ServiceNetSortKey>) => void;
  filteredPorts: PortBinding[];
  protoFilter: ProtoFilter;
  setProtoFilter: (f: ProtoFilter) => void;
  portSearch: string;
  setPortSearch: (v: string) => void;
  portSort: SortState<PortSortKey>;
  onPortSort: (updater: (prev: SortState<PortSortKey>) => SortState<PortSortKey>) => void;
  pidToUnit: Map<number, string>;
  interfaces: NetInterfaceStat[];
  sortedInterfaces: NetInterfaceStat[];
  ifaceSort: SortState<NetIfaceSortKey>;
  onIfaceSort: (updater: (prev: SortState<NetIfaceSortKey>) => SortState<NetIfaceSortKey>) => void;
  /** 点击服务跳转服务页签并选中该服务 */
  onOpenService: (unit: string) => void;
}

export function NetworkIOTabPanel({
  managerMeta,
  netChartData,
  serviceNetList,
  svcNetSort,
  onSvcNetSort,
  filteredPorts,
  protoFilter,
  setProtoFilter,
  portSearch,
  setPortSearch,
  portSort,
  onPortSort,
  pidToUnit,
  interfaces,
  sortedInterfaces,
  ifaceSort,
  onIfaceSort,
  onOpenService,
}: NetworkIOTabPanelProps) {
  return (
    <div className="space-y-4">
      <MultiLineChart
        showWeek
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
          <span className="font-normal text-[13px] text-zinc-500">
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
              <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[13px] text-zinc-400">
                <tr>
                  <SortableTh label={managerMeta.unitTerm} sortKey="name" sort={svcNetSort} defaultDir="asc" onSort={(k, d) => onSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="活跃 TCP 连接" sortKey="conns" sort={svcNetSort} defaultDir="desc" onSort={(k, d) => onSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="下行速率 RX" sortKey="rx" sort={svcNetSort} defaultDir="desc" onSort={(k, d) => onSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="上行速率 TX" sortKey="tx" sort={svcNetSort} defaultDir="desc" onSort={(k, d) => onSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="总速率" sortKey="total" sort={svcNetSort} defaultDir="desc" onSort={(k, d) => onSvcNetSort((p) => toggleSortState(p, k, d))} className="px-3" />
                </tr>
              </thead>
              <tbody className="divide-y divide-zinc-800/70">
                {serviceNetList.map((s) => {
                  const totalNet = (s.net_rx_bps ?? 0) + (s.net_tx_bps ?? 0);
                  return (
                    <tr
                      key={s.name}
                      onClick={() => onOpenService(s.name)}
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
              <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[13px] text-zinc-400">
                <tr>
                  <SortableTh label="协议" sortKey="proto" sort={portSort} defaultDir="asc" onSort={(k, d) => onPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="端口" sortKey="port" sort={portSort} defaultDir="asc" onSort={(k, d) => onPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="监听地址" sortKey="address" sort={portSort} defaultDir="asc" onSort={(k, d) => onPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="PID" sortKey="pid" sort={portSort} defaultDir="asc" onSort={(k, d) => onPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="进程" sortKey="process" sort={portSort} defaultDir="asc" onSort={(k, d) => onPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="关联服务" sortKey="unit" sort={portSort} defaultDir="asc" onSort={(k, d) => onPortSort((p) => toggleSortState(p, k, d))} className="px-3" />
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
                            "rounded border px-1.5 py-0.5 text-[13px]",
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
                            onClick={() => onOpenService(unit)}
                            className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 font-mono text-[13px] text-sky-300 hover:bg-sky-500/20"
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
              <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[13px] text-zinc-400">
                <tr>
                  <SortableTh label="接口" sortKey="name" sort={ifaceSort} defaultDir="asc" onSort={(k, d) => onIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="实时下行 RX" sortKey="rx_bps" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => onIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="实时上行 TX" sortKey="tx_bps" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => onIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="累计 RX" sortKey="rx_bytes" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => onIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="累计 TX" sortKey="tx_bytes" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => onIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
                  <SortableTh label="错包 / 丢包" sortKey="errors" sort={ifaceSort} defaultDir="desc" onSort={(k, d) => onIfaceSort((p) => toggleSortState(p, k, d))} className="px-3" />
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
  );
}