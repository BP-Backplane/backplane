import { useCallback, useRef, useState } from "react";
import type { ExecTargetType, FileEntry, WindowsFileSecurity } from "../../types/backplane";
import type { Identities, RunFSCommand } from "./types";

export function usePermTarget({
  runFSCommand,
  targetType,
  targetID,
  isWindowsPerm,
}: {
  runFSCommand: RunFSCommand;
  targetType: ExecTargetType;
  targetID: string;
  isWindowsPerm: boolean;
}) {
  const [chmodTarget, setChmodTarget] = useState<FileEntry | null>(null);
  const [identities, setIdentities] = useState<Identities>({ users: [], groups: [] });
  const [winSecurity, setWinSecurity] = useState<WindowsFileSecurity | null>(null);
  const [winSecurityLoading, setWinSecurityLoading] = useState(false);
  const [winSecurityError, setWinSecurityError] = useState("");
  const permReqSeqRef = useRef(0);

  // 重置权限上下文：递增序号作废在途的 identities / perms 请求并清空已打开状态，
  // 供切换执行目标、节点或在线状态复位时调用，避免旧目标的权限弹窗残留。
  const resetPermSession = useCallback(() => {
    permReqSeqRef.current += 1;
    setChmodTarget(null);
    setIdentities({ users: [], groups: [] });
    setWinSecurity(null);
    setWinSecurityLoading(false);
    setWinSecurityError("");
  }, []);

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

  return {
    chmodTarget,
    setChmodTarget,
    identities,
    winSecurity,
    winSecurityLoading,
    winSecurityError,
    openPermModal,
    resetPermSession,
  };
}