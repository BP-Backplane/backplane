import { useCallback, useRef, useState } from "react";
import { toast } from "sonner";
import type { ExecTargetType } from "../../types/backplane";
import type { UploadTask } from "./types";

export function useFileUploads({
  nodeId,
  targetType,
  targetID,
  joinPath,
  refreshDir,
}: {
  nodeId: string;
  targetType: ExecTargetType;
  targetID: string;
  joinPath: (name: string) => string;
  refreshDir: () => void;
}) {
  const [uploads, setUploads] = useState<UploadTask[]>([]);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const uploadXHRsRef = useRef<Record<string, XMLHttpRequest>>({});

  const uploadFiles = useCallback(
    (fileList: FileList | File[]) => {
      const items = Array.from(fileList);
      if (items.length === 0) return;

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
            refreshDir();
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
    [nodeId, targetType, targetID, joinPath, refreshDir]
  );

  return { uploads, setUploads, uploadFiles, fileInputRef, uploadXHRsRef };
}