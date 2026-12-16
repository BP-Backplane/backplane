import clsx from "clsx";
import { Globe, Package, RefreshCw, Terminal } from "lucide-react";
import { formatManagerBadge } from "./formatters";

interface PkgSourcesHeaderProps {
  manager: string;
  managerLabel?: string;
  /** Precomputed badge text (from effective manager); falls back to `manager`. */
  managerBadge?: string;
  availableManagers: string[];
  isOnline: boolean;
  busy: boolean;
  loading: boolean;
  updatingIndex: boolean;
  os: {
    pretty_name?: string;
    id?: string;
    codename?: string;
    version_id?: string;
    arch?: string;
    has_ubuntu_ports?: boolean;
    is_pve?: boolean;
  };
  activeMirrors?: string[];
  updateCmd?: string;
  supported: boolean;
  onRefresh: () => void;
  onRunUpdate: () => void;
  onSwitchManager: (mgr: string) => void;
}

export function PkgSourcesHeader({
  manager,
  managerLabel,
  managerBadge: managerBadgeProp,
  availableManagers,
  isOnline,
  busy,
  loading,
  updatingIndex,
  os,
  activeMirrors,
  updateCmd,
  supported,
  onRefresh,
  onRunUpdate,
  onSwitchManager,
}: PkgSourcesHeaderProps) {
  const managerBadge = managerBadgeProp ?? formatManagerBadge(manager);
  const osReleaseTag = os.id
    ? os.codename || os.version_id
      ? `${os.id}/${os.codename || os.version_id}`
      : os.id
    : "";

  return (
    <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <Package className="h-4 w-4 text-sky-400" />
            <h2 className="text-sm font-semibold text-zinc-100">软件源管理</h2>
            {manager && (
              <span
                className="rounded border border-sky-500/40 bg-sky-500/15 px-2 py-0.5 text-[13px] font-semibold text-sky-200"
                title={managerLabel || managerBadge}
              >
                {managerBadge}
              </span>
            )}
            {availableManagers.length > 1 && (
              <div
                className="inline-flex items-center gap-0.5 rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-[13px]"
                role="group"
                aria-label="切换包管理器"
              >
                {availableManagers.map((mgr) => {
                  const active = mgr === manager;
                  return (
                    <button
                      key={mgr}
                      type="button"
                      disabled={!isOnline || busy}
                      onClick={() => onSwitchManager(mgr)}
                      className={clsx(
                        "rounded-md px-2 py-0.5 font-medium transition-colors disabled:opacity-50",
                        active
                          ? "bg-sky-600/25 text-sky-200"
                          : "text-zinc-400 hover:text-zinc-200"
                      )}
                    >
                      {formatManagerBadge(mgr)}
                    </button>
                  );
                })}
              </div>
            )}
            {os.pretty_name && (
              <span className="rounded bg-zinc-800 px-2 py-0.5 text-[13px] text-zinc-300">
                {os.pretty_name}
              </span>
            )}
            {osReleaseTag && (
              <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 font-mono text-[13px] text-sky-300">
                {osReleaseTag}
              </span>
            )}
            {os.arch && (
              <span className="rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-[13px] text-zinc-300">
                {os.arch}
              </span>
            )}
            {os.has_ubuntu_ports && (
              <span className="rounded border border-violet-500/30 bg-violet-500/10 px-1.5 py-0.5 text-xs text-violet-300">
                ubuntu-ports
              </span>
            )}
            {os.is_pve && (
              <span className="rounded border border-amber-500/35 bg-amber-500/15 px-1.5 py-0.5 text-xs font-medium text-amber-300">
                Proxmox VE
              </span>
            )}
          </div>
          <div className="flex flex-wrap items-center gap-2 text-xs text-zinc-400">
            <span>当前活跃镜像站点：</span>
            {activeMirrors?.length ? (
              activeMirrors.map((m) => (
                <span
                  key={m}
                  className="inline-flex items-center gap-1 rounded border border-zinc-700/80 bg-zinc-950 px-1.5 py-0.5 font-mono text-[13px] text-emerald-300"
                >
                  <Globe className="h-3 w-3 text-emerald-400" />
                  {m}
                </span>
              ))
            ) : (
              <span className="text-zinc-500">暂无活跃 HTTP/HTTPS 镜像源</span>
            )}
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            disabled={!isOnline || busy}
            onClick={onRefresh}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100 disabled:opacity-40"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            刷新配置
          </button>

          <button
            type="button"
            disabled={!isOnline || !supported || busy}
            onClick={onRunUpdate}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/40 bg-emerald-500/15 px-3 py-1.5 text-xs font-medium text-emerald-200 hover:bg-emerald-500/25 disabled:opacity-40"
          >
            <Terminal className={clsx("h-3.5 w-3.5", updatingIndex && "animate-pulse")} />
            {updatingIndex
              ? "正在更新索引..."
              : updateCmd
                ? `执行 ${updateCmd}`
                : "刷新软件源索引"}
          </button>
        </div>
      </div>
    </section>
  );
}