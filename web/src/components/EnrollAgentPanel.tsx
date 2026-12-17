import { useCallback, useEffect, useRef, useState } from "react";
import clsx from "clsx";
import { Copy, Plus, RefreshCw, Terminal, X } from "lucide-react";
import { toast } from "sonner";
import { isAbortError } from "../utils/api";
import { copyTextToClipboard } from "../utils/thermal";
import {
  AGENT_DOWNLOADS,
  buildInstallCmd,
  type InstallPlatform,
} from "../utils/installCmd";

interface EnrollAgentPanelProps {
  /** Optional discovered target label/IP for contextual copy */
  targetLabel?: string;
}

const PLATFORM_TABS: { id: InstallPlatform; label: string; hint: string }[] = [
  {
    id: "linux",
    label: "Linux",
    hint: "自动适配 systemd / OpenRC / SysVinit，识别 x86_64 / ARM64 并校验 SHA-256",
  },
  {
    id: "darwin",
    label: "macOS",
    hint: "自动注册 LaunchDaemon（cn.itouc.backplane.bp-agent）实现开机自启与崩溃自拉起",
  },
  {
    id: "windows",
    label: "Windows",
    hint: "安装为 Windows 服务（bp-agent），数据目录默认 C:\\ProgramData\\Backplane\\agent",
  },
];

export function EnrollAgentPanel({ targetLabel }: EnrollAgentPanelProps) {
  const [reusable, setReusable] = useState(false);
  // 签发结果绑定其签发模式：仅当与当前选中模式一致时才用于展示/复制，
  // 避免旧模式的迟到响应让安装命令展示与所选模式不符的令牌。
  const [tokenResult, setTokenResult] = useState<{ token: string; reusable: boolean } | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [platform, setPlatform] = useState<InstallPlatform>("linux");

  // 竞态防护（仿 ExecTargetSelector seqRef 范式）：每次签发递增序号并持有
  // 独立 AbortController；模式切换/卸载时中止在途请求，旧响应按序号作废。
  const reqSeqRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);

  const mintToken = useCallback(async (isReusable: boolean) => {
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    const seq = ++reqSeqRef.current;
    setLoading(true);
    setError(null);
    setTokenResult(null);
    try {
      const ttlSeconds = isReusable ? 86400 : 3600;
      const resp = await fetch("/api/v1/tokens", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ reusable: isReusable, ttl_seconds: ttlSeconds }),
        signal: controller.signal,
      });
      const json = (await resp.json().catch(() => ({}))) as { token?: string; error?: string };
      if (seq !== reqSeqRef.current) return; // 过期响应：模式已切换或已重新签发
      if (!resp.ok || !json.token) {
        throw new Error(json.error || `HTTP ${resp.status}`);
      }
      setTokenResult({ token: json.token, reusable: isReusable });
    } catch (e) {
      if (seq !== reqSeqRef.current || isAbortError(e)) return;
      setTokenResult(null);
      setError(e instanceof Error ? e.message : "签发注册令牌失败");
    } finally {
      if (seq === reqSeqRef.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    void mintToken(reusable);
    return () => {
      // 模式切换/卸载（含弹窗关闭）：中止在途请求并作废其响应
      abortRef.current?.abort();
      reqSeqRef.current += 1;
    };
  }, [reusable, mintToken]);

  const masterOrigin = window.location.origin;
  const activeToken = tokenResult?.reusable === reusable ? tokenResult.token : null;
  const installCmd = buildInstallCmd(platform, masterOrigin, activeToken);
  const platformMeta = PLATFORM_TABS.find((t) => t.id === platform)!;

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
            ? `在目标主机（${targetLabel}）按所选平台执行以下命令即可自动下载并注册：`
            : "在待接入主机按所选平台执行以下命令即可自动下载并注册（无需预先在拓扑中发现）："}
        </p>
        <div className="inline-flex rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-[13px]">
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

      <div className="inline-flex rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-[13px]">
        {PLATFORM_TABS.map((tab) => (
          <button
            key={tab.id}
            type="button"
            onClick={() => setPlatform(tab.id)}
            className={clsx(
              "rounded-md px-2.5 py-1 transition-colors",
              platform === tab.id ? "bg-zinc-700/60 text-zinc-100" : "text-zinc-400 hover:text-zinc-200"
            )}
          >
            {tab.label}
          </button>
        ))}
      </div>

      <p className="text-[13px] text-zinc-500">
        {platform === "windows" ? "⚠ 以管理员身份运行 PowerShell 执行：" : "以 root/sudo 权限执行："}
        {platformMeta.hint}
      </p>

      <pre className="overflow-x-auto whitespace-pre-wrap rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-[13px] leading-relaxed text-zinc-200 select-all">
        {loading ? "正在从 Master 签发注册令牌..." : installCmd}
      </pre>

      {error && (
        <div className="rounded border border-red-500/40 bg-red-500/10 px-2.5 py-1.5 text-[13px] text-red-300">
          签发令牌失败（{error}），请点击「刷新令牌」重试
        </div>
      )}

      <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-zinc-800/80 bg-zinc-950/60 px-3 py-2 text-[13px]">
        <div className="flex min-w-0 items-center gap-2">
          <span className="shrink-0 text-zinc-500">当前 Token：</span>
          <code className="truncate font-mono text-zinc-200 select-all">
            {loading ? "生成中..." : activeToken || "-"}
          </code>
        </div>
        {activeToken && !loading && (
          <button
            type="button"
            onClick={() => void handleCopy(activeToken, "注册 Token")}
            className="bp-btn shrink-0 rounded border border-zinc-700 bg-zinc-800 px-2 py-0.5 text-xs text-zinc-300 hover:bg-zinc-700"
          >
            仅复制 Token
          </button>
        )}
      </div>

      <div className="rounded-lg border border-zinc-800/80 bg-zinc-950/40 px-3 py-2">
        <p className="text-[13px] text-zinc-500">
          离线下载区（6 平台二进制）：下载后请以{" "}
          <code className="font-mono text-zinc-400">.sha256</code> 校验文件核对完整性
          （Linux/macOS 用{" "}
          <code className="font-mono text-zinc-400">sha256sum -c</code>，Windows 用{" "}
          <code className="font-mono text-zinc-400">
            Get-FileHash -Algorithm SHA256
          </code>
          ）：
        </p>
        <div className="mt-1.5 grid grid-cols-2 gap-x-4 gap-y-1 sm:grid-cols-3">
          {AGENT_DOWNLOADS.map((entry) => (
            <div key={entry.filename} className="flex min-w-0 flex-col">
              <a
                href={`/downloads/${entry.filename}`}
                className="truncate text-[13px] text-zinc-400 underline hover:text-zinc-200"
                title={entry.filename}
              >
                {entry.label}
              </a>
              <a
                href={`/downloads/${entry.filename}.sha256`}
                className="truncate font-mono text-xs text-zinc-600 underline hover:text-zinc-400"
                title={`${entry.filename}.sha256`}
              >
                .sha256
              </a>
            </div>
          ))}
        </div>
      </div>

      <div className="flex flex-wrap items-center justify-between gap-2 pt-0.5">
        <span className="text-[13px] text-zinc-500">
          自动识别平台架构，校验 SHA-256 后注册系统服务/守护进程；亦可在上方离线下载区手动部署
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
            disabled={loading || !activeToken}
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
              <p className="text-[13px] text-zinc-400">
                适用于跨网段、未触发 ARP 探测或新装系统的 Linux / macOS / Windows 主机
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