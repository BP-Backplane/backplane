/**
 * 服务列表表格面板（Sub-tab 1 左列）：过滤/排序/启停/自启/日志/编辑入口。
 * 行为与样式与拆解前完全一致，仅做结构内聚。
 */
import clsx from "clsx";
import {
  FileCode2,
  Power,
  RefreshCw,
  RotateCw,
  Search,
  Square,
  Terminal,
  Play,
} from "lucide-react";
import type { ServiceUnit } from "../../types/backplane";
import type {
  ServiceManagerKind,
  ServiceControlOp,
  ServiceCapabilityFlags,
} from "../../utils/serviceManager";
import {
  isStartEnabled,
  loadingHintText,
  rowControlAccess,
  serviceDisplayTitle,
  startModeLabel,
} from "../../utils/serviceManager";
import { formatBytes } from "../../utils/thermal";
import {
  formatRate,
  serviceStateBadge,
  SortableTh,
  toggleSortState,
  type ServiceFilter,
  type ServiceSortKey,
  type SortState,
} from "./formatters";

interface ServiceUnitsPanelProps {
  managerKind: ServiceManagerKind;
  managerMeta: { badge: string; name: string; tabTitle: string; columnLabel: string; unitTerm: string; cls: string };
  caps: ServiceCapabilityFlags;
  online: boolean;
  snapLoading: boolean;
  platformUnsupported: boolean;
  services: ServiceUnit[];
  filteredServices: ServiceUnit[];
  svcCounts: { all: number; active: number; inactive: number; failed: number; enabled: number };
  svcFilter: ServiceFilter;
  setSvcFilter: (f: ServiceFilter) => void;
  svcSearch: string;
  setSvcSearch: (v: string) => void;
  svcSort: SortState<ServiceSortKey>;
  onSort: (updater: (prev: SortState<ServiceSortKey>) => SortState<ServiceSortKey>) => void;
  selectedUnit: string | null;
  setSelectedUnit: (unit: string) => void;
  setEditingUnit: (unit: string) => void;
  controllingKey: string | null;
  handleControlClick: (unit: string, operation: ServiceControlOp) => void;
}

export function ServiceUnitsPanel({
  managerKind,
  managerMeta,
  caps,
  online,
  snapLoading,
  platformUnsupported,
  services,
  filteredServices,
  svcCounts,
  svcFilter,
  setSvcFilter,
  svcSearch,
  setSvcSearch,
  svcSort,
  onSort,
  selectedUnit,
  setSelectedUnit,
  setEditingUnit,
  controllingKey,
  handleControlClick,
}: ServiceUnitsPanelProps) {
  return (
    <section
      className={clsx(
        "rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4",
        selectedUnit ? "lg:col-span-7" : ""
      )}
    >
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-3">
        <div className="flex flex-wrap items-center gap-1.5">
          {(
            [
              { id: "all", label: "全部", count: svcCounts.all },
              { id: "active", label: "运行/激活", count: svcCounts.active },
              { id: "failed", label: "异常 failed", count: svcCounts.failed },
              { id: "inactive", label: "已停止", count: svcCounts.inactive },
              { id: "enabled", label: "开机自启", count: svcCounts.enabled },
            ] as const
          ).map((item) => (
            <button
              key={item.id}
              type="button"
              onClick={() => setSvcFilter(item.id)}
              className={clsx(
                "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs",
                svcFilter === item.id
                  ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              <span>{item.label}</span>
              <span className="tabular-nums text-[11px] opacity-75">{item.count}</span>
            </button>
          ))}
        </div>

        <div className="relative">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
          <input
            type="text"
            value={svcSearch}
            onChange={(e) => setSvcSearch(e.target.value)}
            placeholder="搜索服务名、描述、PID..."
            className="w-52 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
          />
        </div>
      </div>

      <div className="max-h-[620px] overflow-auto rounded-lg border border-zinc-800/80 bg-zinc-950/70">
        {snapLoading && services.length === 0 ? (
          <div className="py-12 text-center text-xs text-zinc-500">{loadingHintText(managerKind)}</div>
        ) : platformUnsupported ? (
          <div className="py-12 text-center text-xs text-zinc-500">
            当前平台/环境暂无受支持的服务管理器，无法展示服务列表
          </div>
        ) : filteredServices.length === 0 ? (
          <div className="py-12 text-center text-xs text-zinc-500">没有匹配的系统服务</div>
        ) : (
          <table className="w-full border-collapse text-left text-xs">
            <thead className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-900/95 text-[11px] text-zinc-400">
              <tr>
                <SortableTh
                  label={managerMeta.columnLabel}
                  sortKey="name"
                  sort={svcSort}
                  defaultDir="asc"
                  onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))}
                  className="px-3"
                />
                <SortableTh label="状态" sortKey="state" sort={svcSort} defaultDir="asc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} />
                <SortableTh
                  label={managerKind === "scm" ? "启动类型" : "开机自启"}
                  sortKey="autostart"
                  sort={svcSort}
                  defaultDir="desc"
                  onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))}
                />
                <SortableTh label="PID / 内存" sortKey="memory" sort={svcSort} defaultDir="desc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} />
                <SortableTh label="IO / 网络" sortKey="io_net" sort={svcSort} defaultDir="desc" onSort={(k, d) => onSort((p) => toggleSortState(p, k, d))} />
                <th className="px-3 py-2 text-right font-medium">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/70">
              {filteredServices.map((svc) => {
                const badge = serviceStateBadge(svc);
                const isActive = svc.active_state === "active";
                const isEnabled = isStartEnabled(svc);
                const access = rowControlAccess(svc, managerKind, caps, online);
                const isProtected = access.isProtected;
                const busy = controllingKey?.startsWith(svc.name + ":") ?? false;
                const selected = selectedUnit === svc.name;
                const hasIO = (svc.disk_read_bps ?? 0) + (svc.disk_write_bps ?? 0) > 0;
                const hasNet = (svc.net_rx_bps ?? 0) + (svc.net_tx_bps ?? 0) > 0;
                const titlePair = serviceDisplayTitle(managerKind, svc);

                return (
                  <tr
                    key={svc.name}
                    onClick={() => setSelectedUnit(svc.name)}
                    className={clsx(
                      "cursor-pointer transition-colors hover:bg-zinc-900/80",
                      selected && "bg-blue-500/10"
                    )}
                  >
                    <td className="px-3 py-2">
                      <div className="flex items-center gap-1.5">
                        <span
                          className={clsx(
                            "font-medium text-zinc-100",
                            managerKind !== "scm" && !svc.display_name && "font-mono",
                            managerKind !== "scm" && svc.display_name && titlePair.primary === svc.name && "font-mono"
                          )}
                        >
                          {titlePair.primary}
                        </span>
                        {isProtected && (
                          <span className="rounded border border-amber-500/30 bg-amber-500/10 px-1 text-[10px] text-amber-300">
                            核心
                          </span>
                        )}
                      </div>
                      {titlePair.secondary && (
                        <div className="mt-0.5 line-clamp-1 font-mono text-[11px] text-zinc-400">
                          {titlePair.secondary}
                        </div>
                      )}
                      {svc.description && (
                        <div className="mt-0.5 line-clamp-1 text-[11px] text-zinc-500">
                          {svc.description}
                        </div>
                      )}
                      {access.protectionNotice && managerKind === "launchd" && (
                        <div className="mt-0.5 text-[10px] text-amber-400/80" title={access.protectionNotice}>
                          受保护：仅允许重启
                        </div>
                      )}
                    </td>

                    <td className="px-2.5 py-2 whitespace-nowrap">
                      <span
                        className={clsx(
                          "inline-block rounded border px-1.5 py-0.5 text-[11px] font-medium",
                          badge.cls
                        )}
                      >
                        {badge.label}
                      </span>
                    </td>

                    <td
                      className="px-2.5 py-2 whitespace-nowrap"
                      onClick={(e) => e.stopPropagation()}
                    >
                      {access.canToggleAutostart ? (
                        <button
                          type="button"
                          disabled={busy || !online}
                          onClick={() =>
                            handleControlClick(svc.name, isEnabled ? "disable" : "enable")
                          }
                          title={
                            isEnabled
                              ? managerKind === "scm"
                                ? "点击禁用服务自启 (Disabled)"
                                : "点击禁用开机自启"
                              : managerKind === "scm"
                                ? "点击开启服务自启 (Auto)"
                                : "点击开启开机自启"
                          }
                          className={clsx(
                            "bp-btn inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-[11px] transition-colors disabled:opacity-45",
                            isEnabled
                              ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300 hover:bg-emerald-500/25"
                              : "border-zinc-700 bg-zinc-900 text-zinc-400 hover:text-zinc-200"
                          )}
                        >
                          <Power className="h-3 w-3" />
                          <span>{isEnabled ? "已开启" : "未开启"}</span>
                        </button>
                      ) : (
                        <span
                          className="text-[11px] text-zinc-500"
                          title={startModeLabel(managerKind, svc).label}
                        >
                          {startModeLabel(managerKind, svc).label}
                        </span>
                      )}
                    </td>

                    <td className="px-2.5 py-2 whitespace-nowrap tabular-nums text-[11px] text-zinc-300">
                      <div>{svc.main_pid ? `PID ${svc.main_pid}` : "-"}</div>
                      <div className="text-zinc-500">
                        {svc.memory_bytes ? formatBytes(svc.memory_bytes) : "-"}
                      </div>
                    </td>

                    <td className="px-2.5 py-2 whitespace-nowrap tabular-nums text-[11px]">
                      <div className={hasIO ? "text-amber-300" : "text-zinc-500"}>
                        IO: {hasIO ? `R ${formatRate(svc.disk_read_bps)} / W ${formatRate(svc.disk_write_bps)}` : "-"}
                      </div>
                      <div className={hasNet ? "text-sky-300" : "text-zinc-500"}>
                        Net: {hasNet ? `↓ ${formatRate(svc.net_rx_bps)} / ↑ ${formatRate(svc.net_tx_bps)}` : svc.tcp_conns ? `${svc.tcp_conns} TCP` : "-"}
                      </div>
                    </td>

                    <td
                      className="px-3 py-2 text-right whitespace-nowrap"
                      onClick={(e) => e.stopPropagation()}
                    >
                      <div className="inline-flex items-center gap-1">
                        {!isActive ? (
                          access.canStart ? (
                            <button
                              type="button"
                              disabled={busy || !online}
                              onClick={() => handleControlClick(svc.name, "start")}
                              title={
                                managerKind === "launchd"
                                  ? "启动服务 (launchctl kickstart)"
                                  : "启动服务"
                              }
                              className="bp-btn inline-flex items-center gap-1 rounded border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-1 text-[11px] text-emerald-300 hover:bg-emerald-500/20 disabled:opacity-40"
                            >
                              <Play className="h-3 w-3" />
                              启动
                            </button>
                          ) : access.protectionNotice ? (
                            <span
                              title={access.protectionNotice}
                            className="inline-flex items-center rounded border border-zinc-800 bg-zinc-950 px-1.5 py-1 text-[11px] text-zinc-500"
                            >
                              仅可重启
                            </span>
                          ) : (
                            <button
                              type="button"
                              disabled={busy || !online}
                              onClick={() => handleControlClick(svc.name, "start")}
                              title="启动服务"
                              className="bp-btn inline-flex items-center gap-1 rounded border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-1 text-[11px] text-emerald-300 hover:bg-emerald-500/20 disabled:opacity-40"
                            >
                              <Play className="h-3 w-3" />
                              启动
                            </button>
                          )
                        ) : access.canStop ? (
                          <button
                            type="button"
                            disabled={busy || !online}
                            onClick={() => handleControlClick(svc.name, "stop")}
                            title={
                              managerKind === "launchd"
                                ? "停止服务 (launchctl bootout)"
                                : "停止服务"
                            }
                            className="bp-btn inline-flex items-center gap-1 rounded border border-red-500/35 bg-red-500/10 px-1.5 py-1 text-[11px] text-red-300 hover:bg-red-500/20 disabled:opacity-35"
                          >
                            <Square className="h-3 w-3" />
                            停止
                          </button>
                        ) : (
                          <span
                            title={access.protectionNotice ?? `禁止从控制台停止 ${svc.name}，仅允许重启`}
                            className="inline-flex items-center rounded border border-zinc-800 bg-zinc-950 px-1.5 py-1 text-[11px] text-zinc-500"
                          >
                            禁止关闭
                          </span>
                        )}
                        {access.canRestart && (
                          <button
                            type="button"
                            disabled={busy || !online}
                            onClick={() => handleControlClick(svc.name, "restart")}
                            title={
                              managerKind === "launchd"
                                ? "重启服务 (launchctl kickstart -k)"
                                : "重启服务"
                            }
                            className="bp-btn inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-900 px-1.5 py-1 text-[11px] text-zinc-200 hover:border-zinc-600 disabled:opacity-40"
                          >
                            <RotateCw className={clsx("h-3 w-3", busy && "animate-spin")} />
                            重启
                          </button>
                        )}
                        {managerKind === "systemd" && caps.restart && (
                          <button
                            type="button"
                            disabled={busy || !online}
                            onClick={() => handleControlClick(svc.name, "reload")}
                            title="重载服务配置 (systemctl reload)"
                            className="bp-btn inline-flex items-center gap-1 rounded border border-zinc-800 bg-zinc-950 px-1.5 py-1 text-[11px] text-zinc-400 hover:border-zinc-600 disabled:opacity-40"
                          >
                            <RefreshCw className="h-3 w-3" />
                            reload
                          </button>
                        )}
                        <button
                          type="button"
                          onClick={() => setSelectedUnit(svc.name)}
                          title="查看服务详情与日志"
                          className={clsx(
                            "bp-btn inline-flex items-center gap-1 rounded border px-1.5 py-1 text-[11px]",
                            selected
                              ? "border-blue-500/50 bg-blue-500/20 text-blue-200"
                              : "border-zinc-700 bg-zinc-900 text-zinc-300 hover:border-zinc-600"
                          )}
                        >
                          <Terminal className="h-3 w-3" />
                          日志
                        </button>
                        {caps.unitEditor && (
                          <button
                            type="button"
                            disabled={!online}
                            onClick={() => setEditingUnit(svc.name)}
                            title="编辑 systemd 服务文件"
                            className="bp-btn inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-900 px-1.5 py-1 text-[11px] text-zinc-300 hover:border-zinc-600 disabled:opacity-40"
                          >
                            <FileCode2 className="h-3 w-3" />
                            编辑
                          </button>
                        )}
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>
    </section>
  );
}
