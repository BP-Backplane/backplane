import { useEffect, useState } from "react";
import clsx from "clsx";
import { Activity, Power } from "lucide-react";
import type { BmcOperationInspect } from "../types/backplane";
import {
  BMC_VERIFICATION_STATUS_META,
  fetchBmcOperation,
  formatElapsedMs,
  normalizeVerificationStatus,
} from "../utils/bmcProbe";

const TERMINAL_STATUSES: ReadonlySet<string> = new Set([
  "timed_out",
  "indeterminate",
  "waiting_agent",
]);

const POLL_INTERVAL_MS = 2000;

/**
 * 判定是否应停止轮询：终态即停；verified 是物理电源迁移的终态，但 cycle 操作
 * 在 verified 且 agent_recovery == 'waiting' 时后端仍在追踪受控主机恢复证据，
 * 前端必须继续轮询直到恢复状态收敛（recovered/unavailable）。
 */
export function shouldStopPolling(op: BmcOperationInspect): boolean {
  if (TERMINAL_STATUSES.has(op.verification_status)) return true;
  if (op.verification_status === "verified") {
    return op.agent_recovery !== "waiting";
  }
  return false;
}

/** 把 unix 秒格式化为本地时间 HH:MM:SS（0 返回空串）。 */
export function formatObservedAt(unixSeconds: number): string {
  if (!Number.isFinite(unixSeconds) || unixSeconds <= 0) return "";
  const d = new Date(unixSeconds * 1000);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

/**
 * BMC 电源操作验证实时追踪器：轮询 GET /api/v1/bmc/operations/{id} 直到终态。
 * 展示请求的操作、ResetType、代理节点、最近新鲜电源观测、耗时、受控主机恢复状态与最终状态。
 * 仅派发成功（verifying）时显示「已派发，正在验证电源状态...」，绝不显示「已验证」。
 *
 * 轮询为串行链式：上一次请求完成（或失败）后才调度下一次，绝不并发/乱序；
 * 到达终态或操作已不存在（404 → null）时停止轮询。
 */
export function BmcPowerOperationProgress({ operationId }: { operationId: string }) {
  const [inspect, setInspect] = useState<BmcOperationInspect | null>(null);

  useEffect(() => {
    let disposed = false;
    let timer: number | null = null;
    let inFlight = false;
    const load = async () => {
      if (disposed || inFlight) return;
      inFlight = true;
      try {
        const op = await fetchBmcOperation(operationId);
        if (disposed) return;
        setInspect(op);
        if (op === null) return; // 操作已清理/不存在：停止轮询
        if (shouldStopPolling(op)) return; // 终态（或 verified 且恢复追踪已收敛）：停止轮询
      } catch {
        // 网络抖动忽略，下一轮重试
      } finally {
        inFlight = false;
      }
      if (!disposed) {
        timer = window.setTimeout(() => void load(), POLL_INTERVAL_MS);
      }
    };
    void load();
    return () => {
      disposed = true;
      if (timer !== null) window.clearTimeout(timer);
    };
  }, [operationId]);

  if (!inspect) return null;
  const status = normalizeVerificationStatus(inspect.verification_status);
  const meta = BMC_VERIFICATION_STATUS_META[status];
  const observedAt = formatObservedAt(inspect.last_observed_at_unix ?? 0);

  return (
    <div className="rounded-lg border border-zinc-800 bg-zinc-950/70 p-3 text-xs" data-testid="bmc-power-progress">
      <div className="flex items-center justify-between gap-2">
        <span className="font-medium text-zinc-300">电源操作验证</span>
        <span className={clsx("rounded border px-1.5 py-0.5 text-[13px]", meta.badge)} data-testid="bmc-power-status">
          {meta.label}
        </span>
      </div>
      <div className="mt-2 grid grid-cols-2 gap-x-3 gap-y-1 text-zinc-400">
        <div>
          操作：<span className="font-mono text-zinc-200">{inspect.operation}</span>
        </div>
        <div>
          ResetType：<span className="font-mono text-zinc-200">{inspect.reset_type || "-"}</span>
        </div>
        <div>
          代理节点：<span className="font-mono text-zinc-200">{inspect.via_node || "-"}</span>
        </div>
        <div>
          耗时：<span className="font-mono text-zinc-200">{formatElapsedMs(inspect.elapsed_ms)}</span>
        </div>
        <div>
          最近电源观测：
          <span className="font-mono text-zinc-200">
            {inspect.last_power_state ? inspect.last_power_state : "-"}
            {observedAt ? `（${observedAt}）` : ""}
          </span>
        </div>
        <div>
          主机恢复：
          <span className="font-mono text-zinc-200">{inspect.agent_recovery || "-"}</span>
        </div>
      </div>
      {status === "verified" && (
        <div className="mt-2 flex items-center gap-1 text-emerald-300">
          <Power className="h-3.5 w-3.5" />
          电源状态已验证
        </div>
      )}
      {(status === "timed_out" || status === "indeterminate") && (
        <div className="mt-2 flex items-center gap-1 text-rose-300">
          <Activity className="h-3.5 w-3.5" />
          {meta.label}
        </div>
      )}
      {inspect.dispatch_error && (
        <div className="mt-1 text-rose-300">派发错误：{inspect.dispatch_error}</div>
      )}
    </div>
  );
}