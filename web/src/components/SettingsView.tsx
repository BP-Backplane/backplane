import { useCallback, useEffect, useRef, useState } from "react";
import clsx from "clsx";
import {
  AlertTriangle,
  ArrowUpCircle,
  Clock,
  Database,
  HardDrive,
  Loader2,
  Power,
  Server,
  Users,
} from "lucide-react";
import { toast } from "sonner";
import type {
  BroadcastNodeOutcome,
  NodeRecord,
  ProbeIntervalsConfig,
  RetentionConfig,
  SQLMigrationSummary,
  SystemInfo,
  SystemSettingsView,
} from "../types/backplane";
import { isAbortError } from "../utils/api";
import { usePolling } from "../utils/usePolling";
import { useConsoleRole } from "./ConsoleAuth";
import { BTN_PRIMARY, BTN_SECONDARY, DEFAULT_INTERVALS, DEFAULT_RETENTION } from "./settings/shared";
import { DatabaseSection } from "./settings/DatabaseSection";
import { IntervalsSection } from "./settings/IntervalsSection";
import { NodeManagementSection } from "./settings/NodeManagementSection";
import { SystemSection } from "./settings/SystemSection";
import { UpdatesSection } from "./settings/UpdatesSection";
import { UsersSection } from "./settings/UsersSection";
import { useDatabaseDraft } from "./settings/useDatabaseDraft";
import { useUpdatesState } from "./settings/useUpdatesState";

type SettingsSection = "intervals" | "nodes" | "updates" | "database" | "users" | "system";

const SETTINGS_SECTIONS: SettingsSection[] = ["intervals", "nodes", "updates", "database", "users", "system"];

/** 从 URL ?tab= 读取当前设置分区；非法值回退 intervals，非管理员访问 users 同样回退。 */
function readSectionFromURL(admin: boolean): SettingsSection {
  const t = new URLSearchParams(window.location.search).get("tab");
  if (t && (SETTINGS_SECTIONS as string[]).includes(t)) {
    if (t === "users" && !admin) return "intervals";
    return t as SettingsSection;
  }
  return "intervals";
}

interface SettingsViewProps {
  nodes?: NodeRecord[];
  onNodeMetaSaved?: (updated: NodeRecord) => void;
  onNodeDeleted?: (nodeId: string, customToast?: string) => void;
}

export function SettingsView({ nodes = [], onNodeMetaSaved, onNodeDeleted }: SettingsViewProps) {
  const role = useConsoleRole();
  const isAdmin = role === "admin";
  const [section, setSection] = useState<SettingsSection>(() => readSectionFromURL(isAdmin));
  const [loading, setLoading] = useState(true);
  const [settingsView, setSettingsView] = useState<SystemSettingsView | null>(null);
  /** 首次设置加载失败的原因；失败时禁止用默认值渲染可编辑表单并保存全量配置。 */
  const [settingsError, setSettingsError] = useState<string | null>(null);
  const [sysInfo, setSysInfo] = useState<SystemInfo | null>(null);

  const [intervals, setIntervals] = useState<ProbeIntervalsConfig>(DEFAULT_INTERVALS);
  const [retention, setRetention] = useState<RetentionConfig>(DEFAULT_RETENTION);
  const [aiProxyEnabled, setAIProxyEnabled] = useState(true);

  const db = useDatabaseDraft();

  const [savingSettings, setSavingSettings] = useState(false);
  const [broadcastResults, setBroadcastResults] = useState<BroadcastNodeOutcome[] | null>(null);

  // Master 重启后的恢复轮询：usePolling 每 1.4s 探测 /health，恢复或超时后停止
  const [recoveryPolling, setRecoveryPolling] = useState(false);
  const recoveryDeadlineRef = useRef(0);
  const [restartingPhase, setRestartingPhase] = useState<"idle" | "restarting" | "reconnecting">("idle");
  const [confirmRestartOpen, setConfirmRestartOpen] = useState(false);

  // loadAll 依赖 hydrateFromView，而后者依赖 updates.hydrate；用 ref 打破循环引用。
  const loadAllRef = useRef<() => Promise<void>>(async () => {});

  const updates = useUpdatesState({
    onRestartPending: () => {
      setRestartingPhase("restarting");
      window.setTimeout(waitForMasterRecovery, 900);
    },
    reload: () => loadAllRef.current(),
  });

  const waitForMasterRecovery = useCallback(() => {
    setRestartingPhase("reconnecting");
    recoveryDeadlineRef.current = Date.now() + 45_000;
    setRecoveryPolling(true);
  }, []);

  const triggerMasterRestart = async () => {
    setConfirmRestartOpen(false);
    setRestartingPhase("restarting");
    try {
      const res = await fetch("/api/v1/system/restart", { method: "POST" });
      const json = await res.json();
      if (!res.ok) {
        throw new Error(json?.error || `HTTP ${res.status}`);
      }
      toast.info(json.message || "Master 正在重启...");
      window.setTimeout(waitForMasterRecovery, 800);
    } catch (err) {
      setRestartingPhase("idle");
      toast.error(String(err instanceof Error ? err.message : err));
    }
  };

  const hydrateFromView = useCallback((v: SystemSettingsView) => {
    setSettingsView(v);
    setIntervals(v.intervals);
    setRetention(v.retention);
    setAIProxyEnabled(v.ai?.proxy_enabled ?? true);
    updates.hydrate(v.updates);
    db.hydrate(v.database);
  }, [updates.hydrate, db.hydrate]);

  const loadAll = useCallback(async () => {
    setLoading(true);
    setSettingsError(null);
    try {
      const [sRes, iRes] = await Promise.all([
        fetch("/api/v1/system/settings"),
        fetch("/api/v1/system/info"),
      ]);
      if (sRes.ok) {
        const sData = (await sRes.json()) as SystemSettingsView;
        hydrateFromView(sData);
      } else {
        let detail = `HTTP ${sRes.status}`;
        try {
          const sErr = (await sRes.json()) as { error?: string } | null;
          if (sErr?.error) detail = sErr.error;
        } catch {
          /* 响应体非 JSON，保留状态码作为错误详情 */
        }
        setSettingsError(detail);
        toast.error("加载系统设置失败: " + detail);
      }
      if (iRes.ok) {
        const iData = (await iRes.json()) as SystemInfo;
        setSysInfo(iData);
      }
    } catch (err) {
      const detail = String(err instanceof Error ? err.message : err);
      setSettingsError(detail);
      toast.error("加载系统设置失败: " + detail);
    } finally {
      setLoading(false);
    }
  }, [hydrateFromView]);
  loadAllRef.current = loadAll;

  const pollMasterRecovery = useCallback(
    async (signal: AbortSignal) => {
      if (Date.now() > recoveryDeadlineRef.current) {
        setRecoveryPolling(false);
        setRestartingPhase("idle");
        toast.error("Master 重启超时未恢复，请检查服务日志");
        return;
      }
      try {
        const res = await fetch("/api/v1/health", { cache: "no-store", signal });
        if (!res.ok) return; // still restarting
        setRecoveryPolling(false);
        setRestartingPhase("idle");
        toast.success("Master 已重启并恢复上线");
        await loadAll();
      } catch (err) {
        if (isAbortError(err)) return;
        // still restarting
      }
    },
    [loadAll]
  );

  usePolling(pollMasterRecovery, { intervalMs: 1400, enabled: recoveryPolling });

  useEffect(() => {
    void loadAll();
  }, [loadAll]);

  const buildPayload = (broadcast: boolean) => ({
    intervals,
    retention,
    ai: { proxy_enabled: aiProxyEnabled },
    updates: {
      channel: updates.updateChannel,
      repo_base_url: updates.repoBaseURL,
      repo_owner: updates.repoOwner,
      repo_name: updates.repoName,
      release_token: updates.releaseToken,
    },
    database: {
      driver: db.driver,
      host: db.host,
      port: db.port,
      database: db.dbName,
      username: db.username,
      password: db.password,
      ssl_mode: db.sslMode,
      table_prefix: db.tablePrefix,
      max_open_conns: db.maxOpen,
      max_idle_conns: db.maxIdle,
      conn_max_lifetime_sec: db.connLife,
    },
    broadcast,
  });

  const saveSettings = async (broadcast: boolean, restartAfterSave = false) => {
    // 全量保存提交整个 payload；首次 hydration 失败时不得用默认值提交（会触发意外的 DB 迁移与配置覆盖）。
    if (!settingsView) {
      toast.error("系统设置尚未加载成功，无法保存，请先重试加载");
      return;
    }
    setSavingSettings(true);
    if (broadcast) setBroadcastResults(null);
    try {
      const res = await fetch("/api/v1/system/settings", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(buildPayload(broadcast)),
      });
      const json = await res.json();
      if (!res.ok) {
        throw new Error(json?.error || `HTTP ${res.status}`);
      }
      if (json.settings) {
        hydrateFromView(json.settings as SystemSettingsView);
      }
      const mig = (json.migration as SQLMigrationSummary | undefined) ?? null;
      if (mig) {
        db.setMigrateResult(mig);
      }
      const list = (json.broadcast as BroadcastNodeOutcome[] | undefined) ?? null;
      if (broadcast && list) {
        setBroadcastResults(list);
        const okCnt = list.filter((x) => x.ok).length;
        toast.success(`设置已保存，实时广播至 ${okCnt}/${list.length} 台在线节点`);
      } else if (mig && !restartAfterSave) {
        toast.success(`已保存并迁移数据至 ${mig.driver}（${mig.nodes} 节点），重启后正式生效`);
      } else if (!restartAfterSave) {
        toast.success("系统设置已保存");
      }
      if (restartAfterSave) {
        await triggerMasterRestart();
      }
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
    } finally {
      setSavingSettings(false);
    }
  };

  const broadcastIntervalsOnly = async () => {
    setSavingSettings(true);
    setBroadcastResults(null);
    try {
      const res = await fetch("/api/v1/system/intervals/broadcast", { method: "POST" });
      const json = await res.json();
      if (!res.ok) throw new Error(json?.error || `HTTP ${res.status}`);
      const list = (json.outcomes as BroadcastNodeOutcome[] | undefined) ?? [];
      setBroadcastResults(list);
      toast.success(`已向 ${json.succeeded ?? 0}/${json.total ?? list.length} 台在线 Agent 推送间隔配置`);
    } catch (err) {
      toast.error(String(err instanceof Error ? err.message : err));
    } finally {
      setSavingSettings(false);
    }
  };

  const navTabs: Array<{ id: SettingsSection; label: string; icon: typeof Clock }> = [
    { id: "intervals", label: "探测与采集间隔", icon: Clock },
    { id: "nodes", label: "节点管理", icon: HardDrive },
    { id: "updates", label: "检查更新与升级", icon: ArrowUpCircle },
    { id: "database", label: "数据库连接", icon: Database },
    ...(isAdmin ? [{ id: "users" as const, label: "用户与权限", icon: Users }] : []),
    { id: "system", label: "Master 状态与重启", icon: Server },
  ];

  // URL 同步：挂载与 popstate（前进/后退）时按 ?tab= 读取当前分区；非管理员不可进入 users。
  useEffect(() => {
    const onPopState = () => setSection(readSectionFromURL(isAdmin));
    window.addEventListener("popstate", onPopState);
    return () => window.removeEventListener("popstate", onPopState);
  }, [isAdmin]);

  useEffect(() => {
    if (section === "users" && !isAdmin) setSection("intervals");
  }, [section, isAdmin]);

  const selectSection = (id: SettingsSection) => {
    setSection(id);
    const url = new URL(window.location.href);
    if (id === "intervals") {
      url.searchParams.delete("tab");
    } else {
      url.searchParams.set("tab", id);
    }
    window.history.pushState(null, "", url.toString());
  };

  if (loading && !settingsView) {
    return (
      <div className="flex h-64 items-center justify-center rounded-xl border border-zinc-800/80 bg-zinc-900/50 text-xs text-zinc-400">
        <Loader2 className="mr-2 h-4 w-4 animate-spin text-zinc-400" />
        正在加载系统设置...
      </div>
    );
  }

  // 首次加载失败：渲染可重试的错误状态，禁止用默认值表单编辑与保存全量配置。
  if (!settingsView) {
    return (
      <div className="space-y-3 rounded-xl border border-amber-800/60 bg-amber-950/30 p-4 text-xs text-amber-200">
        <div className="flex items-center gap-2 font-medium">
          <AlertTriangle className="h-4 w-4 shrink-0" />
          <span>系统设置加载失败，已禁用表单编辑与保存，避免以默认值覆盖服务端配置。</span>
        </div>
        {settingsError && (
          <p className="break-all font-mono text-[13px] text-amber-300/80">{settingsError}</p>
        )}
        <button
          type="button"
          disabled={loading}
          onClick={() => void loadAll()}
          className={BTN_PRIMARY}
        >
          {loading && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
          重试加载
        </button>
      </div>
    );
  }

  return (
    <div className="space-y-4">
      {/* Compact single-line status banner when restarting or DB pending restart */}
      {restartingPhase !== "idle" ? (
        <div className="flex items-center justify-between rounded-xl border border-zinc-700/80 bg-zinc-900/90 px-4 py-2.5 text-xs text-zinc-200">
          <div className="flex items-center gap-2">
            <Loader2 className="h-3.5 w-3.5 animate-spin text-zinc-300" />
            <span>
              {restartingPhase === "restarting"
                ? "Master 正在优雅关闭并重启..."
                : "正在等待 Master 服务恢复连接..."}
            </span>
          </div>
          <span className="font-mono text-[13px] text-zinc-500">Auto-Reconnect</span>
        </div>
      ) : (
        settingsView?.restart_required && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-zinc-700/80 bg-zinc-900/80 px-4 py-2.5 text-xs text-zinc-300">
            <div className="flex items-center gap-2">
              <AlertTriangle className="h-3.5 w-3.5 text-zinc-400" />
              <span>
                已保存存储引擎（<span className="font-mono text-zinc-100">{settingsView.database.driver}</span>
                ），当前运行为 <span className="font-mono text-zinc-100">{settingsView.active_db_driver}</span>，重启后生效。
              </span>
            </div>
            <button
              type="button"
              onClick={() => setConfirmRestartOpen(true)}
              className={BTN_PRIMARY}
            >
              立即重启生效
            </button>
          </div>
        )
      )}

      {/* Clean underline tab bar matching NodeWorkspace */}
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-4 pt-1">
        <nav className="-mb-px flex flex-wrap items-center gap-1" aria-label="系统设置导航">
          {navTabs.map((t) => {
            const Icon = t.icon;
            const active = section === t.id;
            return (
              <button
                key={t.id}
                type="button"
                onClick={() => selectSection(t.id)}
                className={clsx(
                  "inline-flex items-center gap-1.5 border-b-2 px-3 py-2.5 text-xs font-medium transition-colors",
                  active
                    ? "border-sky-500 text-zinc-100"
                    : "border-transparent text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
                )}
              >
                <Icon className="h-3.5 w-3.5" />
                <span>{t.label}</span>
              </button>
            );
          })}
        </nav>

        <div className="flex items-center gap-3 pb-1 text-[13px] text-zinc-500">
          <span>
            版本 <span className="font-mono text-zinc-300">{sysInfo?.version || "-"}</span>
          </span>
          <span>
            存储{" "}
            <span className="font-mono text-zinc-300">
              {sysInfo?.active_db_driver || settingsView?.active_db_driver || "local"}
            </span>
          </span>
        </div>
      </div>

      {section === "intervals" && (
        <IntervalsSection
          intervals={intervals}
          onIntervalsChange={setIntervals}
          retention={retention}
          onRetentionChange={setRetention}
          aiProxyEnabled={aiProxyEnabled}
          onAIProxyToggle={() => setAIProxyEnabled((v) => !v)}
          savingSettings={savingSettings}
          broadcastResults={broadcastResults}
          onBroadcastOnly={() => void broadcastIntervalsOnly()}
          onSave={(broadcast) => void saveSettings(broadcast)}
        />
      )}

      {section === "nodes" && (
        <NodeManagementSection
          nodes={nodes}
          onNodeMetaSaved={onNodeMetaSaved}
          onNodeDeleted={onNodeDeleted}
        />
      )}

      {section === "updates" && (
        <UpdatesSection
          updateChannel={updates.updateChannel}
          setUpdateChannel={updates.setUpdateChannel}
          repoBaseURL={updates.repoBaseURL}
          setRepoBaseURL={updates.setRepoBaseURL}
          repoOwner={updates.repoOwner}
          setRepoOwner={updates.setRepoOwner}
          repoName={updates.repoName}
          setRepoName={updates.setRepoName}
          releaseToken={updates.releaseToken}
          setReleaseToken={updates.setReleaseToken}
          hasReleaseToken={updates.hasReleaseToken}
          savingSettings={savingSettings}
          checkingUpdate={updates.checkingUpdate}
          updateCheck={updates.updateCheck}
          selectedNodeIDs={updates.selectedNodeIDs}
          setSelectedNodeIDs={updates.setSelectedNodeIDs}
          updatingMaster={updates.updatingMaster}
          updatingAgents={updates.updatingAgents}
          agentUpdateResults={updates.agentUpdateResults}
          onSaveSettings={(broadcast) => void saveSettings(broadcast)}
          onCheckUpdates={(ch) => void updates.checkUpdates(ch)}
          onMasterUpdate={() => void updates.masterUpdate()}
          onBatchUpdateAgents={() => void updates.batchUpdateAgents()}
        />
      )}

      {section === "database" && (
        <DatabaseSection
          db={db}
          settingsView={settingsView}
          restartSupported={Boolean(sysInfo?.restart_supported)}
          savingSettings={savingSettings}
          restarting={restartingPhase !== "idle"}
          onSaveSettings={(broadcast, restartAfterSave) => void saveSettings(broadcast, restartAfterSave)}
        />
      )}

      {section === "users" && isAdmin && <UsersSection />}

      {section === "system" && (
        <SystemSection
          sysInfo={sysInfo}
          restarting={restartingPhase !== "idle"}
          onRequestRestart={() => setConfirmRestartOpen(true)}
        />
      )}

      {/* Confirm Master Restart Modal */}
      {confirmRestartOpen && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
          <div className="w-full max-w-md rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
            <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
              <Power className="h-4 w-4 text-zinc-300" />
              <span>确认重启 Master 控制面</span>
            </div>
            <p className="mt-2 text-xs leading-relaxed text-zinc-400">
              重启过程中 Agent 连接与终端会话会短暂断开，Master 恢复上线后将自动重连（约 2 ~ 5 秒）。是否立即重启？
            </p>
            <div className="mt-5 flex justify-end gap-2">
              <button
                type="button"
                onClick={() => setConfirmRestartOpen(false)}
                className={BTN_SECONDARY}
              >
                取消
              </button>
              <button
                type="button"
                onClick={() => void triggerMasterRestart()}
                className="rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-rose-500"
              >
                确认重启
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}