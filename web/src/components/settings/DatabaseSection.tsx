import clsx from "clsx";
import type { ReactNode } from "react";
import { CheckCircle2, Loader2, ShieldCheck } from "lucide-react";
import type { SystemSettingsView } from "../../types/backplane";
import { BTN_PRIMARY, BTN_SECONDARY, INPUT_CLASS } from "./shared";
import type { DatabaseDraftApi } from "./useDatabaseDraft";

interface DatabaseSectionProps {
  db: DatabaseDraftApi;
  settingsView: SystemSettingsView | null;
  restartSupported: boolean;
  savingSettings: boolean;
  restarting: boolean;
  onSaveSettings: (broadcast: boolean, restartAfterSave: boolean) => void;
}

/** 数据库连接与迁移面板；连接测试由 useDatabaseDraft 发起，本组件仅呈现 UI。 */
export function DatabaseSection({
  db,
  settingsView,
  restartSupported,
  savingSettings,
  restarting,
  onSaveSettings,
}: DatabaseSectionProps) {
  const { driver, host, port, dbName, username, password, hasPassword, sslMode, tablePrefix, maxOpen, maxIdle, connLife } = db;

  const isDBChanged =
    driver !== (settingsView?.active_db_driver || "local") ||
    (driver !== "local" &&
      settingsView != null &&
      (host.trim() !== settingsView.database.host ||
        port !== settingsView.database.port ||
        dbName.trim() !== settingsView.database.database ||
        tablePrefix.trim() !== settingsView.database.table_prefix));

  return (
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
            const selected = driver === item.id;
            const activeNow = settingsView?.active_db_driver === item.id;
            return (
              <button
                key={item.id}
                type="button"
                onClick={() => db.switchDriver(item.id)}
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

        {driver !== "local" && (
          <div className="grid grid-cols-1 gap-3 border-t border-zinc-800/80 pt-4 sm:grid-cols-3">
            <div>
              <label className="mb-1 block text-[13px] text-zinc-400">数据库主机 (Host)</label>
              <input
                type="text"
                value={host}
                onChange={(e) => db.patch({ host: e.target.value })}
                className={INPUT_CLASS}
              />
            </div>
            <div>
              <label className="mb-1 block text-[13px] text-zinc-400">端口 (Port)</label>
              <input
                type="number"
                value={port}
                onChange={(e) => db.patch({ port: Number(e.target.value) || 0 })}
                className={INPUT_CLASS}
              />
            </div>
            <div>
              <label className="mb-1 block text-[13px] text-zinc-400">数据库名 (Database)</label>
              <input
                type="text"
                value={dbName}
                onChange={(e) => db.patch({ database: e.target.value })}
                className={INPUT_CLASS}
              />
            </div>
            <div>
              <label className="mb-1 block text-[13px] text-zinc-400">用户名 (Username)</label>
              <input
                type="text"
                value={username}
                onChange={(e) => db.patch({ username: e.target.value })}
                className={INPUT_CLASS}
              />
            </div>
            <div>
              <label className="mb-1 block text-[13px] text-zinc-400">密码 (Password)</label>
              <input
                type="password"
                value={password}
                onChange={(e) => db.patch({ password: e.target.value })}
                placeholder={hasPassword ? "********（已保存，留空不修改）" : "输入连接密码"}
                className={INPUT_CLASS}
              />
            </div>
            <div>
              <label className="mb-1 block text-[13px] text-zinc-400">SSL / TLS 模式</label>
              <select
                value={sslMode}
                onChange={(e) => db.patch({ ssl_mode: e.target.value })}
                className={INPUT_CLASS}
              >
                {driver === "postgres" ? (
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
                value={tablePrefix}
                onChange={(e) => db.patch({ table_prefix: e.target.value })}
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
                  value={maxOpen}
                  onChange={(e) => db.patch({ max_open_conns: Number(e.target.value) || 20 })}
                  className={INPUT_CLASS}
                />
                <input
                  type="number"
                  min={1}
                  max={100}
                  value={maxIdle}
                  onChange={(e) => db.patch({ max_idle_conns: Number(e.target.value) || 5 })}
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
                value={connLife}
                onChange={(e) => db.patch({ conn_max_lifetime_sec: Number(e.target.value) || 300 })}
                className={INPUT_CLASS}
              />
            </div>
          </div>
        )}

        <div className="flex flex-wrap items-center justify-end gap-2 border-t border-zinc-800/80 pt-3">
          {driver !== "local" && (
            <button
              type="button"
              disabled={db.testingDB}
              onClick={() => void db.testConnection()}
              className={BTN_SECONDARY}
            >
              {db.testingDB ? (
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
              onClick={() => onSaveSettings(false, false)}
              className={BTN_SECONDARY}
            >
              仅保存并迁移
            </button>
          )}
          <button
            type="button"
            disabled={savingSettings || restarting}
            onClick={() => onSaveSettings(false, Boolean(isDBChanged && restartSupported))}
            className={BTN_PRIMARY}
          >
            {savingSettings && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            {isDBChanged
              ? restartSupported
                ? "保存、迁移并重启生效"
                : "保存并自动迁移"
              : "保存配置"}
          </button>
        </div>
      </div>

      {db.testResult && (
        <ResultBanner>
          连接成功（{db.testResult.driver} · {db.testResult.latency_ms}ms
          {db.testResult.server_version ? ` · ${db.testResult.server_version}` : ""}），表结构：
          {db.testResult.schema_initialized
            ? `已初始化（${db.testResult.existing_nodes} 台节点）`
            : "未建表（保存时将自动建表并迁移）"}
        </ResultBanner>
      )}

      {db.migrateResult && (
        <ResultBanner>
          迁移完成（{db.migrateResult.driver}）：已写入 {db.migrateResult.nodes} 节点、{db.migrateResult.tokens} Token、
          {db.migrateResult.ai_endpoints} AI 端点、{db.migrateResult.metrics_samples} 指标样本、
          {db.migrateResult.kernel_logs} 条内核日志、{db.migrateResult.alert_rules} 告警规则、
          {db.migrateResult.alert_events} 告警历史、{db.migrateResult.audit_events} 审计日志、
          {db.migrateResult.webservices_targets} Web 监控目标。
        </ResultBanner>
      )}
    </div>
  );
}

function ResultBanner({ children }: { children: ReactNode }) {
  return (
    <div className="flex items-start gap-2 rounded-xl border border-zinc-800 bg-zinc-900/70 px-3.5 py-2.5 text-xs text-zinc-300">
      <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-400" />
      <span>{children}</span>
    </div>
  );
}