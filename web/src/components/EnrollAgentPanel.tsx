import { useCallback, useEffect, useState } from "react";
import clsx from "clsx";
import { Copy, Plus, RefreshCw, Terminal, X } from "lucide-react";
import { toast } from "sonner";
import { copyTextToClipboard } from "../utils/thermal";

interface EnrollAgentPanelProps {
  /** Optional discovered target label/IP for contextual copy */
  targetLabel?: string;
}

export function EnrollAgentPanel({ targetLabel }: EnrollAgentPanelProps) {
  const [reusable, setReusable] = useState(false);
  const [token, setToken] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const mintToken = useCallback(async (isReusable: boolean) => {
    setLoading(true);
    setError(null);
    try {
      const ttlSeconds = isReusable ? 86400 : 3600;
      const resp = await fetch("/api/v1/tokens", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ reusable: isReusable, ttl_seconds: ttlSeconds }),
      });
      const json = (await resp.json().catch(() => ({}))) as { token?: string; error?: string };
      if (!resp.ok || !json.token) {
        throw new Error(json.error || `HTTP ${resp.status}`);
      }
      setToken(json.token);
    } catch (e) {
      setToken(null);
      setError(e instanceof Error ? e.message : "签发注册令牌失败");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void mintToken(reusable);
  }, [reusable, mintToken]);

  const masterOrigin = window.location.origin;
  const installCmd = `curl -fsSL ${masterOrigin}/install-agent.sh | sudo bash -s -- --master ${masterOrigin} --token ${token ?? "<ENROLL_TOKEN>"}`;

  const handleCopy = async (text: string, label: string) => {
    const ok = await copyTextToClipboard(text);
    if (ok) {
      toast.success(`已复制${label}到剪贴板`);
    } else {
      toast.error("浏览器阻止自动复制，请手动选择复制");
    }
  };

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-xs text-emerald-300">
          {targetLabel
            ? `在目标主机（${targetLabel}）以 root 权限执行以下命令即可自动下载并注册：`
            : "在待接入的 Linux 主机以 root 权限执行以下命令即可自动下载并注册（无需预先在拓扑中发现）："}
        </p>
        <div className="inline-flex rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-[11px]">
          <button
            type="button"
            onClick={() => setReusable(false)}
            className={clsx(
              "rounded-md px-2 py-1 transition-colors",
              !reusable ? "bg-emerald-600/25 text-emerald-300" : "text-zinc-400 hover:text-zinc-200"
            )}
          >
            单次令牌 (1h)
          </button>
          <button
            type="button"
            onClick={() => setReusable(true)}
            className={clsx(
              "rounded-md px-2 py-1 transition-colors",
              reusable ? "bg-sky-600/25 text-sky-300" : "text-zinc-400 hover:text-zinc-200"
            )}
          >
            批量复用 (24h)
          </button>
        </div>
      </div>

      <pre className="overflow-x-auto rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-[11px] leading-relaxed text-zinc-200 select-all">
        {loading ? "正在从 Master 签发注册令牌..." : installCmd}
      </pre>

      {error && (
        <div className="rounded border border-red-500/40 bg-red-500/10 px-2.5 py-1.5 text-[11px] text-red-300">
          签发令牌失败（{error}），请点击「刷新令牌」重试
        </div>
      )}

      <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-zinc-800/80 bg-zinc-950/60 px-3 py-2 text-[11px]">
        <div className="flex min-w-0 items-center gap-2">
          <span className="shrink-0 text-zinc-500">当前 Token：</span>
          <code className="truncate font-mono text-zinc-200 select-all">
            {loading ? "生成中..." : token || "-"}
          </code>
        </div>
        {token && !loading && (
          <button
            type="button"
            onClick={() => void handleCopy(token, "注册 Token")}
            className="bp-btn shrink-0 rounded border border-zinc-700 bg-zinc-800 px-2 py-0.5 text-[10px] text-zinc-300 hover:bg-zinc-700"
          >
            仅复制 Token
          </button>
        )}
      </div>

      <div className="flex flex-wrap items-center justify-between gap-2 pt-0.5">
        <span className="text-[11px] text-zinc-500">
          自动识别 x86_64 / ARM64，校验 SHA-256 并配置 systemd；离线环境可直接下载{" "}
          <a
            href="/downloads/bp-agent-linux-amd64"
            className="text-zinc-400 underline hover:text-zinc-200"
          >
            amd64
          </a>
          {" / "}
          <a
            href="/downloads/bp-agent-linux-arm64"
            className="text-zinc-400 underline hover:text-zinc-200"
          >
            arm64
          </a>
        </span>
        <div className="flex items-center gap-2">
          <button
            type="button"
            disabled={loading}
            onClick={() => void mintToken(reusable)}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-700 bg-zinc-800 px-2.5 py-1.5 text-xs text-zinc-200 hover:bg-zinc-700 disabled:opacity-50"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            刷新令牌
          </button>
          <button
            type="button"
            disabled={loading || !token}
            onClick={() => void handleCopy(installCmd, "一键纳管命令")}
            className="bp-btn shrink-0 inline-flex items-center gap-1.5 rounded-lg bg-emerald-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
          >
            <Copy className="h-3.5 w-3.5" />
            复制一键纳管命令
          </button>
        </div>
      </div>
    </div>
  );
}

interface EnrollAgentModalProps {
  open: boolean;
  onClose: () => void;
}

export function EnrollAgentModal({ open, onClose }: EnrollAgentModalProps) {
  if (!open) return null;

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm"
      onClick={onClose}
    >
      <div
        className="w-full max-w-2xl rounded-xl border border-zinc-700/80 bg-zinc-900 p-5 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="flex items-start justify-between gap-3 border-b border-zinc-800 pb-3">
          <div className="flex items-center gap-2.5">
            <div className="flex h-9 w-9 items-center justify-center rounded-lg border border-emerald-500/30 bg-emerald-500/15 text-emerald-300">
              <Terminal className="h-4 w-4" />
            </div>
            <div>
              <h3 className="text-sm font-semibold text-zinc-100">接入新主机 (Agent 一键纳管)</h3>
              <p className="text-[11px] text-zinc-400">
                适用于跨网段、未触发 ARP 探测或新装系统的 Linux 服务器
              </p>
            </div>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="关闭"
            className="bp-btn rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-100"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="mt-4">
          <EnrollAgentPanel />
        </div>
      </div>
    </div>
  );
}

interface EnrollButtonProps {
  onClick: () => void;
}

export function EnrollHostButton({ onClick }: EnrollButtonProps) {
  return (
    <button
      type="button"
      onClick={onClick}
      className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/40 bg-emerald-500/15 px-2.5 py-1 text-xs font-medium text-emerald-300 hover:bg-emerald-500/25"
    >
      <Plus className="h-3.5 w-3.5" />
      <span>接入主机</span>
    </button>
  );
}
