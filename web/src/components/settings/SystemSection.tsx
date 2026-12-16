import clsx from "clsx";
import { RotateCcw } from "lucide-react";
import type { SystemInfo } from "../../types/backplane";
import { formatBytes, formatUptime } from "../../utils/thermal";

interface SystemSectionProps {
  sysInfo: SystemInfo | null;
  restarting: boolean;
  onRequestRestart: () => void;
}

/** Master 运行状态、重启控制与已托管 Agent 安装包列表。 */
export function SystemSection({ sysInfo, restarting, onRequestRestart }: SystemSectionProps) {
  return (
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
            disabled={!sysInfo?.restart_supported || restarting}
            onClick={onRequestRestart}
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