import { useEffect, useId, useMemo, useState } from "react";
import clsx from "clsx";
import { Loader2, Plus, ShieldAlert, ShieldCheck, Trash2, X } from "lucide-react";
import type {
  FileEntry,
  WindowsACE,
  WindowsACEInheritance,
  WindowsACERights,
  WindowsACEType,
  WindowsFileAttributes,
  WindowsFileSecurity,
} from "../types/backplane";

interface IdentityOption {
  id: number;
  name: string;
  sid?: string;
}

interface WindowsPermModalProps {
  entry: FileEntry;
  security: WindowsFileSecurity | null;
  loadingSecurity: boolean;
  loadError?: string;
  users: IdentityOption[];
  groups: IdentityOption[];
  busy: boolean;
  onClose: () => void;
  onSubmit: (payload: {
    owner?: string;
    inherit_acl?: boolean;
    attributes: WindowsFileAttributes;
    entries?: WindowsACE[];
    recursive: boolean;
  }) => void;
}

const RIGHTS_OPTIONS: Array<{ value: WindowsACERights; label: string }> = [
  { value: "full", label: "完全控制 (Full Control)" },
  { value: "modify", label: "修改 (Modify)" },
  { value: "read_exec", label: "读取和执行 (Read & Execute)" },
  { value: "read", label: "只读 (Read)" },
  { value: "write", label: "写入 (Write)" },
];

const INHERIT_SCOPE_OPTIONS: Array<{ value: WindowsACEInheritance; label: string }> = [
  { value: "subfolders_files", label: "此文件夹、子文件夹和文件" },
  { value: "subfolders", label: "此文件夹和子文件夹" },
  { value: "files", label: "此文件夹和文件" },
  { value: "this_only", label: "仅此文件夹" },
];

const DEFAULT_ATTRS: WindowsFileAttributes = {
  readonly: false,
  hidden: false,
  system: false,
  archive: false,
};

export function WindowsPermModal({
  entry,
  security,
  loadingSecurity,
  loadError,
  users,
  groups,
  busy,
  onClose,
  onSubmit,
}: WindowsPermModalProps) {
  const [owner, setOwner] = useState(entry.owner || "");
  const [inheritACL, setInheritACL] = useState(true);
  const [attrs, setAttrs] = useState<WindowsFileAttributes>(DEFAULT_ATTRS);
  const [explicitRules, setExplicitRules] = useState<WindowsACE[]>([]);
  const [inheritedRules, setInheritedRules] = useState<WindowsACE[]>([]);
  const [recursive, setRecursive] = useState(false);
  const [disablePromptOpen, setDisablePromptOpen] = useState(false);

  // Quick-add draft state
  const [newPrincipal, setNewPrincipal] = useState("");
  const [newType, setNewType] = useState<WindowsACEType>("allow");
  const [newRights, setNewRights] = useState<WindowsACERights>("read_exec");
  const [newScope, setNewScope] = useState<WindowsACEInheritance>(
    entry.is_dir ? "subfolders_files" : "this_only"
  );

  useEffect(() => {
    if (!security) return;
    setOwner(security.owner || entry.owner || "");
    setInheritACL(security.inherit_acl);
    setAttrs(security.attributes ?? DEFAULT_ATTRS);
    const list = security.entries ?? [];
    setExplicitRules(list.filter((r) => !r.inherited));
    setInheritedRules(list.filter((r) => r.inherited));
  }, [security, entry.owner]);

  const allIdentities = useMemo(() => {
    const merged: IdentityOption[] = [];
    const seen = new Set<string>();
    for (const item of [...groups, ...users]) {
      const k = item.name.toLowerCase();
      if (!k || seen.has(k)) continue;
      seen.add(k);
      merged.push(item);
    }
    return merged;
  }, [users, groups]);

  const addRule = () => {
    const principal = newPrincipal.trim();
    if (!principal) return;
    setExplicitRules((prev) => [
      ...prev,
      {
        principal,
        type: newType,
        rights: newRights,
        inherited: false,
        inheritance: entry.is_dir ? newScope : "this_only",
      },
    ]);
    setNewPrincipal("");
  };

  const updateExplicitRule = (index: number, patch: Partial<WindowsACE>) => {
    setExplicitRules((prev) => prev.map((r, i) => (i === index ? { ...r, ...patch } : r)));
  };

  const removeExplicitRule = (index: number) => {
    setExplicitRules((prev) => prev.filter((_, i) => i !== index));
  };

  const handleDisableInheritance = (convertToExplicit: boolean) => {
    if (convertToExplicit) {
      const converted: WindowsACE[] = inheritedRules.map((r) => ({
        ...r,
        inherited: false,
        inheritance: entry.is_dir ? r.inheritance || "subfolders_files" : "this_only",
      }));
      setExplicitRules((prev) => [...prev, ...converted]);
    }
    setInheritedRules([]);
    setInheritACL(false);
    setDisablePromptOpen(false);
  };

  const attrChips: Array<{ key: keyof WindowsFileAttributes; label: string; tag: string }> = [
    { key: "readonly", label: "只读", tag: "R" },
    { key: "hidden", label: "隐藏", tag: "H" },
    { key: "system", label: "系统", tag: "S" },
    { key: "archive", label: "存档", tag: "A" },
  ];

  const titleId = useId();

  // Escape 关闭弹窗；保存进行中（busy）时忽略，避免请求返回后状态错乱。
  useEffect(() => {
    if (busy) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [busy, onClose]);

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        className="max-h-[90vh] w-full max-w-2xl overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
      >
        {/* Header */}
        <div className="flex items-start justify-between gap-2">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <h3 id={titleId} className="text-sm font-semibold text-zinc-100">Windows NTFS 安全与属性</h3>
              <span className="rounded bg-sky-500/15 px-1.5 py-0.5 text-xs font-medium text-sky-300">
                {entry.is_dir ? "文件夹" : "文件"}
              </span>
            </div>
            <p className="mt-0.5 truncate font-mono text-[13px] text-zinc-400">{entry.path}</p>
          </div>
          <button
            type="button"
            disabled={busy}
            onClick={onClose}
            aria-label="关闭"
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {loadingSecurity ? (
          <div className="flex items-center justify-center gap-2 py-12 text-xs text-zinc-400">
            <Loader2 className="h-4 w-4 animate-spin text-sky-400" />
            <span>正在读取 NTFS 安全描述符 (DACL / Owner / 属性)...</span>
          </div>
        ) : loadError ? (
          <div className="mt-4 rounded-xl border border-rose-500/30 bg-rose-500/10 p-3 text-xs text-rose-300">
            {loadError}
          </div>
        ) : (
          <>
            {security?.read_only_volume && (
              <div className="mt-4 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-xs text-amber-200">
                当前卷（{security.filesystem || "只读介质 / ISO"}）为物理只读卷，仅可查看权限信息，无法修改 NTFS ACL、所有者或文件属性。
              </div>
            )}

            {security && !security.read_only_volume && security.supports_acl === false && (
              <div className="mt-4 rounded-xl border border-sky-500/30 bg-sky-500/10 px-3 py-2 text-xs text-sky-200">
                当前文件系统为 {security.filesystem || "非 NTFS"}，不支持 NTFS ACL / 所有者管理，仅支持调整 R / H / S / A 属性。
              </div>
            )}

            {/* Owner + Attributes */}
            <div className="mt-4 grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div>
                <label className="mb-1 block text-[13px] text-zinc-400">
                  所有者 (NTFS Owner)
                </label>
                <input
                  type="text"
                  list="bp-win-identities"
                  value={owner}
                  disabled={!!security?.read_only_volume || security?.supports_acl === false}
                  onChange={(e) => setOwner(e.target.value)}
                  placeholder="例如 BUILTIN\Administrators 或用户名"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50 disabled:opacity-50"
                />
              </div>

              <div>
                <label className="mb-1 block text-[13px] text-zinc-400">DOS / 文件属性</label>
                <div className="flex flex-wrap gap-1.5">
                  {attrChips.map((chip) => {
                    const active = attrs[chip.key];
                    return (
                      <button
                        key={chip.key}
                        type="button"
                        onClick={() => setAttrs((prev) => ({ ...prev, [chip.key]: !prev[chip.key] }))}
                        className={clsx(
                          "inline-flex items-center gap-1 rounded-lg border px-2.5 py-1 text-[13px] transition-colors",
                          active
                            ? "border-sky-500/45 bg-sky-500/15 text-sky-200"
                            : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
                        )}
                      >
                        <span className="font-mono font-semibold">{chip.tag}</span>
                        <span>{chip.label}</span>
                      </button>
                    );
                  })}
                </div>
              </div>
            </div>

            {allIdentities.length > 0 && (
              <datalist id="bp-win-identities">
                {allIdentities.map((id) => (
                  <option key={id.name} value={id.name}>
                    {id.sid ? `${id.name} (${id.sid})` : id.name}
                  </option>
                ))}
              </datalist>
            )}

            {/* ACL Inheritance bar */}
            <div className="mt-4 rounded-xl border border-zinc-800/90 bg-zinc-950/70 p-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2 text-xs">
                  {inheritACL ? (
                    <>
                      <ShieldCheck className="h-4 w-4 text-emerald-400" />
                      <span className="text-zinc-200">已启用权限继承（继承自父目录）</span>
                    </>
                  ) : (
                    <>
                      <ShieldAlert className="h-4 w-4 text-amber-400" />
                      <span className="text-zinc-200">已禁用继承（受保护的显式 DACL）</span>
                    </>
                  )}
                </div>

                {inheritACL ? (
                  <button
                    type="button"
                    onClick={() => setDisablePromptOpen((v) => !v)}
                    className="rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1 text-[13px] text-zinc-200 hover:border-amber-500/40 hover:text-amber-200"
                  >
                    禁用继承
                  </button>
                ) : (
                  <button
                    type="button"
                    onClick={() => setInheritACL(true)}
                    className="rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-2.5 py-1 text-[13px] text-emerald-300 hover:bg-emerald-500/20"
                  >
                    启用继承
                  </button>
                )}
              </div>

              {disablePromptOpen && inheritACL && (
                <div className="mt-2.5 flex flex-wrap items-center justify-between gap-2 border-t border-zinc-800 pt-2.5 text-[13px]">
                  <span className="text-zinc-400">如何处理当前从父对象继承的权限？</span>
                  <div className="flex flex-wrap gap-1.5">
                    <button
                      type="button"
                      onClick={() => handleDisableInheritance(true)}
                      className="rounded-md border border-sky-500/40 bg-sky-500/15 px-2 py-1 text-sky-200 hover:bg-sky-500/25"
                    >
                      转换为显式规则（推荐）
                    </button>
                    <button
                      type="button"
                      onClick={() => handleDisableInheritance(false)}
                      className="rounded-md border border-rose-500/35 bg-rose-500/10 px-2 py-1 text-rose-300 hover:bg-rose-500/20"
                    >
                      删除所有已继承规则
                    </button>
                  </div>
                </div>
              )}
            </div>

            {/* Explicit DACL rules */}
            <div className="mt-4">
              <div className="mb-1.5 flex items-center justify-between">
                <span className="text-xs font-medium text-zinc-200">
                  显式访问控制规则 ({explicitRules.length})
                </span>
                <span className="text-[13px] text-zinc-500">拒绝 (Deny) 将优先于允许 (Allow)</span>
              </div>

              <div className="overflow-hidden rounded-xl border border-zinc-800/90 bg-zinc-950/60">
                {explicitRules.length === 0 ? (
                  <div className="px-3 py-4 text-center text-[13px] text-zinc-500">
                    暂无显式规则（{inheritACL ? "当前完全依赖父目录继承规则" : "注意：没有任何规则将导致拒绝所有人访问"}）
                  </div>
                ) : (
                  <div className="divide-y divide-zinc-800/70">
                    {explicitRules.map((rule, idx) => (
                      <div
                        key={`${rule.principal}-${idx}`}
                        className="grid grid-cols-1 gap-2 p-2.5 sm:grid-cols-12 sm:items-center"
                      >
                        <input
                          type="text"
                          list="bp-win-identities"
                          value={rule.principal}
                          onChange={(e) => updateExplicitRule(idx, { principal: e.target.value })}
                          className="rounded border border-zinc-800 bg-zinc-900 px-2 py-1 font-mono text-[13px] text-zinc-100 outline-none focus:border-sky-500/50 sm:col-span-4"
                        />
                        <select
                          value={rule.type}
                          onChange={(e) =>
                            updateExplicitRule(idx, { type: e.target.value as WindowsACEType })
                          }
                          className={clsx(
                            "rounded border border-zinc-800 bg-zinc-900 px-2 py-1 text-[13px] outline-none sm:col-span-2",
                            rule.type === "deny" ? "text-rose-300" : "text-emerald-300"
                          )}
                        >
                          <option value="allow">允许</option>
                          <option value="deny">拒绝</option>
                        </select>
                        <select
                          value={rule.rights}
                          onChange={(e) =>
                            updateExplicitRule(idx, { rights: e.target.value as WindowsACERights })
                          }
                          className={clsx(
                            "rounded border border-zinc-800 bg-zinc-900 px-2 py-1 text-[13px] text-zinc-200 outline-none",
                            entry.is_dir ? "sm:col-span-3" : "sm:col-span-5"
                          )}
                        >
                          {RIGHTS_OPTIONS.map((opt) => (
                            <option key={opt.value} value={opt.value}>
                              {opt.label}
                            </option>
                          ))}
                          {rule.rights === "custom" && (
                            <option value="custom">
                              自定义 (0x{(rule.mask ?? 0).toString(16).toUpperCase()})
                            </option>
                          )}
                        </select>
                        {entry.is_dir && (
                          <select
                            value={rule.inheritance || "subfolders_files"}
                            onChange={(e) =>
                              updateExplicitRule(idx, {
                                inheritance: e.target.value as WindowsACEInheritance,
                              })
                            }
                            className="rounded border border-zinc-800 bg-zinc-900 px-2 py-1 text-[13px] text-zinc-300 outline-none sm:col-span-2"
                          >
                            {INHERIT_SCOPE_OPTIONS.map((opt) => (
                              <option key={opt.value} value={opt.value}>
                                {opt.label}
                              </option>
                            ))}
                          </select>
                        )}
                        <div className="flex justify-end sm:col-span-1">
                          <button
                            type="button"
                            onClick={() => removeExplicitRule(idx)}
                            className="rounded p-1 text-zinc-500 hover:bg-zinc-800 hover:text-rose-400"
                            title="删除规则"
                          >
                            <Trash2 className="h-3.5 w-3.5" />
                          </button>
                        </div>
                      </div>
                    ))}
                  </div>
                )}

                {/* Add new rule row */}
                <div className="grid grid-cols-1 gap-2 border-t border-zinc-800 bg-zinc-900/50 p-2.5 sm:grid-cols-12 sm:items-center">
                  <input
                    type="text"
                    list="bp-win-identities"
                    value={newPrincipal}
                    onChange={(e) => setNewPrincipal(e.target.value)}
                    placeholder="添加用户或组 (如 Users / Everyone)"
                    className="rounded border border-zinc-800 bg-zinc-950 px-2 py-1 font-mono text-[13px] text-zinc-100 outline-none focus:border-sky-500/50 sm:col-span-4"
                  />
                  <select
                    value={newType}
                    onChange={(e) => setNewType(e.target.value as WindowsACEType)}
                    className="rounded border border-zinc-800 bg-zinc-950 px-2 py-1 text-[13px] text-zinc-200 outline-none sm:col-span-2"
                  >
                    <option value="allow">允许</option>
                    <option value="deny">拒绝</option>
                  </select>
                  <select
                    value={newRights}
                    onChange={(e) => setNewRights(e.target.value as WindowsACERights)}
                    className={clsx(
                      "rounded border border-zinc-800 bg-zinc-950 px-2 py-1 text-[13px] text-zinc-200 outline-none",
                      entry.is_dir ? "sm:col-span-3" : "sm:col-span-4"
                    )}
                  >
                    {RIGHTS_OPTIONS.map((opt) => (
                      <option key={opt.value} value={opt.value}>
                        {opt.label}
                      </option>
                    ))}
                  </select>
                  {entry.is_dir && (
                    <select
                      value={newScope}
                      onChange={(e) => setNewScope(e.target.value as WindowsACEInheritance)}
                      className="rounded border border-zinc-800 bg-zinc-950 px-2 py-1 text-[13px] text-zinc-300 outline-none sm:col-span-2"
                    >
                      {INHERIT_SCOPE_OPTIONS.map((opt) => (
                        <option key={opt.value} value={opt.value}>
                          {opt.label}
                        </option>
                      ))}
                    </select>
                  )}
                  <div className={clsx("flex justify-end", entry.is_dir ? "sm:col-span-1" : "sm:col-span-2")}>
                    <button
                      type="button"
                      disabled={!newPrincipal.trim()}
                      onClick={addRule}
                      className="inline-flex items-center gap-1 rounded-md bg-sky-600/80 px-2 py-1 text-[13px] font-medium text-white hover:bg-sky-500 disabled:opacity-40"
                    >
                      <Plus className="h-3 w-3" />
                      {entry.is_dir ? "" : "添加"}
                    </button>
                  </div>
                </div>
              </div>
            </div>

            {/* Inherited DACL rules (read-only) */}
            {inheritedRules.length > 0 && (
              <div className="mt-4">
                <div className="mb-1.5 text-[13px] font-medium text-zinc-400">
                  从父目录继承的权限 ({inheritedRules.length}) · 只读
                </div>
                <div className="divide-y divide-zinc-800/50 overflow-hidden rounded-xl border border-zinc-800/60 bg-zinc-950/35">
                  {inheritedRules.map((rule, idx) => (
                    <div
                      key={`inh-${rule.principal}-${idx}`}
                      className="flex flex-wrap items-center justify-between gap-2 px-3 py-1.5 text-[13px] text-zinc-400"
                    >
                      <span className="font-mono text-zinc-300">{rule.principal}</span>
                      <div className="flex items-center gap-2">
                        <span className={rule.type === "deny" ? "text-rose-400" : "text-emerald-400"}>
                          {rule.type === "deny" ? "拒绝" : "允许"}
                        </span>
                        <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs text-zinc-300">
                          {RIGHTS_OPTIONS.find((o) => o.value === rule.rights)?.label ||
                            `自定义 (0x${(rule.mask ?? 0).toString(16).toUpperCase()})`}
                        </span>
                      </div>
                    </div>
                  ))}
                </div>
              </div>
            )}

            {/* Recursive option for directories */}
            {entry.is_dir && (
              <label className="mt-4 flex cursor-pointer items-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950/70 px-3 py-2 text-xs text-zinc-300 select-none hover:border-zinc-700">
                <input
                  type="checkbox"
                  checked={recursive}
                  onChange={(e) => setRecursive(e.target.checked)}
                  className="h-3.5 w-3.5 rounded border-zinc-700 bg-zinc-900 text-sky-500 focus:ring-0"
                />
                <span>递归应用到子目录和文件（同步所有者、属性并重置子对象继承权限）</span>
              </label>
            )}
          </>
        )}

        {/* Actions */}
        <div className="mt-5 flex justify-end gap-2">
          <button
            type="button"
            disabled={busy}
            onClick={onClose}
            className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
          >
            取消
          </button>
          <button
            type="button"
            disabled={busy || loadingSecurity || !!loadError || !!security?.read_only_volume}
            onClick={() =>
              onSubmit({
                owner: security?.supports_acl === false ? undefined : owner.trim(),
                inherit_acl: security?.supports_acl === false ? undefined : inheritACL,
                attributes: attrs,
                entries: security?.supports_acl === false ? undefined : explicitRules,
                recursive,
              })
            }
            className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
          >
            {busy && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            应用 NTFS 设置
          </button>
        </div>
      </div>
    </div>
  );
}
