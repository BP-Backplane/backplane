import { useCallback, useRef, useState } from "react";
import { toast } from "sonner";
import type { ExecTargetType } from "../../types/backplane";
import type { UploadTask } from "./types";

/** 浏览目标身份：节点 + 执行目标 + 当前目录，用于判断上传完成时视图是否仍在原处。 */
export interface DirIdentity {
  nodeId: string;
  targetType: ExecTargetType;
  targetID: string;
  dirPath: string;
}

/** 两个目标身份是否完全一致（任一字段不同即视为已离开上传时的目录）。 */
export function sameDirIdentity(a: DirIdentity, b: DirIdentity): boolean {
  return (
    a.nodeId === b.nodeId &&
    a.targetType === b.targetType &&
    a.targetID === b.targetID &&
    a.dirPath === b.dirPath
  );
}

export function useFileUploads({
  nodeId,
  targetType,
  targetID,
  dirPath,
  joinPath,
  refreshDir,
}: {
  nodeId: string;
  targetType: ExecTargetType;
  targetID: string;
  dirPath: string;
  joinPath: (name: string) => string;
  refreshDir: () => void;
}) {
  const [uploads, setUploads] = useState<UploadTask[]>([]);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const uploadXHRsRef = useRef<Record<string, XMLHttpRequest>>({});

  // 当前激活的目标身份（每次渲染同步）；上传完成时与发起上传时捕获的身份比对，
  // 避免用户已切换节点/目标/目录后，旧上传把视图拉回旧目录。
  const activeRef = useRef<DirIdentity>({ nodeId, targetType, targetID, dirPath });
  activeRef.current = { nodeId, targetType, targetID, dirPath };

  const uploadFiles = useCallback(
    (fileList: FileList | File[]) => {
      const items = Array.from(fileList);
      if (items.length === 0) return;

      const started: DirIdentity = { nodeId, targetType, targetID, dirPath };

      for (const file of items) {
        const destPath = joinPath(file.name);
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

        // 上传请求本身始终使用发起时捕获的目标参数，不受后续切换影响
        const qs = new URLSearchParams({
          target_type: targetType,
          target_id: targetID,
          path: destPath,
        });
        const xhr = new XMLHttpRequest();
        uploadXHRsRef.current[taskId] = xhr;
        const startedAt = Date.now();

        xhr.open("POST", `/api/v1/nodes/${encodeURIComponent(nodeId)}/files/upload?${qs.toString()}`);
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
            // 仅当仍停留在上传时的节点/目标/目录时才刷新，避免旧目录覆盖当前视图
            if (sameDirIdentity(activeRef.current, started)) refreshDir();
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
    },
    [nodeId, targetType, targetID, dirPath, joinPath, refreshDir]
  );

  return { uploads, setUploads, uploadFiles, fileInputRef, uploadXHRsRef };
}