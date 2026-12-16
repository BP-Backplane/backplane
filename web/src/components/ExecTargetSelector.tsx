import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import { RefreshCw } from "lucide-react";
import type { ExecTarget, ExecTargetType } from "../types/backplane";
import { CustomSelect, type SelectOption } from "./CustomSelect";

export function targetKey(type: ExecTargetType, id: string): string {
  return type === "host" ? "host:" : `${type}:${id}`;
}

export function parseTargetKey(key: string): { type: ExecTargetType; id: string } {
  const idx = key.indexOf(":");
  if (idx < 0) return { type: "host", id: "" };
  const t = key.slice(0, idx) as ExecTargetType;
  const id = key.slice(idx + 1);
  if (t !== "lxc" && t !== "docker") return { type: "host", id: "" };
  return { type: t, id };
}

export function useExecTargets(nodeId: string, online: boolean) {
  const [targets, setTargets] = useState<ExecTarget[]>([
    { type: "host", id: "host", name: "宿主机", engine: "host", status: "running", default: true },
  ]);
  const [loading, setLoading] = useState(false);
  // 竞态防护：每次刷新递增序号并持有独立 AbortController；
  // 切换节点或卸载时中止旧请求，旧节点的响应按序号作废。
  const reqSeqRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);

  const refreshTargets = useCallback(async () => {
    if (!online) return;
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    const seq = ++reqSeqRef.current;
    setLoading(true);
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(nodeId)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ action: "exec_targets_list" }),
        signal: controller.signal,
      });
      const data = await res.json();
      if (seq !== reqSeqRef.current) return; // 过期响应：节点已切换
      const list = data?.data?.targets as ExecTarget[] | undefined;
      if (res.ok && data?.ok && Array.isArray(list) && list.length > 0) {
        setTargets(list);
      }
    } catch {
      // keep existing target list on transient error / abort
    } finally {
      if (seq === reqSeqRef.current) setLoading(false);
    }
  }, [nodeId, online]);

  useEffect(() => {
    void refreshTargets();
    return () => {
      // 节点切换/卸载：中止在途请求并作废其响应
      abortRef.current?.abort();
      reqSeqRef.current += 1;
    };
  }, [refreshTargets]);

  return { targets, loading, refreshTargets };
}

export function ExecTargetSelector({
  targets,
  valueKey,
  onChange,
  onRefresh,
  loading,
  onlyRunning = false,
  className,
}: {
  targets: ExecTarget[];
  valueKey: string;
  onChange: (target: { type: ExecTargetType; id: string; label: string }) => void;
  onRefresh: () => void;
  loading?: boolean;
  onlyRunning?: boolean;
  className?: string;
}) {
  const filtered = useMemo(
    () =>
      targets.filter((t) => {
        if (t.type === "host") return true;
        if (!onlyRunning) return true;
        return t.status.toLowerCase() === "running";
      }),
    [targets, onlyRunning]
  );

  const options: SelectOption[] = useMemo(
    () =>
      filtered.map((t) => {
        const key = targetKey(t.type, t.id);
        if (t.type === "host") {
          return {
            value: key,
            label: `宿主机 (${t.name})`,
            sublabel: t.os || "host",
          };
        }
        const tag = t.engine === "pve-lxc" ? `LXC #${t.id}` : t.engine.toUpperCase();
        const extra = [tag, t.status, t.ip].filter(Boolean).join(" · ");
        return {
          value: key,
          label: t.name || t.id,
          sublabel: extra,
        };
      }),
    [filtered]
  );

  return (
    <div className={clsx("flex items-center gap-1.5", className)}>
      <CustomSelect
        value={valueKey}
        onChange={(nextKey) => {
          const parsed = parseTargetKey(nextKey);
          const matched = targets.find((t) => targetKey(t.type, t.id) === nextKey);
          onChange({
            type: parsed.type,
            id: parsed.id,
            label: matched ? (matched.type === "host" ? "宿主机" : matched.name || matched.id) : "宿主机",
          });
        }}
        options={options}
        className="min-w-[210px] max-w-[320px]"
        ariaLabel="切换执行目标（宿主机 / LXC / Docker）"
      />
      <button
        type="button"
        onClick={onRefresh}
        disabled={loading}
        title="刷新本机 LXC / Docker 容器列表"
        aria-label="刷新本机 LXC / Docker 容器列表"
        aria-busy={loading || undefined}
        className="bp-btn inline-flex h-8 w-8 items-center justify-center rounded-lg border border-zinc-800 bg-zinc-950 text-zinc-400 hover:border-zinc-700 hover:text-zinc-200 disabled:opacity-40"
      >
        <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
      </button>
    </div>
  );
}
