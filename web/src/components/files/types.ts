import type {
  ExecTargetType,
  FileEntry,
  FileReadResult,
  WindowsACE,
  WindowsFileAttributes,
} from "../../types/backplane";

/** 执行目标身份：节点 + 执行目标（类型、ID）。文件操作上下文变化即视为不同身份。 */
export interface ExecIdentity {
  nodeId: string;
  targetType: ExecTargetType;
  targetID: string;
}

/** 两个执行目标身份是否完全一致（任一字段不同即视为已切换上下文）。 */
export function sameExecIdentity(
  a: ExecIdentity | null | undefined,
  b: ExecIdentity | null | undefined
): boolean {
  if (!a || !b) return !a && !b;
  return a.nodeId === b.nodeId && a.targetType === b.targetType && a.targetID === b.targetID;
}

/**
 * 新建文件重名检查：fs_write 对已存在文件会直接截断覆盖（Agent 端无 create-only
 * 语义），创建前先对照当前目录列表拒绝重名，避免静默覆盖已有文件。
 * 同时比对完整路径，覆盖名称中带目录分隔符的情况。
 */
export function isNameTakenInEntries(
  entries: FileEntry[] | undefined,
  name: string,
  destPath: string
): boolean {
  return (entries ?? []).some((e) => e.name === name || e.path === destPath);
}

export interface NodeFilesViewProps {
  node: { id: string; status: string };
}

export interface UploadTask {
  id: string;
  name: string;
  destPath: string;
  size: number;
  loaded: number;
  speedBps: number;
  status: "uploading" | "done" | "error";
  error?: string;
}

export type RunFSCommand = (action: string, params: Record<string, unknown>) => Promise<any>;

export interface Identities {
  users: Array<{ id: number; name: string; sid?: string }>;
  groups: Array<{ id: number; name: string; sid?: string }>;
}

export interface PermSubmitPayload {
  mode: string;
  owner: string;
  group: string;
  recursive: boolean;
}

export interface WinPermSubmitPayload {
  owner?: string;
  inherit_acl?: boolean;
  attributes: WindowsFileAttributes;
  entries?: WindowsACE[];
  recursive: boolean;
}

export interface EditorState {
  file: FileReadResult;
  saving: boolean;
}

export function sepFromListing(listing: { separator?: string } | null): string {
  return listing?.separator || "/";
}

export function isWindowsPermModel(listing: { separator?: string; perm_model?: string } | null): boolean {
  return listing?.perm_model === "windows" || sepFromListing(listing) === "\\";
}

export function joinInCurrentDir(
  curPath: string,
  sep: string,
  targetType: ExecTargetType,
  name: string
): string {
  if (!curPath || curPath === "/") {
    return targetType === "host" && sep === "\\" ? name : `/${name}`;
  }
  return curPath.endsWith(sep) ? `${curPath}${name}` : `${curPath}${sep}${name}`;
}

export function buildBreadcrumbs(curPath: string, sep: string): Array<{ label: string; path: string }> {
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
}

export function downloadFileViaAnchor(nodeId: string, targetType: ExecTargetType, targetID: string, filePath: string) {
  const qs = new URLSearchParams({
    target_type: targetType,
    target_id: targetID,
    path: filePath,
  });
  const url = `/api/v1/nodes/${encodeURIComponent(nodeId)}/files/download?${qs.toString()}`;
  const a = document.createElement("a");
  a.href = url;
  a.download = "";
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
}

export type { ExecTargetType, FileEntry, FileListResult, FileReadResult, WindowsFileSecurity } from "../../types/backplane";