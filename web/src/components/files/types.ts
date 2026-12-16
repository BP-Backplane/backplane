import type {
  ExecTargetType,
  FileReadResult,
  WindowsACE,
  WindowsFileAttributes,
} from "../../types/backplane";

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