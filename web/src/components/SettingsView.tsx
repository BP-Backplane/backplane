import { useCallback, useEffect, useRef, useState } from "react";
import clsx from "clsx";
import {
  AlertTriangle,
  ArrowUpCircle,
  CheckCircle2,
  Clock,
  Database,
  Download,
  HardDrive,
  Loader2,
  Power,
  Radio,
  RefreshCw,
  RotateCcw,
  Save,
  Server,
  ShieldCheck,
  Users,
  XCircle,
} from "lucide-react";
import { toast } from "sonner";
import type {
  BroadcastNodeOutcome,
  NodeRecord,
  ProbeIntervalsConfig,
  RetentionConfig,
  SQLConnectionTestResult,
  SQLMigrationSummary,
  SystemInfo,
  SystemSettingsView,
  UpdateCheckResult,
} from "../types/backplane";
import { formatBytes, formatUptime } from "../utils/thermal";
import { isAbortError } from "../utils/api";
import { usePolling } from "../utils/usePolling";
import { useConsoleRole } from "./ConsoleAuth";
import { NodeManagementSection } from "./settings/NodeManagementSection";
import { UsersSection } from "./settings/UsersSection";

type SettingsSection = "intervals" | "nodes" | "updates" | "database" | "users" | "system";

const DEFAULT_INTERVALS: ProbeIntervalsConfig = {
  heartbeat_interval_sec: 5,
  heartbeat_timeout_sec: 15,
  topology_interval_sec: 30,
  ai_poll_interval_sec: 15,
  alert_eval_interval_sec: 10,
  web_overview_cache_ttl_sec: 10,
  perf_cache_ttl_sec: 60,
};

const DEFAULT_RETENTION: RetentionConfig = {
  metrics_hours: 168,
  sensor_hours: 24,
  kernel_lines: 100000,
  audit_max_rows: 2000,
  alert_max_rows: 1000,
};

const BTN_SECONDARY =
  "bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:bg-zinc-900 hover:text-zinc-100 disabled:opacity-45";

const BTN_PRIMARY =
  "bp-btn inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-45";

const INPUT_CLASS =
  "w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-zinc-600 disabled:opacity-50";

interface SettingsViewProps {
  nodes?: NodeRecord[];
  onNodeMetaSaved?: (updated: NodeRecord) => void;
  onNodeDeleted?: (nodeId: string, customToast?: string) => void;
}

export function SettingsView({ nodes = [], onNodeMetaSaved, onNodeDeleted }: SettingsViewProps) {
  const role = useConsoleRole();
  const isAdmin = role === "admin";
  const [section, setSection] = useState<SettingsSection>("intervals");
  const [loading, setLoading] = useState(true);
  const [settingsView, setSettingsView] = useState<SystemSettingsView | null>(null);
  const [sysInfo, setSysInfo] = useState<SystemInfo | null>(null);

  const [intervals, setIntervals] = useState<ProbeIntervalsConfig>(DEFAULT_INTERVALS);
  const [retention, setRetention] = useState<RetentionConfig>(DEFAULT_RETENTION);
  const [aiProxyEnabled, setAIProxyEnabled] = useState(true);

  const [updateChannel, setUpdateChannel] = useState<"latest" | "stable">("latest");
  const [repoBaseURL, setRepoBaseURL] = useState("https://git.itouc.cn");
  const [repoOwner, setRepoOwner] = useState("Backplane");
  const [repoName, setRepoName] = useState("backplane");
  const [releaseToken, setReleaseToken] = useState("");
  const [hasReleaseToken, setHasReleaseToken] = useState(false);

  const [dbDriver, setDBDriver] = useState<"local" | "postgres" | "mysql">("local");
  const [dbHost, setDBHost] = useState("127.0.0.1");
  const [dbPort, setDBPort] = useState(5432);
  const [dbName, setDBName] = useState("backplane");
  const [dbUser, setDBUser] = useState("backplane");
  const [dbPassword, setDBPassword] = useState("");
  const [hasDBPassword, setHasDBPassword] = useState(false);
  const [dbSSLMode, setDBSSLMode] = useState("disable");
  const [dbPrefix, setDBPrefix] = useState("bp_");
  const [dbMaxOpen, setDBMaxOpen] = useState(20);
  const [dbMaxIdle, setDBMaxIdle] = useState(5);
  const [dbConnLife, setDBConnLife] = useState(300);

  const [savingSettings, setSavingSettings] = useState(false);
  const [broadcastResults, setBroadcastResults] = useState<BroadcastNodeOutcome[] | null>(null);

  const [checkingUpdate, setCheckingUpdate] = useState(false);
  const [updateCheck, setUpdateCheck] = useState<UpdateCheckResult | null>(null);
  const [updatingMaster, setUpdatingMaster] = useState(false);
  const [selectedNodeIDs, setSelectedNodeIDs] = useState<string[]>([]);
  const [updatingAgents, setUpdatingAgents] = useState(false);
  const [agentUpdateResults, setAgentUpdateResults] = useState<BroadcastNodeOutcome[] | null>(null);

  const [testingDB, setTestingDB] = useState(false);
  const [dbTestResult, setDBTestResult] = useState<SQLConnectionTestResult | null>(null);
  const [dbMigrateResult, setDBMigrateResult] = useState<SQLMigrationSummary | null>(null);

  const [confirmRestartOpen, setConfirmRestartOpen] = useState(false);
  const [restartingPhase, setRestartingPhase] = useState<"idle" | "restarting" | "reconnecting">("idle");

  const hydrateFromView = useCallback((v: SystemSettingsView) => {
    setSettingsView(v);
    setIntervals(v.intervals);
    setRetention(v.retention);
    setAIProxyEnabled(v.ai?.proxy_enabled ?? true);
    setUpdateChannel(v.updates.channel);
    setRepoBaseURL(v.updates.repo_base_url);
    setRepoOwner(v.updates.repo_owner);
    setRepoName(v.updates.repo_name);
    setHasReleaseToken(v.updates.has_release_token);
    setReleaseToken("");

    setDBDriver(v.database.driver);
    setDBHost(v.database.host);
    setDBPort(v.database.port);
    setDBName(v.database.database);
    setDBUser(v.database.username);
    setHasDBPassword(v.database.has_password);
    setDBPassword("");
    setDBSSLMode(v.database.ssl_mode);
    setDBPrefix(v.database.table_prefix);
    setDBMaxOpen(v.database.max_open_conns);
    setDBMaxIdle(v.database.max_idle_conns);
    setDBConnLife(v.database.conn_max_lifetime_sec);
  }, []);

  const loadAll = useCallback(async () => {
    setLoading(true);
    try {
      const [sRes, iRes] = await Promise.all([
        fetch("/api/v1/system/settings"),
        fetch("/api/v1/system/info"),
      ]);
      if (sRes.ok) {
        const sData = (await sRes.json()) as SystemSettingsView;
        hydrateFromView(sData);
      }
      if (iRes.ok) {
        const iData = (await iRes.json()) as SystemInfo;
        setSysInfo(iData);
      }
    } catch (err) {
      toast.error("加载系统设置失败: " + String(err instanceof Error ? err.message : err));
    } finally {
      setLoading(false);
    }
  }, [hydrateFromView]);

  useEffect(() => {
    void loadAll();
  }, [loadAll]);

  const buildPayload = (broadcast: boolean) => ({
    intervals,
    retention,
    ai: { proxy_enabled: aiProxyEnabled },
    updates: {
      channel: updateChannel,
      repo_base_url: repoBaseURL,
      repo_owner: repoOwner,
      repo_name: repoName,
      release_token: releaseToken,
    },
    database: {
      driver: dbDriver,
      host: dbHost,
      port: dbPort,
      database: dbName,
      username: dbUser,
      password: dbPassword,
      ssl_mode: dbSSLMode,
      table_prefix: dbPrefix,
      max_open_conns: dbMaxOpen,
      max_idle_conns: dbMaxIdle,
      conn_max_lifetime_sec: dbConnLife,
    },
    broadcast,
  });

  // Master 重启后的恢复轮询：usePolling 每 1.4s 探测 /health，恢复或超时后停止
  const [recoveryPolling, setRecoveryPolling] = useState(false);
  const recoveryDeadlineRef = useRef(0);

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

  const saveSettings = async (broadcast: boolean, restartAfterSave = false) => {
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
        setDBMigrateResult(mig);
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

  const runCheckUpdates = async (ch: "latest" | "stable" = updateChannel) => {
    setCheckingUpdate(true);
    setAgentUpdateResults(null);
    try {
      const res = await fetch(`/api/v1/system/update/check?channel=${encodeURIComponent(ch)}`);
      const json = await res.json();
      if (!res.ok) throw new Error(json?.error || `HTTP ${res.status}`);
      const result = json as UpdateCheckResult;
      setUpdateCheck(result);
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
      toast.error("检查更新失败: " + String(err instanceof Error ? err.message : err));
    } finally {
      setCheckingUpdate(false);
    }
  };

  const runMasterUpdate = async () => {
    setUpdatingMaster(true);
    try {
      const res = await fetch("/api/v1/system/update/master", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ channel: updateChannel }),
      });
      const json = await res.json();
      if (!res.ok) throw new Error(json?.error || `HTTP ${res.status}`);
      toast.success(json.message || "Master 更新包已就绪");
      if (json.restart_pending) {
        setRestartingPhase("restarting");
        window.setTimeout(waitForMasterRecovery, 900);
      } else {
        await loadAll();
      }
    } catch (err) {
      toast.error("更新 Master 失败: " + String(err instanceof Error ? err.message : err));
    } finally {
      setUpdatingMaster(false);
    }
  };

  const runBatchUpdateAgents = async () => {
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
      window.setTimeout(() => void runCheckUpdates(updateChannel), 3500);
    } catch (err) {
      toast.error("批量下发更新失败: " + String(err instanceof Error ? err.message : err));
    } finally {
      setUpdatingAgents(false);
    }
  };

  const currentDBDraft = () => ({
    driver: dbDriver,
    host: dbHost,
    port: dbPort,
    database: dbName,
    username: dbUser,
    password: dbPassword,
    ssl_mode: dbSSLMode,
    table_prefix: dbPrefix,
    max_open_conns: dbMaxOpen,
    max_idle_conns: dbMaxIdle,
    conn_max_lifetime_sec: dbConnLife,
  });

  const testDBConnection = async () => {
    setTestingDB(true);
    setDBTestResult(null);
    try {
      const res = await fetch("/api/v1/system/db/test", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(currentDBDraft()),
      });
      const json = await res.json();
      if (!res.ok) throw new Error(json?.error || `HTTP ${res.status}`);
      setDBTestResult(json as SQLConnectionTestResult);
      toast.success(`数据库连接正常 (${json.latency_ms ?? 0}ms)`);
    } catch (err) {
      toast.error("连接测试失败: " + String(err instanceof Error ? err.message : err));
    } finally {
      setTestingDB(false);
    }
  };

  const switchDBDriver = (next: "local" | "postgres" | "mysql") => {
    setDBDriver(next);
    setDBTestResult(null);
    setDBMigrateResult(null);
    if (next === "postgres") {
      if (dbPort === 3306 || !dbPort) setDBPort(5432);
      if (dbSSLMode === "false" || !dbSSLMode) setDBSSLMode("disable");
    } else if (next === "mysql") {
      if (dbPort === 5432 || !dbPort) setDBPort(3306);
      if (dbSSLMode === "disable" || !dbSSLMode) setDBSSLMode("false");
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

  const isDBChanged =
    dbDriver !== (settingsView?.active_db_driver || "local") ||
    (dbDriver !== "local" &&
      settingsView != null &&
      (dbHost.trim() !== settingsView.database.host ||
        dbPort !== settingsView.database.port ||
        dbName.trim() !== settingsView.database.database ||
        dbPrefix.trim() !== settingsView.database.table_prefix));

  if (loading && !settingsView) {
    return (
      <div className="flex h-64 items-center justify-center rounded-xl border border-zinc-800/80 bg-zinc-900/50 text-xs text-zinc-400">
        <Loader2 className="mr-2 h-4 w-4 animate-spin text-zinc-400" />
        正在加载系统设置...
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
                onClick={() => setSection(t.id)}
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

      {/* SECTION 0: NODE MANAGEMENT */}
      {section === "nodes" && (
        <NodeManagementSection
          nodes={nodes}
          onNodeMetaSaved={onNodeMetaSaved}
          onNodeDeleted={onNodeDeleted}
        />
      )}

      {/* SECTION 1: PROBE & POLLING INTERVALS */}
      {section === "intervals" && (
        <div className="space-y-4">
          <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
            <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-3">
              <div>
                <h3 className="text-sm font-semibold text-zinc-100">节点链路与采集周期</h3>
                <p className="mt-0.5 text-[13px] text-zinc-500">保存并广播后即时推送到在线 Agent</p>
              </div>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <IntervalField
                  label="Agent 心跳间隔 (秒)"
                  hint="2 ~ 300s，影响在线状态与瞬时监控精度"
                  value={intervals.heartbeat_interval_sec}
                  min={2}
                  max={300}
                  onChange={(v) => setIntervals((p) => ({ ...p, heartbeat_interval_sec: v }))}
                />
                <IntervalField
                  label="节点离线判定超时 (秒)"
                  hint="6 ~ 600s，需严格大于心跳间隔"
                  value={intervals.heartbeat_timeout_sec}
                  min={6}
                  max={600}
                  onChange={(v) => setIntervals((p) => ({ ...p, heartbeat_timeout_sec: v }))}
                />
                <IntervalField
                  label="硬件拓扑与传感器刷新 (秒)"
                  hint="5 ~ 600s，硬件/温度与拓扑重采周期"
                  value={intervals.topology_interval_sec}
                  min={5}
                  max={600}
                  onChange={(v) => setIntervals((p) => ({ ...p, topology_interval_sec: v }))}
                />
              </div>
            </div>

            <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-3">
              <div>
                <h3 className="text-sm font-semibold text-zinc-100">Master 后台轮询与缓存 TTL</h3>
                <p className="mt-0.5 text-[13px] text-zinc-500">保存后即时热更新后台定时器</p>
              </div>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <IntervalField
                  label="AI 服务监控采集 (秒)"
                  hint="5 ~ 300s"
                  value={intervals.ai_poll_interval_sec}
                  min={5}
                  max={300}
                  onChange={(v) => setIntervals((p) => ({ ...p, ai_poll_interval_sec: v }))}
                />
                <IntervalField
                  label="告警规则评估周期 (秒)"
                  hint="3 ~ 300s"
                  value={intervals.alert_eval_interval_sec}
                  min={3}
                  max={300}
                  onChange={(v) => setIntervals((p) => ({ ...p, alert_eval_interval_sec: v }))}
                />
                <IntervalField
                  label="Web 总览缓存 TTL (秒)"
                  hint="2 ~ 300s"
                  value={intervals.web_overview_cache_ttl_sec}
                  min={2}
                  max={300}
                  onChange={(v) => setIntervals((p) => ({ ...p, web_overview_cache_ttl_sec: v }))}
                />
                <IntervalField
                  label="性能分析缓存 TTL (秒)"
                  hint="5 ~ 600s"
                  value={intervals.perf_cache_ttl_sec}
                  min={5}
                  max={600}
                  onChange={(v) => setIntervals((p) => ({ ...p, perf_cache_ttl_sec: v }))}
                />
              </div>
              <div className="flex flex-wrap items-center justify-between gap-3 border-t border-zinc-800/80 pt-3">
                <div className="min-w-0">
                  <p className="text-xs font-medium text-zinc-200">AI 反向代理（客户端 IP 请求归因）</p>
                  <p className="mt-0.5 text-[13px] text-zinc-500">
                    开启后可将客户端 base_url 指向 <code className="font-mono text-zinc-400">/api/v1/ai/proxy/&#123;service_id&#125;</code>
                    ，由 Master 转发并按来源 IP 计数；关闭后代理入口返回 403，直连推理服务的流量不受影响。保存后即时生效。
                  </p>
                </div>
                <button
                  type="button"
                  role="switch"
                  aria-checked={aiProxyEnabled}
                  onClick={() => setAIProxyEnabled((v) => !v)}
                  className={clsx(
                    "inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-[13px] transition-colors",
                    aiProxyEnabled
                      ? "border-sky-500/50 bg-sky-500/15 text-sky-300"
                      : "border-zinc-700 bg-zinc-900 text-zinc-400 hover:text-zinc-200"
                  )}
                >
                  <span
                    className={clsx(
                      "inline-block h-2 w-2 rounded-full",
                      aiProxyEnabled ? "bg-sky-400" : "bg-zinc-600"
                    )}
                  />
                  {aiProxyEnabled ? "已启用" : "已关闭"}
                </button>
              </div>
            </div>
          </div>

          <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-3">
            <h3 className="text-sm font-semibold text-zinc-100">历史数据与日志保留上限</h3>
            <div className="grid grid-cols-2 gap-3 sm:grid-cols-5">
              <IntervalField
                label="指标保留 (小时)"
                value={retention.metrics_hours}
                min={1}
                max={720}
                onChange={(v) => setRetention((p) => ({ ...p, metrics_hours: v }))}
              />
              <IntervalField
                label="传感器保留 (小时)"
                value={retention.sensor_hours}
                min={1}
                max={720}
                onChange={(v) => setRetention((p) => ({ ...p, sensor_hours: v }))}
              />
              <IntervalField
                label="内核日志行数"
                value={retention.kernel_lines}
                min={1000}
                max={1000000}
                onChange={(v) => setRetention((p) => ({ ...p, kernel_lines: v }))}
              />
              <IntervalField
                label="审计事件上限"
                value={retention.audit_max_rows}
                min={100}
                max={50000}
                onChange={(v) => setRetention((p) => ({ ...p, audit_max_rows: v }))}
              />
              <IntervalField
                label="告警历史上限"
                value={retention.alert_max_rows}
                min={100}
                max={50000}
                onChange={(v) => setRetention((p) => ({ ...p, alert_max_rows: v }))}
              />
            </div>
          </div>

          <div className="flex flex-wrap items-center justify-end gap-2">
            <button
              type="button"
              disabled={savingSettings}
              onClick={() => void broadcastIntervalsOnly()}
              className={BTN_SECONDARY}
            >
              <Radio className="h-3.5 w-3.5" />
              仅广播当前周期
            </button>
            <button
              type="button"
              disabled={savingSettings}
              onClick={() => void saveSettings(false)}
              className={BTN_SECONDARY}
            >
              <Save className="h-3.5 w-3.5" />
              仅保存
            </button>
            <button
              type="button"
              disabled={savingSettings}
              onClick={() => void saveSettings(true)}
              className={BTN_PRIMARY}
            >
              {savingSettings && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              保存并广播至在线 Agent
            </button>
          </div>

          {broadcastResults && (
            <OutcomeList title="在线节点周期广播结果" outcomes={broadcastResults} />
          )}
        </div>
      )}

      {/* SECTION 2: UPDATES & BATCH AGENT SELF-UPDATE */}
      {section === "updates" && (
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
                onClick={() => void saveSettings(false)}
                className={BTN_SECONDARY}
              >
                <Save className="h-3.5 w-3.5" />
                保存更新源
              </button>
              <button
                type="button"
                disabled={checkingUpdate}
                onClick={() => void runCheckUpdates(updateChannel)}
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
                    onClick={() => void runMasterUpdate()}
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
                    onClick={() => void runBatchUpdateAgents()}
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
      )}

      {/* SECTION 3: DATABASE BACKEND & AUTO-MIGRATION */}
      {section === "database" && (
        <div className="space-y-4">
          <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-4">
            <div>
              <h3 className="text-sm font-semibold text-zinc-100">持久化数据库后端</h3>
              <p className="mt-0.5 text-xs text-zinc-400">
                支持本地文件、PostgreSQL 与 MySQL 之间双向切换；保存新驱动时自动初始化表结构并迁移数据，随后重启 Master 生效。
              </p>
            </div>

            <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
              {(
                [
                  {
                    id: "local",
                    title: "本地存储 (JSON 文件)",
                    desc: "零外部依赖，适合轻量部署",
                  },
                  {
                    id: "postgres",
                    title: "PostgreSQL",
                    desc: "推荐生产环境，事务一致与长周期查询",
                  },
                  {
                    id: "mysql",
                    title: "MySQL / MariaDB",
                    desc: "兼容主流 MySQL 8.0 / MariaDB",
                  },
                ] as const
              ).map((item) => {
                const selected = dbDriver === item.id;
                const activeNow = settingsView?.active_db_driver === item.id;
                return (
                  <button
                    key={item.id}
                    type="button"
                    onClick={() => switchDBDriver(item.id)}
                    className={clsx(
                      "rounded-xl border p-3 text-left transition-colors",
                      selected
                        ? "border-sky-500/50 bg-zinc-800/70 text-zinc-100"
                        : "border-zinc-800 bg-zinc-950/60 text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
                    )}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-xs font-semibold">{item.title}</span>
                      {activeNow && (
                        <span className="rounded border border-zinc-700 bg-zinc-900 px-1.5 py-0.5 text-xs text-zinc-300">
                          运行中
                        </span>
                      )}
                    </div>
                    <p className="mt-1 text-[13px] text-zinc-500">{item.desc}</p>
                  </button>
                );
              })}
            </div>

            {dbDriver !== "local" && (
              <div className="grid grid-cols-1 gap-3 border-t border-zinc-800/80 pt-4 sm:grid-cols-3">
                <div>
                  <label className="mb-1 block text-[13px] text-zinc-400">数据库主机 (Host)</label>
                  <input
                    type="text"
                    value={dbHost}
                    onChange={(e) => setDBHost(e.target.value)}
                    className={INPUT_CLASS}
                  />
                </div>
                <div>
                  <label className="mb-1 block text-[13px] text-zinc-400">端口 (Port)</label>
                  <input
                    type="number"
                    value={dbPort}
                    onChange={(e) => setDBPort(Number(e.target.value) || 0)}
                    className={INPUT_CLASS}
                  />
                </div>
                <div>
                  <label className="mb-1 block text-[13px] text-zinc-400">数据库名 (Database)</label>
                  <input
                    type="text"
                    value={dbName}
                    onChange={(e) => setDBName(e.target.value)}
                    className={INPUT_CLASS}
                  />
                </div>
                <div>
                  <label className="mb-1 block text-[13px] text-zinc-400">用户名 (Username)</label>
                  <input
                    type="text"
                    value={dbUser}
                    onChange={(e) => setDBUser(e.target.value)}
                    className={INPUT_CLASS}
                  />
                </div>
                <div>
                  <label className="mb-1 block text-[13px] text-zinc-400">密码 (Password)</label>
                  <input
                    type="password"
                    value={dbPassword}
                    onChange={(e) => setDBPassword(e.target.value)}
                    placeholder={hasDBPassword ? "********（已保存，留空不修改）" : "输入连接密码"}
                    className={INPUT_CLASS}
                  />
                </div>
                <div>
                  <label className="mb-1 block text-[13px] text-zinc-400">SSL / TLS 模式</label>
                  <select
                    value={dbSSLMode}
                    onChange={(e) => setDBSSLMode(e.target.value)}
                    className={INPUT_CLASS}
                  >
                    {dbDriver === "postgres" ? (
                      <>
                        <option value="disable">disable (关闭 TLS)</option>
                        <option value="require">require (强制加密)</option>
                        <option value="verify-full">verify-full (严格证书校验)</option>
                      </>
                    ) : (
                      <>
                        <option value="false">false (关闭 TLS)</option>
                        <option value="preferred">preferred (优先加密)</option>
                        <option value="skip-verify">skip-verify (加密不校验证书)</option>
                        <option value="true">true (强制校验 TLS)</option>
                      </>
                    )}
                  </select>
                </div>
                <div>
                  <label className="mb-1 block text-[13px] text-zinc-400">表前缀 (Table Prefix)</label>
                  <input
                    type="text"
                    value={dbPrefix}
                    onChange={(e) => setDBPrefix(e.target.value)}
                    className={INPUT_CLASS}
                  />
                </div>
                <div>
                  <label className="mb-1 block text-[13px] text-zinc-400">连接池 MaxOpen / MaxIdle</label>
                  <div className="flex gap-2">
                    <input
                      type="number"
                      min={1}
                      max={200}
                      value={dbMaxOpen}
                      onChange={(e) => setDBMaxOpen(Number(e.target.value) || 20)}
                      className={INPUT_CLASS}
                    />
                    <input
                      type="number"
                      min={1}
                      max={100}
                      value={dbMaxIdle}
                      onChange={(e) => setDBMaxIdle(Number(e.target.value) || 5)}
                      className={INPUT_CLASS}
                    />
                  </div>
                </div>
                <div>
                  <label className="mb-1 block text-[13px] text-zinc-400">连接最长存活 (秒)</label>
                  <input
                    type="number"
                    min={30}
                    max={86400}
                    value={dbConnLife}
                    onChange={(e) => setDBConnLife(Number(e.target.value) || 300)}
                    className={INPUT_CLASS}
                  />
                </div>
              </div>
            )}

            <div className="flex flex-wrap items-center justify-end gap-2 border-t border-zinc-800/80 pt-3">
              {dbDriver !== "local" && (
                <button
                  type="button"
                  disabled={testingDB}
                  onClick={() => void testDBConnection()}
                  className={BTN_SECONDARY}
                >
                  {testingDB ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <ShieldCheck className="h-3.5 w-3.5" />
                  )}
                  测试连接
                </button>
              )}
              {isDBChanged && (
                <button
                  type="button"
                  disabled={savingSettings}
                  onClick={() => void saveSettings(false)}
                  className={BTN_SECONDARY}
                >
                  仅保存并迁移
                </button>
              )}
              <button
                type="button"
                disabled={savingSettings || restartingPhase !== "idle"}
                onClick={() =>
                  void saveSettings(false, Boolean(isDBChanged && sysInfo?.restart_supported))
                }
                className={BTN_PRIMARY}
              >
                {savingSettings && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                {isDBChanged
                  ? sysInfo?.restart_supported
                    ? "保存、迁移并重启生效"
                    : "保存并自动迁移"
                  : "保存配置"}
              </button>
            </div>
          </div>

          {dbTestResult && (
            <div className="flex items-start gap-2 rounded-xl border border-zinc-800 bg-zinc-900/70 px-3.5 py-2.5 text-xs text-zinc-300">
              <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-400" />
              <span>
                连接成功（{dbTestResult.driver} · {dbTestResult.latency_ms}ms
                {dbTestResult.server_version ? ` · ${dbTestResult.server_version}` : ""}），表结构：
                {dbTestResult.schema_initialized
                  ? `已初始化（${dbTestResult.existing_nodes} 台节点）`
                  : "未建表（保存时将自动建表并迁移）"}
              </span>
            </div>
          )}

          {dbMigrateResult && (
            <div className="flex items-start gap-2 rounded-xl border border-zinc-800 bg-zinc-900/70 px-3.5 py-2.5 text-xs text-zinc-300">
              <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-400" />
              <span>
                迁移完成（{dbMigrateResult.driver}）：已写入 {dbMigrateResult.nodes} 节点、{dbMigrateResult.tokens} Token、
                {dbMigrateResult.ai_endpoints} AI 端点、{dbMigrateResult.metrics_samples} 指标样本、
                {dbMigrateResult.kernel_logs} 条内核日志、{dbMigrateResult.alert_rules} 告警规则、
                {dbMigrateResult.alert_events} 告警历史、{dbMigrateResult.audit_events} 审计日志、
                {dbMigrateResult.webservices_targets} Web 监控目标。
              </span>
            </div>
          )}
        </div>
      )}

      {/* SECTION 4: CONSOLE USERS & ROLES (admin only) */}
      {section === "users" && isAdmin && <UsersSection />}

      {/* SECTION 5: MASTER INFO & RESTART */}
      {section === "system" && (
        <div className="space-y-4">
          <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-4">
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div>
                <h3 className="text-sm font-semibold text-zinc-100">Master 运行状态与控制</h3>
                <p className="mt-0.5 text-xs text-zinc-400">
                  支持优雅关闭监听端口、刷新落盘句柄后原地拉起 Master 进程。
                </p>
              </div>

              <button
                type="button"
                disabled={!sysInfo?.restart_supported || restartingPhase !== "idle"}
                onClick={() => setConfirmRestartOpen(true)}
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-950 px-3.5 py-1.5 text-xs font-medium text-zinc-200 hover:border-rose-500/50 hover:text-rose-200 disabled:opacity-45"
              >
                <RotateCcw className="h-3.5 w-3.5" />
                重启 Master
              </button>
            </div>

            {sysInfo && (
              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-3 text-xs">
                <InfoTile label="版本" value={sysInfo.version} mono />
                <InfoTile label="Commit / 构建时间" value={`${sysInfo.commit || "-"} · ${sysInfo.build_time || "-"}`} mono />
                <InfoTile label="运行环境" value={`${sysInfo.os}/${sysInfo.arch} · ${sysInfo.go_version}`} mono />
                <InfoTile label="运行时长" value={formatUptime(sysInfo.uptime_sec)} />
                <InfoTile label="在线节点" value={`${sysInfo.online_nodes} / ${sysInfo.total_nodes}`} />
                <InfoTile label="当前存储引擎" value={sysInfo.active_db_driver} mono />
                <InfoTile label="可执行文件路径" value={sysInfo.executable} mono />
                <InfoTile label="数据目录" value={sysInfo.data_dir || "(内存模式)"} mono />
                <InfoTile label="Agent 托管目录" value={sysInfo.agent_bin_dir || "-"} mono />
              </div>
            )}
          </div>

          <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-3">
            <h4 className="text-sm font-semibold text-zinc-100">已托管的各平台 Agent 安装包</h4>
            {!sysInfo?.hosted_agents || sysInfo.hosted_agents.length === 0 ? (
              <div className="rounded-lg border border-zinc-800 bg-zinc-950/60 p-4 text-center text-xs text-zinc-500">
                当前托管目录下暂未发现安装包；可在「检查更新与升级」同步 Release 二进制。
              </div>
            ) : (
              <div className="overflow-x-auto rounded-lg border border-zinc-800">
                <table className="w-full text-left text-xs">
                  <thead className="border-b border-zinc-800 bg-zinc-950/70 text-[13px] text-zinc-400">
                    <tr>
                      <th className="py-2 pl-3 pr-3">文件名</th>
                      <th className="py-2 pr-3">目标平台</th>
                      <th className="py-2 pr-3">大小</th>
                      <th className="py-2 pr-3">SHA-256</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-zinc-800/60 font-mono text-[13px]">
                    {(sysInfo.hosted_agents ?? []).map((bin) => (
                      <tr key={bin.filename} className="hover:bg-white/[0.02]">
                        <td className="py-2 pl-3 pr-3 text-zinc-200">{bin.filename}</td>
                        <td className="py-2 pr-3 text-zinc-400">
                          {bin.os}/{bin.arch}
                        </td>
                        <td className="py-2 pr-3 text-zinc-400">{formatBytes(bin.size)}</td>
                        <td className="py-2 pr-3 text-zinc-400">{bin.sha256}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        </div>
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

function IntervalField({
  label,
  hint,
  value,
  min,
  max,
  onChange,
}: {
  label: string;
  hint?: string;
  value: number;
  min: number;
  max: number;
  onChange: (val: number) => void;
}) {
  return (
    <div>
      <label className="mb-1 block text-xs font-medium text-zinc-200">{label}</label>
      <input
        type="number"
        min={min}
        max={max}
        value={value}
        onChange={(e) => onChange(Number(e.target.value) || 0)}
        className={INPUT_CLASS}
      />
      {hint && <p className="mt-1 text-xs leading-snug text-zinc-500">{hint}</p>}
    </div>
  );
}

function InfoTile({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <div className="rounded-lg border border-zinc-800/80 bg-zinc-950/60 px-3 py-2">
      <div className="text-xs text-zinc-500">{label}</div>
      <div className={clsx("mt-0.5 truncate text-zinc-200", mono && "font-mono text-[13px]")} title={value}>
        {value}
      </div>
    </div>
  );
}

function OutcomeList({ title, outcomes }: { title: string; outcomes: BroadcastNodeOutcome[] }) {
  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-2">
      <div className="text-xs font-semibold text-zinc-200">{title}</div>
      {outcomes.length === 0 ? (
        <div className="text-[13px] text-zinc-500">当前无在线节点。</div>
      ) : (
        <div className="grid grid-cols-1 gap-2 sm:grid-cols-2 lg:grid-cols-3">
          {outcomes.map((o) => (
            <div
              key={o.node_id}
              className="flex items-start gap-2 rounded-lg border border-zinc-800 bg-zinc-950/70 px-2.5 py-2 text-[13px]"
            >
              {o.ok ? (
                <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-400" />
              ) : (
                <XCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-rose-400" />
              )}
              <div className="min-w-0">
                <div className="truncate font-mono font-medium text-zinc-200">{o.hostname || o.node_id}</div>
                <div className="truncate text-xs text-zinc-400">{o.ok ? o.message || "成功" : o.error}</div>
              </div>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}
