import clsx from "clsx";
import { FilePlus2, FolderPlus, HardDrive, RefreshCw, Upload } from "lucide-react";
import type { ExecTarget, ExecTargetType } from "../../types/backplane";
import { ExecTargetSelector, targetKey } from "../ExecTargetSelector";

export function FilesToolbar({
  targets,
  targetsLoading,
  onRefreshTargets,
  targetType,
  targetID,
  onTargetChange,
  roots,
  curPath,
  onSelectRoot,
  isOnline,
  loading,
  onUploadClick,
  onNewFile,
  onNewDir,
  onRefresh,
  fileInputRef,
  onFileInputSelected,
}: {
  targets: ExecTarget[];
  targetsLoading: boolean;
  onRefreshTargets: () => void;
  targetType: ExecTargetType;
  targetID: string;
  onTargetChange: (next: { type: ExecTargetType; id: string; label: string }) => void;
  roots?: string[];
  curPath: string;
  onSelectRoot: (root: string) => void;
  isOnline: boolean;
  loading: boolean;
  onUploadClick: () => void;
  onNewFile: () => void;
  onNewDir: () => void;
  onRefresh: () => void;
  fileInputRef: React.RefObject<HTMLInputElement | null>;
  onFileInputSelected: (files: FileList) => void;
}) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-3.5 py-2.5">
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-xs font-medium text-zinc-400">文件系统</span>
        <ExecTargetSelector
          targets={targets}
          valueKey={targetKey(targetType, targetID)}
          onChange={onTargetChange}
          onRefresh={onRefreshTargets}
          loading={targetsLoading}
          onlyRunning
        />

        {roots && roots.length > 1 && (
          <div className="flex items-center gap-1">
            {roots.map((r) => (
              <button
                key={r}
                type="button"
                onClick={() => onSelectRoot(r)}
                className={clsx(
                  "inline-flex items-center gap-1 rounded-md border px-2 py-1 font-mono text-[13px]",
                  curPath.startsWith(r)
                    ? "border-sky-500/40 bg-sky-500/15 text-sky-200"
                    : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                )}
              >
                <HardDrive className="h-3 w-3" />
                {r}
              </button>
            ))}
          </div>
        )}
      </div>

      <div className="flex flex-wrap items-center gap-1.5">
        <input
          ref={fileInputRef}
          type="file"
          multiple
          className="hidden"
          onChange={(e) => {
            if (e.target.files) {
              onFileInputSelected(e.target.files);
              e.target.value = "";
            }
          }}
        />
        <button
          type="button"
          disabled={!isOnline}
          onClick={onUploadClick}
          className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/35 bg-sky-500/10 px-2.5 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20 disabled:opacity-40"
        >
          <Upload className="h-3.5 w-3.5" />
          上传文件
        </button>
        <button
          type="button"
          disabled={!isOnline}
          onClick={onNewFile}
          className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100 disabled:opacity-40"
        >
          <FilePlus2 className="h-3.5 w-3.5" />
          新建文件
        </button>
        <button
          type="button"
          disabled={!isOnline}
          onClick={onNewDir}
          className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100 disabled:opacity-40"
        >
          <FolderPlus className="h-3.5 w-3.5" />
          新建目录
        </button>
        <button
          type="button"
          disabled={!isOnline || loading}
          onClick={onRefresh}
          className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100 disabled:opacity-40"
        >
          <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
          刷新
        </button>
      </div>
    </div>
  );
}