import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Upload } from "lucide-react";
import { toast } from "sonner";
import type {
  ExecTargetType,
  FileEntry,
  FileListResult,
  FileReadResult,
  NodeRecord,
  WindowsACE,
  WindowsFileAttributes,
} from "../types/backplane";
import { isAbortError } from "../utils/api";
import { sortFileEntries, type FileSortDir, type FileSortKey } from "../utils/fileSort";
import { useExecTargets } from "./ExecTargetSelector";
import { WindowsPermModal } from "./WindowsPermModal";
import { ChmodModal } from "./files/ChmodModal";
import { ConfirmDeleteModal } from "./files/ConfirmDeleteModal";
import { FileEditorModalLazy } from "./files/FileEditorModalLazy";
import { FileTable } from "./files/FileTable";
import { FilesToolbar } from "./files/FilesToolbar";
import { Breadcrumbs, PathBar } from "./files/PathBar";
import { PromptModal } from "./files/PromptModal";
import { UploadQueue } from "./files/UploadQueue";
import {
  buildBreadcrumbs,
  downloadFileViaAnchor,
  isWindowsPermModel,
  joinInCurrentDir,
  sepFromListing,
} from "./files/types";
import { useFileUploads } from "./files/useFileUploads";
import { usePermTarget } from "./files/usePermTarget";

interface NodeFilesViewProps {
  node: NodeRecord;
}

export function NodeFilesView({ node }: NodeFilesViewProps) {
  const isOnline = node.status === "online";
  const { targets, loading: targetsLoading, refreshTargets } = useExecTargets(node.id, isOnline);

  const [targetType, setTargetType] = useState<ExecTargetType>("host");
  const [targetID, setTargetID] = useState("");
  const [curPath, setCurPath] = useState("");
  const [pathInput, setPathInput] = useState("");
  const [listing, setListing] = useState<FileListResult | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [showHidden, setShowHidden] = useState(true);
  const [filterText, setFilterText] = useState("");
  const [sortKey, setSortKey] = useState<FileSortKey>("name");
  const [sortDir, setSortDir] = useState<FileSortDir>("asc");
  const [isDragOver, setIsDragOver] = useState(false);

  // Modals / Drawers
  const [editorFile, setEditorFile] = useState<FileReadResult | null>(null);
  const [editorSaving, setEditorSaving] = useState(false);
  const [newDirOpen, setNewDirOpen] = useState(false);
  const [newDirName, setNewDirName] = useState("");
  const [newFileOpen, setNewFileOpen] = useState(false);
  const [newFileName, setNewFileName] = useState("");
  const [renameTarget, setRenameTarget] = useState<FileEntry | null>(null);
  const [renameValue, setRenameValue] = useState("");
  const [deleteTarget, setDeleteTarget] = useState<FileEntry | null>(null);
  const [actionBusy, setActionBusy] = useState(false);

  const runFSCommand = useCallback(
    async (action: string, params: Record<string, unknown>, signal?: AbortSignal) => {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(node.id)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ action, params }),
        signal,
      });
      const data = await res.json();
      if (!res.ok || !data?.ok) {
        throw new Error(data?.error || `操作失败 (HTTP ${res.status})`);
      }
      return data;
    },
    [node.id]
  );

  // fs_list 竞态防护：每次请求递增序号并持有独立 AbortController；
  // 切换节点/目标/目录或卸载时中止旧请求，旧响应按序号作废。
  const listSeqRef = useRef(0);
  const listAbortRef = useRef<AbortController | null>(null);

  const loadDirectory = useCallback(
    async (reqPath: string, tType = targetType, tID = targetID) => {
      if (!isOnline) return;
      listAbortRef.current?.abort();
      const controller = new AbortController();
      listAbortRef.current = controller;
      const seq = ++listSeqRef.current;
      setLoading(true);
      setError("");
      try {
        const data = await runFSCommand(
          "fs_list",
          {
            target_type: tType,
            target_id: tID,
            path: reqPath,
          },
          controller.signal
        );
        if (seq !== listSeqRef.current) return; // 过期响应：已有更新的目录请求
        const result = data?.data?.result as FileListResult | undefined;
        if (result) {
          setListing(result);
          setCurPath(result.path);
          setPathInput(result.path);
        }
      } catch (err) {
        if (seq !== listSeqRef.current) return;
        if (isAbortError(err)) return; // 主动取消，不展示错误
        setError(String(err instanceof Error ? err.message : err));
      } finally {
        if (seq === listSeqRef.current) setLoading(false);
      }
    },
    [isOnline, runFSCommand, targetType, targetID]
  );

  // Reset on node switch
  useEffect(() => {
    setTargetType("host");
    setTargetID("");
    setCurPath("");
    setPathInput("");
    setListing(null);
    setError("");
    void loadDirectory("", "host", "");
    return () => {
      // 节点切换/卸载：中止在途列表请求并作废其响应，避免旧节点数据覆盖新视图
      listAbortRef.current?.abort();
      listSeqRef.current += 1;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [node.id, isOnline]);

  const handleTargetChange = (next: { type: ExecTargetType; id: string; label: string }) => {
    setTargetType(next.type);
    setTargetID(next.id);
    const startPath = next.type === "host" ? "" : "/";
    setCurPath(startPath);
    setPathInput(startPath);
    void loadDirectory(startPath, next.type, next.id);
  };

  const sep = sepFromListing(listing);
  const isWindowsPerm = isWindowsPermModel(listing);
  const joinInCurrentDirPath = useCallback(
    (name: string) => joinInCurrentDir(curPath, sep, targetType, name),
    [curPath, sep, targetType]
  );

  const breadcrumbs = useMemo(() => buildBreadcrumbs(curPath, sep), [curPath, sep]);

  const filteredEntries = useMemo(() => {
    const q = filterText.trim().toLowerCase();
    const filtered = (listing?.entries ?? []).filter((e) => {
      if (!showHidden && (e.name.startsWith(".") || e.win_attrs?.includes("H"))) return false;
      if (!q) return true;
      return e.name.toLowerCase().includes(q) || (e.link_target?.toLowerCase().includes(q) ?? false);
    });
    return sortFileEntries(filtered, sortKey, sortDir);
  }, [listing, showHidden, filterText, sortKey, sortDir]);

  const toggleSort = (key: FileSortKey) => {
    if (sortKey === key) {
      setSortDir((d) => (d === "asc" ? "desc" : "asc"));
    } else {
      setSortKey(key);
      setSortDir(key === "mtime" || key === "size" ? "desc" : "asc");
    }
  };

  const { uploads, setUploads, uploadFiles, fileInputRef, uploadXHRsRef } = useFileUploads({
    nodeId: node.id,
    targetType,
    targetID,
    dirPath: curPath,
    joinPath: joinInCurrentDirPath,
    refreshDir: () => void loadDirectory(curPath),
  });

  const {
    chmodTarget,
    setChmodTarget,
    identities,
    winSecurity,
    winSecurityLoading,
    winSecurityError,
    openPermModal,
  } = usePermTarget({ runFSCommand, targetType, targetID, isWindowsPerm });

  const openEntry = async (entry: FileEntry) => {
    if (entry.is_dir) {
      void loadDirectory(entry.path);
      return;
    }
    try {
      const data = await runFSCommand("fs_read", {
        target_type: targetType,
        target_id: targetID,
        path: entry.path,
      });
      const file = data?.data?.file as FileReadResult | undefined;
      if (!file) return;
      if (file.is_binary) {
        toast.info("检测到二进制文件，请点击下载按钮保存到本地查看");
        return;
      }
      setEditorFile(file);
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
    }
  };

  const downloadFile = (filePath: string) => {
    downloadFileViaAnchor(node.id, targetType, targetID, filePath);
  };

  const saveEditor = async (nextContent: string): Promise<boolean> => {
    if (!editorFile) return false;
    setEditorSaving(true);
    try {
      await runFSCommand("fs_write", {
        target_type: targetType,
        target_id: targetID,
        path: editorFile.path,
        content: nextContent,
      });
      toast.success(`已保存 ${editorFile.path}`);
      void loadDirectory(curPath);
      return true;
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
      return false;
    } finally {
      setEditorSaving(false);
    }
  };

  const handleCreateDir = async (e: React.FormEvent) => {
    e.preventDefault();
    const name = newDirName.trim();
    if (!name) return;
    setActionBusy(true);
    try {
      await runFSCommand("fs_mkdir", {
        target_type: targetType,
        target_id: targetID,
        path: joinInCurrentDirPath(name),
      });
      toast.success(`已创建目录 ${name}`);
      setNewDirOpen(false);
      setNewDirName("");
      void loadDirectory(curPath);
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
    } finally {
      setActionBusy(false);
    }
  };

  const handleCreateFile = async (e: React.FormEvent) => {
    e.preventDefault();
    const name = newFileName.trim();
    if (!name) return;
    const dest = joinInCurrentDirPath(name);
    setActionBusy(true);
    try {
      await runFSCommand("fs_write", {
        target_type: targetType,
        target_id: targetID,
        path: dest,
        content: "",
      });
      toast.success(`已创建文件 ${name}`);
      setNewFileOpen(false);
      setNewFileName("");
      void loadDirectory(curPath);
      setEditorFile({ path: dest, size: 0, content: "", is_binary: false });
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
    } finally {
      setActionBusy(false);
    }
  };

  const handleRename = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!renameTarget) return;
    const nextName = renameValue.trim();
    if (!nextName || nextName === renameTarget.name) return;
    const newPath = nextName.includes("/") || nextName.includes("\\") ? nextName : joinInCurrentDirPath(nextName);
    setActionBusy(true);
    try {
      await runFSCommand("fs_rename", {
        target_type: targetType,
        target_id: targetID,
        old_path: renameTarget.path,
        new_path: newPath,
      });
      toast.success("重命名成功");
      setRenameTarget(null);
      void loadDirectory(curPath);
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
    } finally {
      setActionBusy(false);
    }
  };

  const handleSetPerms = async (payload: {
    mode: string;
    owner: string;
    group: string;
    recursive: boolean;
  }) => {
    if (!chmodTarget) return;
    setActionBusy(true);
    try {
      const data = await runFSCommand("fs_set_perms", {
        target_type: targetType,
        target_id: targetID,
        path: chmodTarget.path,
        mode: payload.mode,
        owner: payload.owner,
        group: payload.group,
        recursive: payload.recursive,
      });
      toast.success(data?.output || `已更新权限与属主 (${payload.mode})`);
      setChmodTarget(null);
      void loadDirectory(curPath);
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
    } finally {
      setActionBusy(false);
    }
  };

  const handleSetWinPerms = async (payload: {
    owner?: string;
    inherit_acl?: boolean;
    attributes: WindowsFileAttributes;
    entries?: WindowsACE[];
    recursive: boolean;
  }) => {
    if (!chmodTarget) return;
    setActionBusy(true);
    try {
      const params: Record<string, unknown> = {
        target_type: targetType,
        target_id: targetID,
        path: chmodTarget.path,
        attributes: payload.attributes,
        recursive: payload.recursive,
      };
      if (payload.owner !== undefined) params.owner = payload.owner;
      if (payload.inherit_acl !== undefined) params.inherit_acl = payload.inherit_acl;
      if (payload.entries !== undefined) params.entries = payload.entries;
      const data = await runFSCommand("fs_set_perms", params);
      toast.success(data?.output || "已更新 Windows NTFS 权限与属性");
      setChmodTarget(null);
      void loadDirectory(curPath);
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
    } finally {
      setActionBusy(false);
    }
  };

  const handleDelete = async () => {
    if (!deleteTarget) return;
    setActionBusy(true);
    try {
      await runFSCommand("fs_delete", {
        target_type: targetType,
        target_id: targetID,
        path: deleteTarget.path,
      });
      toast.success(`已删除 ${deleteTarget.name}`);
      setDeleteTarget(null);
      void loadDirectory(curPath);
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
    } finally {
      setActionBusy(false);
    }
  };

  return (
    <div
      className="relative space-y-3"
      onDragOver={(e) => {
        e.preventDefault();
        setIsDragOver(true);
      }}
      onDragLeave={(e) => {
        if (!e.currentTarget.contains(e.relatedTarget as Node)) {
          setIsDragOver(false);
        }
      }}
      onDrop={(e) => {
        e.preventDefault();
        setIsDragOver(false);
        if (isOnline && e.dataTransfer.files.length > 0) {
          uploadFiles(e.dataTransfer.files);
        }
      }}
    >
      {/* Top toolbar */}
      <FilesToolbar
        targets={targets}
        targetsLoading={targetsLoading}
        onRefreshTargets={() => void refreshTargets()}
        targetType={targetType}
        targetID={targetID}
        onTargetChange={handleTargetChange}
        roots={listing?.roots}
        curPath={curPath}
        onSelectRoot={(r) => void loadDirectory(r)}
        isOnline={isOnline}
        loading={loading}
        onUploadClick={() => fileInputRef.current?.click()}
        onNewFile={() => {
          setNewFileName("");
          setNewFileOpen(true);
        }}
        onNewDir={() => {
          setNewDirName("");
          setNewDirOpen(true);
        }}
        onRefresh={() => void loadDirectory(curPath)}
        fileInputRef={fileInputRef}
        onFileInputSelected={uploadFiles}
      />

      {/* Path Navigation + Filter */}
      <PathBar
        canGoUp={!!listing?.parent}
        loading={loading}
        onGoUp={() => listing?.parent && void loadDirectory(listing.parent)}
        pathInput={pathInput}
        onPathChange={setPathInput}
        onSubmitPath={() => void loadDirectory(pathInput.trim() || "/")}
        filterText={filterText}
        onFilterChange={setFilterText}
        showHidden={showHidden}
        onToggleHidden={() => setShowHidden((v) => !v)}
      />

      {/* Breadcrumbs */}
      <Breadcrumbs crumbs={breadcrumbs} onNavigate={(p) => void loadDirectory(p)} />

      {/* Active Upload Progress List */}
      <UploadQueue
        uploads={uploads}
        onAbort={(id) => uploadXHRsRef.current[id]?.abort()}
        onClearCompleted={() => setUploads((prev) => prev.filter((u) => u.status === "uploading"))}
      />

      {/* Directory Table */}
      <FileTable
        isOnline={isOnline}
        loading={loading}
        listing={listing}
        error={error}
        entries={filteredEntries}
        isWindowsPerm={isWindowsPerm}
        sortKey={sortKey}
        sortDir={sortDir}
        onSort={toggleSort}
        onOpen={(entry) => void openEntry(entry)}
        onDownload={downloadFile}
        onRename={(entry) => {
          setRenameTarget(entry);
          setRenameValue(entry.name);
        }}
        onPerm={(entry) => void openPermModal(entry)}
        onDelete={setDeleteTarget}
      />

      {/* Drag & drop overlay */}
      {isDragOver && (
        <div className="pointer-events-none fixed inset-0 z-40 flex items-center justify-center bg-sky-950/40 backdrop-blur-[2px]">
          <div className="rounded-2xl border-2 border-dashed border-sky-400 bg-zinc-900/95 px-8 py-6 text-center shadow-2xl">
            <Upload className="mx-auto h-8 w-8 text-sky-400" />
            <p className="mt-2 text-sm font-semibold text-zinc-100">松开即可上传至当前目录</p>
            <p className="mt-1 font-mono text-xs text-sky-300">{curPath || "/"}</p>
          </div>
        </div>
      )}

      {/* Syntax-Highlighted Multi-Mode Editor Modal */}
      {editorFile && (
        <FileEditorModalLazy
          file={editorFile}
          saving={editorSaving}
          onSave={saveEditor}
          onDownload={downloadFile}
          onClose={() => setEditorFile(null)}
        />
      )}

      {/* New Directory Modal */}
      {newDirOpen && (
        <PromptModal
          title="新建目录"
          label="目录名称"
          placeholder="例如 models"
          value={newDirName}
          busy={actionBusy}
          onChange={setNewDirName}
          onClose={() => setNewDirOpen(false)}
          onSubmit={handleCreateDir}
        />
      )}

      {/* New File Modal */}
      {newFileOpen && (
        <PromptModal
          title="新建文件"
          label="文件名称"
          placeholder="例如 config.yaml"
          value={newFileName}
          busy={actionBusy}
          onChange={setNewFileName}
          onClose={() => setNewFileOpen(false)}
          onSubmit={handleCreateFile}
        />
      )}

      {/* Rename Modal */}
      {renameTarget && (
        <PromptModal
          title="重命名 / 移动"
          label="新名称或目标绝对路径"
          placeholder={renameTarget.name}
          value={renameValue}
          busy={actionBusy}
          onChange={setRenameValue}
          onClose={() => setRenameTarget(null)}
          onSubmit={handleRename}
        />
      )}

      {/* Graphical Permissions & Ownership Modal (Unix POSIX vs Windows NTFS) */}
      {chmodTarget && isWindowsPerm && (
        <WindowsPermModal
          entry={chmodTarget}
          security={winSecurity}
          loadingSecurity={winSecurityLoading}
          loadError={winSecurityError}
          users={identities.users}
          groups={identities.groups}
          busy={actionBusy}
          onClose={() => setChmodTarget(null)}
          onSubmit={(payload) => void handleSetWinPerms(payload)}
        />
      )}
      {chmodTarget && !isWindowsPerm && (
        <ChmodModal
          entry={chmodTarget}
          users={identities.users}
          groups={identities.groups}
          busy={actionBusy}
          onClose={() => setChmodTarget(null)}
          onSubmit={(payload) => void handleSetPerms(payload)}
        />
      )}

      {/* Delete Confirm Modal */}
      {deleteTarget && (
        <ConfirmDeleteModal
          entry={deleteTarget}
          busy={actionBusy}
          onCancel={() => setDeleteTarget(null)}
          onConfirm={() => void handleDelete()}
        />
      )}
    </div>
  );
}