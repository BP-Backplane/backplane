import clsx from "clsx";
import {
  AlertCircle,
  AlertTriangle,
  CheckCircle2,
  FileCode2,
  RotateCcw,
  Save,
  Trash2,
} from "lucide-react";
import type { PkgDiagnostic, PkgSourceFile } from "../../types/backplane";
import { PkgEntriesTable } from "./PkgEntriesTable";

interface PkgFileEditorProps {
  activeFile: PkgSourceFile;
  viewMode: "structured" | "editor";
  onViewModeChange: (mode: "structured" | "editor") => void;
  draftContent: string;
  onDraftContentChange: (content: string) => void;
  dirty: boolean;
  hasSectionOrName: boolean;
  serverDiags: PkgDiagnostic[] | null;
  isOnline: boolean;
  busy: boolean;
  savingFile: boolean;
  deletingFile: boolean;
  canDeleteFile: boolean;
  confirmDeletePath: string | null;
  onConfirmDelete: (path: string) => void;
  onCancelDelete: () => void;
  onDeleteFile: (path: string) => void;
  onSaveFile: (runUpdate: boolean) => void;
  onRestore: () => void;
  updateCmd: string;
}

/** Right pane: file header, structured entries table, and raw text editor. */
export function PkgFileEditor({
  activeFile,
  viewMode,
  onViewModeChange,
  draftContent,
  onDraftContentChange,
  dirty,
  hasSectionOrName,
  serverDiags,
  isOnline,
  busy,
  savingFile,
  deletingFile,
  canDeleteFile,
  confirmDeletePath,
  onConfirmDelete,
  onCancelDelete,
  onDeleteFile,
  onSaveFile,
  onRestore,
  updateCmd,
}: PkgFileEditorProps) {
  return (
    <div className="space-y-3 rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4 lg:col-span-8">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 pb-3">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <FileCode2 className="h-4 w-4 shrink-0 text-sky-400" />
            <span className="truncate font-mono text-xs font-semibold text-zinc-100">
              {activeFile.path}
            </span>
            {!activeFile.exists && (
              <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs text-zinc-400">
                尚未创建
              </span>
            )}
            {dirty && (
              <span className="rounded border border-amber-500/40 bg-amber-500/15 px-1.5 py-0.5 text-xs text-amber-300">
                未保存修改
              </span>
            )}
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div className="flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-xs">
            <button
              type="button"
              onClick={() => onViewModeChange("structured")}
              className={clsx(
                "rounded-md px-2.5 py-1 transition-colors",
                viewMode === "structured"
                  ? "bg-zinc-800 text-zinc-100"
                  : "text-zinc-400 hover:text-zinc-200"
              )}
            >
              条目视图
            </button>
            <button
              type="button"
              onClick={() => onViewModeChange("editor")}
              className={clsx(
                "rounded-md px-2.5 py-1 transition-colors",
                viewMode === "editor"
                  ? "bg-zinc-800 text-zinc-100"
                  : "text-zinc-400 hover:text-zinc-200"
              )}
            >
              文本编辑
            </button>
          </div>

          {canDeleteFile && activeFile.can_delete && (
            confirmDeletePath === activeFile.path ? (
              <div className="inline-flex items-center gap-1.5">
                <button
                  type="button"
                  disabled={!isOnline || deletingFile}
                  onClick={() => onDeleteFile(activeFile.path)}
                  className="rounded-md bg-red-600 px-2.5 py-1 text-xs font-medium text-white hover:bg-red-500 disabled:opacity-40"
                >
                  {deletingFile ? "删除中..." : "确认删除"}
                </button>
                <button
                  type="button"
                  onClick={onCancelDelete}
                  className="rounded-md border border-zinc-700 px-2 py-1 text-xs text-zinc-300 hover:bg-zinc-800"
                >
                  取消
                </button>
              </div>
            ) : (
              <button
                type="button"
                disabled={!isOnline || busy}
                onClick={() => onConfirmDelete(activeFile.path)}
                className="bp-btn inline-flex items-center gap-1 rounded-lg border border-red-500/30 bg-red-500/10 px-2.5 py-1 text-xs text-red-300 hover:bg-red-500/20 disabled:opacity-40"
              >
                <Trash2 className="h-3.5 w-3.5" />
                删除文件
              </button>
            )
          )}
        </div>
      </div>

      {viewMode === "structured" ? (
        (activeFile.entries?.length ?? 0) === 0 ? (
          <div className="rounded-lg border border-dashed border-zinc-800 py-8 text-center text-xs text-zinc-500">
            此文件暂无有效仓库条目（可切换至「文本编辑」查看或添加）
          </div>
        ) : (
          <PkgEntriesTable entries={activeFile.entries ?? []} hasSectionOrName={hasSectionOrName} />
        )
      ) : (
        <div className="space-y-3">
          <textarea
            rows={14}
            value={draftContent}
            onChange={(e) => onDraftContentChange(e.target.value)}
            spellCheck={false}
            className="w-full rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-xs leading-relaxed text-zinc-100 focus:border-sky-500 focus:outline-none"
          />

          {serverDiags && serverDiags.length > 0 && (
            <div className="space-y-1 rounded-lg border border-red-500/35 bg-red-500/10 p-2.5 text-xs text-red-200">
              {serverDiags.map((d, i) => (
                <div
                  key={i}
                  className={clsx(
                    "flex items-center gap-1.5",
                    d.severity === "warning" && "text-amber-200"
                  )}
                >
                  {d.severity === "warning" ? (
                    <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-400" />
                  ) : (
                    <AlertCircle className="h-3.5 w-3.5 shrink-0 text-red-400" />
                  )}
                  <span>
                    {d.line ? `第 ${d.line} 行：` : ""}
                    {d.message}
                  </span>
                </div>
              ))}
            </div>
          )}

          <div className="flex flex-wrap items-center justify-between gap-2">
            <button
              type="button"
              disabled={!dirty || busy}
              onClick={onRestore}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800 disabled:opacity-40"
            >
              <RotateCcw className="h-3.5 w-3.5" />
              还原修改
            </button>

            <div className="flex flex-wrap items-center gap-2">
              <button
                type="button"
                disabled={!isOnline || !dirty || busy}
                onClick={() => onSaveFile(false)}
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/40 bg-sky-500/15 px-3 py-1.5 text-xs font-medium text-sky-200 hover:bg-sky-500/25 disabled:opacity-40"
              >
                <Save className="h-3.5 w-3.5" />
                保存文件
              </button>
              <button
                type="button"
                disabled={!isOnline || (!dirty && !activeFile.exists) || busy}
                onClick={() => onSaveFile(true)}
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-40"
              >
                <CheckCircle2 className="h-3.5 w-3.5" />
                {savingFile ? "保存中..." : `保存并运行 ${updateCmd}`}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

/** Whether any entry in the file carries a repo section/name (adds a table column). */
export function fileHasSectionOrName(activeFile: PkgSourceFile | null): boolean {
  if (!activeFile) return false;
  return (
    activeFile.format === "repo" ||
    activeFile.format === "ini" ||
    (activeFile.entries ?? []).some((e) => Boolean(e.section || e.name))
  );
}