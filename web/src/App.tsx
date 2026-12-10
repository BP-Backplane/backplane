import { Suspense, lazy, useCallback, useEffect, useRef, useState } from "react";
import { Activity, Loader2, Menu, Settings } from "lucide-react";
import { Toaster, toast } from "sonner";
import { BackplaneMark } from "./components/BackplaneLogo";
import { ClusterOverview } from "./components/ClusterOverview";
import { ConsoleAccountMenu, ConsoleGate, useConsoleRole } from "./components/ConsoleAuth";
import { EnrollAgentModal, EnrollHostButton } from "./components/EnrollAgentPanel";
import { ErrorBoundary } from "./components/ErrorBoundary";
import { Sidebar, VIEW_TITLES, type RouteView } from "./components/Sidebar";
import type { AlertEvent, MasterEvent, NodeLayoutOverride, NodeRecord, NodeTopologyResponse } from "./types/backplane";

// 路由级视图按需加载，拆分主包；仅在进入对应视图时才拉取代码
const LazyNodeWorkspace = lazy(() =>
  import("./components/NodeWorkspace").then((m) => ({ default: m.NodeWorkspace }))
);
const LazyBmcManagerView = lazy(() =>
  import("./components/BmcManagerView").then((m) => ({ default: m.BmcManagerView }))
);
const LazyAlertsCenterView = lazy(() =>
  import("./components/AlertsCenterView").then((m) => ({ default: m.AlertsCenterView }))
);
const LazyAuditLogView = lazy(() =>
  import("./components/AuditLogView").then((m) => ({ default: m.AuditLogView }))
);
const LazyClusterTopologyView = lazy(() =>
  import("./components/ClusterTopologyView").then((m) => ({ default: m.ClusterTopologyView }))
);
const LazyWebOverviewView = lazy(() =>
  import("./components/WebOverviewView").then((m) => ({ default: m.WebOverviewView }))
);
const LazyVersionBaselineView = lazy(() =>
  import("./components/VersionBaselineView").then((m) => ({ default: m.VersionBaselineView }))
);
const LazySettingsView = lazy(() =>
  import("./components/SettingsView").then((m) => ({ default: m.SettingsView }))
);

const ViewSuspenseFallback = (
  <div className="flex h-[420px] items-center justify-center rounded-xl border border-zinc-800/90 bg-zinc-900/60 text-xs text-zinc-400">
    <Loader2 className="mr-2 h-4 w-4 animate-spin text-sky-400" />
    正在加载视图...
  </div>
);

const SIDEBAR_STORAGE_KEY = "backplane.sidebar.collapsed";

export function App() {
  return <ConsoleGate><ConsoleApp /></ConsoleGate>;
}

function ConsoleApp() {
  const role = useConsoleRole();
  const [nodes, setNodes] = useState<NodeRecord[]>([]);
  const [selectedNodeId, setSelectedNodeId] = useState<string | null>(() =>
    new URLSearchParams(window.location.search).get("node")
  );
  const [selectedTopo, setSelectedTopo] = useState<NodeTopologyResponse | null>(null);
  const [wsConnected, setWsConnected] = useState(false);
  const [lastEventTime, setLastEventTime] = useState<string | null>(null);
  const [firingAlertCount, setFiringAlertCount] = useState(() => 0);
  // 递增信号：WS 告警事件与节点 meta 变更时递增，驱动 AlertsCenterView 重拉
  const [alertRefreshSignal, setAlertRefreshSignal] = useState(() => 0);
  // 节点 meta 保存后的延迟重拉信号（延迟较长，避免覆盖 AlertEventRow 本地状态）
  const [metaRefreshSignal, setMetaRefreshSignal] = useState(0);
  const [metaRefreshDebounceTick, setMetaRefreshDebounceTick] = useState(0);
  const [sidebarCollapsed, setSidebarCollapsed] = useState<boolean>(() => {
    try {
      return window.localStorage.getItem(SIDEBAR_STORAGE_KEY) === "1";
    } catch {
      return false;
    }
  });
  const [mobileMenuOpen, setMobileMenuOpen] = useState(false);
  const [enrollModalOpen, setEnrollModalOpen] = useState(false);
  const [routeView, setRouteView] = useState<RouteView>(() => {
    const p = window.location.pathname;
    if (p === "/bmc") return "bmc";
    if (p === "/alerts") return "alerts";
    if (p === "/audit") return "audit";
    if (p === "/topology" || p === "/network" || new URLSearchParams(window.location.search).get("view") === "topology") {
      return "topology";
    }
    if (p === "/web-overview") return "web_overview";
    if (p === "/settings") return "settings";
    if (p === "/versions") return "versions";
    return "overview";
  });
  const selectedNodeIdRef = useRef<string | null>(selectedNodeId);
  const nodesRef = useRef<NodeRecord[]>(nodes);
  const selectedTopoHashRef = useRef<string | null>(null);
  const lastTopoFetchAtRef = useRef<number>(0);

  const toggleSidebar = useCallback(() => {
    setSidebarCollapsed((prev) => {
      const next = !prev;
      try {
        window.localStorage.setItem(SIDEBAR_STORAGE_KEY, next ? "1" : "0");
      } catch {
        // ignore storage errors
      }
      return next;
    });
  }, []);

  const navigateView = useCallback((view: RouteView) => {
    setSelectedNodeId(null);
    setRouteView(view);
    const url = new URL(window.location.href);
    url.searchParams.delete("node");
    url.searchParams.delete("view");
    if (view === "bmc") {
      url.pathname = "/bmc";
    } else if (view === "topology") {
      url.pathname = "/topology";
    } else if (view === "alerts") {
      url.pathname = "/alerts";
    } else if (view === "audit") {
      url.pathname = "/audit";
    } else if (view === "web_overview") {
      url.pathname = "/web-overview";
    } else if (view === "settings") {
      url.pathname = "/settings";
    } else if (view === "versions") {
      url.pathname = "/versions";
    } else {
      url.pathname = "/";
    }
    window.history.pushState(null, "", url.toString());
  }, []);

  const selectNode = useCallback((id: string | null, tab?: string) => {
    setSelectedNodeId(id);
    const url = new URL(window.location.href);
    url.pathname = "/";
    url.searchParams.delete("view");
    if (id) {
      url.searchParams.set("node", id);
      if (tab) {
        url.searchParams.set("tab", tab);
      } else {
        url.searchParams.delete("tab");
      }
    } else {
      url.searchParams.delete("node");
      url.searchParams.delete("tab");
    }
    window.history.pushState(null, "", url.toString());
  }, []);

  useEffect(() => {
    const onPopState = () => {
      const nodeParam = new URLSearchParams(window.location.search).get("node");
      setSelectedNodeId(nodeParam);
      const p = window.location.pathname;
      if (p === "/bmc") {
        setRouteView("bmc");
      } else if (p === "/alerts") {
        setRouteView("alerts");
      } else if (p === "/audit") {
        setRouteView("audit");
      } else if (p === "/topology" || p === "/network" || new URLSearchParams(window.location.search).get("view") === "topology") {
        setRouteView("topology");
      } else if (p === "/web-overview") {
        setRouteView("web_overview");
      } else if (p === "/settings") {
        setRouteView("settings");
      } else if (p === "/versions") {
        setRouteView("versions");
      } else {
        setRouteView("overview");
      }
    };
    window.addEventListener("popstate", onPopState);
    return () => window.removeEventListener("popstate", onPopState);
  }, []);

  useEffect(() => {
    selectedNodeIdRef.current = selectedNodeId;
  }, [selectedNodeId]);

  // 节点 meta 保存后的延迟重拉：等 WS node_online 事件（~500ms 防抖）完成后再拉，
  // 用最新服务端数据覆盖本地乐观更新（避免被旧 WS 快照覆盖 meta）。
  useEffect(() => {
    if (metaRefreshSignal === 0) return;
    const timer = window.setTimeout(() => setMetaRefreshDebounceTick(metaRefreshSignal), 1600);
    return () => window.clearTimeout(timer);
  }, [metaRefreshSignal]);

  const fetchNodes = useCallback(async () => {
    try {
      const res = await fetch("/api/v1/nodes");
      if (!res.ok) return;
      const data = await res.json();
      const list = (data.nodes as NodeRecord[] | undefined) ?? [];
      nodesRef.current = list;
      setNodes(list);
    } catch {
      // ignore transient network errors
    }
  }, []);

  // firing 告警计数拉取：接口未就绪 / 网络错时静默为 0，不 toast 不报错
  const fetchFiringCount = useCallback(async () => {
    try {
      const res = await fetch("/api/v1/alerts/history?status=firing");
      if (!res.ok) return;
      const json = await res.json();
      const count = typeof json.firing_count === "number" ? json.firing_count : 0;
      setFiringAlertCount(count);
    } catch {
      // ignore: 告警接口可能未就绪
    }
  }, []);

  // 节点 meta 保存成功后：乐观更新本地列表（保留服务端回传 NodeRecord）
  const handleNodeMetaSaved = useCallback((updated: NodeRecord) => {
    setNodes((prev) => {
      const next = prev.map((n) => (n.id === updated.id ? updated : n));
      nodesRef.current = next;
      return next;
    });
    toast.success("已保存");
    setAlertRefreshSignal((n) => n + 1);
    setMetaRefreshSignal((n) => n + 1);
  }, []);

  // 节点删除成功后：从本地列表移除；若选中节点已删则回到概览
  const handleNodeDeleted = useCallback((deletedId: string, customToast?: string) => {
    setNodes((prev) => {
      const next = prev.filter((n) => n.id !== deletedId);
      nodesRef.current = next;
      return next;
    });
    if (selectedNodeIdRef.current === deletedId) {
      setSelectedNodeId(null);
    }
    toast.success(customToast || "节点已删除");
  }, []);

  const fetchNodeTopo = useCallback(async (id: string) => {
    try {
      lastTopoFetchAtRef.current = Date.now();
      const res = await fetch(`/api/v1/nodes/${id}/topology`);
      if (!res.ok) return;
      const data: NodeTopologyResponse = await res.json();
      if (selectedNodeIdRef.current !== id) return;
      selectedTopoHashRef.current = data.topology_hash || null;
      setSelectedTopo(data);
    } catch {
      // ignore transient errors
    }
  }, []);

  useEffect(() => {
    fetchNodes();
    void fetchFiringCount();
    const timer = window.setInterval(() => {
      if (!document.hidden) {
        void fetchNodes();
        void fetchFiringCount();
      }
    }, 30000);
    const onVisibilityChange = () => {
      if (!document.hidden) {
        void fetchNodes();
        void fetchFiringCount();
        const curId = selectedNodeIdRef.current;
        if (curId && Date.now() - lastTopoFetchAtRef.current >= 25_000) {
          void fetchNodeTopo(curId);
        }
      }
    };
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [fetchNodes, fetchNodeTopo, fetchFiringCount]);

  // meta 保存后的延迟重拉节点列表
  useEffect(() => {
    if (metaRefreshDebounceTick > 0) void fetchNodes();
  }, [metaRefreshDebounceTick, fetchNodes]);

  useEffect(() => {
    selectedTopoHashRef.current = null;
    lastTopoFetchAtRef.current = 0;
    if (selectedNodeId) {
      fetchNodeTopo(selectedNodeId);
    } else {
      setSelectedTopo(null);
    }
  }, [selectedNodeId, fetchNodeTopo]);

  // Real-time Master WebSocket event subscription
  useEffect(() => {
    let ws: WebSocket | null = null;
    let timer: number | undefined;
    let nodesDebounceTimer: number | undefined;
    let closed = false;

    const scheduleFetchNodes = () => {
      window.clearTimeout(nodesDebounceTimer);
      nodesDebounceTimer = window.setTimeout(() => {
        if (!closed && !document.hidden) {
          void fetchNodes();
        }
      }, 500);
    };

    let firingDebounceTimer: number | undefined;
    const scheduleFetchFiring = () => {
      window.clearTimeout(firingDebounceTimer);
      firingDebounceTimer = window.setTimeout(() => {
        if (!closed) void fetchFiringCount();
      }, 500);
    };

    const connect = () => {
      const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
      ws = new WebSocket(`${proto}//${window.location.host}/api/v1/ws/events`);
      ws.onopen = () => setWsConnected(true);
      ws.onclose = () => {
        setWsConnected(false);
        if (!closed) {
          timer = window.setTimeout(connect, 2500);
        }
      };
      ws.onmessage = (ev) => {
        try {
          const evt: MasterEvent = JSON.parse(ev.data);
          setLastEventTime(new Date().toLocaleTimeString([], { hour12: false }));
          if (evt.type === "heartbeat" && evt.node_id && evt.payload) {
            const nowISO = new Date().toISOString();
            const hb = evt.payload as NonNullable<NodeRecord["last_heartbeat"]>;
            const minUnix = (hb.timestamp_unix || Math.floor(Date.now() / 1000)) - ((hb.timestamp_unix || Math.floor(Date.now() / 1000)) % 60);
            setNodes((prev) =>
              prev.map((n) => {
                if (n.id !== evt.node_id) return n;
                const hist = [...(n.status_history ?? [])];
                const last = hist[hist.length - 1];
                if (!last || last.m < minUnix) {
                  hist.push({ m: minUnix, up: true });
                }
                const trimmed = hist.length > 24 ? hist.slice(hist.length - 24) : hist;
                return {
                  ...n,
                  status: "online",
                  last_seen: nowISO,
                  last_heartbeat: hb,
                  status_history: trimmed,
                };
              })
            );
          } else if (evt.type === "node_online" || evt.type === "node_offline" || evt.type === "host_updated") {
            scheduleFetchNodes();
          } else if (evt.type === "alert_triggered" || evt.type === "alert_resolved") {
            // 告警事件：防抖重拉 firing 计数 + 递增信号通知告警中心重拉；
            // payload 解析失败（非对象 / 无 title）静默跳过
            scheduleFetchFiring();
            setAlertRefreshSignal((n) => n + 1);
            const payload = evt.payload as Partial<AlertEvent> | undefined;
            if (evt.type === "alert_triggered" && payload && typeof payload === "object" && typeof payload.title === "string") {
              const who = payload.hostname || payload.node_id || "未知节点";
              toast.warning(`节点 ${who} 触发告警：${payload.title}`);
            }
            // alert_resolved 不弹 toast，避免恢复风暴骚扰
          } else if (evt.type === "topology_updated") {
            if (evt.node_id && evt.node_id === selectedNodeIdRef.current && !document.hidden) {
              const incomingHash =
                typeof (evt.payload as { topology_hash?: unknown } | undefined)?.topology_hash === "string"
                  ? (evt.payload as { topology_hash: string }).topology_hash
                  : "";
              const hashChanged = Boolean(incomingHash && incomingHash !== selectedTopoHashRef.current);
              const staleEnough = Date.now() - lastTopoFetchAtRef.current >= 25_000;
              if (hashChanged || staleEnough) {
                void fetchNodeTopo(evt.node_id);
              }
            }
          }
        } catch {
          // ignore malformed event
        }
      };
    };

    connect();
    return () => {
      closed = true;
      window.clearTimeout(timer);
      window.clearTimeout(nodesDebounceTimer);
      window.clearTimeout(firingDebounceTimer);
      ws?.close();
    };
  }, [fetchNodes, fetchNodeTopo, fetchFiringCount]);

  const selectedNode = nodes.find((n) => n.id === selectedNodeId);
  const onlineCount = nodes.filter((n) => n.status === "online").length;

  return (
    <div className="flex min-h-screen bg-[#0d0d10] text-zinc-100">
      <Toaster theme="dark" position="bottom-right" />

      <Sidebar
        activeView={routeView}
        hasSelectedNode={Boolean(selectedNodeId)}
        collapsed={sidebarCollapsed}
        mobileOpen={mobileMenuOpen}
        onlineCount={onlineCount}
        totalCount={nodes.length}
        firingAlertCount={firingAlertCount}
        onToggleCollapse={toggleSidebar}
        onNavigate={navigateView}
        onCloseMobile={() => setMobileMenuOpen(false)}
      />

      <div className="flex min-w-0 flex-1 flex-col md:py-2 md:pr-2">
        <div className="flex min-w-0 flex-1 flex-col bg-[#131317] md:rounded-2xl md:border md:border-white/[0.07]">
          <header className="sticky top-0 z-30 border-b border-white/[0.06] bg-[#131317]/85 backdrop-blur-md md:rounded-t-2xl">
            <div className="flex h-14 items-center justify-between gap-3 px-4 sm:px-6">
              <div className="flex min-w-0 items-center gap-2.5">
                <button
                  type="button"
                  onClick={() => setMobileMenuOpen(true)}
                  aria-label="打开菜单"
                  className="bp-btn inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-white/[0.08] bg-white/[0.04] text-zinc-300 hover:bg-white/[0.08] hover:text-zinc-100 md:hidden"
                >
                  <Menu className="h-4 w-4" />
                </button>

                <button
                  type="button"
                  onClick={() => navigateView("overview")}
                  aria-label="Backplane"
                  className="flex h-8 w-8 shrink-0 items-center justify-center md:hidden"
                >
                  <BackplaneMark className="h-7 w-7" />
                </button>

                <div className="flex min-w-0 items-center gap-1.5 text-sm font-medium text-zinc-300 sm:text-base">
                  {selectedNodeId ? (
                    <>
                      <button
                        type="button"
                        onClick={() => selectNode(null)}
                        className="text-zinc-400 hover:text-zinc-100"
                      >
                        概览
                      </button>
                      <span className="text-zinc-600">/</span>
                      <span className="truncate font-semibold text-zinc-100">
                        {selectedNode?.host.hostname || selectedNodeId}
                      </span>
                    </>
                  ) : (
                    <span className="truncate font-semibold text-zinc-100">{VIEW_TITLES[routeView]}</span>
                  )}
                </div>
              </div>

              <div className="flex shrink-0 items-center gap-2.5 text-xs text-zinc-400 sm:text-sm">
                {role === "admin" && <EnrollHostButton onClick={() => setEnrollModalOpen(true)} />}
                {role === "admin" && (
                  <button
                    type="button"
                    onClick={() => navigateView("settings")}
                    aria-label="系统设置"
                    aria-current={!selectedNodeId && routeView === "settings" ? "page" : undefined}
                    className={
                      !selectedNodeId && routeView === "settings"
                        ? "bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/40 bg-sky-500/15 px-2.5 py-1 text-xs font-medium text-sky-200"
                        : "bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-900 px-2.5 py-1 text-xs font-medium text-zinc-300 hover:border-zinc-700 hover:bg-zinc-800 hover:text-zinc-100"
                    }
                  >
                    <Settings className="h-3.5 w-3.5" />
                    <span className="hidden sm:inline">系统设置</span>
                  </button>
                )}
                <ConsoleAccountMenu />
                <div className="flex items-center gap-2">
                  <span
                    className={
                      wsConnected
                        ? "inline-block h-2 w-2 rounded-full bg-emerald-400 animate-pulse"
                        : "inline-block h-2 w-2 rounded-full bg-zinc-500"
                    }
                  />
                  <Activity className={wsConnected ? "h-4 w-4 text-emerald-400" : "h-4 w-4 text-zinc-500"} />
                  <span className="hidden sm:inline">
                    {wsConnected
                      ? lastEventTime
                        ? `实时流已连接 · ${lastEventTime}`
                        : "实时流已连接"
                      : "重连中..."}
                  </span>
                </div>
              </div>
            </div>
          </header>

          <main className="min-w-0 flex-1">
            <div className="mx-auto max-w-[1600px] px-4 py-6 sm:px-6">
              <ErrorBoundary
                key={`${routeView}:${selectedNodeId ?? ""}`}
                title="页面渲染遇到意外错误"
                onBack={() => navigateView("overview")}
                backLabel="返回集群概览"
              >
                {selectedNode && selectedTopo ? (
                  <Suspense fallback={ViewSuspenseFallback}>
                    <LazyNodeWorkspace
                      node={selectedNode}
                      topo={selectedTopo}
                      onBack={() => selectNode(null)}
                      onSavedLayout={(layout: Record<string, NodeLayoutOverride>) =>
                        setSelectedTopo((prev) => (prev ? { ...prev, layout } : prev))
                      }
                    />
                  </Suspense>
                ) : routeView === "bmc" ? (
                  <Suspense fallback={ViewSuspenseFallback}>
                    <LazyBmcManagerView />
                  </Suspense>
                ) : routeView === "alerts" ? (
                  <Suspense fallback={ViewSuspenseFallback}>
                    <LazyAlertsCenterView
                      refreshSignal={alertRefreshSignal}
                      onFiringCountChange={setFiringAlertCount}
                    />
                  </Suspense>
                ) : routeView === "audit" ? (
                  role === "admin" ? (
                    <Suspense fallback={ViewSuspenseFallback}>
                      <LazyAuditLogView nodes={nodes} />
                    </Suspense>
                  ) : (
                    <p className="text-sm text-zinc-400">操作审计仅管理员可访问。</p>
                  )
                ) : routeView === "topology" ? (
                  <Suspense fallback={ViewSuspenseFallback}>
                    <LazyClusterTopologyView onSelectNode={(id) => selectNode(id)} />
                  </Suspense>
                ) : routeView === "web_overview" ? (
                  <Suspense fallback={ViewSuspenseFallback}>
                    <LazyWebOverviewView onOpenNodeWebServices={(id) => selectNode(id, "webservices")} />
                  </Suspense>
                ) : routeView === "versions" ? (
                  <Suspense fallback={ViewSuspenseFallback}>
                    <LazyVersionBaselineView />
                  </Suspense>
                ) : routeView === "settings" ? (
                  role === "admin" ? (
                    <Suspense fallback={ViewSuspenseFallback}>
                      <LazySettingsView
                        nodes={nodes}
                        onNodeMetaSaved={handleNodeMetaSaved}
                        onNodeDeleted={handleNodeDeleted}
                      />
                    </Suspense>
                  ) : (
                    <p className="text-sm text-zinc-400">系统设置仅管理员可访问。</p>
                  )
                ) : (
                  <ClusterOverview
                    nodes={nodes}
                    onSelectNode={(id) => selectNode(id)}
                  />
                )}
              </ErrorBoundary>
            </div>
          </main>
        </div>
      </div>
      {role === "admin" && <EnrollAgentModal open={enrollModalOpen} onClose={() => setEnrollModalOpen(false)} />}
    </div>
  );
}

export default App;
