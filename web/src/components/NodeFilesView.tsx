import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  Check,
  ChevronRight,
  Download,
  Edit3,
  Eye,
  EyeOff,
  File,
  FileCode2,
  FilePlus2,
  Folder,
  FolderPlus,
  HardDrive,
  Link2,
  Loader2,
  RefreshCw,
  Search,
  Shield,
  Trash2,
  Upload,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type {
  ExecTargetType,
  FileEntry,
  FileListResult,
  FileReadResult,
  NodeRecord,
  WindowsACE,
  WindowsFileAttributes,
  WindowsFileSecurity,
} from "../types/backplane";
import { formatOctalMode, formatSymbolicMode, parseOctalMode, type ParsedUnixMode, type TripletPerm } from "../utils/fileMode";
import { sortFileEntries, type FileSortDir, type FileSortKey } from "../utils/fileSort";
import { formatBytes } from "../utils/thermal";
import { ExecTargetSelector, targetKey, useExecTargets } from "./ExecTargetSelector";
import { WindowsPermModal } from "./WindowsPermModal";

const LazyFileEditorModal = lazy(() =>
  import("./FileEditorModal").then((m) => ({ default: m.FileEditorModal }))
);

interface NodeFilesViewProps {
  node: NodeRecord;
}

interface UploadTask {
  id: string;
  name: string;
  destPath: string;
  size: number;
  loaded: number;
  speedBps: number;
  status: "uploading" | "done" | "error";
  error?: string;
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
  const [chmodTarget, setChmodTarget] = useState<FileEntry | null>(null);
  const [identities, setIdentities] = useState<{
    users: Array<{ id: number; name: string; sid?: string }>;
    groups: Array<{ id: number; name: string; sid?: string }>;
  }>({ users: [], groups: [] });
  const [winSecurity, setWinSecurity] = useState<WindowsFileSecurity | null>(null);
  const [winSecurityLoading, setWinSecurityLoading] = useState(false);
  const [winSecurityError, setWinSecurityError] = useState("");
  const permReqSeqRef = useRef(0);
  const [deleteTarget, setDeleteTarget] = useState<FileEntry | null>(null);
  const [actionBusy, setActionBusy] = useState(false);

  const [uploads, setUploads] = useState<UploadTask[]>([]);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const uploadXHRsRef = useRef<Record<string, XMLHttpRequest>>({});

  const runFSCommand = useCallback(
    async (action: string, params: Record<string, unknown>) => {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(node.id)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ action, params }),
      });
      const data = await res.json();
      if (!res.ok || !data?.ok) {
        throw new Error(data?.error || `操作失败 (HTTP ${res.status})`);
      }
      return data;
    },
    [node.id]
  );

  const loadDirectory = useCallback(
    async (reqPath: string, tType = targetType, tID = targetID) => {
      if (!isOnline) return;
      setLoading(true);
      setError("");
      try {
        const data = await runFSCommand("fs_list", {
          target_type: tType,
          target_id: tID,
          path: reqPath,
        });
        const result = data?.data?.result as FileListResult | undefined;
        if (result) {
          setListing(result);
          setCurPath(result.path);
          setPathInput(result.path);
        }
      } catch (err) {
        setError(String(err instanceof Error ? err.message : err));
      } finally {
        setLoading(false);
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

  const sep = listing?.separator || "/";
  const isWindowsPerm = listing?.perm_model === "windows" || sep === "\\";
  const joinInCurrentDir = useCallback(
    (name: string) => {
      if (!curPath || curPath === "/") {
        return targetType === "host" && sep === "\\" ? name : `/${name}`;
      }
      return curPath.endsWith(sep) ? `${curPath}${name}` : `${curPath}${sep}${name}`;
    },
    [curPath, sep, targetType]
  );

  const breadcrumbs = useMemo(() => {
    if (!curPath) return [];
    if (sep === "\\") {
      if (curPath === "/") return [{ label: "全部驱动器", path: "/" }];
      const parts = curPath.split("\\").filter(Boolean);
      const crumbs: Array<{ label: string; path: string }> = [{ label: "此电脑", path: "/" }];
      let acc = "";
      parts.forEach((p, idx) => {
        if (idx === 0) {
          acc = `${p}\\`;
        } else {
          acc = acc.endsWith("\\") ? `${acc}${p}` : `${acc}\\${p}`;
        }
        crumbs.push({ label: p, path: acc });
      });
      return crumbs;
    }
    const parts = curPath.split("/").filter(Boolean);
    const crumbs: Array<{ label: string; path: string }> = [{ label: "/", path: "/" }];
    let acc = "";
    for (const p of parts) {
      acc += "/" + p;
      crumbs.push({ label: p, path: acc });
    }
    return crumbs;
  }, [curPath, sep]);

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
    const qs = new URLSearchParams({
      target_type: targetType,
      target_id: targetID,
      path: filePath,
    });
    const url = `/api/v1/nodes/${encodeURIComponent(node.id)}/files/download?${qs.toString()}`;
    const a = document.createElement("a");
    a.href = url;
    a.download = "";
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
  };

  const uploadFiles = (fileList: FileList | File[]) => {
    const items = Array.from(fileList);
    if (items.length === 0) return;

    for (const file of items) {
      const destPath = joinInCurrentDir(file.name);
      const taskId = `up-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const task: UploadTask = {
        id: taskId,
        name: file.name,
        destPath,
        size: file.size,
        loaded: 0,
        speedBps: 0,
        status: "uploading",
      };
      setUploads((prev) => [task, ...prev.slice(0, 9)]);

      const qs = new URLSearchParams({
        target_type: targetType,
        target_id: targetID,
        path: destPath,
      });
      const xhr = new XMLHttpRequest();
      uploadXHRsRef.current[taskId] = xhr;
      const startedAt = Date.now();

      xhr.open("POST", `/api/v1/nodes/${encodeURIComponent(node.id)}/files/upload?${qs.toString()}`);
      xhr.setRequestHeader("Content-Type", "application/octet-stream");

      xhr.upload.onprogress = (ev) => {
        if (!ev.lengthComputable) return;
        const elapsedSec = Math.max(0.2, (Date.now() - startedAt) / 1000);
        const speed = ev.loaded / elapsedSec;
        setUploads((prev) =>
          prev.map((u) => (u.id === taskId ? { ...u, loaded: ev.loaded, speedBps: speed } : u))
        );
      };

      xhr.onload = () => {
        delete uploadXHRsRef.current[taskId];
        if (xhr.status >= 200 && xhr.status < 300) {
          setUploads((prev) =>
            prev.map((u) =>
              u.id === taskId ? { ...u, loaded: file.size, status: "done" } : u
            )
          );
          toast.success(`已上传 ${file.name}`);
          void loadDirectory(curPath);
        } else {
          let errMsg = `HTTP ${xhr.status}`;
          try {
            const parsed = JSON.parse(xhr.responseText);
            if (parsed?.error) errMsg = parsed.error;
          } catch {
            // ignore parse error
          }
          setUploads((prev) =>
            prev.map((u) => (u.id === taskId ? { ...u, status: "error", error: errMsg } : u))
          );
          toast.error(`上传 ${file.name} 失败: ${errMsg}`);
        }
      };

      xhr.onerror = () => {
        delete uploadXHRsRef.current[taskId];
        setUploads((prev) =>
          prev.map((u) => (u.id === taskId ? { ...u, status: "error", error: "网络中断" } : u))
        );
        toast.error(`上传 ${file.name} 网络中断`);
      };

      xhr.onabort = () => {
        delete uploadXHRsRef.current[taskId];
        setUploads((prev) => prev.filter((u) => u.id !== taskId));
      };

      xhr.send(file);
    }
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
        path: joinInCurrentDir(name),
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
    const dest = joinInCurrentDir(name);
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
    const newPath = nextName.includes("/") || nextName.includes("\\") ? nextName : joinInCurrentDir(nextName);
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

  const openPermModal = useCallback(
    async (entry: FileEntry) => {
      const reqId = ++permReqSeqRef.current;
      setChmodTarget(entry);
      setWinSecurity(null);
      setWinSecurityError("");

      if (isWindowsPerm) {
        setWinSecurityLoading(true);
        const [idRes, permRes] = await Promise.allSettled([
          runFSCommand("fs_identities", {
            target_type: targetType,
            target_id: targetID,
          }),
          runFSCommand("fs_get_perms", {
            target_type: targetType,
            target_id: targetID,
            path: entry.path,
          }),
        ]);
        if (permReqSeqRef.current !== reqId) return;

        if (idRes.status === "fulfilled") {
          const users = (idRes.value?.data?.users as Array<{ id: number; name: string; sid?: string }> | undefined) ?? [];
          const groups = (idRes.value?.data?.groups as Array<{ id: number; name: string; sid?: string }> | undefined) ?? [];
          setIdentities({ users, groups });
        } else {
          setIdentities({ users: [], groups: [] });
        }

        if (permRes.status === "fulfilled") {
          const sec = permRes.value?.data?.windows as WindowsFileSecurity | undefined;
          if (sec) {
            setWinSecurity(sec);
          } else {
            setWinSecurityError("未返回 Windows NTFS 权限详情");
          }
        } else {
          setWinSecurityError(
            String(permRes.reason instanceof Error ? permRes.reason.message : permRes.reason)
          );
        }
        setWinSecurityLoading(false);
        return;
      }

      setWinSecurityLoading(false);
      try {
        const data = await runFSCommand("fs_identities", {
          target_type: targetType,
          target_id: targetID,
        });
        if (permReqSeqRef.current !== reqId) return;
        const users = (data?.data?.users as Array<{ id: number; name: string; sid?: string }> | undefined) ?? [];
        const groups = (data?.data?.groups as Array<{ id: number; name: string; sid?: string }> | undefined) ?? [];
        setIdentities({ users, groups });
      } catch {
        if (permReqSeqRef.current === reqId) {
          setIdentities({ users: [], groups: [] });
        }
      }
    },
    [isWindowsPerm, runFSCommand, targetType, targetID]
  );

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
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-3.5 py-2.5">
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-xs font-medium text-zinc-400">文件系统</span>
          <ExecTargetSelector
            targets={targets}
            valueKey={targetKey(targetType, targetID)}
            onChange={handleTargetChange}
            onRefresh={() => void refreshTargets()}
            loading={targetsLoading}
            onlyRunning
          />

          {listing?.roots && listing.roots.length > 1 && (
            <div className="flex items-center gap-1">
              {listing.roots.map((r) => (
                <button
                  key={r}
                  type="button"
                  onClick={() => void loadDirectory(r)}
                  className={clsx(
                    "inline-flex items-center gap-1 rounded-md border px-2 py-1 font-mono text-[11px]",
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
                uploadFiles(e.target.files);
                e.target.value = "";
              }
            }}
          />
          <button
            type="button"
            disabled={!isOnline}
            onClick={() => fileInputRef.current?.click()}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/35 bg-sky-500/10 px-2.5 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20 disabled:opacity-40"
          >
            <Upload className="h-3.5 w-3.5" />
            上传文件
          </button>
          <button
            type="button"
            disabled={!isOnline}
            onClick={() => {
              setNewFileName("");
              setNewFileOpen(true);
            }}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100 disabled:opacity-40"
          >
            <FilePlus2 className="h-3.5 w-3.5" />
            新建文件
          </button>
          <button
            type="button"
            disabled={!isOnline}
            onClick={() => {
              setNewDirName("");
              setNewDirOpen(true);
            }}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100 disabled:opacity-40"
          >
            <FolderPlus className="h-3.5 w-3.5" />
            新建目录
          </button>
          <button
            type="button"
            disabled={!isOnline || loading}
            onClick={() => void loadDirectory(curPath)}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100 disabled:opacity-40"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            刷新
          </button>
        </div>
      </div>

      {/* Path Navigation + Filter */}
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-zinc-800/80 bg-zinc-900/50 px-3 py-2">
        <div className="flex min-w-0 flex-1 items-center gap-1.5">
          <button
            type="button"
            disabled={!listing?.parent || loading}
            onClick={() => listing?.parent && void loadDirectory(listing.parent)}
            title="返回上一级"
            className="bp-btn inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-md border border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-zinc-700 disabled:opacity-35"
          >
            <ArrowUp className="h-3.5 w-3.5" />
          </button>

          <form
            onSubmit={(e) => {
              e.preventDefault();
              void loadDirectory(pathInput.trim() || "/");
            }}
            className="flex min-w-[200px] flex-1 items-center gap-1.5"
          >
            <input
              type="text"
              value={pathInput}
              onChange={(e) => setPathInput(e.target.value)}
              placeholder="输入绝对路径并回车..."
              className="w-full rounded-md border border-zinc-800 bg-zinc-950 px-2.5 py-1 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-sky-500/50"
            />
          </form>
        </div>

        <div className="flex items-center gap-2">
          <div className="relative w-44 sm:w-52">
            <Search className="pointer-events-none absolute left-2 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
            <input
              type="text"
              value={filterText}
              onChange={(e) => setFilterText(e.target.value)}
              placeholder="过滤当前目录..."
              className="w-full rounded-md border border-zinc-800 bg-zinc-950 py-1 pl-7 pr-2 text-xs text-zinc-200 placeholder-zinc-500 outline-none focus:border-sky-500/50"
            />
          </div>
          <button
            type="button"
            onClick={() => setShowHidden((v) => !v)}
            className={clsx(
              "inline-flex items-center gap-1 rounded-md border px-2 py-1 text-[11px]",
              showHidden
                ? "border-sky-500/35 bg-sky-500/10 text-sky-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
            )}
            title="显示/隐藏以 . 开头的隐藏文件"
          >
            {showHidden ? <Eye className="h-3 w-3" /> : <EyeOff className="h-3 w-3" />}
            隐藏文件
          </button>
        </div>
      </div>

      {/* Breadcrumbs */}
      {breadcrumbs.length > 0 && (
        <div className="flex flex-wrap items-center gap-0.5 px-1 text-xs">
          {breadcrumbs.map((b, idx) => (
            <span key={b.path} className="inline-flex items-center gap-0.5">
              {idx > 0 && <ChevronRight className="h-3.5 w-3.5 text-zinc-600" />}
              <button
                type="button"
                onClick={() => void loadDirectory(b.path)}
                className={clsx(
                  "rounded px-1.5 py-0.5 font-mono transition-colors",
                  idx === breadcrumbs.length - 1
                    ? "bg-zinc-800 text-zinc-100"
                    : "text-zinc-400 hover:bg-zinc-800/70 hover:text-zinc-200"
                )}
              >
                {b.label}
              </button>
            </span>
          ))}
        </div>
      )}

      {/* Active Upload Progress List */}
      {uploads.length > 0 && (
        <div className="space-y-1.5 rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-3">
          <div className="flex items-center justify-between text-xs font-medium text-zinc-300">
            <span>上传队列 ({uploads.filter((u) => u.status === "uploading").length} 进行中)</span>
            <button
              type="button"
              onClick={() => setUploads((prev) => prev.filter((u) => u.status === "uploading"))}
              className="text-[11px] text-zinc-400 hover:text-zinc-200"
            >
              清除已完成
            </button>
          </div>
          {uploads.map((u) => {
            const pct = u.size > 0 ? Math.min(100, Math.round((u.loaded * 100) / u.size)) : u.status === "done" ? 100 : 0;
            return (
              <div key={u.id} className="rounded-lg border border-zinc-800 bg-zinc-950/70 px-3 py-2 text-xs">
                <div className="flex items-center justify-between gap-2">
                  <span className="truncate font-mono text-zinc-200">{u.destPath}</span>
                  <div className="flex shrink-0 items-center gap-2 tabular-nums">
                    {u.status === "uploading" ? (
                      <>
                        <span className="text-sky-300">
                          {formatBytes(u.loaded)} / {formatBytes(u.size)} ({pct}%) · {formatBytes(u.speedBps)}/s
                        </span>
                        <button
                          type="button"
                          onClick={() => uploadXHRsRef.current[u.id]?.abort()}
                          className="text-zinc-500 hover:text-rose-400"
                          title="取消上传"
                        >
                          <X className="h-3.5 w-3.5" />
                        </button>
                      </>
                    ) : u.status === "done" ? (
                      <span className="inline-flex items-center gap-1 text-emerald-400">
                        <Check className="h-3.5 w-3.5" />
                        已完成 ({formatBytes(u.size)})
                      </span>
                    ) : (
                      <span className="text-rose-400">{u.error || "失败"}</span>
                    )}
                  </div>
                </div>
                {u.status === "uploading" && (
                  <div className="mt-1.5 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                    <div
                      className="h-full rounded-full bg-sky-400 transition-all"
                      style={{ width: `${pct}%` }}
                    />
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}

      {/* Directory Table */}
      <div className="overflow-hidden rounded-xl border border-zinc-800/90 bg-zinc-900/60">
        {!isOnline ? (
          <div className="py-16 text-center text-xs text-zinc-500">节点当前离线</div>
        ) : error ? (
          <div className="px-4 py-12 text-center text-xs text-rose-300">{error}</div>
        ) : loading && !listing ? (
          <div className="flex items-center justify-center gap-2 py-16 text-xs text-zinc-400">
            <Loader2 className="h-4 w-4 animate-spin text-sky-400" />
            <span>正在加载目录...</span>
          </div>
        ) : filteredEntries.length === 0 ? (
          <div className="py-16 text-center text-xs text-zinc-500">当前目录为空或无匹配项</div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-left text-xs tabular-nums">
              <thead className="border-b border-zinc-800 bg-zinc-950/60 text-[11px] text-zinc-400">
                <tr>
                  <SortableHeader
                    label="名称"
                    colKey="name"
                    activeKey={sortKey}
                    dir={sortDir}
                    onSort={toggleSort}
                    className="py-2.5 pl-4 pr-3"
                  />
                  <SortableHeader
                    label="大小"
                    colKey="size"
                    activeKey={sortKey}
                    dir={sortDir}
                    onSort={toggleSort}
                    className="py-2.5 pr-3"
                  />
                  <SortableHeader
                    label={isWindowsPerm ? "属性 / ACL" : "权限"}
                    colKey="mode"
                    activeKey={sortKey}
                    dir={sortDir}
                    onSort={toggleSort}
                    className="py-2.5 pr-3"
                  />
                  <SortableHeader
                    label={isWindowsPerm ? "所有者" : "属主"}
                    colKey="owner"
                    activeKey={sortKey}
                    dir={sortDir}
                    onSort={toggleSort}
                    className="py-2.5 pr-3"
                  />
                  <SortableHeader
                    label="修改时间"
                    colKey="mtime"
                    activeKey={sortKey}
                    dir={sortDir}
                    onSort={toggleSort}
                    className="py-2.5 pr-3"
                  />
                  <th className="py-2.5 pr-4 text-right font-medium">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-zinc-800/50">
                {filteredEntries.map((entry) => (
                  <tr
                    key={entry.path}
                    className="group transition-colors hover:bg-white/[0.03]"
                  >
                    <td className="py-2 pl-4 pr-3">
                      <button
                        type="button"
                        onClick={() => void openEntry(entry)}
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
                          <span className="truncate font-mono text-[10px] text-zinc-500">
                            → {entry.link_target}
                          </span>
                        )}
                      </button>
                    </td>
                    <td className="py-2 pr-3 font-mono text-zinc-400">
                      {entry.is_dir ? "-" : formatBytes(entry.size)}
                    </td>
                    <td className="py-2 pr-3 font-mono text-[11px] text-zinc-400">
                      <button
                        type="button"
                        onClick={() => void openPermModal(entry)}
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
                    <td className="py-2 pr-3 font-mono text-[11px] text-zinc-400">
                      <button
                        type="button"
                        onClick={() => void openPermModal(entry)}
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
                    <td className="py-2 pr-3 font-mono text-[11px] text-zinc-400">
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
                              onClick={() => void openEntry(entry)}
                              className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-sky-300"
                              title="在线查看 / 编辑"
                            >
                              <FileCode2 className="h-3.5 w-3.5" />
                            </button>
                            <button
                              type="button"
                              onClick={() => downloadFile(entry.path)}
                              className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-emerald-300"
                              title="下载到本地"
                            >
                              <Download className="h-3.5 w-3.5" />
                            </button>
                          </>
                        )}
                        <button
                          type="button"
                          onClick={() => {
                            setRenameTarget(entry);
                            setRenameValue(entry.name);
                          }}
                          className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-100"
                          title="重命名 / 移动"
                        >
                          <Edit3 className="h-3.5 w-3.5" />
                        </button>
                        <button
                          type="button"
                          onClick={() => void openPermModal(entry)}
                          className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-amber-300"
                          title={
                            isWindowsPerm
                              ? "修改 Windows NTFS 权限、属性与所有者"
                              : "修改权限与属主 (chmod / chown)"
                          }
                        >
                          <Shield className="h-3.5 w-3.5" />
                        </button>
                        <button
                          type="button"
                          onClick={() => setDeleteTarget(entry)}
                          className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-rose-400"
                          title="删除"
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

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
        <Suspense
          fallback={
            <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm">
              <div className="flex items-center gap-2 rounded-xl border border-zinc-800 bg-[#141418] px-5 py-3 text-xs text-zinc-300">
                <Loader2 className="h-4 w-4 animate-spin text-sky-400" />
                <span>正在加载代码编辑器...</span>
              </div>
            </div>
          }
        >
          <LazyFileEditorModal
            file={editorFile}
            saving={editorSaving}
            onSave={saveEditor}
            onDownload={downloadFile}
            onClose={() => setEditorFile(null)}
          />
        </Suspense>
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
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
          <div className="w-full max-w-md rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
            <h3 className="text-sm font-semibold text-zinc-100">确认删除</h3>
            <p className="mt-2 text-xs leading-relaxed text-zinc-400">
              确定要永久删除{deleteTarget.is_dir ? "目录及其全部内容" : "文件"}：
            </p>
            <p className="mt-1.5 break-all rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-rose-300">
              {deleteTarget.path}
            </p>
            <div className="mt-5 flex justify-end gap-2">
              <button
                type="button"
                disabled={actionBusy}
                onClick={() => setDeleteTarget(null)}
                className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
              >
                取消
              </button>
              <button
                type="button"
                disabled={actionBusy}
                onClick={() => void handleDelete()}
                className="inline-flex items-center gap-1.5 rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-50"
              >
                {actionBusy && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                确认删除
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

function SortableHeader({
  label,
  colKey,
  activeKey,
  dir,
  onSort,
  className,
}: {
  label: string;
  colKey: FileSortKey;
  activeKey: FileSortKey;
  dir: FileSortDir;
  onSort: (key: FileSortKey) => void;
  className?: string;
}) {
  const active = activeKey === colKey;
  return (
    <th className={clsx("font-medium", className)}>
      <button
        type="button"
        onClick={() => onSort(colKey)}
        className={clsx(
          "inline-flex items-center gap-1 rounded px-1 py-0.5 transition-colors select-none",
          active ? "text-sky-300" : "text-zinc-400 hover:bg-zinc-800/70 hover:text-zinc-200"
        )}
      >
        <span>{label}</span>
        {active ? (
          dir === "asc" ? (
            <ArrowUp className="h-3 w-3 text-sky-400" />
          ) : (
            <ArrowDown className="h-3 w-3 text-sky-400" />
          )
        ) : (
          <ArrowUpDown className="h-3 w-3 text-zinc-600" />
        )}
      </button>
    </th>
  );
}

function PromptModal({
  title,
  label,
  placeholder,
  value,
  busy,
  onChange,
  onClose,
  onSubmit,
}: {
  title: string;
  label: string;
  placeholder: string;
  value: string;
  busy: boolean;
  onChange: (val: string) => void;
  onClose: () => void;
  onSubmit: (e: React.FormEvent) => void;
}) {
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <form
        onSubmit={onSubmit}
        className="w-full max-w-md rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
      >
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-zinc-100">{title}</h3>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
        <div className="mt-4">
          <label className="mb-1 block text-xs text-zinc-400">{label}</label>
          <input
            type="text"
            autoFocus
            value={value}
            onChange={(e) => onChange(e.target.value)}
            placeholder={placeholder}
            className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
          />
        </div>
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
            type="submit"
            disabled={busy || !value.trim()}
            className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
          >
            {busy && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            确定
          </button>
        </div>
      </form>
    </div>
  );
}

const CHMOD_PRESETS = [
  { mode: "0644", label: "常规文件", desc: "644" },
  { mode: "0755", label: "脚本 / 目录", desc: "755" },
  { mode: "0600", label: "仅所有者密钥", desc: "600" },
  { mode: "0700", label: "私有目录", desc: "700" },
  { mode: "0777", label: "完全开放", desc: "777" },
];

function ChmodModal({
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
              <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-[10px] text-zinc-300">
                {entry.is_dir ? "文件夹" : "文件"}
              </span>
            </div>
            <p className="mt-0.5 truncate font-mono text-[11px] text-zinc-400">{entry.path}</p>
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
            <label className="mb-1 block text-[11px] text-zinc-400">所有者 (Owner / UID)</label>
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
            <label className="mb-1 block text-[11px] text-zinc-400">所属组 (Group / GID)</label>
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
            <div className="text-[10px] text-zinc-500">当前权限与归属预览</div>
            <div className="mt-0.5 font-mono text-xs font-semibold text-sky-300">
              {symbolic} {owner || "-"}:{group || "-"}
            </div>
          </div>
          <div className="text-right">
            <div className="text-[10px] text-zinc-500">八进制数值</div>
            <div className="mt-0.5 font-mono text-base font-semibold tabular-nums text-zinc-100">
              {octal}
            </div>
          </div>
        </div>

        {/* Quick Presets */}
        <div className="mt-3">
          <div className="mb-1.5 text-[11px] text-zinc-400">常用预设</div>
          <div className="flex flex-wrap gap-1.5">
            {CHMOD_PRESETS.map((p) => {
              const active = octal === p.mode;
              return (
                <button
                  key={p.mode}
                  type="button"
                  onClick={() => setPerm(parseOctalMode(p.mode))}
                  className={clsx(
                    "inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-[11px] transition-colors",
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
            <thead className="border-b border-zinc-800 bg-zinc-900/70 text-[11px] text-zinc-400">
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
                    <div className="font-mono text-[10px] text-zinc-500">{r.sub}</div>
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
                            "mx-auto inline-flex h-7 w-14 items-center justify-center rounded-lg border font-mono text-[11px] font-medium transition-colors",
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
            <span className="text-[11px] text-zinc-500">特殊标志:</span>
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
                    "rounded-md border px-2 py-0.5 font-mono text-[11px] transition-colors",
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
