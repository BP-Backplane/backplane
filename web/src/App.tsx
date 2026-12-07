import { useCallback, useEffect, useRef, useState } from "react";
import { Activity, Layers } from "lucide-react";
import { Toaster } from "sonner";
import { ClusterOverview } from "./components/ClusterOverview";
import { ClusterTopologyView } from "./components/ClusterTopologyView";
import { HardwareTwinCanvas } from "./components/HardwareTwinCanvas";
import type { MasterEvent, NodeLayoutOverride, NodeRecord, NodeTopologyResponse } from "./types/backplane";

export function App() {
  const [nodes, setNodes] = useState<NodeRecord[]>([]);
  const [selectedNodeId, setSelectedNodeId] = useState<string | null>(() =>
    new URLSearchParams(window.location.search).get("node")
  );
  const [selectedTopo, setSelectedTopo] = useState<NodeTopologyResponse | null>(null);
  const [wsConnected, setWsConnected] = useState(false);
  const [lastEventTime, setLastEventTime] = useState<string | null>(null);
  const [clusterTab, setClusterTab] = useState<"overview" | "topology">("overview");
  const selectedNodeIdRef = useRef<string | null>(selectedNodeId);

  const selectNode = useCallback((id: string | null) => {
    setSelectedNodeId(id);
    const url = new URL(window.location.href);
    if (id) {
      url.searchParams.set("node", id);
    } else {
      url.searchParams.delete("node");
    }
    window.history.pushState(null, "", url.toString());
  }, []);

  useEffect(() => {
    const onPopState = () => {
      setSelectedNodeId(new URLSearchParams(window.location.search).get("node"));
    };
    window.addEventListener("popstate", onPopState);
    return () => window.removeEventListener("popstate", onPopState);
  }, []);

  useEffect(() => {
    selectedNodeIdRef.current = selectedNodeId;
  }, [selectedNodeId]);

  const fetchNodes = useCallback(async () => {
    try {
      const res = await fetch("/api/v1/nodes");
      if (!res.ok) return;
      const data = await res.json();
      setNodes(data.nodes ?? []);
    } catch {
      // ignore transient network errors
    }
  }, []);

  const fetchNodeTopo = useCallback(async (id: string) => {
    try {
      const res = await fetch(`/api/v1/nodes/${id}/topology`);
      if (!res.ok) return;
      const data: NodeTopologyResponse = await res.json();
      setSelectedTopo(data);
    } catch {
      // ignore transient errors
    }
  }, []);

  useEffect(() => {
    fetchNodes();
  }, [fetchNodes]);

  useEffect(() => {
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
    let closed = false;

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
            setNodes((prev) =>
              prev.map((n) =>
                n.id === evt.node_id
                  ? {
                      ...n,
                      status: "online",
                      last_seen: nowISO,
                      last_heartbeat: evt.payload as NodeRecord["last_heartbeat"],
                    }
                  : n
              )
            );
          } else if (evt.type === "node_online" || evt.type === "node_offline" || evt.type === "host_updated") {
            fetchNodes();
          } else if (evt.type === "topology_updated") {
            if (evt.node_id && evt.node_id === selectedNodeIdRef.current) {
              fetchNodeTopo(evt.node_id);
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
      ws?.close();
    };
  }, [fetchNodes, fetchNodeTopo]);

  const selectedNode = nodes.find((n) => n.id === selectedNodeId);

  return (
    <div className="min-h-screen bg-zinc-950 text-zinc-100">
      <Toaster theme="dark" position="bottom-right" />

      <header className="sticky top-0 z-30 border-b border-zinc-800/80 bg-zinc-950/90 backdrop-blur">
        <div className="mx-auto flex max-w-7xl items-center justify-between px-4 py-3 sm:px-6">
          <div className="flex items-center gap-2.5">
            <div className="flex h-7 w-7 items-center justify-center rounded-lg bg-blue-600/20 text-blue-400">
              <Layers className="h-4 w-4" />
            </div>
            <span className="text-sm font-semibold tracking-tight text-zinc-100">Backplane</span>
            <span className="hidden text-xs text-zinc-500 sm:inline">
              Hardware Digital Twin &amp; Cluster Control Plane
            </span>
          </div>

          <div className="flex items-center gap-2 text-xs text-zinc-400">
            <span
              className={
                wsConnected
                  ? "inline-block h-2 w-2 rounded-full bg-emerald-400 animate-pulse"
                  : "inline-block h-2 w-2 rounded-full bg-zinc-500"
              }
            />
            <Activity className={wsConnected ? "h-3.5 w-3.5 text-emerald-400" : "h-3.5 w-3.5 text-zinc-500"} />
            <span>
              {wsConnected
                ? lastEventTime
                  ? `实时流已连接 · ${lastEventTime}`
                  : "实时流已连接"
                : "重连中..."}
            </span>
          </div>
        </div>
      </header>

      <main className="mx-auto max-w-7xl px-4 py-6 sm:px-6">
        {selectedNode && selectedTopo ? (
          <HardwareTwinCanvas
            node={selectedNode}
            topo={selectedTopo}
            onBack={() => selectNode(null)}
            onSavedLayout={(layout: Record<string, NodeLayoutOverride>) =>
              setSelectedTopo((prev) => (prev ? { ...prev, layout } : prev))
            }
          />
        ) : (
          <div className="space-y-4">
            <div className="inline-flex rounded-lg border border-zinc-800 bg-zinc-900/80 p-1 text-xs">
              <button
                type="button"
                onClick={() => setClusterTab("overview")}
                className={
                  clusterTab === "overview"
                    ? "rounded-md bg-zinc-800 px-3 py-1.5 font-medium text-zinc-100"
                    : "rounded-md px-3 py-1.5 text-zinc-400 hover:text-zinc-200"
                }
              >
                节点概览
              </button>
              <button
                type="button"
                onClick={() => setClusterTab("topology")}
                className={
                  clusterTab === "topology"
                    ? "rounded-md bg-zinc-800 px-3 py-1.5 font-medium text-zinc-100"
                    : "rounded-md px-3 py-1.5 text-zinc-400 hover:text-zinc-200"
                }
              >
                全网拓扑与探测
              </button>
            </div>
            {clusterTab === "overview" ? (
              <ClusterOverview nodes={nodes} onSelectNode={(id) => selectNode(id)} />
            ) : (
              <ClusterTopologyView onSelectNode={(id) => selectNode(id)} />
            )}
          </div>
        )}
      </main>
    </div>
  );
}

export default App;
