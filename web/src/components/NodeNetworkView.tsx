import { useCallback, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Clock,
  Globe,
  Info,
  List,
  Network,
  Play,
  Plug,
  RefreshCw,
  Search,
  Shield,
  ShieldAlert,
  ShieldCheck,
  ShieldQuestion,
} from "lucide-react";
import { toast } from "sonner";
import type {
  FirewallEngine,
  NetFirewallStatus,
  NetProbeMode,
  NetProbeResult,
  NodeRecord,
  NodeTopologyResponse,
  PortBinding,
} from "../types/backplane";
import {
  NET_PROBE_MODES,
  buildProbeParams,
  firewallEngineState,
  firewallEngineStateText,
  firewallEngineStateTone,
  firewallEngineSummary,
  filterAndSortPorts,
  formatTlsExpiry,
  httpStatusTone,
  netErrorKindText,
  netErrorKindTone,
  type SourceKind,
} from "../utils/network";

// 控制通道 fetch 的防卡死超时（毫秒）：节点侧命令可能慢，但 UI 绝不能无限等待。
const COMMAND_FETCH_TIMEOUT_MS = 25_000;

/** 带超时保护的节点命令通道 POST，返回解析后的 json.data。 */
async function postNodeCommand<T>(
  nodeId: string,
  action: string,
  params?: unknown
): Promise<T | null> {
  const controller = new AbortController();
  const timer = window.setTimeout(() => controller.abort(), COMMAND_FETCH_TIMEOUT_MS);
  try {
    const resp = await fetch(`/api/v1/nodes/${nodeId}/command`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action, params }),
      signal: controller.signal,
    });
    const json = await resp.json().catch(() => null);
    if (!resp.ok || !json?.ok) {
      throw new Error(json?.error || `指令失败 (HTTP ${resp.status})`);
    }
    return (json.data as T) ?? null;
  } finally {
    window.clearTimeout(timer);
  }
}

// 跨浏览器可靠的 abort 判定：依赖 DOMException.name 而非文案（Chrome 的
// abort 文案为 "The user aborted a request."，不含 "aborted" 关键字）。
function isAbortError(err: unknown): boolean {
  return (err as { name?: string } | null)?.name === "AbortError";
}

interface ProbeHistoryItem {
  id: string;
  at_unix: number;
  request: { mode: NetProbeMode; host: string; port?: number; path?: string };
  result: NetProbeResult;
}

interface NodeNetworkViewProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
}

const QUICK_PORTS = [22, 80, 443, 6443, 8000, 11434];
const HISTORY_LIMIT = 10;

export function NodeNetworkView({ node, topo }: NodeNetworkViewProps) {
  // ---- 探测表单状态 ----
  const [mode, setMode] = useState<NetProbeMode>("dns");
  const [host, setHost] = useState("");
  const [portStr, setPortStr] = useState("");
  const [pathStr, setPathStr] = useState("");
  const [timeoutStr, setTimeoutStr] = useState("3000");
  const [probing, setProbing] = useState(false);
  const [history, setHistory] = useState<ProbeHistoryItem[]>([]);
  // 探测请求序号（仿 NodeKernelLogsView requestSeqRef 范式）：并发/重复触发时
  // 只有最新一次请求的响应允许写入历史，慢的旧响应直接丢弃。
  const probeSeqRef = useRef(0);

  const offline = node.status !== "online";
  const modeMeta = NET_PROBE_MODES.find((m) => m.id === mode)!;
  const showPort = mode !== "dns";
  const showPath = mode === "http" || mode === "https";

  const runProbe = useCallback(async () => {
    if (offline) {
      toast.error("节点当前离线，无法下发探测指令");
      return;
    }
    const built = buildProbeParams({ mode, hostRaw: host, portRaw: portStr, timeoutRaw: timeoutStr, pathRaw: pathStr });
    if (!built.ok) {
      toast.error(built.error);
      return;
    }
    setProbing(true);
    const seq = ++probeSeqRef.current;
    try {
      const result = await postNodeCommand<NetProbeResult>(node.id, "net_probe", built.params);
      if (seq !== probeSeqRef.current) return; // 已有更新的请求：丢弃陈旧响应
      if (result === null) {
        toast.error("节点未返回探测结果");
        return;
      }
      const item: ProbeHistoryItem = {
        id: `${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
        at_unix: Math.floor(Date.now() / 1000),
        request: { mode: built.params.mode, host: built.params.host, port: built.params.port, path: built.params.path },
        result,
      };
      setHistory((prev) => [item, ...prev].slice(0, HISTORY_LIMIT));
      if (result.error) {
        toast.warning(`探测失败：${netErrorKindText(result.error_kind)}（结果已记入历史）`);
      } else {
        toast.success("探测完成（结果已记入历史）");
      }
    } catch (err) {
      if (seq === probeSeqRef.current) {
        toast.error(
          isAbortError(err) ? "探测请求超时（>25s），已放弃等待" : `探测请求异常: ${String(err)}`
        );
      }
    } finally {
      // 仅最新请求负责收起 loading，避免旧请求提前结束新请求的在途状态
      if (seq === probeSeqRef.current) setProbing(false);
    }
  }, [mode, host, portStr, pathStr, timeoutStr, node.id, offline]);

  // ---- 防火墙/端口态势状态 ----
  const [fwStatus, setFwStatus] = useState<NetFirewallStatus | null>(null);
  const [fwLoading, setFwLoading] = useState(false);
  const [portKeyword, setPortKeyword] = useState("");
  // 采集请求序号：与 probeSeqRef 同理，丢弃陈旧响应防错乱覆盖。
  const fwSeqRef = useRef(0);

  const collectFirewall = useCallback(async () => {
    if (offline) {
      toast.error("节点当前离线，无法下发采集指令");
      return;
    }
    setFwLoading(true);
    const seq = ++fwSeqRef.current;
    try {
      const data = await postNodeCommand<NetFirewallStatus>(node.id, "net_firewall_status");
      if (seq !== fwSeqRef.current) return; // 已有更新的采集：丢弃陈旧响应
      if (data === null) {
        toast.error("节点未返回防火墙状态");
        return;
      }
      setFwStatus(data);
      toast.success("防火墙与端口态势已刷新（只读诊断）");
    } catch (err) {
      if (seq === fwSeqRef.current) {
        toast.error(
          isAbortError(err) ? "采集请求超时（>25s），已放弃等待" : `采集请求异常: ${String(err)}`
        );
      }
    } finally {
      if (seq === fwSeqRef.current) setFwLoading(false);
    }
  }, [node.id, offline]);

  // 心跳拓扑监听端口（与本次采集快照区分来源展示）
  const topoPorts = useMemo<PortBinding[]>(() => topo.listening_ports ?? [], [topo.listening_ports]);
  const snapPorts = useMemo<PortBinding[]>(
    () => (fwStatus ? fwStatus.listen_ports ?? [] : []),
    [fwStatus]
  );
  // 去重合并：同一 (proto,address,port) 视为同一绑定（pid 可能因采集时序/权限
  // 差异而缺失或不同，不入键），进程信息取非空一方，双来源同绑定时两徽标并存。
  const mergedPorts = useMemo<Array<PortBinding & { sources: Array<"collect" | "heartbeat"> }>>(() => {
    const seen = new Map<string, PortBinding & { sources: Array<"collect" | "heartbeat"> }>();
    const push = (list: PortBinding[], source: "collect" | "heartbeat") => {
      for (const p of list) {
        const key = `${p.proto}|${p.address}|${p.port}`;
        const prev = seen.get(key);
        if (prev) {
          if (!prev.sources.includes(source)) prev.sources.push(source);
          // 进程信息取非空一方：先到者缺 process/pid 时被后到者补齐
          if (!prev.process && p.process) prev.process = p.process;
          if (prev.pid === undefined && p.pid !== undefined) prev.pid = p.pid;
        } else {
          seen.set(key, { ...p, sources: [source] });
        }
      }
    };
    push(fwStatus ? snapPorts : [], "collect");
    push(topoPorts, "heartbeat");
    return Array.from(seen.values());
  }, [snapPorts, topoPorts, fwStatus]);
  const filteredPorts = useMemo(
    () => filterAndSortPorts(mergedPorts, portKeyword) as Array<PortBinding & { sources: SourceKind[] }>,
    [mergedPorts, portKeyword]
  );

  const engineSummary = fwStatus ? firewallEngineSummary(fwStatus) : null;

  return (
    <div className="space-y-4">
      {offline && (
        <section className="rounded-xl border border-amber-500/35 bg-amber-500/10 p-3.5 text-xs text-amber-300">
          <div className="flex items-center gap-2 font-semibold">
            <Info className="h-4 w-4" />
            节点当前状态为「{node.status}」，探测与采集按钮已禁用；上线后可继续使用。
          </div>
        </section>
      )}

      {/* ================= 上区：连通性探测工具 ================= */}
      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-2.5">
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
            <Network className="h-4 w-4 text-blue-400" />
            <span>连通性探测工具</span>
            <span className="rounded border border-zinc-700 bg-zinc-950 px-1.5 py-0.5 text-[10px] font-normal text-zinc-400">
              net_probe
            </span>
          </div>
          <span className="text-[11px] text-zinc-500">
            由节点本机发起 DNS / TCP / HTTP(S) 探测，诊断到外部服务的连通性
          </span>
        </div>

        {/* 模式切换 */}
        <div className="mb-3 flex flex-wrap items-center gap-1.5">
          {NET_PROBE_MODES.map((m) => (
            <button
              key={m.id}
              type="button"
              onClick={() => setMode(m.id)}
              title={m.hint}
              className={clsx(
                "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs transition-colors",
                mode === m.id
                  ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
            >
              {m.id === "dns" && <Globe className="h-3.5 w-3.5" />}
              {m.id === "tcp" && <Plug className="h-3.5 w-3.5" />}
              {(m.id === "http" || m.id === "https") && <Network className="h-3.5 w-3.5" />}
              <span>{m.label}</span>
            </button>
          ))}
          <span className="ml-1 text-[11px] text-zinc-500">{modeMeta.hint}</span>
        </div>

        {/* 表单 */}
        <div className="flex flex-wrap items-end gap-3">
          <label className="flex flex-col gap-1 text-[11px] text-zinc-400">
            <span>目标 Host（域名或 IP）</span>
            <input
              type="text"
              value={host}
              onChange={(e) => setHost(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") runProbe();
              }}
              placeholder="example.com 或 192.168.1.1"
              className="w-56 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-blue-500 focus:outline-none"
            />
          </label>

          {showPort && (
            <div className="flex flex-col gap-1">
              <label className="flex flex-col gap-1 text-[11px] text-zinc-400">
                <span>
                  端口 {modeMeta.portRequired ? "（必填）" : `（默认 ${modeMeta.defaultPort}）`}
                </span>
                <input
                  type="text"
                  inputMode="numeric"
                  value={portStr}
                  onChange={(e) => setPortStr(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") runProbe();
                  }}
                  placeholder={String(modeMeta.defaultPort ?? 443)}
                  className="w-28 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-blue-500 focus:outline-none"
                />
              </label>
              <div className="flex flex-wrap gap-1">
                {QUICK_PORTS.map((p) => (
                  <button
                    key={p}
                    type="button"
                    onClick={() => setPortStr(String(p))}
                    className={clsx(
                      "bp-btn rounded border px-1.5 py-0.5 text-[10px] tabular-nums transition-colors",
                      portStr === String(p)
                        ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                        : "border-zinc-800 bg-zinc-950 text-zinc-500 hover:text-zinc-300"
                    )}
                  >
                    {p}
                  </button>
                ))}
              </div>
            </div>
          )}

          {showPath && (
            <label className="flex flex-col gap-1 text-[11px] text-zinc-400">
              <span>Path（默认 /）</span>
              <input
                type="text"
                value={pathStr}
                onChange={(e) => setPathStr(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") runProbe();
                }}
                placeholder="/"
                className="w-44 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-blue-500 focus:outline-none"
              />
            </label>
          )}

          <label className="flex flex-col gap-1 text-[11px] text-zinc-400">
            <span>超时（ms，500..8000）</span>
            <input
              type="text"
              inputMode="numeric"
              value={timeoutStr}
              onChange={(e) => setTimeoutStr(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") runProbe();
              }}
              className="w-24 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
            />
          </label>

          <button
            type="button"
            disabled={offline || probing}
            onClick={runProbe}
            title="从节点本机发起探测（25s 前端超时保护）"
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-blue-500/40 bg-blue-500/15 px-3 py-1.5 text-xs text-blue-200 hover:bg-blue-500/25 disabled:opacity-40"
          >
            <Play className={clsx("h-3.5 w-3.5", probing && "animate-pulse")} />
            {probing ? "探测中..." : "开始探测"}
          </button>
        </div>

        {/* 历史对比列表 */}
        {history.length > 0 && (
          <div className="mt-4 border-t border-zinc-800/80 pt-3">
            <div className="mb-2 flex items-center gap-2 text-xs font-semibold text-zinc-300">
              <List className="h-3.5 w-3.5 text-zinc-500" />
              <span>最近探测历史（最多 {HISTORY_LIMIT} 条，新在前）</span>
            </div>
            <div className="space-y-1.5">
              {history.map((item) => (
                <ProbeHistoryRow key={item.id} item={item} />
              ))}
            </div>
          </div>
        )}
      </section>

      {/* ================= 下区：只读防火墙与端口态势 ================= */}
      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-2.5">
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
            <Shield className="h-4 w-4 text-emerald-400" />
            <span>只读防火墙与端口态势</span>
            <span className="rounded border border-zinc-700 bg-zinc-950 px-1.5 py-0.5 text-[10px] font-normal text-zinc-400">
              net_firewall_status
            </span>
          </div>
          <div className="flex items-center gap-2">
            <span className="text-[11px] text-emerald-400/90">只读诊断，不修改任何防火墙规则</span>
            <button
              type="button"
              disabled={offline || fwLoading}
              onClick={collectFirewall}
              title="采集节点本机防火墙引擎状态与监听端口（只读）"
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/40 bg-emerald-500/15 px-3 py-1.5 text-xs text-emerald-300 hover:bg-emerald-500/25 disabled:opacity-40"
            >
              <RefreshCw className={clsx("h-3.5 w-3.5", fwLoading && "animate-spin")} />
              {fwLoading ? "采集中..." : fwStatus ? "刷新采集" : "一键采集"}
            </button>
          </div>
        </div>

        {!fwStatus ? (
          <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-6 text-center text-xs text-zinc-500">
            {offline
              ? "节点离线，无法采集防火墙态势"
              : "尚未采集防火墙态势——点击右上角「一键采集」由节点本机执行只读诊断"}
          </div>
        ) : (
          <>
            {/* 采集摘要 */}
            <div className="mb-3 flex flex-wrap items-center gap-x-3 gap-y-1.5 text-[11px] text-zinc-400">
              <span className="inline-flex items-center gap-1.5 rounded-md border border-zinc-700 bg-zinc-950 px-2 py-0.5 font-semibold text-zinc-200">
                {fwStatus.os || "未知系统"}
              </span>
              {engineSummary && (
                <span className="tabular-nums">
                  引擎：
                  <span className="text-emerald-300">已启用 {engineSummary.on}</span> ·{" "}
                  <span className="text-amber-300">已禁用 {engineSummary.off}</span> ·{" "}
                  <span className="text-zinc-400">未知 {engineSummary.unknown}</span>
                </span>
              )}
              {fwStatus.default_route && (
                <span className="font-mono">默认路由：{fwStatus.default_route}</span>
              )}
              <span className="tabular-nums text-zinc-500">
                采集于 {new Date(fwStatus.collected_at_unix * 1000).toLocaleTimeString([], { hour12: false })}
              </span>
            </div>

            {/* 引擎卡片 */}
            <div className="mb-4 grid grid-cols-1 gap-2 sm:grid-cols-2 xl:grid-cols-3">
              {fwStatus.engines.map((engine) => (
                <EngineCard key={engine.name} engine={engine} />
              ))}
              {fwStatus.engines.length === 0 && (
                <div className="col-span-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-4 text-center text-xs text-zinc-500">
                  未识别到任何防火墙引擎（可能是精简容器/系统）
                </div>
              )}
            </div>

            {/* 端口监听表 */}
            <div>
              <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2 text-xs font-semibold text-zinc-300">
                  <Plug className="h-3.5 w-3.5 text-zinc-500" />
                  <span>端口监听表（{filteredPorts.length} 条）</span>
                  <span className="rounded border border-emerald-500/30 bg-emerald-500/10 px-1.5 py-0.5 text-[10px] font-normal text-emerald-300">
                    本次采集
                  </span>
                  <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 text-[10px] font-normal text-sky-300">
                    心跳拓扑
                  </span>
                  <span className="text-[10px] font-normal text-zinc-500">来源徽标</span>
                </div>
                <div className="relative">
                  <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
                  <input
                    type="text"
                    value={portKeyword}
                    onChange={(e) => setPortKeyword(e.target.value)}
                    placeholder="搜索端口 / 地址 / 进程..."
                    className="w-52 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
                  />
                </div>
              </div>
              <div className="max-h-72 overflow-y-auto rounded-lg border border-zinc-800">
                {filteredPorts.length === 0 ? (
                  <div className="bg-zinc-950 px-3 py-4 text-center text-xs text-zinc-500">
                    无匹配监听端口
                  </div>
                ) : (
                  <table className="w-full text-left font-mono text-[11px]">
                    <thead className="sticky top-0 bg-zinc-950 text-zinc-500">
                      <tr className="border-b border-zinc-800">
                        <th className="px-2.5 py-1.5 font-normal">协议</th>
                        <th className="px-2.5 py-1.5 font-normal">地址</th>
                        <th className="px-2.5 py-1.5 font-normal">端口</th>
                        <th className="px-2.5 py-1.5 font-normal">进程</th>
                        <th className="px-2.5 py-1.5 font-normal">来源</th>
                      </tr>
                    </thead>
                    <tbody>
                      {filteredPorts.map((p) => (
                        <tr key={`${p.proto}-${p.address}-${p.port}`} className="border-b border-zinc-800/60 text-zinc-300 last:border-b-0 hover:bg-zinc-900/70">
                          <td className="px-2.5 py-1 uppercase">{p.proto}</td>
                          <td className="px-2.5 py-1">{p.address}</td>
                          <td className="px-2.5 py-1 tabular-nums text-zinc-100">{p.port}</td>
                          <td className="max-w-[16rem] truncate px-2.5 py-1">
                            {p.process ? `${p.process}${p.pid ? ` (${p.pid})` : ""}` : "—"}
                          </td>
                          <td className="px-2.5 py-1">
                            {p.sources.includes("collect") && p.sources.includes("heartbeat") ? (
                              <>
                                <SourceBadge kind="collect" /> <SourceBadge kind="heartbeat" />
                              </>
                            ) : p.sources.includes("collect") ? (
                              <SourceBadge kind="collect" />
                            ) : (
                              <SourceBadge kind="heartbeat" />
                            )}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}
              </div>
            </div>
          </>
        )}
      </section>
    </div>
  );
}

// ---------------------------------------------------------------------------
// 子组件
// ---------------------------------------------------------------------------

function SourceBadge({ kind }: { kind: "collect" | "heartbeat" }) {
  return kind === "collect" ? (
    <span className="rounded border border-emerald-500/30 bg-emerald-500/10 px-1 py-0.2 text-[10px] text-emerald-300">
      本次采集
    </span>
  ) : (
    <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1 py-0.2 text-[10px] text-sky-300">
      心跳拓扑
    </span>
  );
}

/** 单条探测历史行：分段耗时展示（DNS/TCP/HTTP/TLS 或失败徽章）。 */
function ProbeHistoryRow({ item }: { item: ProbeHistoryItem }) {
  const { request, result } = item;
  const tlsExpiry = formatTlsExpiry(result.tls_expiry_unix);
  const failed = Boolean(result.error);
  return (
    <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-[11px]">
        <Clock className="h-3 w-3 text-zinc-600" />
        <span className="tabular-nums text-zinc-500">
          {new Date(item.at_unix * 1000).toLocaleTimeString([], { hour12: false })}
        </span>
        <span className="rounded border border-zinc-700 bg-zinc-900 px-1.5 py-0.2 uppercase text-zinc-400">
          {request.mode}
        </span>
        <span className="font-mono text-zinc-200">
          {request.host}
          {request.port ? `:${request.port}` : ""}
          {request.path ? request.path : ""}
        </span>
        <span className="ml-auto flex flex-wrap items-center gap-1.5">
          {/* 分段耗时/结果链 */}
          {result.dns_ms !== undefined && result.dns_ms !== null && (
            <StageBadge tone="border-sky-500/30 bg-sky-500/10 text-sky-300">
              DNS {result.dns_ms}ms{result.resolved_ips?.length ? ` → ${result.resolved_ips.join(", ")}` : ""}
            </StageBadge>
          )}
          {result.tcp_ms !== undefined && result.tcp_ms !== null && (
            <StageBadge
              tone={
                result.tcp_connected
                  ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-300"
                  : "border-rose-500/30 bg-rose-500/10 text-rose-300"
              }
            >
              TCP {result.tcp_connected ? "已连" : "未连"} {result.tcp_ms}ms
            </StageBadge>
          )}
          {result.http_status !== undefined && result.http_status !== null && (
            <StageBadge tone={httpStatusTone(result.http_status)}>HTTP {result.http_status}</StageBadge>
          )}
          {tlsExpiry && <StageBadge tone="border-purple-500/30 bg-purple-500/10 text-purple-300">{tlsExpiry}</StageBadge>}
          {result.tls_subject && (
            <span className="max-w-[14rem] truncate font-mono text-[10px] text-zinc-500" title={result.tls_subject}>
              {result.tls_subject}
            </span>
          )}
          {failed && (
            <>
              <span
                className={clsx(
                  "rounded border px-1.5 py-0.2 text-[10px] font-semibold",
                  netErrorKindTone(result.error_kind)
                )}
              >
                {netErrorKindText(result.error_kind)}
              </span>
              <span className="max-w-[24rem] truncate text-[11px] text-red-300" title={result.error}>
                {result.error}
              </span>
            </>
          )}
        </span>
      </div>
    </div>
  );
}

function StageBadge({ tone, children }: { tone: string; children: React.ReactNode }) {
  return (
    <span className={clsx("rounded border px-1.5 py-0.2 text-[10px] tabular-nums", tone)}>{children}</span>
  );
}

/** 单个防火墙引擎卡片：三态徽章 + <details> 折叠原文。 */
function EngineCard({ engine }: { engine: FirewallEngine }) {
  const state = firewallEngineState(engine);
  const StateIcon =
    state === "on" ? ShieldCheck : state === "off" ? ShieldAlert : ShieldQuestion;
  return (
    <div className="rounded-lg border border-zinc-800 bg-zinc-950 p-3">
      <div className="flex items-center justify-between gap-2">
        <span className="inline-flex items-center gap-1.5 text-xs font-semibold text-zinc-200">
          <StateIcon className={clsx("h-3.5 w-3.5", state === "on" && "text-emerald-400", state === "off" && "text-amber-400")} />
          <span className="font-mono">{engine.name}</span>
        </span>
        <span
          className={clsx(
            "rounded border px-1.5 py-0.2 text-[10px] font-semibold",
            firewallEngineStateTone(state)
          )}
          title={
            state === "unknown"
              ? "无法判断启用状态（引擎未安装/不可用/无权限），与「已禁用」不同"
              : undefined
          }
        >
          {firewallEngineStateText(state)}
        </span>
      </div>

      {state === "unknown" && (
        <p className="mt-1.5 text-[10px] text-zinc-500">
          {engine.note || "无法判断该引擎的启用状态（未安装或无权限查询），不代表防火墙已禁用。"}
        </p>
      )}
      {engine.state_text && state !== "unknown" && (
        <p className="mt-1.5 truncate font-mono text-[10px] text-zinc-400" title={engine.state_text}>
          {engine.state_text}
        </p>
      )}

      {(engine.state_text || engine.rules_text) && (
        <details className="mt-1.5">
          <summary className="cursor-pointer select-none text-[10px] text-zinc-500 hover:text-zinc-300">
            查看原始输出
          </summary>
          <div className="mt-1 max-h-40 space-y-1.5 overflow-y-auto rounded border border-zinc-800 bg-zinc-900/70 p-2 font-mono text-[10px] text-zinc-400">
            {engine.state_text && (
              <div>
                <div className="mb-0.5 text-zinc-600">state_text:</div>
                <div className="whitespace-pre-wrap break-all">{engine.state_text}</div>
              </div>
            )}
            {engine.rules_text && (
              <div>
                <div className="mb-0.5 text-zinc-600">rules_text:</div>
                <div className="whitespace-pre-wrap break-all">{engine.rules_text}</div>
              </div>
            )}
          </div>
        </details>
      )}
    </div>
  );
}
