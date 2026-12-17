import { useCallback, useRef, useState } from "react";
import { toast } from "sonner";
import type { BroadcastNodeOutcome, UpdateCheckResult } from "../../types/backplane";
import { isAbortError } from "../../utils/api";

export type UpdateChannel = "latest" | "stable";

interface UseUpdatesStateOptions {
  /** Master 更新包就绪且需要重启时回调（父级负责进入 restarting 阶段并等待恢复）。 */
  onRestartPending: () => void;
  /** 无需重启时重新拉取系统信息。 */
  reload: () => Promise<void>;
}

/** 检查更新 / Master 升级 / Agent 批量自更新的状态与请求逻辑。 */
export function useUpdatesState({ onRestartPending, reload }: UseUpdatesStateOptions) {
  const [updateChannel, setUpdateChannelState] = useState<UpdateChannel>("latest");
  const [repoBaseURL, setRepoBaseURL] = useState("https://git.itouc.cn");
  const [repoOwner, setRepoOwner] = useState("Backplane");
  const [repoName, setRepoName] = useState("backplane");
  const [releaseToken, setReleaseToken] = useState("");
  const [hasReleaseToken, setHasReleaseToken] = useState(false);

  const [checkingUpdate, setCheckingUpdate] = useState(false);
  const [updateCheck, setUpdateCheck] = useState<UpdateCheckResult | null>(null);
  /** updateCheck 对应的检查渠道；渠道切换后与 updateCheck 一起作废，避免展示与升级渠道错配。 */
  const [checkedChannel, setCheckedChannel] = useState<UpdateChannel | null>(null);
  const [updatingMaster, setUpdatingMaster] = useState(false);
  const [selectedNodeIDs, setSelectedNodeIDs] = useState<string[]>([]);
  const [updatingAgents, setUpdatingAgents] = useState(false);
  const [agentUpdateResults, setAgentUpdateResults] = useState<BroadcastNodeOutcome[] | null>(null);

  // 检查更新的请求序号与 AbortController：渠道切换或重复点击时作废旧请求，迟到响应不得覆盖新结果。
  const checkSeqRef = useRef(0);
  const checkAbortRef = useRef<AbortController | null>(null);
  const updateChannelRef = useRef(updateChannel);
  updateChannelRef.current = updateChannel;

  /** 作废在途检查请求与过期结果（渠道切换、服务端回填时调用）。 */
  const invalidateUpdateCheck = useCallback(() => {
    checkSeqRef.current += 1;
    checkAbortRef.current?.abort();
    checkAbortRef.current = null;
    setUpdateCheck(null);
    setCheckedChannel(null);
    setSelectedNodeIDs([]);
    setCheckingUpdate(false);
  }, []);

  /** 渠道切换：作废旧渠道的检查结果，保证检查结果与当前渠道始终一致。 */
  const setUpdateChannel = useCallback((ch: UpdateChannel) => {
    if (updateChannelRef.current === ch) return;
    invalidateUpdateCheck();
    setUpdateChannelState(ch);
  }, [invalidateUpdateCheck]);

  /** 服务端视图回填；token 不回传，始终清空。渠道以服务端为准，旧检查结果一并作废。 */
  const hydrate = useCallback((v: {
    channel: UpdateChannel;
    repo_base_url: string;
    repo_owner: string;
    repo_name: string;
    has_release_token: boolean;
  }) => {
    invalidateUpdateCheck();
    setUpdateChannelState(v.channel);
    setRepoBaseURL(v.repo_base_url);
    setRepoOwner(v.repo_owner);
    setRepoName(v.repo_name);
    setHasReleaseToken(v.has_release_token);
    setReleaseToken("");
  }, [invalidateUpdateCheck]);

  const checkUpdates = useCallback(async (ch: UpdateChannel = updateChannel) => {
    // 中止上一次在途请求并递增序号：旧渠道/旧请求的迟到响应不得覆盖最新结果。
    checkAbortRef.current?.abort();
    const controller = new AbortController();
    checkAbortRef.current = controller;
    const seq = ++checkSeqRef.current;

    setCheckingUpdate(true);
    setAgentUpdateResults(null);
    try {
      const res = await fetch(`/api/v1/system/update/check?channel=${encodeURIComponent(ch)}`, {
        signal: controller.signal,
      });
      const json = await res.json();
      if (!res.ok) throw new Error(json?.error || `HTTP ${res.status}`);
      if (seq !== checkSeqRef.current) return; // 已被更新的请求或渠道切换作废
      const result = json as UpdateCheckResult;
      setUpdateCheck(result);
      setCheckedChannel(ch);
      const needsIDs = result.agents
        .filter((a) => a.status === "online" && a.needs_update)
        .map((a) => a.node_id);
      setSelectedNodeIDs(needsIDs);
      toast.success(
        result.has_update
          ? `发现新版本 ${result.latest_version}`
          : `Master 已是 ${ch} 最新版本`
      );
    } catch (err) {
      if (isAbortError(err) || seq !== checkSeqRef.current) return;
      toast.error("检查更新失败: " + String(err instanceof Error ? err.message : err));
    } finally {
      if (seq === checkSeqRef.current) setCheckingUpdate(false);
    }
  }, [updateChannel]);

  const masterUpdate = useCallback(async () => {
    // 存在检查结果时，升级渠道必须与结果对应的渠道一致，避免“展示旧渠道、升级新渠道”的错配。
    const channel = checkedChannel ?? updateChannel;
    setUpdatingMaster(true);
    try {
      const res = await fetch("/api/v1/system/update/master", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ channel }),
      });
      const json = await res.json();
      if (!res.ok) throw new Error(json?.error || `HTTP ${res.status}`);
      toast.success(json.message || "Master 更新包已就绪");
      if (json.restart_pending) {
        onRestartPending();
      } else {
        await reload();
      }
    } catch (err) {
      toast.error("更新 Master 失败: " + String(err instanceof Error ? err.message : err));
    } finally {
      setUpdatingMaster(false);
    }
  }, [checkedChannel, updateChannel, onRestartPending, reload]);

  const batchUpdateAgents = useCallback(async () => {
    if (selectedNodeIDs.length === 0) {
      toast.warning("请先勾选需要升级的在线节点");
      return;
    }
    setUpdatingAgents(true);
    setAgentUpdateResults(null);
    try {
      const res = await fetch("/api/v1/system/update/agents", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          node_ids: selectedNodeIDs,
          target_version: updateCheck?.latest_version || "",
        }),
      });
      const json = await res.json();
      if (!res.ok) throw new Error(json?.error || `HTTP ${res.status}`);
      const list = (json.outcomes as BroadcastNodeOutcome[] | undefined) ?? [];
      setAgentUpdateResults(list);
      toast.success(`自更新下发完成：${json.succeeded ?? 0}/${json.total ?? list.length} 台成功`);
      window.setTimeout(() => void checkUpdates(updateChannel), 3500);
    } catch (err) {
      toast.error("批量下发更新失败: " + String(err instanceof Error ? err.message : err));
    } finally {
      setUpdatingAgents(false);
    }
  }, [selectedNodeIDs, updateCheck, updateChannel, checkUpdates]);

  return {
    updateChannel,
    setUpdateChannel,
    repoBaseURL,
    setRepoBaseURL,
    repoOwner,
    setRepoOwner,
    repoName,
    setRepoName,
    releaseToken,
    setReleaseToken,
    hasReleaseToken,
    checkingUpdate,
    updateCheck,
    checkedChannel,
    updatingMaster,
    selectedNodeIDs,
    setSelectedNodeIDs,
    updatingAgents,
    agentUpdateResults,
    hydrate,
    checkUpdates,
    masterUpdate,
    batchUpdateAgents,
  };
}