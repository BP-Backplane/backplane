import { useState } from "react";
import clsx from "clsx";
import { Loader2, X } from "lucide-react";
import type { FileEntry } from "../../types/backplane";
import {
  formatOctalMode,
  formatSymbolicMode,
  parseOctalMode,
  type ParsedUnixMode,
  type TripletPerm,
} from "../../utils/fileMode";

const CHMOD_PRESETS = [
  { mode: "0644", label: "常规文件", desc: "644" },
  { mode: "0755", label: "脚本 / 目录", desc: "755" },
  { mode: "0600", label: "仅所有者密钥", desc: "600" },
  { mode: "0700", label: "私有目录", desc: "700" },
  { mode: "0777", label: "完全开放", desc: "777" },
];

export function ChmodModal({
  entry,
  users,
  groups,
  busy,
  onClose,
  onSubmit,
}: {
  entry: FileEntry;
  users: Array<{ id: number; name: string }>;
  groups: Array<{ id: number; name: string }>;
  busy: boolean;
  onClose: () => void;
  onSubmit: (payload: { mode: string; owner: string; group: string; recursive: boolean }) => void;
}) {
  const [perm, setPerm] = useState<ParsedUnixMode>(() =>
    parseOctalMode(entry.mode_octal || (entry.is_dir ? "0755" : "0644"))
  );
  const [owner, setOwner] = useState(entry.owner || "");
  const [group, setGroup] = useState(entry.group || "");
  const [recursive, setRecursive] = useState(false);

  const octal = formatOctalMode(perm);
  const symbolic = formatSymbolicMode(perm, entry.is_dir);

  const toggleBit = (role: "owner" | "group" | "other", bit: keyof TripletPerm) => {
    setPerm((prev) => ({
      ...prev,
      [role]: { ...prev[role], [bit]: !prev[role][bit] },
    }));
  };

  const roles: Array<{ key: "owner" | "group" | "other"; title: string; sub: string }> = [
    { key: "owner", title: "所有者 (Owner)", sub: owner || "user" },
    { key: "group", title: "所属组 (Group)", sub: group || "group" },
    { key: "other", title: "其他用户 (Public)", sub: "others" },
  ];

  const bits: Array<{ key: keyof TripletPerm; label: string; weight: number }> = [
    { key: "r", label: "读取 (R)", weight: 4 },
    { key: "w", label: "写入 (W)", weight: 2 },
    { key: "x", label: "执行 (X)", weight: 1 },
  ];

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="max-h-[90vh] w-full max-w-lg overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
        <div className="flex items-start justify-between gap-2">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <h3 className="text-sm font-semibold text-zinc-100">权限与归属设置</h3>
              <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs text-zinc-300">
                {entry.is_dir ? "文件夹" : "文件"}
              </span>
            </div>
            <p className="mt-0.5 truncate font-mono text-[13px] text-zinc-400">{entry.path}</p>
          </div>
          <button
            type="button"
            disabled={busy}
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Owner & Group */}
        <div className="mt-4 grid grid-cols-1 gap-3 sm:grid-cols-2">
          <div>
            <label className="mb-1 block text-[13px] text-zinc-400">所有者 (Owner / UID)</label>
            <input
              type="text"
              list="bp-chmod-users"
              value={owner}
              onChange={(e) => setOwner(e.target.value)}
              placeholder="例如 root 或 UID"
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
            {users.length > 0 && (
              <datalist id="bp-chmod-users">
                {users.map((u) => (
                  <option key={`${u.id}-${u.name}`} value={u.name}>
                    {`${u.name} (UID ${u.id})`}
                  </option>
                ))}
              </datalist>
            )}
          </div>
          <div>
            <label className="mb-1 block text-[13px] text-zinc-400">所属组 (Group / GID)</label>
            <input
              type="text"
              list="bp-chmod-groups"
              value={group}
              onChange={(e) => setGroup(e.target.value)}
              placeholder="例如 root 或 GID"
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
            {groups.length > 0 && (
              <datalist id="bp-chmod-groups">
                {groups.map((g) => (
                  <option key={`${g.id}-${g.name}`} value={g.name}>
                    {`${g.name} (GID ${g.id})`}
                  </option>
                ))}
              </datalist>
            )}
          </div>
        </div>

        {/* Live Mode Preview */}
        <div className="mt-3 flex items-center justify-between rounded-xl border border-zinc-800 bg-zinc-950/80 px-3.5 py-2.5">
          <div>
            <div className="text-xs text-zinc-500">当前权限与归属预览</div>
            <div className="mt-0.5 font-mono text-xs font-semibold text-sky-300">
              {symbolic} {owner || "-"}:{group || "-"}
            </div>
          </div>
          <div className="text-right">
            <div className="text-xs text-zinc-500">八进制数值</div>
            <div className="mt-0.5 font-mono text-base font-semibold tabular-nums text-zinc-100">
              {octal}
            </div>
          </div>
        </div>

        {/* Quick Presets */}
        <div className="mt-3">
          <div className="mb-1.5 text-[13px] text-zinc-400">常用预设</div>
          <div className="flex flex-wrap gap-1.5">
            {CHMOD_PRESETS.map((p) => {
              const active = octal === p.mode;
              return (
                <button
                  key={p.mode}
                  type="button"
                  onClick={() => setPerm(parseOctalMode(p.mode))}
                  className={clsx(
                    "inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-[13px] transition-colors",
                    active
                      ? "border-sky-500/45 bg-sky-500/15 text-sky-200"
                      : "border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-zinc-700 hover:text-zinc-100"
                  )}
                >
                  <span className="font-mono font-semibold">{p.desc}</span>
                  <span className="text-zinc-400">{p.label}</span>
                </button>
              );
            })}
          </div>
        </div>

        {/* 3x3 Permission Matrix */}
        <div className="mt-4 overflow-hidden rounded-xl border border-zinc-800/90 bg-zinc-950/60">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-zinc-800 bg-zinc-900/70 text-[13px] text-zinc-400">
              <tr>
                <th className="py-2 pl-3.5 pr-2 font-medium">角色</th>
                {bits.map((b) => (
                  <th key={b.key} className="px-2 py-2 text-center font-medium">
                    {b.label}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/60">
              {roles.map((r) => (
                <tr key={r.key}>
                  <td className="py-2.5 pl-3.5 pr-2">
                    <div className="font-medium text-zinc-200">{r.title}</div>
                    <div className="font-mono text-xs text-zinc-500">{r.sub}</div>
                  </td>
                  {bits.map((b) => {
                    const checked = perm[r.key][b.key];
                    return (
                      <td key={b.key} className="px-2 py-2.5 text-center">
                        <button
                          type="button"
                          role="checkbox"
                          aria-checked={checked}
                          onClick={() => toggleBit(r.key, b.key)}
                          className={clsx(
                            "mx-auto inline-flex h-7 w-14 items-center justify-center rounded-lg border font-mono text-[13px] font-medium transition-colors",
                            checked
                              ? "border-sky-500/45 bg-sky-500/20 text-sky-200"
                              : "border-zinc-800 bg-zinc-900/70 text-zinc-500 hover:border-zinc-700 hover:text-zinc-300"
                          )}
                        >
                          {checked ? b.key.toUpperCase() : "-"}
                        </button>
                      </td>
                    );
                  })}
                </tr>
              ))}
            </tbody>
          </table>
        </div>

        {/* Special bits + Recursive directory toggle */}
        <div className="mt-3 flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-[13px] text-zinc-500">特殊标志:</span>
            {(
              [
                { key: "suid", label: "SUID (4)" },
                { key: "sgid", label: "SGID (2)" },
                { key: "sticky", label: "Sticky (1)" },
              ] as const
            ).map((sp) => {
              const active = perm[sp.key];
              return (
                <button
                  key={sp.key}
                  type="button"
                  onClick={() => setPerm((prev) => ({ ...prev, [sp.key]: !prev[sp.key] }))}
                  className={clsx(
                    "rounded-md border px-2 py-0.5 font-mono text-[13px] transition-colors",
                    active
                      ? "border-amber-500/45 bg-amber-500/15 text-amber-200"
                      : "border-zinc-800 bg-zinc-950 text-zinc-500 hover:border-zinc-700 hover:text-zinc-300"
                  )}
                >
                  {sp.label}
                </button>
              );
            })}
          </div>
        </div>

        {entry.is_dir && (
          <label className="mt-3 flex cursor-pointer items-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950/70 px-3 py-2 text-xs text-zinc-300 select-none hover:border-zinc-700">
            <input
              type="checkbox"
              checked={recursive}
              onChange={(e) => setRecursive(e.target.checked)}
              className="h-3.5 w-3.5 rounded border-zinc-700 bg-zinc-900 text-sky-500 focus:ring-0"
            />
            <span>递归应用到所有子目录与文件 (chmod / chown -R)</span>
          </label>
        )}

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
            disabled={busy}
            onClick={() =>
              onSubmit({
                mode: octal,
                owner: owner.trim(),
                group: group.trim(),
                recursive,
              })
            }
            className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
          >
            {busy && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            应用设置 ({octal})
          </button>
        </div>
      </div>
    </div>
  );
}