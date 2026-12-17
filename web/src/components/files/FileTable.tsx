import clsx from "clsx";
import {
  Download,
  Edit3,
  File,
  FileCode2,
  Folder,
  Link2,
  Loader2,
  Shield,
  Trash2,
} from "lucide-react";
import type { FileEntry, FileListResult } from "../../types/backplane";
import type { FileSortDir, FileSortKey } from "../../utils/fileSort";
import { formatBytes } from "../../utils/thermal";
import { SortableHeader } from "./SortableHeader";
import { isRootFilePath } from "./types";

export function FileTable({
  isOnline,
  loading,
  stale,
  listing,
  error,
  entries,
  isWindowsPerm,
  sortKey,
  sortDir,
  onSort,
  onOpen,
  onDownload,
  onRename,
  onPerm,
  onDelete,
}: {
  isOnline: boolean;
  loading: boolean;
  /** 当前列表属于上一个执行目标身份（尚未被新列表替换）：只展示加载态，禁止操作旧行。 */
  stale: boolean;
  listing: FileListResult | null;
  error: string;
  entries: FileEntry[];
  isWindowsPerm: boolean;
  sortKey: FileSortKey;
  sortDir: FileSortDir;
  onSort: (key: FileSortKey) => void;
  onOpen: (entry: FileEntry) => void;
  onDownload: (path: string) => void;
  onRename: (entry: FileEntry) => void;
  onPerm: (entry: FileEntry) => void;
  onDelete: (entry: FileEntry) => void;
}) {
  return (
    <div className="overflow-hidden rounded-xl border border-zinc-800/90 bg-zinc-900/60">
      {!isOnline ? (
        <div className="py-16 text-center text-xs text-zinc-500">节点当前离线</div>
      ) : error ? (
        <div className="px-4 py-12 text-center text-xs text-rose-300">{error}</div>
      ) : stale || (loading && !listing) ? (
        <div className="flex items-center justify-center gap-2 py-16 text-xs text-zinc-400">
          <Loader2 className="h-4 w-4 animate-spin text-sky-400" />
          <span>正在加载目录...</span>
        </div>
      ) : entries.length === 0 ? (
        <div className="py-16 text-center text-xs text-zinc-500">当前目录为空或无匹配项</div>
      ) : (
        <div className="overflow-x-auto">
          <table className="w-full text-left text-xs tabular-nums">
            <thead className="border-b border-zinc-800 bg-zinc-950/60 text-[13px] text-zinc-400">
              <tr>
                <SortableHeader
                  label="名称"
                  colKey="name"
                  activeKey={sortKey}
                  dir={sortDir}
                  onSort={onSort}
                  className="py-2.5 pl-4 pr-3"
                />
                <SortableHeader
                  label="大小"
                  colKey="size"
                  activeKey={sortKey}
                  dir={sortDir}
                  onSort={onSort}
                  className="py-2.5 pr-3"
                />
                <SortableHeader
                  label={isWindowsPerm ? "属性 / ACL" : "权限"}
                  colKey="mode"
                  activeKey={sortKey}
                  dir={sortDir}
                  onSort={onSort}
                  className="py-2.5 pr-3"
                />
                <SortableHeader
                  label={isWindowsPerm ? "所有者" : "属主"}
                  colKey="owner"
                  activeKey={sortKey}
                  dir={sortDir}
                  onSort={onSort}
                  className="py-2.5 pr-3"
                />
                <SortableHeader
                  label="修改时间"
                  colKey="mtime"
                  activeKey={sortKey}
                  dir={sortDir}
                  onSort={onSort}
                  className="py-2.5 pr-3"
                />
                <th className="py-2.5 pr-4 text-right font-medium">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/50">
              {entries.map((entry) => (
                <tr
                  key={entry.path}
                  className="group transition-colors hover:bg-white/[0.03]"
                >
                  <td className="py-2 pl-4 pr-3">
                    <button
                      type="button"
                      onClick={() => onOpen(entry)}
                      className="flex items-center gap-2 text-left"
                    >
                      {entry.is_dir ? (
                        <Folder className="h-4 w-4 shrink-0 text-amber-400" />
                      ) : entry.is_symlink ? (
                        <Link2 className="h-4 w-4 shrink-0 text-cyan-400" />
                      ) : (
                        <File className="h-4 w-4 shrink-0 text-zinc-400" />
                      )}
                      <span
                        className={clsx(
                          "font-mono",
                          entry.is_dir
                            ? "font-medium text-zinc-100 group-hover:text-sky-300"
                            : "text-zinc-200 group-hover:text-sky-300"
                        )}
                      >
                        {entry.name}
                      </span>
                      {entry.is_symlink && entry.link_target && (
                        <span className="truncate font-mono text-xs text-zinc-500">
                          → {entry.link_target}
                        </span>
                      )}
                    </button>
                  </td>
                  <td className="py-2 pr-3 font-mono text-zinc-400">
                    {entry.is_dir ? "-" : formatBytes(entry.size)}
                  </td>
                  <td className="py-2 pr-3 font-mono text-[13px] text-zinc-400">
                    <button
                      type="button"
                      onClick={() => onPerm(entry)}
                      className="rounded px-1 py-0.5 hover:bg-zinc-800 hover:text-zinc-200"
                      title={
                        isWindowsPerm
                          ? "点击查看并修改 Windows NTFS ACL 与属性"
                          : "点击图形化修改权限与属主"
                      }
                    >
                      {entry.mode}
                      {entry.mode_octal
                        ? ` (${entry.mode_octal})`
                        : entry.win_attrs
                          ? ` [${entry.win_attrs}]`
                          : ""}
                    </button>
                  </td>
                  <td className="py-2 pr-3 font-mono text-[13px] text-zinc-400">
                    <button
                      type="button"
                      onClick={() => onPerm(entry)}
                      className="rounded px-1 py-0.5 hover:bg-zinc-800 hover:text-zinc-200"
                      title={isWindowsPerm ? "点击修改 NTFS 所有者" : "点击修改所有者与所属组"}
                    >
                      {entry.owner
                        ? entry.group
                          ? `${entry.owner}:${entry.group}`
                          : entry.owner
                        : "-"}
                    </button>
                  </td>
                  <td className="py-2 pr-3 font-mono text-[13px] text-zinc-400">
                    {entry.mod_time_unix
                      ? new Date(entry.mod_time_unix * 1000).toLocaleString([], { hour12: false })
                      : "-"}
                  </td>
                  <td className="py-2 pr-4 text-right">
                    <div className="inline-flex items-center gap-1">
                      {!entry.is_dir && (
                        <>
                          <button
                            type="button"
                            onClick={() => onOpen(entry)}
                            className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-sky-300"
                            title="在线查看 / 编辑"
                          >
                            <FileCode2 className="h-3.5 w-3.5" />
                          </button>
                          <button
                            type="button"
                            onClick={() => onDownload(entry.path)}
                            className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-emerald-300"
                            title="下载到本地"
                          >
                            <Download className="h-3.5 w-3.5" />
                          </button>
                        </>
                      )}
                      <button
                        type="button"
                        onClick={() => onRename(entry)}
                        className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-100"
                        title="重命名 / 移动"
                      >
                        <Edit3 className="h-3.5 w-3.5" />
                      </button>
                      <button
                        type="button"
                        onClick={() => onPerm(entry)}
                        className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-amber-300"
                        title={
                          isWindowsPerm
                            ? "修改 Windows NTFS 权限、属性与所有者"
                            : "修改权限与属主 (chmod / chown)"
                        }
                      >
                        <Shield className="h-3.5 w-3.5" />
                      </button>
                      {/* 文件系统/卷根目录（如 Windows 盘符 C:\）不提供删除入口，Agent 端也会拒绝。 */}
                      {!isRootFilePath(entry.path) && (
                        <button
                          type="button"
                          onClick={() => onDelete(entry)}
                          className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-rose-400"
                          title="删除"
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </button>
                      )}
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}