import { useEffect } from "react";
import clsx from "clsx";
import { Cpu, Layers, Network, PanelLeftClose, PanelLeftOpen, Server, X } from "lucide-react";

export type RouteView = "overview" | "topology" | "bmc";

interface NavItem {
  id: RouteView;
  label: string;
  icon: typeof Server;
  tone?: "default" | "rose";
}

export const VIEW_TITLES: Record<RouteView, string> = {
  overview: "集群主机",
  topology: "全网拓扑",
  bmc: "BMC 带外管理",
};

const NAV_ITEMS: NavItem[] = [
  { id: "overview", label: "集群主机", icon: Server, tone: "default" },
  { id: "topology", label: "全网拓扑", icon: Network, tone: "default" },
  { id: "bmc", label: "BMC 带外管理", icon: Cpu, tone: "rose" },
];

interface SidebarProps {
  activeView: RouteView;
  hasSelectedNode: boolean;
  collapsed: boolean;
  mobileOpen: boolean;
  onlineCount: number;
  totalCount: number;
  onToggleCollapse: () => void;
  onNavigate: (view: RouteView) => void;
  onCloseMobile: () => void;
}

export function Sidebar({
  activeView,
  hasSelectedNode,
  collapsed,
  mobileOpen,
  onlineCount,
  totalCount,
  onToggleCollapse,
  onNavigate,
  onCloseMobile,
}: SidebarProps) {
  useEffect(() => {
    if (!mobileOpen) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") onCloseMobile();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [mobileOpen, onCloseMobile]);

  const renderNavItems = (isCollapsed: boolean) => (
    <nav className="flex flex-col gap-1.5" aria-label="主导航">
      {!isCollapsed && (
        <div className="px-3 pb-1 text-xs font-semibold uppercase tracking-wider text-zinc-500">
          控制台视图
        </div>
      )}
      {NAV_ITEMS.map((item) => {
        const Icon = item.icon;
        const isActive = !hasSelectedNode && activeView === item.id;
        return (
          <button
            key={item.id}
            type="button"
            title={isCollapsed ? item.label : undefined}
            aria-label={item.label}
            aria-current={isActive ? "page" : undefined}
            onClick={() => {
              onNavigate(item.id);
              onCloseMobile();
            }}
            className={clsx(
              "bp-btn flex items-center rounded-lg text-sm font-medium transition-colors",
              isCollapsed ? "h-10 w-10 justify-center self-center px-0" : "gap-3 px-3 py-2.5 text-left",
              isActive
                ? item.tone === "rose"
                  ? "border border-rose-500/35 bg-rose-600/20 text-rose-200"
                  : "border border-zinc-700/80 bg-zinc-800/90 text-zinc-100"
                : "border border-transparent text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200"
            )}
          >
            <Icon
              className={clsx(
                "h-[18px] w-[18px] shrink-0",
                isActive && item.tone === "rose" ? "text-rose-300" : isActive ? "text-blue-400" : "text-zinc-400"
              )}
            />
            {!isCollapsed && <span className="truncate">{item.label}</span>}
          </button>
        );
      })}
    </nav>
  );

  return (
    <>
      {/* Desktop full-height collapsible sidebar */}
      <aside
        className={clsx(
          "hidden shrink-0 border-r border-zinc-800/80 bg-zinc-950 md:flex md:flex-col md:justify-between",
          "sticky top-0 h-screen transition-[width] duration-200",
          collapsed ? "w-16" : "w-60"
        )}
      >
        <div>
          <div
            className={clsx(
              "flex h-14 items-center border-b border-zinc-800/80",
              collapsed ? "justify-center px-2" : "justify-between px-3.5"
            )}
          >
            {!collapsed && (
              <button
                type="button"
                onClick={() => onNavigate("overview")}
                className="flex min-w-0 items-center gap-2.5 text-left"
              >
                <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg bg-blue-600/20 text-blue-400">
                  <Layers className="h-4 w-4" />
                </div>
                <span className="truncate text-base font-semibold tracking-tight text-zinc-100">Backplane</span>
              </button>
            )}

            <button
              type="button"
              onClick={onToggleCollapse}
              aria-label={collapsed ? "展开侧边栏" : "收起侧边栏"}
              title={collapsed ? "展开侧边栏" : "收起侧边栏"}
              className="bp-btn inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-md text-zinc-400 hover:bg-zinc-900 hover:text-zinc-100"
            >
              {collapsed ? <PanelLeftOpen className="h-4 w-4" /> : <PanelLeftClose className="h-4 w-4" />}
            </button>
          </div>

          <div className={clsx(collapsed ? "px-2 py-3.5" : "px-3 py-4")}>{renderNavItems(collapsed)}</div>
        </div>

        <div
          className={clsx(
            "border-t border-zinc-800/70 py-3.5 text-xs text-zinc-500",
            collapsed ? "flex justify-center px-2" : "flex items-center justify-between px-4"
          )}
          title={`在线节点 ${onlineCount} / ${totalCount}`}
        >
          {collapsed ? (
            <span className="tabular-nums font-medium text-zinc-400">
              {onlineCount}/{totalCount}
            </span>
          ) : (
            <>
              <span>在线节点</span>
              <span className="tabular-nums font-medium text-zinc-300">
                {onlineCount} / {totalCount}
              </span>
            </>
          )}
        </div>
      </aside>

      {/* Mobile drawer sidebar */}
      {mobileOpen && (
        <div className="fixed inset-0 z-40 flex md:hidden">
          <div
            className="fixed inset-0 bg-black/60 backdrop-blur-[1px]"
            onClick={onCloseMobile}
            aria-hidden="true"
          />
          <aside className="relative z-10 flex w-56 max-w-[75vw] flex-col justify-between border-r border-zinc-800 bg-zinc-950 shadow-2xl">
            <div>
              <div className="flex h-12 items-center justify-between border-b border-zinc-800/80 px-3">
                <button
                  type="button"
                  onClick={() => {
                    onNavigate("overview");
                    onCloseMobile();
                  }}
                  className="flex items-center gap-2 text-left"
                >
                  <div className="flex h-7 w-7 items-center justify-center rounded-lg bg-blue-600/20 text-blue-400">
                    <Layers className="h-4 w-4" />
                  </div>
                  <span className="text-sm font-semibold tracking-tight text-zinc-100">Backplane</span>
                </button>
                <button
                  type="button"
                  onClick={onCloseMobile}
                  aria-label="关闭菜单"
                  className="rounded-md p-1 text-zinc-400 hover:bg-zinc-900 hover:text-zinc-100"
                >
                  <X className="h-4 w-4" />
                </button>
              </div>
              <div className="px-3 py-4">{renderNavItems(false)}</div>
            </div>

            <div className="flex items-center justify-between border-t border-zinc-800/70 px-4 py-3 text-[11px] text-zinc-500">
              <span>在线节点</span>
              <span className="tabular-nums font-medium text-zinc-300">
                {onlineCount} / {totalCount}
              </span>
            </div>
          </aside>
        </div>
      )}
    </>
  );
}
