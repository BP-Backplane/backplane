import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Boxes,
  CirclePause,
  CircleStop,
  Container,
  FileText,
  Info,
  Layers,
  Loader2,
  Play,
  RefreshCw,
  RotateCcw,
  Search,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type {
  NodeRecord,
  NodeTopologyResponse,
  RuntimeEngine,
  RuntimeInstance,
  RuntimeListResult,
  RuntimeLogsResult,
  RuntimeOp,
} from "../types/backplane";
import {
  RUNTIME_ENGINE_FILTERS,
  RUNTIME_ENGINE_LABELS,
  RUNTIME_STATE_FILTERS,
  RUNTIME_TAIL_OPTIONS,
  buildRuntimeControlRequest,
  buildRuntimeLogsRequest,
  filterAndSortInstances,
  formatRuntimeMem,
  runtimeAllEnginesUnavailable,
  runtimeControlHint,
  runtimeEngineAvailState,
  runtimeEngineAvailStateText,
  runtimeEngineAvailStateTone,
  runtimeEngineDisplayList,
  runtimeEngineSupportsLogs,
  runtimeInstanceState,
  runtimeInstanceStateText,
  runtimeInstanceStateTone,
  runtimeMemPctTone,
  runtimeMemUsagePct,
  type RuntimeEngineFilter,
} from "../utils/runtime";
import { formatCollectedAt } from "../utils/webservices";

/** 实例状态筛选下拉选项（全部 + 归一三态）。 */
type RuntimeInstanceStateFilter = "all" | "running" | "stopped" | "other";

// 控制通道 fetch 的防卡死超时（毫秒，仿 NodeNetworkView postNodeCommand 范式）：
// 各 action 节点侧耗时不同（控制动作可能重启/销毁流程较慢），分级设定。
const COMMAND_TIMEOUT_LIST_MS = 25_000;
const COMMAND_TIMEOUT_LOGS_MS = 20_000;
const COMMAND_TIMEOUT_CONTROL_MS = 65_000;

/**
 * 带超时保护的节点命令通道 POST；超时按 AbortError 抛出。
 *
 * 按冻结契约解包外层键：Go 侧 CommandResponse.Data 为 map，约定形如
 * {"runtime_list": RuntimeListResult} 等（见 backplane.ts 冻结注释与
 * pkg/protocol/runtime.go 文件头）；故优先读 json.data[action]，
 * 兼容未封装的旧后端直接返回负载本体（data[action] 缺失时回落整个 data）。
 */
async function postNodeCommand<T>(
  nodeId: string,
  action: string,
  params: unknown,
  timeoutMs: number
): Promise<T | null> {
  const controller = new AbortController();
  const timer = window.setTimeout(() => controller.abort(), timeoutMs);
  try {
    const resp = await fetch(`/api/v1/nodes/${encodeURIComponent(nodeId)}/command`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action, params }),
      signal: controller.signal,
    });
    const json = await resp.json().catch(() => null);
    if (!resp.ok || !json?.ok) {
      throw new Error(json?.error || `指令失败 (HTTP ${resp.status})`);
    }
    // 解包外层键（如 data.runtime_list），兼容未封装时回落整个 data
    const data = json.data as Record<string, unknown> | T | null | undefined;
    const payload = (data as Record<string, unknown> | null | undefined)?.[action] ?? data;
    return (payload as T) ?? null;
  } finally {
    window.clearTimeout(timer);
  }
}

// 跨浏览器可靠的 abort 判定：依赖 DOMException.name 而非文案（对齐 NodeNetworkView）。
function isAbortError(err: unknown): boolean {
  return (err as { name?: string } | null)?.name === "AbortError";
}

/** RuntimeInstance → 日志抽屉目标（日志引擎白名单已在 openLogs 入口收窄）。 */
function logTargetOf(instance: RuntimeInstance): LogTarget {
  return { engine: instance.engine as RuntimeEngine, container: instance.id, name: instance.name };
}

const OP_LABELS: Record<RuntimeOp, string> = {
  start: "启动",
  stop: "停止",
  restart: "重启",
};

/** 日志抽屉目标实例（engine 收窄为可日志引擎）。 */
interface LogTarget {
  engine: RuntimeEngine;
  container: string;
  name: string;
}

interface NodeRuntimeViewProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
}

export function NodeRuntimeView({ node }: NodeRuntimeViewProps) {
  const offline = node.status !== "online";

  // ---- runtime_list 状态 ----
  const [list, setList] = useState<RuntimeListResult | null>(null);
  const [loading, setLoading] = useState(false);
  // 列表请求序号（仿 NodeNetworkView seqRef 范式）：并发/重复触发时只有最新
  // 一次请求的响应允许写入状态，慢的旧响应直接丢弃。
  const listSeqRef = useRef(0);

  const fetchList = useCallback(
    async (quiet = false) => {
      if (offline) {
        toast.error("节点当前离线，无法下发 runtime_list 指令");
        return;
      }
      if (!quiet) setLoading(true);
      const seq = ++listSeqRef.current;
      try {
        const data = await postNodeCommand<RuntimeListResult>(
          node.id,
          "runtime_list",
          undefined,
          COMMAND_TIMEOUT_LIST_MS
        );
        if (seq !== listSeqRef.current) return; // 已有更新的请求：丢弃陈旧响应
        if (data === null) {
          toast.error("节点未返回运行时列表");
          return;
        }
        setList(data);
        if (!quiet) toast.success(`已枚举 ${data.instances?.length ?? 0} 个容器/VM 实例`);
      } catch (err) {
        if (seq === listSeqRef.current) {
          toast.error(
            isAbortError(err)
              ? "列表请求超时（>25s），已放弃等待"
              : `列表请求异常: ${String(err)}`
          );
        }
      } finally {
        // 仅最新请求负责收起 loading，避免旧请求提前结束新请求的在途状态
        if (seq === listSeqRef.current) setLoading(false);
      }
    },
    [node.id, offline]
  );

  // 挂载/切节点即自动拉取一次（离线节点不发请求，仅展示禁用提示）。
  // 依赖故意仅 [node.id] 而不加 offline：online↔offline 切换不重新自动
  // 拉取（离线后用户上线时可手动点「一键枚举/刷新列表」，由下方离线重置
  // effect 作废旧响应，避免节点短暂在线又离线的区间里自发重拉）。
  useEffect(() => {
    setList(null);
    if (node.status === "online") void fetchList(true);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [node.id]);

  // 节点离线/上线切换时作废在途列表与控制请求；离线同时清空展示并关闭
  // 日志抽屉（作废在途日志请求），避免陈旧响应回写。
  useEffect(() => {
    listSeqRef.current++;
    setPendingOp(null);
    if (offline) {
      setLoading(false);
      setList(null);
      closeLogs();
    }
  }, [offline]); // eslint-disable-line react-hooks/exhaustive-deps

  // ---- 控制动作状态 ----
  const [pendingOp, setPendingOp] = useState<{ id: string; op: RuntimeOp } | null>(null);

  const runControl = useCallback(
    async (instance: RuntimeInstance, op: RuntimeOp) => {
      if (offline) {
        toast.error("节点当前离线，无法下发控制指令");
        return;
      }
      const hint = runtimeControlHint(instance, op);
      if (hint) {
        toast.error(hint);
        return;
      }
      const built = buildRuntimeControlRequest({
        engine: instance.engine,
        op,
        instance: instance.id,
      });
      if (!built.ok) {
        toast.error(built.error);
        return;
      }
      // stop/restart 属破坏性动作：弹确认框防止误停线上容器/VM（start 免确认）；
      // 确认在参数校验之后、请求发出之前执行
      if (op !== "start") {
        const ok = window.confirm(
          `确定${OP_LABELS[op]}[${instance.engine}] 实例「${instance.name || instance.id}」(${instance.id})？\n` +
            (op === "stop"
              ? "停止后其上服务将立即中断，请确认无业务影响。"
              : "重启期间实例将短暂不可用，请确认无业务影响。")
        );
        if (!ok) return;
      }
      const pendingId = `${instance.engine}:${instance.id}`;
      setPendingOp({ id: pendingId, op });
      try {
        const data = await postNodeCommand<{ ok: boolean; message?: string }>(
          node.id,
          "runtime_control",
          built.params,
          COMMAND_TIMEOUT_CONTROL_MS
        );
        if (data === null) {
          toast.error("节点未返回控制结果");
          return;
        }
        if (data.ok) {
          toast.success(`${OP_LABELS[op]}「${instance.name || instance.id}」已执行`);
        } else {
          toast.error(`${OP_LABELS[op]}失败：${data.message || "节点返回 ok=false"}`);
        }
        // 无论成败均刷新列表（状态可能已变化）
        void fetchList(true);
      } catch (err) {
        toast.error(
          isAbortError(err)
            ? "控制请求超时（>65s），已放弃等待（请以列表刷新后的状态为准）"
            : `控制请求异常: ${String(err)}`
        );
      } finally {
        setPendingOp(null);
      }
    },
    [node.id, offline, fetchList]
  );

  // ---- 日志抽屉状态 ----
  const [logTarget, setLogTarget] = useState<LogTarget | null>(null);
  const [tail, setTail] = useState<number>(RUNTIME_TAIL_OPTIONS[0]);
  const logSeqRef = useRef(0);

  const openLogs = useCallback((instance: RuntimeInstance) => {
    if (!runtimeEngineSupportsLogs(instance.engine)) return; // 仅 docker/podman 支持
    setLogTarget({
      engine: instance.engine as RuntimeEngine,
      container: instance.id,
      name: instance.name,
    });
    setTail(RUNTIME_TAIL_OPTIONS[0]);
    void fetchLogs(logTargetOf(instance), RUNTIME_TAIL_OPTIONS[0]);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // 日志抽屉结果状态（声明前置供 fetchLogs 使用）
  const [logResult, setLogResult] = useState<RuntimeLogsResult | null>(null);
  const [logsLoading, setLogsLoading] = useState(false);

  const fetchLogs = useCallback(
    async (target: LogTarget, tailLines: number) => {
      if (offline) {
        toast.error("节点当前离线，无法拉取容器日志");
        return;
      }
      const built = buildRuntimeLogsRequest({
        engine: target.engine,
        container: target.container,
        tail: tailLines,
      });
      if (!built.ok) {
        toast.error(built.error);
        return;
      }
      setLogsLoading(true);
      const seq = ++logSeqRef.current;
      try {
        const data = await postNodeCommand<RuntimeLogsResult>(
          node.id,
          "runtime_logs",
          built.params,
          COMMAND_TIMEOUT_LOGS_MS
        );
        if (seq !== logSeqRef.current) return; // 已有更新的拉取：丢弃陈旧响应
        if (data === null) {
          toast.error("节点未返回日志结果");
          return;
        }
        setLogResult(data);
      } catch (err) {
        if (seq === logSeqRef.current) {
          toast.error(
            isAbortError(err)
              ? "日志请求超时（>20s），已放弃等待"
              : `日志请求异常: ${String(err)}`
          );
        }
      } finally {
        if (seq === logSeqRef.current) setLogsLoading(false);
      }
    },
    [node.id, offline]
  );

  const closeLogs = useCallback(() => {
    logSeqRef.current++; // 使在途请求作废，防止关闭后陈旧响应回写
    setLogTarget(null);
    setLogResult(null);
    setLogsLoading(false);
  }, []);

  const changeTail = useCallback(
    (n: number) => {
      if (!logTarget) return;
      setTail(n);
      void fetchLogs(logTarget, n);
    },
    [logTarget, fetchLogs]
  );

  // ---- 引擎可用性展示数据 ----
  const engineList = useMemo(() => runtimeEngineDisplayList(list?.engines), [list]);
  const allUnavailable = useMemo(() => runtimeAllEnginesUnavailable(list?.engines), [list]);

  // ---- 实例筛选状态 ----
  const [engineFilter, setEngineFilter] = useState<RuntimeEngineFilter>("all");
  const [stateFilter, setStateFilter] = useState<RuntimeInstanceStateFilter>("all");
  const [keyword, setKeyword] = useState("");

  const instances = list?.instances ?? [];
  const filteredInstances = useMemo(
    () => filterAndSortInstances(instances, { engine: engineFilter, state: stateFilter, keyword }),
    [instances, engineFilter, stateFilter, keyword]
  );

  return (
    <div className="space-y-4">
      {offline && (
        <section className="rounded-xl border border-amber-500/35 bg-amber-500/10 p-3.5 text-xs text-amber-300">
          <div className="flex items-center gap-2 font-semibold">
            <Info className="h-4 w-4" />
            节点当前状态为「{node.status}」，列表拉取与启动/停止/重启控制已禁用；上线后可继续使用。
          </div>
        </section>
      )}

      {/* ================= 运行时引擎可用状态卡片 ================= */}
      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2.5 border-b border-zinc-800/80 pb-2.5">
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
            <Boxes className="h-4 w-4 text-sky-400" />
            <span>运行时引擎</span>
            <span className="rounded border border-zinc-700 bg-zinc-950 px-1.5 py-0.5 text-[10px] font-normal text-zinc-400">
              runtime_list
            </span>
          </div>
          <div className="flex items-center gap-2">
            {list && (
              <span className="text-[11px] tabular-nums text-zinc-500">
                采集于 {new Date(list.collected_at_unix * 1000).toLocaleTimeString([], { hour12: false })}
              </span>
            )}
            <button
              type="button"
              disabled={offline || loading}
              onClick={() => void fetchList(false)}
              title="枚举节点本机容器/VM 运行时引擎与实例列表（25s 前端超时保护）"
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/40 bg-sky-500/15 px-3 py-1.5 text-xs text-sky-300 hover:bg-sky-500/25 disabled:opacity-40"
            >
              <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
              {loading ? "枚举中..." : list ? "刷新列表" : "一键枚举"}
            </button>
          </div>
        </div>

        {loading && !list ? (
          <div className="flex min-h-[80px] items-center justify-center rounded-lg border border-zinc-800 bg-zinc-950">
            <span className="flex items-center gap-2 text-xs text-zinc-400">
              <Loader2 className="h-4 w-4 animate-spin text-sky-400" />
              正在枚举运行时引擎与实例...
            </span>
          </div>
        ) : !list ? (
          <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-6 text-center text-xs text-zinc-500">
            {offline
              ? "节点离线，无法枚举运行时引擎"
              : "尚未采集运行时信息——点击右上角「一键枚举」由节点本机执行 runtime_list"}
          </div>
        ) : (
          <>
            {allUnavailable && (
              <div className="mb-3 flex items-center justify-center gap-2 rounded-lg border border-zinc-700 bg-zinc-950 px-4 py-5 text-xs text-zinc-400">
                <Boxes className="h-4 w-4 text-zinc-600" />
                未检测到容器/虚拟化运行时（docker / podman / libvirt / PVE 均未安装或不可用）
              </div>
            )}
            <div className="grid grid-cols-2 gap-2 sm:grid-cols-3 xl:grid-cols-5">
              {engineList.map((engine) => {
                const state = runtimeEngineAvailState(engine);
                return (
                  <div
                    key={engine.engine}
                    className="rounded-lg border border-zinc-800 bg-zinc-950 p-3"
                    title={
                      state === "unavailable"
                        ? "引擎 CLI 未安装或不可用（与「已安装但无实例」不同）"
                        : undefined
                    }
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-xs font-semibold text-zinc-200">
                        {RUNTIME_ENGINE_LABELS[engine.engine]}
                      </span>
                      <span
                        className={clsx(
                          "rounded border px-1.5 py-[2px] text-[10px] font-semibold",
                          runtimeEngineAvailStateTone(state)
                        )}
                      >
                        {runtimeEngineAvailStateText(state)}
                      </span>
                    </div>
                    <div className="mt-1.5 truncate font-mono text-[10px] text-zinc-500" title={engine.version || undefined}>
                      {engine.available ? engine.version || "版本未知" : "—"}
                    </div>
                    <div className="mt-0.5 text-[10px] text-zinc-600">
                      {runtimeEngineSupportsLogs(engine.engine) ? "支持日志拉取" : "不支持日志拉取"}
                    </div>
                  </div>
                );
              })}
            </div>
          </>
        )}
      </section>

      {/* ================= 容器/VM 实例表 ================= */}
      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 pb-2.5">
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
            <Layers className="h-4 w-4 text-emerald-400" />
            <span>容器与 VM 实例</span>
            {list && (
              <span className="rounded-full border border-zinc-800 bg-zinc-900 px-2 py-0.5 text-[11px] font-normal tabular-nums text-zinc-400">
                {formatCollectedAt(list.collected_at_unix)}
              </span>
            )}
          </div>
          <div className="flex flex-wrap items-center gap-1.5">
            {RUNTIME_ENGINE_FILTERS.map((f) => (
              <button
                key={f.id}
                type="button"
                onClick={() => setEngineFilter(f.id)}
                className={clsx(
                  "bp-btn inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs",
                  engineFilter === f.id
                    ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                    : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                )}
              >
                <span>{f.label}</span>
                <span className="tabular-nums text-[11px] opacity-75">
                  {f.id === "all" ? instances.length : instances.filter((i) => i.engine === f.id).length}
                </span>
              </button>
            ))}
            <div className="relative">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
              <input
                type="text"
                value={keyword}
                onChange={(e) => setKeyword(e.target.value)}
                placeholder="搜索名称 / ID / 镜像..."
                className="w-48 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-blue-500 focus:outline-none"
              />
            </div>
            <select
              value={stateFilter}
              onChange={(e) => setStateFilter(e.target.value as RuntimeInstanceStateFilter)}
              className="rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1.5 text-xs text-zinc-300 focus:border-blue-500 focus:outline-none"
            >
              {RUNTIME_STATE_FILTERS.map((f) => (
                <option key={f.id} value={f.id}>
                  {f.label}
                </option>
              ))}
            </select>
          </div>
        </div>

        {!list ? (
          <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-8 text-center text-xs text-zinc-500">
            {offline ? "节点离线，无法枚举实例" : "先点击上方「一键枚举」获取实例列表"}
          </div>
        ) : filteredInstances.length === 0 ? (
          <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-4 py-8 text-center text-xs text-zinc-500">
            {instances.length === 0
              ? allUnavailable
                ? "未检测到容器/虚拟化运行时，实例列表为空"
                : "引擎可用，但未枚举到任何容器/VM 实例"
              : "没有匹配当前筛选条件的实例"}
          </div>
        ) : (
          <div className="max-h-[30rem] overflow-auto rounded-lg border border-zinc-800">
            <table className="w-full text-left text-[11px]">
              <thead className="sticky top-0 bg-zinc-950 text-zinc-500">
                <tr className="border-b border-zinc-800">
                  <th className="px-2.5 py-2 font-normal">名称</th>
                  <th className="px-2.5 py-2 font-normal">ID</th>
                  <th className="px-2.5 py-2 font-normal">运行时</th>
                  <th className="px-2.5 py-2 font-normal">状态</th>
                  <th className="px-2.5 py-2 font-normal">镜像</th>
                  <th className="px-2.5 py-2 font-normal">CPU%</th>
                  <th className="px-2.5 py-2 font-normal">内存</th>
                  <th className="px-2.5 py-2 font-normal">操作</th>
                </tr>
              </thead>
              <tbody>
                {filteredInstances.map((inst) => (
                  <InstanceRow
                    key={`${inst.engine}:${inst.id}`}
                    instance={inst}
                    offline={offline}
                    pendingOp={pendingOp}
                    onControl={runControl}
                    onOpenLogs={openLogs}
                  />
                ))}
              </tbody>
            </table>
          </div>
        )}

        {list && !allUnavailable && instances.length > 0 && (
          <p className="mt-2 text-[10px] text-zinc-600">
            控制动作仅支持 start / stop / restart（rm / destroy / exec 等一律被后端拒绝）；
            日志拉取仅 docker / podman 引擎可用。
          </p>
        )}
      </section>

      {/* ================= 日志抽屉 ================= */}
      {logTarget && (
        <LogsDrawer
          target={logTarget}
          tail={tail}
          result={logResult}
          loading={logsLoading}
          offline={offline}
          onChangeTail={changeTail}
          onRefresh={() => void fetchLogs(logTarget, tail)}
          onClose={closeLogs}
        />
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// 子组件
// ---------------------------------------------------------------------------

function InstanceRow({
  instance,
  offline,
  pendingOp,
  onControl,
  onOpenLogs,
}: {
  instance: RuntimeInstance;
  offline: boolean;
  pendingOp: { id: string; op: RuntimeOp } | null;
  onControl: (instance: RuntimeInstance, op: RuntimeOp) => void;
  onOpenLogs: (instance: RuntimeInstance) => void;
}) {
  const state = runtimeInstanceState(instance.status);
  const memPct = runtimeMemUsagePct(instance.mem_used_mb, instance.mem_limit_mb);
  const memTone = runtimeMemPctTone(memPct);
  const pending = pendingOp?.id === `${instance.engine}:${instance.id}` ? pendingOp.op : null;
  const controls: RuntimeOp[] = ["start", "stop", "restart"];

  return (
    <tr className="border-b border-zinc-800/60 text-zinc-300 last:border-b-0 hover:bg-zinc-900/70">
      <td className="max-w-[10rem] truncate px-2.5 py-1.5 font-medium text-zinc-100" title={instance.name}>
        {instance.name || "—"}
      </td>
      <td className="max-w-[9rem] truncate px-2.5 py-1.5 font-mono text-zinc-400" title={instance.id}>
        {instance.id}
      </td>
      <td className="px-2.5 py-1.5">
        <span className="rounded border border-zinc-700 bg-zinc-800/70 px-1.5 py-[2px] font-mono text-[10px] uppercase text-zinc-300">
          {instance.engine}
        </span>
      </td>
      <td className="px-2.5 py-1.5" title={instance.status}>
        <span className={clsx("inline-flex items-center gap-1 rounded border px-1.5 py-[2px] text-[10px] font-medium", runtimeInstanceStateTone(state))}>
          {state === "running" && <Play className="h-2.5 w-2.5" />}
          {state === "stopped" && <CircleStop className="h-2.5 w-2.5" />}
          {state === "other" && <CirclePause className="h-2.5 w-2.5" />}
          {runtimeInstanceStateText(state)}
        </span>
        {state === "other" && (
          <span className="ml-1 font-mono text-[10px] text-zinc-500" title="引擎原始状态串">
            {instance.status}
          </span>
        )}
      </td>
      <td className="max-w-[12rem] truncate px-2.5 py-1.5 font-mono text-zinc-400" title={instance.image}>
        {instance.image || "—"}
      </td>
      <td className="px-2.5 py-1.5 tabular-nums">
        {Number.isFinite(instance.cpu_pct) ? `${instance.cpu_pct.toFixed(1)}%` : "—"}
      </td>
      <td className="px-2.5 py-1.5">
        <div className={clsx("tabular-nums", memTone === "bad" && "text-red-300", memTone === "warn" && "text-amber-300")}>
          {formatRuntimeMem(instance.mem_used_mb, instance.mem_limit_mb)}
        </div>
        {memPct !== null && (
          <div className="mt-0.5 h-1 w-20 overflow-hidden rounded bg-zinc-800" title={`内存占比 ${memPct.toFixed(1)}%`}>
            <div
              className={clsx("h-full rounded", memTone === "bad" ? "bg-red-500/70" : memTone === "warn" ? "bg-amber-500/70" : "bg-emerald-500/60")}
              style={{ width: `${memPct}%` }}
            />
          </div>
        )}
      </td>
      <td className="px-2.5 py-1.5">
        <div className="flex flex-wrap items-center gap-1">
          {controls.map((op) => {
            const hint = runtimeControlHint(instance, op);
            const isPending = pending === op;
            return (
              <button
                key={op}
                type="button"
                disabled={offline || pending !== null || hint !== null}
                onClick={() => onControl(instance, op)}
                title={hint ?? `${OP_LABELS[op]}该实例${op !== "start" ? "（需二次确认）" : ""}`}
                className={clsx(
                  "bp-btn inline-flex items-center gap-1 rounded border px-1.5 py-0.5 text-[10px] transition-colors disabled:cursor-not-allowed disabled:opacity-35",
                  op === "start"
                    ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-300 enabled:hover:bg-emerald-500/20"
                    : op === "restart"
                      ? "border-amber-500/35 bg-amber-500/10 text-amber-300 enabled:hover:bg-amber-500/20"
                      : "border-rose-500/35 bg-rose-500/10 text-rose-300 enabled:hover:bg-rose-500/20"
                )}
              >
                {isPending ? (
                  <Loader2 className="h-2.5 w-2.5 animate-spin" />
                ) : op === "start" ? (
                  <Play className="h-2.5 w-2.5" />
                ) : op === "stop" ? (
                  <CircleStop className="h-2.5 w-2.5" />
                ) : (
                  <RotateCcw className="h-2.5 w-2.5" />
                )}
                {OP_LABELS[op]}
              </button>
            );
          })}
          <button
            type="button"
            disabled={offline || !runtimeEngineSupportsLogs(instance.engine)}
            onClick={() => onOpenLogs(instance)}
            title={
              runtimeEngineSupportsLogs(instance.engine)
                ? "查看容器日志（仅末尾 tail 行，只读）"
                : `${instance.engine} 引擎不支持日志拉取（仅 docker/podman）`
            }
            className="bp-btn inline-flex items-center gap-1 rounded border border-sky-500/35 bg-sky-500/10 px-1.5 py-0.5 text-[10px] text-sky-300 transition-colors enabled:hover:bg-sky-500/20 disabled:cursor-not-allowed disabled:opacity-35"
          >
            <FileText className="h-2.5 w-2.5" />
            日志
          </button>
        </div>
      </td>
    </tr>
  );
}

function LogsDrawer({
  target,
  tail,
  result,
  loading,
  offline,
  onChangeTail,
  onRefresh,
  onClose,
}: {
  target: LogTarget;
  tail: number;
  result: RuntimeLogsResult | null;
  loading: boolean;
  offline: boolean;
  onChangeTail: (n: number) => void;
  onRefresh: () => void;
  onClose: () => void;
}) {
  return (
    <div className="fixed inset-0 z-50 flex justify-end bg-black/60" onClick={onClose}>
      <div
        className="flex h-full w-full max-w-2xl flex-col border-l border-zinc-800 bg-zinc-950 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        {/* 抽屉头 */}
        <div className="flex items-center justify-between gap-2 border-b border-zinc-800 px-4 py-3">
          <div className="flex min-w-0 items-center gap-2">
            <Container className="h-4 w-4 shrink-0 text-sky-400" />
            <span className="truncate text-sm font-semibold text-zinc-100" title={target.name}>
              {target.name || target.container}
            </span>
            <span className="rounded border border-zinc-700 bg-zinc-900 px-1.5 py-[2px] font-mono text-[10px] uppercase text-zinc-400">
              {target.engine}
            </span>
            <span className="truncate font-mono text-[10px] text-zinc-500" title={target.container}>
              {target.container}
            </span>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="bp-btn rounded-lg border border-zinc-800 bg-zinc-900 p-1.5 text-zinc-400 hover:text-zinc-100"
            title="关闭日志抽屉"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>

        {/* tail 档位 + 刷新 */}
        <div className="flex flex-wrap items-center gap-1.5 border-b border-zinc-800 px-4 py-2">
          <span className="text-[11px] text-zinc-500">tail 行数：</span>
          {RUNTIME_TAIL_OPTIONS.map((n) => (
            <button
              key={n}
              type="button"
              disabled={loading || offline}
              onClick={() => onChangeTail(n)}
              className={clsx(
                "bp-btn rounded border px-2 py-0.5 text-[11px] tabular-nums transition-colors disabled:opacity-40",
                tail === n
                  ? "border-blue-500/50 bg-blue-500/15 text-blue-200"
                  : "border-zinc-800 bg-zinc-900 text-zinc-400 hover:text-zinc-200"
              )}
            >
              {n}
            </button>
          ))}
          <button
            type="button"
            disabled={loading || offline}
            onClick={onRefresh}
            className="bp-btn ml-auto inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-900 px-2.5 py-1 text-xs text-zinc-300 hover:border-zinc-700 disabled:opacity-40"
          >
            <RefreshCw className={clsx("h-3 w-3", loading && "animate-spin")} />
            {loading ? "拉取中..." : "刷新"}
          </button>
        </div>

        {result?.truncated && (
          <div className="border-b border-amber-500/25 bg-amber-500/10 px-4 py-1.5 text-[11px] text-amber-300">
            日志已截断（仅展示末尾 {result.tail} 行，完整日志请在节点本机查看）
          </div>
        )}

        {/* 日志正文 */}
        <div className="flex-1 overflow-auto p-4">
          {offline ? (
            <div className="px-4 py-8 text-center text-xs text-zinc-500">节点离线，无法拉取容器日志</div>
          ) : loading && !result ? (
            <div className="flex items-center justify-center gap-2 py-8 text-xs text-zinc-400">
              <Loader2 className="h-4 w-4 animate-spin text-sky-400" />
              正在拉取日志...
            </div>
          ) : !result ? (
            <div className="px-4 py-8 text-center text-xs text-zinc-500">暂无日志数据</div>
          ) : result.logs.trim() === "" ? (
            <div className="px-4 py-8 text-center text-xs text-zinc-500">该容器/实例末尾 {result.tail} 行无日志输出</div>
          ) : (
            <pre className="whitespace-pre-wrap break-all font-mono text-[11px] leading-relaxed text-zinc-300">
              {result.logs}
            </pre>
          )}
        </div>
      </div>
    </div>
  );
}