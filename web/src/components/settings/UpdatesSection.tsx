import clsx from "clsx";
import type { BroadcastNodeOutcome, UpdateCheckResult } from "../../types/backplane";
import { BTN_PRIMARY, BTN_SECONDARY, INPUT_CLASS, OutcomeList } from "./shared";
import { Loader2, RefreshCw, Save, Download } from "lucide-react";

export function UpdatesSection({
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
  savingSettings,
  checkingUpdate,
  updateCheck,
  selectedNodeIDs,
  setSelectedNodeIDs,
  updatingMaster,
  updatingAgents,
  agentUpdateResults,
  onSaveSettings,
  onCheckUpdates,
  onMasterUpdate,
  onBatchUpdateAgents,
}: {
  updateChannel: "latest" | "stable";
  setUpdateChannel: (c: "latest" | "stable") => void;
  repoBaseURL: string;
  setRepoBaseURL: (v: string) => void;
  repoOwner: string;
  setRepoOwner: (v: string) => void;
  repoName: string;
  setRepoName: (v: string) => void;
  releaseToken: string;
  setReleaseToken: (v: string) => void;
  hasReleaseToken: boolean;
  savingSettings: boolean;
  checkingUpdate: boolean;
  updateCheck: UpdateCheckResult | null;
  selectedNodeIDs: string[];
  setSelectedNodeIDs: (ids: string[] | ((p: string[]) => string[])) => void;
  updatingMaster: boolean;
  updatingAgents: boolean;
  agentUpdateResults: BroadcastNodeOutcome[] | null;
  onSaveSettings: (broadcast: boolean) => void;
  onCheckUpdates: (ch: "latest" | "stable") => void;
  onMasterUpdate: () => void;
  onBatchUpdateAgents: () => void;
}) {
  return (
    <div className="space-y-4">
      <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">更新源与发行渠道</h3>
            <p className="mt-0.5 text-xs text-zinc-400">
              支持切换滚动开发版（latest）与正式发行版（v* Tag），下载时校验 SHA-256 摘要。
            </p>
          </div>

          <div
            className="inline-flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-xs"
            role="group"
            aria-label="更新渠道切换"
          >
            {(
              [
                { id: "latest", label: "主干最新版 (latest)" },
                { id: "stable", label: "正式稳定版 (stable)" },
              ] as const
            ).map((ch) => {
              const selected = updateChannel === ch.id;
              return (
                <button
                  key={ch.id}
                  type="button"
                  onClick={() => setUpdateChannel(ch.id)}
                  className={clsx(
                    "rounded-md px-3 py-1 font-medium transition-colors",
                    selected ? "bg-zinc-800 text-zinc-100" : "text-zinc-400 hover:text-zinc-200"
                  )}
                >
                  {ch.label}
                </button>
              );
            })}
          </div>
        </div>

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-4">
          <div>
            <label className="mb-1 block text-[13px] text-zinc-400">Gitea 站点地址</label>
            <input
              type="text"
              value={repoBaseURL}
              onChange={(e) => setRepoBaseURL(e.target.value)}
              className={INPUT_CLASS}
            />
          </div>
          <div>
            <label className="mb-1 block text-[13px] text-zinc-400">组织 / 所有者</label>
            <input
              type="text"
              value={repoOwner}
              onChange={(e) => setRepoOwner(e.target.value)}
              className={INPUT_CLASS}
            />
          </div>
          <div>
            <label className="mb-1 block text-[13px] text-zinc-400">仓库名称</label>
            <input
              type="text"
              value={repoName}
              onChange={(e) => setRepoName(e.target.value)}
              className={INPUT_CLASS}
            />
          </div>
          <div>
            <label className="mb-1 block text-[13px] text-zinc-400">Release Token（私有仓库可选）</label>
            <input
              type="password"
              value={releaseToken}
              onChange={(e) => setReleaseToken(e.target.value)}
              placeholder={hasReleaseToken ? "********（已保存，留空不修改）" : "公开仓库可留空"}
              className={INPUT_CLASS}
            />
          </div>
        </div>

        <div className="flex flex-wrap justify-end gap-2">
          <button
            type="button"
            disabled={savingSettings}
            onClick={() => onSaveSettings(false)}
            className={BTN_SECONDARY}
          >
            <Save className="h-3.5 w-3.5" />
            保存更新源
          </button>
          <button
            type="button"
            disabled={checkingUpdate}
            onClick={() => onCheckUpdates(updateChannel)}
            className={BTN_PRIMARY}
          >
            {checkingUpdate ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <RefreshCw className="h-3.5 w-3.5" />
            )}
            检查更新
          </button>
        </div>
      </div>

      {updateCheck && (
        <div className="space-y-4">
          <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-3">
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div>
                <div className="flex flex-wrap items-center gap-2">
                  <h4 className="text-sm font-semibold text-zinc-100">
                    {updateCheck.release_name || updateCheck.latest_version}
                  </h4>
                  <span className="rounded border border-zinc-700 bg-zinc-950 px-1.5 py-0.5 text-xs text-zinc-300">
                    {updateCheck.channel} 渠道
                  </span>
                  <span className="rounded border border-zinc-700 bg-zinc-950 px-1.5 py-0.5 text-xs text-zinc-300">
                    {updateCheck.has_update ? "有新版本可用" : "已是最新版本"}
                  </span>
                </div>
                <p className="mt-1 font-mono text-[13px] text-zinc-400">
                  Master 当前: {updateCheck.current_version} ({updateCheck.master_os}/{updateCheck.master_arch}) → 目标:{" "}
                  {updateCheck.latest_version}
                </p>
              </div>

              <button
                type="button"
                disabled={updatingMaster}
                onClick={onMasterUpdate}
                className={BTN_PRIMARY}
              >
                {updatingMaster ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                ) : (
                  <Download className="h-3.5 w-3.5" />
                )}
                升级 Master 并同步 Agent 包
              </button>
            </div>

            {updateCheck.release_notes && (
              <pre className="max-h-40 overflow-y-auto whitespace-pre-wrap rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-[13px] text-zinc-400">
                {updateCheck.release_notes}
              </pre>
            )}
          </div>

          <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <h4 className="text-sm font-semibold text-zinc-100">在线节点 Agent 批量自更新</h4>
                <p className="mt-0.5 text-[13px] text-zinc-500">
                  同步 Master 本地安装包后，可勾选在线节点统一下发自更新并重启。
                </p>
              </div>

              <button
                type="button"
                disabled={updatingAgents || selectedNodeIDs.length === 0}
                onClick={onBatchUpdateAgents}
                className={BTN_PRIMARY}
              >
                {updatingAgents && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                下发自更新 ({selectedNodeIDs.length})
              </button>
            </div>

            <div className="overflow-x-auto rounded-lg border border-zinc-800">
              <table className="w-full text-left text-xs">
                <thead className="border-b border-zinc-800 bg-zinc-950/70 text-[13px] text-zinc-400">
                  <tr>
                    <th className="py-2 pl-3 pr-2">
                      <input
                        type="checkbox"
                        checked={
                          (updateCheck.agents ?? []).filter((a) => a.status === "online").length > 0 &&
                          (updateCheck.agents ?? [])
                            .filter((a) => a.status === "online")
                            .every((a) => selectedNodeIDs.includes(a.node_id))
                        }
                        onChange={(e) => {
                          if (e.target.checked) {
                            setSelectedNodeIDs(
                              (updateCheck.agents ?? [])
                                .filter((a) => a.status === "online")
                                .map((a) => a.node_id)
                            );
                          } else {
                            setSelectedNodeIDs([]);
                          }
                        }}
                      />
                    </th>
                    <th className="py-2 pr-3">节点名称</th>
                    <th className="py-2 pr-3">平台</th>
                    <th className="py-2 pr-3">状态</th>
                    <th className="py-2 pr-3">当前版本</th>
                    <th className="py-2 pr-3">安装包</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-zinc-800/60">
                  {(updateCheck.agents ?? []).map((ag) => {
                    const online = ag.status === "online";
                    const checked = selectedNodeIDs.includes(ag.node_id);
                    return (
                      <tr key={ag.node_id} className="hover:bg-white/[0.02]">
                        <td className="py-2 pl-3 pr-2">
                          <input
                            type="checkbox"
                            disabled={!online}
                            checked={checked}
                            onChange={(e) => {
                              if (e.target.checked) {
                                setSelectedNodeIDs((p) => [...p, ag.node_id]);
                              } else {
                                setSelectedNodeIDs((p) => p.filter((x) => x !== ag.node_id));
                              }
                            }}
                          />
                        </td>
                        <td className="py-2 pr-3 font-medium text-zinc-200">{ag.hostname || ag.node_id}</td>
                        <td className="py-2 pr-3 font-mono text-[13px] text-zinc-400">
                          {ag.os}/{ag.arch}
                        </td>
                        <td className="py-2 pr-3 text-[13px]">
                          <span className="inline-flex items-center gap-1.5 text-zinc-300">
                            <span
                              className={clsx(
                                "h-1.5 w-1.5 rounded-full",
                                online ? "bg-emerald-400" : "bg-zinc-600"
                              )}
                            />
                            {online ? "在线" : "离线"}
                          </span>
                        </td>
                        <td className="py-2 pr-3 font-mono text-[13px] text-zinc-300">
                          {ag.current_version || "0.1.0-dev"}
                        </td>
                        <td className="py-2 pr-3 text-[13px] text-zinc-400">
                          {ag.hosted_ready ? "已就绪" : "未同步"}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>

            {agentUpdateResults && (
              <OutcomeList title="Agent 批量自更新下发结果" outcomes={agentUpdateResults} />
            )}
          </div>
        </div>
      )}
    </div>
  );
}