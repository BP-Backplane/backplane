import { useState } from "react";
import { Loader2, Trash2, X } from "lucide-react";
import { toast } from "sonner";
import type { NodeMeta, NodeRecord } from "../../types/backplane";

// ===========================================================================
// 节点 meta（分组 / 标签 / 备注）编辑弹窗
// PUT /api/v1/nodes/{id}/meta，body 为 NodeMeta（alias/group/tags/notes），
// 返回 { ok: true, node: NodeRecord }；成功后用服务端回传 node 乐观更新本地列表。
// ===========================================================================

export function NodeMetaEditModal({
  node,
  knownGroups,
  onClose,
  onSaved,
}: {
  node: NodeRecord;
  knownGroups: string[];
  onClose: () => void;
  onSaved: (updated: NodeRecord) => void;
}) {
  const [alias, setAlias] = useState(node.meta?.alias ?? "");
  const [group, setGroup] = useState(node.meta?.group ?? "");
  const [tags, setTags] = useState<string[]>(node.meta?.tags ?? []);
  const [tagInput, setTagInput] = useState("");
  const [notes, setNotes] = useState(node.meta?.notes ?? "");
  const [saving, setSaving] = useState(false);

  const addTag = (raw: string) => {
    const value = raw.trim();
    if (!value) return;
    setTags((prev) => (prev.includes(value) ? prev : [...prev, value]));
  };
  const removeTag = (tag: string) => {
    setTags((prev) => prev.filter((t) => t !== tag));
  };

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (saving) return;
    // 标签输入框内残留文本：提交前先收进 tags
    const pendingTag = tagInput.trim();
    const finalTags = pendingTag && !tags.includes(pendingTag) ? [...tags, pendingTag] : tags;
    const trimmedAlias = alias.trim();
    const trimmedGroup = group.trim();
    const trimmedNotes = notes.trim();
    const body: NodeMeta = {
      // 空字符串字段一律不下发（undefined 经 JSON.stringify 后缺失，由后端按语义处理：
      // 清空 alias/group/notes 时后端按空字符串覆盖，清空 tags 传空数组 []）
      ...(trimmedAlias ? { alias: trimmedAlias } : {}),
      ...(trimmedGroup ? { group: trimmedGroup } : {}),
      tags: finalTags,
      ...(trimmedNotes ? { notes: trimmedNotes } : {}),
    };
    setSaving(true);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/meta`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      const json = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        toast.error(json.error || `保存节点信息失败 (HTTP ${resp.status})`);
        return;
      }
      const updated = json.node as NodeRecord | undefined;
      if (updated) {
        onSaved(updated);
      } else {
        toast.error("保存响应缺少 node 字段");
      }
    } catch (err) {
      toast.error(`保存节点信息异常: ${String(err)}`);
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <form
        onSubmit={(e) => void submit(e)}
        className="max-h-[90vh] w-full max-w-md overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
      >
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-zinc-100">
            节点信息：{node.meta?.alias?.trim() || node.host.hostname || node.id}
          </h3>
          <button type="button" onClick={onClose} className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200">
            <X className="h-4 w-4" />
          </button>
        </div>
        <p className="mt-1 text-xs text-zinc-500">分组 / 标签 / 备注仅存 Master，用于集群组织与筛选</p>

        <div className="mt-4 space-y-3">
          <div className="grid grid-cols-2 gap-2.5">
            <div>
              <label className="mb-1 block text-xs text-zinc-400">别名</label>
              <input
                type="text"
                value={alias}
                onChange={(e) => setAlias(e.target.value)}
                placeholder="如 生产环境主节点"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
            </div>
            <div>
              <label className="mb-1 block text-xs text-zinc-400">分组</label>
              <input
                type="text"
                list="bp-known-groups"
                value={group}
                onChange={(e) => setGroup(e.target.value)}
                placeholder="如 华东机房"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
              <datalist id="bp-known-groups">
                {knownGroups.map((g) => (
                  <option key={g} value={g} />
                ))}
              </datalist>
            </div>
          </div>

          <div>
            <label className="mb-1 block text-xs text-zinc-400">标签（回车或逗号添加，点 × 删除）</label>
            <div className="rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-2 focus-within:border-sky-500/50">
              {tags.length > 0 && (
                <div className="mb-1.5 flex flex-wrap items-center gap-1.5">
                  {tags.map((tag) => (
                    <span
                      key={tag}
                      className="inline-flex items-center gap-1 rounded-full border border-zinc-700/80 bg-zinc-800/70 px-2 py-0.5 text-[11px] text-zinc-200"
                    >
                      {tag}
                      <button
                        type="button"
                        onClick={() => removeTag(tag)}
                        aria-label={`删除标签 ${tag}`}
                        className="text-zinc-500 hover:text-rose-400"
                      >
                        <X className="h-3 w-3" />
                      </button>
                    </span>
                  ))}
                </div>
              )}
              <input
                type="text"
                value={tagInput}
                onChange={(e) => {
                  const v = e.target.value;
                  // 逗号 / 中文逗号直接切分添加
                  if (/[,，]$/.test(v)) {
                    addTag(v.slice(0, -1));
                    setTagInput("");
                  } else {
                    setTagInput(v);
                  }
                }}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    addTag(tagInput);
                    setTagInput("");
                  } else if (e.key === "Backspace" && tagInput === "" && tags.length > 0) {
                    removeTag(tags[tags.length - 1]);
                  }
                }}
                onBlur={() => {
                  if (tagInput.trim()) addTag(tagInput);
                  setTagInput("");
                }}
                placeholder="回车或逗号分隔多个标签"
                className="w-full bg-transparent text-xs text-zinc-100 outline-none placeholder:text-zinc-600"
              />
            </div>
          </div>

          <div>
            <label className="mb-1 block text-xs text-zinc-400">备注</label>
            <textarea
              value={notes}
              onChange={(e) => setNotes(e.target.value)}
              rows={3}
              placeholder="如 2024-03 批次，双路 EPYC"
              className="w-full resize-y rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
          </div>
        </div>

        <div className="mt-5 flex justify-end gap-2">
          <button type="button" onClick={onClose} className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800">
            取消
          </button>
          <button type="submit" disabled={saving} className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50">
            {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            保存
          </button>
        </div>
      </form>
    </div>
  );
}

// 节点删除二次确认弹窗（支持在线节点自动远程卸载 bp-agent 程序/服务，可选是否保留数据；兼容离线节点移除）
export function NodeDeleteConfirmModal({
  node,
  onClose,
  onDeleted,
}: {
  node: NodeRecord;
  onClose: () => void;
  onDeleted: (nodeId: string, customToast?: string) => void;
}) {
  const isOnline = node.status === "online";
  const [deleting, setDeleting] = useState(false);
  const [keepData, setKeepData] = useState(true);
  const [confirmText, setConfirmText] = useState("");
  const [uninstallFailedMsg, setUninstallFailedMsg] = useState<string | null>(null);
  const nodeLabel = node.meta?.alias?.trim() || node.host.hostname || node.id;
  // 需手动输入节点名确认，防止误点删除
  const canConfirm = confirmText.trim() === nodeLabel && !deleting;

  const submit = async (force = false) => {
    if (!canConfirm) return;
    setDeleting(true);
    if (!force) {
      setUninstallFailedMsg(null);
    }
    try {
      const params = new URLSearchParams({
        uninstall_agent: "1",
        keep_data: keepData ? "1" : "0",
      });
      if (force) {
        params.set("force", "1");
      }
      const resp = await fetch(`/api/v1/nodes/${encodeURIComponent(node.id)}?${params.toString()}`, {
        method: "DELETE",
      });
      const json = (await resp.json().catch(() => ({}))) as {
        error?: string;
        uninstall_failed?: boolean;
        agent_uninstalled?: boolean;
      };
      if (!resp.ok) {
        if (json.uninstall_failed) {
          setUninstallFailedMsg(json.error || "远端 bp-agent 自动卸载失败");
          return;
        }
        toast.error(json.error || `删除失败 (HTTP ${resp.status})`);
        return;
      }
      let msg = `节点 ${nodeLabel} 已删除`;
      if (json.agent_uninstalled) {
        msg = keepData
          ? `已卸载 ${nodeLabel} 上的 bp-agent 服务与程序（数据目录已保留）并注销节点`
          : `已彻底卸载 ${nodeLabel} 上的 bp-agent 服务、程序及数据并注销节点`;
      } else if (force) {
        msg = `已强制从 Master 移除节点 ${nodeLabel} 的注册记录`;
      }
      onDeleted(node.id, msg);
    } catch (err) {
      toast.error(`删除异常: ${String(err)}`);
    } finally {
      setDeleting(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="w-full max-w-md rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-2 text-sm font-semibold text-rose-300">
            <Trash2 className="h-4 w-4" />
            <span>{isOnline ? "删除主机并卸载 bp-agent" : "删除离线节点"}</span>
          </div>
          <button
            type="button"
            onClick={onClose}
            disabled={deleting}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200 disabled:opacity-40"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <p className="mt-2 text-xs leading-relaxed text-zinc-300">
          确定删除主机 <span className="font-semibold text-zinc-100">{nodeLabel}</span> ？
          {isOnline
            ? "删除时将自动停止并移除该主机上的 bp-agent 服务与可执行程序，并从 Master 中删除其注册记录与监控历史。"
            : "该节点当前处于离线状态，无法远程卸载 bp-agent；删除操作将直接清除 Master 中保存的节点注册与历史记录。"}
        </p>

        {isOnline && (
          <div className="mt-3 space-y-2 rounded-xl border border-zinc-800 bg-zinc-950/70 p-3">
            <div className="text-[11px] font-medium text-zinc-400">目标主机数据目录清理选项</div>
            <label className="flex cursor-pointer items-start gap-2 rounded-lg border border-zinc-800/80 bg-zinc-900/60 px-2.5 py-2 text-xs hover:border-zinc-700">
              <input
                type="radio"
                name="keep-data-option"
                checked={keepData}
                onChange={() => setKeepData(true)}
                className="mt-0.5 accent-sky-500"
              />
              <div>
                <div className="font-medium text-zinc-200">仅删除服务和程序（保留数据目录）</div>
                <div className="text-[11px] text-zinc-500">移除 bp-agent 服务、二进制与节点凭证，保留数据目录</div>
              </div>
            </label>
            <label className="flex cursor-pointer items-start gap-2 rounded-lg border border-zinc-800/80 bg-zinc-900/60 px-2.5 py-2 text-xs hover:border-zinc-700">
              <input
                type="radio"
                name="keep-data-option"
                checked={!keepData}
                onChange={() => setKeepData(false)}
                className="mt-0.5 accent-rose-500"
              />
              <div>
                <div className="font-medium text-zinc-200">彻底删除服务、程序与数据</div>
                <div className="text-[11px] text-zinc-500">同时清空目标主机上的 bp-agent 状态数据目录（不可恢复）</div>
              </div>
            </label>
          </div>
        )}

        {uninstallFailedMsg && (
          <div className="mt-3 rounded-lg border border-rose-500/40 bg-rose-500/10 p-2.5 text-xs text-rose-200">
            <div className="font-medium">远端自动卸载失败</div>
            <p className="mt-1 text-[11px] text-rose-300/90">{uninstallFailedMsg}</p>
          </div>
        )}

        <div className="mt-3">
          <label className="mb-1 block text-xs text-zinc-400">
            请输入节点名 <span className="font-mono text-zinc-200">{nodeLabel}</span> 确认
          </label>
          <input
            type="text"
            value={confirmText}
            onChange={(e) => setConfirmText(e.target.value)}
            placeholder={nodeLabel}
            autoFocus
            className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-rose-500/50"
          />
        </div>
        <div className="mt-5 flex flex-wrap justify-end gap-2">
          <button
            type="button"
            onClick={onClose}
            disabled={deleting}
            className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800 disabled:opacity-40"
          >
            取消
          </button>
          {uninstallFailedMsg && (
            <button
              type="button"
              disabled={!canConfirm}
              onClick={() => void submit(true)}
              className="inline-flex items-center gap-1.5 rounded-lg border border-amber-500/40 bg-amber-500/15 px-3 py-1.5 text-xs font-medium text-amber-200 hover:bg-amber-500/25 disabled:opacity-40"
            >
              {deleting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              仅强制删除 Master 记录
            </button>
          )}
          <button
            type="button"
            disabled={!canConfirm}
            onClick={() => void submit(false)}
            className="inline-flex items-center gap-1.5 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-40"
          >
            {deleting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            {isOnline ? "卸载并删除" : "删除节点"}
          </button>
        </div>
      </div>
    </div>
  );
}
