import { useMemo, useState } from "react";
import clsx from "clsx";
import { Pencil, Search, StickyNote, Trash2 } from "lucide-react";
import type { NodeRecord } from "../../types/backplane";
import { CustomSelect } from "../CustomSelect";
import { NodeDeleteConfirmModal, NodeMetaEditModal } from "../overview/NodeModals";

const UNGROUPED = "__ungrouped__";

interface NodeManagementSectionProps {
  nodes: NodeRecord[];
  onNodeMetaSaved?: (updated: NodeRecord) => void;
  onNodeDeleted?: (nodeId: string, customToast?: string) => void;
}

export function NodeManagementSection({
  nodes,
  onNodeMetaSaved,
  onNodeDeleted,
}: NodeManagementSectionProps) {
  const [query, setQuery] = useState("");
  const [groupFilter, setGroupFilter] = useState("");
  const [metaEditNode, setMetaEditNode] = useState<NodeRecord | null>(null);
  const [deleteConfirmNode, setDeleteConfirmNode] = useState<NodeRecord | null>(null);

  const allGroups = useMemo(
    () =>
      Array.from(
        new Set(nodes.map((n) => n.meta?.group).filter((g): g is string => Boolean(g && g.trim())))
      ).sort((a, b) => a.localeCompare(b)),
    [nodes]
  );

  const sortedNodes = useMemo(() => {
    const q = query.trim().toLowerCase();
    return [...nodes]
      .filter((n) => {
        if (groupFilter) {
          const g = n.meta?.group?.trim() ?? "";
          if (groupFilter === UNGROUPED) {
            if (g) return false;
          } else if (g !== groupFilter) {
            return false;
          }
        }
        if (!q) return true;
        const haystack = [
          n.id,
          n.host.hostname,
          n.meta?.alias,
          n.meta?.group,
          ...(n.meta?.tags ?? []),
          n.meta?.notes,
          ...(n.host.primary_ips ?? []),
          ...(n.host.tunnel_ips ?? []),
          n.host.os_pretty,
          n.host.os,
        ]
          .filter(Boolean)
          .join(" ")
          .toLowerCase();
        return haystack.includes(q);
      })
      .sort((a, b) => {
        if (a.status !== b.status) return a.status === "online" ? -1 : 1;
        const la = a.meta?.alias?.trim() || a.host.hostname || a.id;
        const lb = b.meta?.alias?.trim() || b.host.hostname || b.id;
        return la.localeCompare(lb, undefined, { numeric: true });
      });
  }, [nodes, query, groupFilter]);

  const onlineCount = nodes.filter((n) => n.status === "online").length;

  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4 sm:p-5">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-zinc-800/80 pb-3">
        <div>
          <h3 className="text-sm font-semibold text-zinc-100">节点管理</h3>
          <p className="mt-0.5 text-xs text-zinc-400">
            编辑主机分组/标签/备注，或删除主机并自动卸载远端 bp-agent 服务与程序（当前共 {nodes.length} 台，在线 {onlineCount} 台）
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div className="relative">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
            <input
              type="text"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="搜索主机名 / 别名 / IP / ID..."
              className="w-56 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pl-8 pr-2.5 text-xs text-zinc-100 outline-none placeholder:text-zinc-600 focus:border-zinc-600"
            />
          </div>

          <CustomSelect
            value={groupFilter}
            onChange={(v: string) => setGroupFilter(v)}
            ariaLabel="按分组筛选节点"
            className="w-40"
            options={[
              { value: "", label: "全部分组" },
              { value: UNGROUPED, label: "未分组" },
              ...allGroups.map((g) => ({ value: g, label: `分组：${g}` })),
            ]}
          />
        </div>
      </div>

      {sortedNodes.length === 0 ? (
        <div className="mt-4 rounded-lg border border-zinc-800/80 bg-zinc-950/60 px-4 py-10 text-center text-xs text-zinc-500">
          {nodes.length === 0 ? "暂无已注册节点" : "当前筛选条件下没有匹配的节点"}
        </div>
      ) : (
        <div className="mt-4 overflow-x-auto rounded-xl border border-zinc-800/80 bg-zinc-950/40">
          <table className="min-w-full divide-y divide-zinc-800/80 text-left text-xs">
            <thead>
              <tr className="bg-zinc-950/80 text-[11px] font-medium text-zinc-400">
                <th className="px-3.5 py-2.5">主机与节点 ID</th>
                <th className="px-3.5 py-2.5">状态</th>
                <th className="px-3.5 py-2.5">系统 / IP / Agent</th>
                <th className="px-3.5 py-2.5">分组 / 标签 / 备注</th>
                <th className="px-3.5 py-2.5 text-right">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/60">
              {sortedNodes.map((node) => {
                const isOnline = node.status === "online";
                const alias = node.meta?.alias?.trim();
                const hostname = node.host.hostname || node.id;
                const ipList = (node.host.primary_ips && node.host.primary_ips.length > 0
                  ? node.host.primary_ips
                  : node.host.tunnel_ips) ?? [];
                const tags = node.meta?.tags ?? [];
                const group = node.meta?.group?.trim();
                const notes = node.meta?.notes?.trim();

                return (
                  <tr key={node.id} className="hover:bg-zinc-900/50">
                    <td className="px-3.5 py-3 align-top">
                      <div className="flex items-center gap-2">
                        <span
                          className={clsx(
                            "h-2 w-2 shrink-0 rounded-full",
                            isOnline ? "bg-emerald-400" : "bg-zinc-600"
                          )}
                        />
                        <span className="font-medium text-zinc-100">
                          {alias ? `${alias} (${hostname})` : hostname}
                        </span>
                      </div>
                      <div className="mt-0.5 pl-4 font-mono text-[11px] text-zinc-500">{node.id}</div>
                    </td>

                    <td className="px-3.5 py-3 align-top whitespace-nowrap">
                      <span
                        className={clsx(
                          "inline-flex items-center rounded-md border px-2 py-0.5 text-[11px] font-medium tabular-nums",
                          isOnline
                            ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-300"
                            : "border-zinc-700 bg-zinc-800/60 text-zinc-400"
                        )}
                      >
                        {isOnline
                          ? node.last_heartbeat?.latency_ms && node.last_heartbeat.latency_ms > 0
                            ? `在线 · ${node.last_heartbeat.latency_ms.toFixed(1)} ms`
                            : "在线"
                          : "离线"}
                      </span>
                    </td>

                    <td className="px-3.5 py-3 align-top text-[11px] text-zinc-300">
                      <div className="truncate max-w-[260px]" title={node.host.os_pretty || node.host.os}>
                        {node.host.os_pretty || node.host.os} ({node.host.arch})
                      </div>
                      <div className="mt-0.5 flex flex-wrap items-center gap-2 font-mono text-zinc-400">
                        <span>{ipList.length > 0 ? ipList.slice(0, 2).join(", ") : "无 IP"}</span>
                        {node.agent_version && (
                          <span className="rounded bg-zinc-800 px-1.5 py-px text-[10px] text-zinc-300">
                            v{node.agent_version.replace(/^v/, "")}
                          </span>
                        )}
                      </div>
                    </td>

                    <td className="px-3.5 py-3 align-top">
                      <div className="flex flex-wrap items-center gap-1.5">
                        {group && (
                          <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 text-[10px] font-medium text-sky-300">
                            {group}
                          </span>
                        )}
                        {tags.map((tag) => (
                          <span
                            key={tag}
                            className="rounded-full border border-zinc-700/80 bg-zinc-800/70 px-1.5 py-px text-[10px] text-zinc-300"
                          >
                            {tag}
                          </span>
                        ))}
                        {notes && (
                          <span
                            className="inline-flex items-center gap-1 text-[11px] text-zinc-400"
                            title={notes}
                          >
                            <StickyNote className="h-3 w-3 text-amber-400" />
                            <span className="max-w-[160px] truncate">{notes}</span>
                          </span>
                        )}
                        {!group && tags.length === 0 && !notes && (
                          <span className="text-[11px] text-zinc-600">—</span>
                        )}
                      </div>
                    </td>

                    <td className="px-3.5 py-3 align-top whitespace-nowrap text-right">
                      <div className="inline-flex items-center gap-1.5">
                        <button
                          type="button"
                          onClick={() => setMetaEditNode(node)}
                          className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100"
                        >
                          <Pencil className="h-3 w-3" />
                          <span>编辑</span>
                        </button>
                        <button
                          type="button"
                          onClick={() => setDeleteConfirmNode(node)}
                          className="bp-btn inline-flex items-center gap-1 rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-1 text-xs text-rose-300 hover:bg-rose-500/20"
                        >
                          <Trash2 className="h-3 w-3" />
                          <span>删除</span>
                        </button>
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      {metaEditNode && (
        <NodeMetaEditModal
          node={metaEditNode}
          knownGroups={allGroups}
          onClose={() => setMetaEditNode(null)}
          onSaved={(updated) => {
            onNodeMetaSaved?.(updated);
            setMetaEditNode(null);
          }}
        />
      )}

      {deleteConfirmNode && (
        <NodeDeleteConfirmModal
          node={deleteConfirmNode}
          onClose={() => setDeleteConfirmNode(null)}
          onDeleted={(id, customToast) => {
            onNodeDeleted?.(id, customToast);
            setDeleteConfirmNode(null);
          }}
        />
      )}
    </section>
  );
}
