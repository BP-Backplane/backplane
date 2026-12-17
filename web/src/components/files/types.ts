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

// Windows 盘符/卷根：C:\、C:、\\?\C:\、\\.\C:\ 等。Agent 端对这类路径的
// fs_delete 直接拒绝，前端同步隐藏删除入口，避免用户点了才报错。
const WINDOWS_VOLUME_ROOT_RE = /^(\\\\[?.]\\)?[A-Za-z]:[\\/]*$/;

/** 判断路径是否为文件系统/卷根目录（Unix "/" 或 Windows 盘符根）。 */
export function isRootFilePath(p: string): boolean {
  const s = (p ?? "").trim();
  if (s === "" || s === "/" || s === "\\") return true;
  return WINDOWS_VOLUME_ROOT_RE.test(s);
}

/**
 * 新建文件重名预检：对照当前目录列表拒绝重名（列表可能过期，仅作 UX 预检）。
 * 最终以 Agent 端 fs_create 的 O_CREATE|O_EXCL 排他创建语义为准，不会截断已有文件。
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