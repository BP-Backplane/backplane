import { useEffect, useMemo } from "react";
import clsx from "clsx";
import { BellRing, Cpu, Globe, Network, PanelLeftClose, PanelLeftOpen, ScrollText, Server, Settings, X } from "lucide-react";
import type { NodeRecord } from "../types/backplane";
import { BackplaneLockup } from "./BackplaneLogo";
import { useConsoleRole } from "./ConsoleAuth";

export type RouteView = "overview" | "topology" | "bmc" | "alerts" | "audit" | "web_overview" | "settings" | "versions";

interface NavItem {
  id: RouteView;
  label: string;
  icon: typeof Server;
}

export const VIEW_TITLES: Record<RouteView, string> = {
  overview: "概览",
  topology: "全网拓扑",
  bmc: "BMC 带外管理",
  alerts: "告警中心",
  audit: "操作审计",
  web_overview: "Web 服务总览",
  settings: "系统设置",
  versions: "固件与驱动",
};

const NAV_ITEMS: NavItem[] = [
  { id: "overview", label: "概览", icon: Server },
  { id: "topology", label: "全网拓扑", icon: Network },
  { id: "bmc", label: "BMC 带外管理", icon: Cpu },
  { id: "alerts", label: "告警中心", icon: BellRing },
  { id: "audit", label: "操作审计", icon: ScrollText },
  { id: "web_overview", label: "Web 服务总览", icon: Globe },
  { id: "settings", label: "系统设置", icon: Settings },
  { id: "versions", label: "固件与驱动", icon: Cpu },
];

interface SidebarProps {
  activeView: RouteView;
  nodes: NodeRecord[];
  selectedNodeId: string | null;
  collapsed: boolean;
  mobileOpen: boolean;
  onlineCount: number;
  totalCount: number;
  /** 触发中（firing）告警数量；> 0 时在告警中心导航项上显示红色徽标 */
  firingAlertCount?: number;
  onToggleCollapse: () => void;
  onNavigate: (view: RouteView) => void;
  onSelectNode: (id: string) => void;
  onCloseMobile: () => void;
}

export function Sidebar({
  activeView,
  nodes,
  selectedNodeId,
  collapsed,
  mobileOpen,
  onlineCount,
  totalCount,
  firingAlertCount = 0,
  onToggleCollapse,
  onNavigate,
  onSelectNode,
  onCloseMobile,
}: SidebarProps) {
  const role = useConsoleRole();
  useEffect(() => {
    if (!mobileOpen) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") onCloseMobile();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [mobileOpen, onCloseMobile]);

  const sortedNodes = useMemo(
    () =>
      [...nodes].sort((a, b) => {
        if (a.status !== b.status) return a.status === "online" ? -1 : 1;
        return (a.host.hostname || a.id).localeCompare(b.host.hostname || b.id, undefined, { numeric: true });
      }),
    [nodes]
  );

  const hasSelectedNode = Boolean(selectedNodeId);

  const renderBrand = (isMobile = false) => (
    <button
      type="button"
      onClick={() => {
        onNavigate("overview");
        if (isMobile) onCloseMobile();
      }}
      aria-label="Backplane"
      className="flex min-w-0 items-center text-left"
    >
      <BackplaneLockup className="h-[24px] w-auto" />
    </button>
  );

  const renderNavContent = (isCollapsed: boolean, isMobile = false) => (
    <div className="flex min-h-0 flex-1 flex-col">
      <nav className="flex flex-col gap-1" aria-label="主导航">
        {!isCollapsed && (
          <div className="px-3.5 pb-1.5 text-[12px] font-medium text-zinc-500">
            控制台
          </div>
        )}
        {NAV_ITEMS.filter((item) => (item.id !== "audit" && item.id !== "settings") || role === "admin").map((item) => {
          const Icon = item.icon;
          const isActive = !hasSelectedNode && activeView === item.id;
          const badge = item.id === "alerts" && firingAlertCount > 0 ? firingAlertCount : 0;
          return (
            <button
              key={item.id}
              type="button"
              title={isCollapsed ? (badge > 0 ? `${item.label} · 触发中 ${badge}` : item.label) : undefined}
              aria-label={item.label}
              aria-current={isActive ? "page" : undefined}
              onClick={() => {
                onNavigate(item.id);
                if (isMobile) onCloseMobile();
              }}
              className={clsx(
                "bp-btn group relative flex items-center rounded-full text-[14px] font-medium transition-colors",
                isCollapsed
                  ? "h-10 w-10 justify-center self-center px-0"
                  : "h-10 w-full gap-3 px-3.5 text-left",
                isActive
                  ? "bg-sky-500/[0.15] text-sky-200"
                  : "text-zinc-300 hover:bg-white/[0.05] hover:text-white"
              )}
            >
              <Icon
                strokeWidth={1.8}
                className={clsx(
                  "h-[18px] w-[18px] shrink-0 transition-colors",
                  isActive ? "text-sky-400" : "text-zinc-400 group-hover:text-zinc-200"
                )}
              />
              {!isCollapsed && (
                <span className="min-w-0 flex-1">
                  <span className="block truncate">{item.label}</span>
                </span>
              )}
              {badge > 0 && !isCollapsed && (
                <span className="ml-auto shrink-0 rounded-full border border-rose-500/40 bg-rose-500/20 px-1.5 py-0.5 text-[11px] font-medium tabular-nums text-rose-300">
                  {badge > 99 ? "99+" : badge}
                </span>
              )}
              {badge > 0 && isCollapsed && (
                <span className="pointer-events-none absolute right-1.5 top-1.5 rounded-full border border-rose-500/60 bg-rose-500 px-[3px] text-[9px] font-bold leading-[14px] text-white tabular-nums shadow-[0_0_6px_rgba(244,63,94,0.6)]">
                  {badge > 99 ? "99+" : badge}
                </span>
              )}
            </button>
          );
        })}
      </nav>

      {!isCollapsed && sortedNodes.length > 0 && (
        <div className="mt-6 flex min-h-0 flex-1 flex-col">
          <div className="flex items-center justify-between px-3.5 pb-1.5 text-[12px] font-medium text-zinc-500">
            <span>节点</span>
            <span className="tabular-nums text-[11px] text-zinc-500">
              {onlineCount}/{totalCount}
            </span>
          </div>
          <div className="flex min-h-0 flex-1 flex-col gap-0.5 overflow-y-auto pr-0.5">
            {sortedNodes.map((n) => {
              const isActive = selectedNodeId === n.id;
              const isOnline = n.status === "online";
              return (
                <button
                  key={n.id}
                  type="button"
                  onClick={() => {
                    onSelectNode(n.id);
                    if (isMobile) onCloseMobile();
                  }}
                  className={clsx(
                    "bp-btn group flex h-9 w-full shrink-0 items-center gap-2.5 rounded-full px-3.5 text-left text-[13px] font-medium transition-colors",
                    isActive
                      ? "bg-sky-500/[0.15] text-sky-200"
                      : "text-zinc-300/90 hover:bg-white/[0.05] hover:text-white"
                  )}
                >
                  <span
                    className={clsx(
                      "h-1.5 w-1.5 shrink-0 rounded-full",
                      isOnline
                        ? isActive
                          ? "bg-sky-400 shadow-[0_0_6px_rgba(56,189,248,0.8)]"
                          : "bg-emerald-400 shadow-[0_0_6px_rgba(52,211,153,0.55)]"
                        : "bg-zinc-600"
                    )}
                  />
                  <span className="truncate">{n.host.hostname || n.id}</span>
                </button>
              );
            })}
          </div>
        </div>
      )}
    </div>
  );

  const renderStatusPill = (isCollapsed: boolean) => {
    const allOnline = totalCount > 0 && onlineCount === totalCount;
    return (
      <div
        className={clsx(
          "px-3 pb-3 pt-2 text-xs",
          isCollapsed ? "flex justify-center" : "flex items-center justify-between px-4"
        )}
        title={`在线节点 ${onlineCount} / ${totalCount}`}
      >
        {isCollapsed ? (
          <span
            className={clsx(
              "rounded-full px-2 py-0.5 text-[11px] font-medium tabular-nums",
              allOnline
                ? "bg-emerald-500/12 text-emerald-400"
                : "bg-zinc-800/80 text-zinc-400"
            )}
          >
            {onlineCount}
          </span>
        ) : (
          <>
            <span className="text-zinc-500">集群状态</span>
            <span
              className={clsx(
                "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-medium tabular-nums",
                allOnline
                  ? "bg-emerald-500/12 text-emerald-400 ring-1 ring-emerald-500/20"
                  : "bg-amber-500/12 text-amber-300 ring-1 ring-amber-500/20"
              )}
            >
              <span
                className={clsx(
                  "h-1.5 w-1.5 rounded-full",
                  allOnline ? "bg-emerald-400" : "bg-amber-400"
                )}
              />
              {onlineCount}/{totalCount} 在线
            </span>
          </>
        )}
      </div>
    );
  };

  return (
    <>
      {/* Desktop full-height collapsible sidebar on matte dark canvas */}
      <aside
        className={clsx(
          "hidden shrink-0 bg-[#0d0d10] md:flex md:flex-col md:justify-between",
          "sticky top-0 h-screen transition-[width] duration-200",
          collapsed ? "w-[68px]" : "w-60"
        )}
      >
        <div className="flex min-h-0 flex-1 flex-col">
          <div
            className={clsx(
              "flex h-14 shrink-0 items-center",
              collapsed ? "justify-center px-2" : "gap-2.5 px-3.5"
            )}
          >
            <button
              type="button"
              onClick={onToggleCollapse}
              aria-label={collapsed ? "展开侧边栏" : "收起侧边栏"}
              title={collapsed ? "展开侧边栏" : "收起侧边栏"}
              className="bp-btn inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-lg text-zinc-400 hover:bg-white/[0.06] hover:text-zinc-100"
            >
              {collapsed ? (
                <PanelLeftOpen className="h-[18px] w-[18px]" strokeWidth={1.8} />
              ) : (
                <PanelLeftClose className="h-[18px] w-[18px]" strokeWidth={1.8} />
              )}
            </button>

            {!collapsed && renderBrand(false)}
          </div>

          <div className={clsx("flex min-h-0 flex-1 flex-col", collapsed ? "px-2 py-2" : "px-2.5 py-2")}>
            {renderNavContent(collapsed, false)}
          </div>
        </div>

        {renderStatusPill(collapsed)}
      </aside>

      {/* Mobile drawer sidebar */}
      {mobileOpen && (
        <div className="fixed inset-0 z-40 flex md:hidden">
          <div
            className="fixed inset-0 bg-black/65 backdrop-blur-[2px]"
            onClick={onCloseMobile}
            aria-hidden="true"
          />
          <aside className="relative z-10 flex w-64 max-w-[78vw] flex-col justify-between border-r border-white/[0.07] bg-[#0d0d10] shadow-2xl">
            <div className="flex min-h-0 flex-1 flex-col">
              <div className="flex h-14 shrink-0 items-center justify-between px-3.5">
                {renderBrand(true)}
                <button
                  type="button"
                  onClick={onCloseMobile}
                  aria-label="关闭菜单"
                  className="rounded-lg p-1.5 text-zinc-400 hover:bg-white/[0.06] hover:text-zinc-100"
                >
                  <X className="h-4 w-4" />
                </button>
              </div>
              <div className="flex min-h-0 flex-1 flex-col px-2.5 py-2">
                {renderNavContent(false, true)}
              </div>
            </div>

            {renderStatusPill(false)}
          </aside>
        </div>
      )}
    </>
  );
}
