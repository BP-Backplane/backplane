import clsx from "clsx";
import { Plus, X } from "lucide-react";
import type { PkgSourceFile } from "../../types/backplane";
import { formatBadgeInfo } from "./formatters";
import { findDropInCollision, resolveDropInDir, resolveNewDropInPath } from "./dropIn";

interface PkgFileListProps {
  files: PkgSourceFile[];
  activePath: string;
  manager: string;
  isOnline: boolean;
  busy: boolean;
  canCreateFile: boolean;
  allowedNewFormats: string[];
  newFileOpen: boolean;
  newFileName: string;
  newFileFormat: string;
  newFileContent: string;
  savingFile: boolean;
  onToggleNewFile: () => void;
  onCloseNewFile: () => void;
  onNewFileNameChange: (name: string) => void;
  onNewFileFormatChange: (fmt: string) => void;
  onNewFileContentChange: (content: string) => void;
  onCreateDropIn: () => void;
  onSelectFile: (f: PkgSourceFile) => void;
}

export function PkgFileList({
  files,
  activePath,
  manager,
  isOnline,
  busy,
  canCreateFile,
  allowedNewFormats,
  newFileOpen,
  newFileName,
  newFileFormat,
  newFileContent,
  savingFile,
  onToggleNewFile,
  onCloseNewFile,
  onNewFileNameChange,
  onNewFileFormatChange,
  onNewFileContentChange,
  onCreateDropIn,
  onSelectFile,
}: PkgFileListProps) {
  const previewPath = newFileOpen
    ? resolveNewDropInPath(manager, files, newFileName, newFileFormat, allowedNewFormats)
    : "";
  const nameCollision = previewPath ? findDropInCollision(previewPath, files) : null;
  return (
    <div className="space-y-2.5 rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-3 lg:col-span-4">
      <div className="flex items-center justify-between border-b border-zinc-800/80 pb-2">
        <span className="text-xs font-semibold text-zinc-200">配置文件 ({files.length})</span>
        {canCreateFile && (
          <button
            type="button"
            disabled={!isOnline || busy}
            onClick={onToggleNewFile}
            className="bp-btn inline-flex items-center gap-1 rounded-md border border-zinc-700 bg-zinc-950 px-2 py-1 text-[13px] text-zinc-300 hover:border-sky-500/50 hover:text-sky-200 disabled:opacity-40"
          >
            <Plus className="h-3 w-3" />
            新建源
          </button>
        )}
      </div>

      {newFileOpen && canCreateFile && (
        <div className="space-y-2 rounded-lg border border-sky-500/35 bg-zinc-950 p-2.5 text-xs">
          <div className="flex items-center justify-between">
            <span className="font-medium text-sky-300">
              新建 {resolveDropInDir(manager, files).split("/").pop()} 文件
            </span>
            <button
              type="button"
              onClick={onCloseNewFile}
              className="text-zinc-500 hover:text-zinc-200"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
          <div className="flex gap-2">
            <input
              type="text"
              value={newFileName}
              onChange={(e) => onNewFileNameChange(e.target.value)}
              placeholder="例如 custom-repo"
              className="min-w-0 flex-1 rounded border border-zinc-700 bg-zinc-900 px-2 py-1 font-mono text-xs text-zinc-100 focus:border-sky-500 focus:outline-none"
            />
            <select
              value={newFileFormat}
              onChange={(e) => onNewFileFormatChange(e.target.value)}
              className="rounded border border-zinc-700 bg-zinc-900 px-2 py-1 text-xs text-zinc-200"
            >
              {allowedNewFormats.map((fmt) => (
                <option key={fmt} value={fmt}>
                  .{fmt}
                </option>
              ))}
            </select>
          </div>
          <textarea
            rows={5}
            value={newFileContent}
            onChange={(e) => onNewFileContentChange(e.target.value)}
            spellCheck={false}
            className="w-full rounded border border-zinc-700 bg-zinc-900 p-2 font-mono text-[13px] text-zinc-100 focus:border-sky-500 focus:outline-none"
          />
          {nameCollision && (
            <p className="text-[11px] leading-snug text-rose-400">
              同名文件已存在：{nameCollision.path}。请换个文件名，或在左侧列表中选中该文件直接编辑。
            </p>
          )}
          <div className="flex justify-end gap-2">
            <button
              type="button"
              onClick={onCloseNewFile}
              className="rounded border border-zinc-700 px-2.5 py-1 text-[13px] text-zinc-300 hover:bg-zinc-800"
            >
              取消
            </button>
            <button
              type="button"
              disabled={savingFile || Boolean(nameCollision)}
              onClick={onCreateDropIn}
              className="rounded bg-sky-600 px-2.5 py-1 text-[13px] font-medium text-white hover:bg-sky-500 disabled:opacity-40"
            >
              创建并保存
            </button>
          </div>
        </div>
      )}

      <div className="space-y-1.5">
        {files.map((f) => {
          const selected = activePath === f.path;
          const entries = f.entries ?? [];
          const enabledCount = entries.filter((e) => e.enabled).length;
          const fmtBadge = formatBadgeInfo(f.format);
          return (
            <button
              key={f.path}
              type="button"
              onClick={() => onSelectFile(f)}
              className={clsx(
                "w-full rounded-lg border px-3 py-2 text-left transition-colors",
                selected
                  ? "border-sky-500/50 bg-sky-500/10 text-zinc-100"
                  : "border-zinc-800/80 bg-zinc-950/60 text-zinc-300 hover:border-zinc-700 hover:bg-zinc-900"
              )}
            >
              <div className="flex items-center justify-between gap-2">
                <span className="truncate font-mono text-xs font-medium">{f.name}</span>
                <div className="flex shrink-0 items-center gap-1">
                  <span className={clsx("rounded px-1.5 py-0.5 text-xs", fmtBadge.className)}>
                    {fmtBadge.label}
                  </span>
                  <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs tabular-nums text-zinc-300">
                    {enabledCount}/{entries.length}
                  </span>
                </div>
              </div>
              <div className="mt-1 truncate font-mono text-xs text-zinc-500">{f.path}</div>
            </button>
          );
        })}
      </div>
    </div>
  );
}