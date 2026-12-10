import { useCallback, useEffect, useMemo, useState } from "react";
import clsx from "clsx";
import {
  AlertCircle,
  AlertTriangle,
  CheckCircle2,
  Copy,
  Eye,
  FileCode2,
  Globe,
  Package,
  Plus,
  RefreshCw,
  RotateCcw,
  Save,
  ShieldCheck,
  Sparkles,
  Terminal,
  Trash2,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type {
  AptDiagnostic,
  AptMirrorPlan,
  AptSourceFile,
  AptSourcesSnapshot,
  NodeRecord,
} from "../types/backplane";
import { copyTextToClipboard } from "../utils/thermal";

interface NodeAptSourcesViewProps {
  node: NodeRecord;
}

interface CommandLogState {
  title: string;
  ok: boolean;
  text: string;
  durationMs?: number;
  ts: number;
}

function buildDefaultDropInTemplate(format: "sources" | "list", codename?: string): string {
  const suite = codename || "stable";
  if (format === "sources") {
    return `Types: deb\nURIs: https://example.com/debian/\nSuites: ${suite}\nComponents: main\n`;
  }
  return `deb https://example.com/debian/ ${suite} main\n`;
}

export function NodeAptSourcesView({ node }: NodeAptSourcesViewProps) {
  const [snapshot, setSnapshot] = useState<AptSourcesSnapshot | null>(null);
  const [loading, setLoading] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  // Mirror switcher state
  const [selectedPreset, setSelectedPreset] = useState("tuna");
  const [customBaseUrl, setCustomBaseUrl] = useState("");
  const [protocol, setProtocol] = useState<"https" | "http">("https");
  const [includeSecurity, setIncludeSecurity] = useState(true);
  const [includeDebSrc, setIncludeDebSrc] = useState(false);
  const [disableEnterprise, setDisableEnterprise] = useState(true);
  const [switchMode, setSwitchMode] = useState<"rewrite" | "template">("rewrite");
  const [rollbackOnError, setRollbackOnError] = useState(true);
  const [previewPlan, setPreviewPlan] = useState<AptMirrorPlan | null>(null);
  const [previewing, setPreviewing] = useState(false);
  const [applying, setApplying] = useState(false);

  // File manager & editor state
  const [selectedPath, setSelectedPath] = useState<string>("");
  const [viewMode, setViewMode] = useState<"structured" | "editor">("structured");
  const [draftContent, setDraftContent] = useState("");
  const [savingFile, setSavingFile] = useState(false);
  const [confirmDeletePath, setConfirmDeletePath] = useState<string | null>(null);
  const [deletingFile, setDeletingFile] = useState(false);
  const [serverDiags, setServerDiags] = useState<AptDiagnostic[] | null>(null);

  // New drop-in modal/panel
  const [newFileOpen, setNewFileOpen] = useState(false);
  const [newFileName, setNewFileName] = useState("");
  const [newFileFormat, setNewFileFormat] = useState<"sources" | "list">("sources");
  const [newFileContent, setNewFileContent] = useState("");

  // apt-get update & log output
  const [updatingIndex, setUpdatingIndex] = useState(false);
  const [cmdLog, setCmdLog] = useState<CommandLogState | null>(null);

  const isOnline = node.status === "online";

  const syncSelectionFromSnapshot = useCallback((snap: AptSourcesSnapshot, preferredPath?: string) => {
    const files = snap.files ?? [];
    if (files.length === 0) {
      setSelectedPath("");
      setDraftContent("");
      return;
    }
    const target =
      (preferredPath && files.find((f) => f.path === preferredPath)) ||
      files.find((f) => f.exists && (f.entries?.length ?? 0) > 0) ||
      files.find((f) => f.exists) ||
      files[0];
    setSelectedPath(target.path);
    setDraftContent(target.content);
    setServerDiags(null);
  }, []);

  const fetchSources = useCallback(
    async (preferredPath?: string) => {
      if (node.status !== "online") {
        setErrorMsg("节点当前离线，无法读取实时 APT 软件源配置");
        return;
      }
      setLoading(true);
      setErrorMsg(null);
      try {
        const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ action: "apt_sources_list" }),
        });
        const data = await resp.json();
        if (!resp.ok || !data.ok) {
          setErrorMsg(data.error || `读取 APT 软件源失败 (HTTP ${resp.status})`);
          return;
        }
        const snap = data.data?.snapshot as AptSourcesSnapshot | undefined;
        if (!snap) {
          setErrorMsg("节点返回的 APT 状态为空");
          return;
        }
        setSnapshot(snap);
        syncSelectionFromSnapshot(snap, preferredPath);
      } catch (err) {
        setErrorMsg(`请求节点异常: ${String(err)}`);
      } finally {
        setLoading(false);
      }
    },
    [node.id, node.status, syncSelectionFromSnapshot]
  );

  useEffect(() => {
    setSnapshot(null);
    setPreviewPlan(null);
    setCmdLog(null);
    setErrorMsg(null);
    void fetchSources();
  }, [fetchSources]);

  const activeFile: AptSourceFile | null = useMemo(() => {
    if (!snapshot?.files?.length) return null;
    return snapshot.files.find((f) => f.path === selectedPath) ?? snapshot.files[0];
  }, [snapshot, selectedPath]);

  const handleSelectFile = (f: AptSourceFile) => {
    setSelectedPath(f.path);
    setDraftContent(f.content);
    setServerDiags(null);
    setConfirmDeletePath(null);
  };

  const dirty = activeFile !== null && draftContent !== activeFile.content;

  const mirrorParams = useMemo(
    () => ({
      preset_id: selectedPreset,
      custom_base_url: selectedPreset === "custom" ? customBaseUrl.trim() : "",
      protocol,
      include_security: includeSecurity,
      include_deb_src: includeDebSrc,
      disable_enterprise: snapshot?.os.is_pve ? disableEnterprise : false,
      mode: switchMode,
      rollback_on_error: rollbackOnError,
    }),
    [
      selectedPreset,
      customBaseUrl,
      protocol,
      includeSecurity,
      includeDebSrc,
      snapshot?.os.is_pve,
      disableEnterprise,
      switchMode,
      rollbackOnError,
    ]
  );

  const handlePreviewMirror = async () => {
    if (!isOnline) return;
    setPreviewing(true);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "apt_mirror_preview",
          params: mirrorParams,
        }),
      });
      const data = await resp.json();
      if (!resp.ok || !data.ok) {
        toast.error(data.error || `生成预览失败 (HTTP ${resp.status})`);
        return;
      }
      const plan = data.data?.plan as AptMirrorPlan | undefined;
      if (!plan) {
        toast.error("节点未返回换源预览");
        return;
      }
      setPreviewPlan(plan);
      if ((plan.changes?.length ?? 0) === 0) {
        toast.info("当前源配置已与所选镜像一致，无需修改");
      }
    } catch (err) {
      toast.error(`预览请求异常: ${String(err)}`);
    } finally {
      setPreviewing(false);
    }
  };

  const handleApplyMirror = async (runUpdate: boolean) => {
    if (!isOnline) return;
    setApplying(true);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "apt_mirror_apply",
          params: { ...mirrorParams, run_update: runUpdate },
        }),
      });
      const data = await resp.json();
      const cmdOut = (data.data?.command_output as string | undefined) ?? "";
      const durationMs = data.data?.duration_ms as number | undefined;
      if (cmdOut) {
        setCmdLog({
          title: runUpdate ? "换源并执行 apt-get update" : "应用 APT 镜像源",
          ok: Boolean(resp.ok && data.ok),
          text: cmdOut,
          durationMs,
          ts: Date.now(),
        });
      }
      if (!resp.ok || !data.ok) {
        toast.error(data.error || `应用镜像源失败 (HTTP ${resp.status})`);
        return;
      }
      toast.success(data.output || "APT 镜像源已应用");
      setPreviewPlan(null);
      const nextSnap = data.data?.snapshot as AptSourcesSnapshot | undefined;
      if (nextSnap) {
        setSnapshot(nextSnap);
        syncSelectionFromSnapshot(nextSnap, selectedPath);
      } else {
        await fetchSources(selectedPath);
      }
    } catch (err) {
      toast.error(`应用请求异常: ${String(err)}`);
    } finally {
      setApplying(false);
    }
  };

  const handleRunAptUpdate = async () => {
    if (!isOnline) return;
    setUpdatingIndex(true);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ action: "apt_update" }),
      });
      const data = await resp.json();
      const cmdOut = (data.data?.command_output as string | undefined) ?? "";
      const durationMs = data.data?.duration_ms as number | undefined;
      setCmdLog({
        title: "apt-get update",
        ok: Boolean(resp.ok && data.ok),
        text: cmdOut || data.error || data.output || "",
        durationMs,
        ts: Date.now(),
      });
      if (!resp.ok || !data.ok) {
        toast.error(data.error || `apt-get update 失败 (HTTP ${resp.status})`);
        return;
      }
      toast.success(data.output || "apt-get update 完成");
    } catch (err) {
      toast.error(`执行 apt-get update 异常: ${String(err)}`);
    } finally {
      setUpdatingIndex(false);
    }
  };

  const handleSaveFile = async (runUpdate: boolean) => {
    if (!isOnline || !activeFile) return;
    setSavingFile(true);
    setServerDiags(null);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "apt_sources_save",
          params: {
            path: activeFile.path,
            content: draftContent,
            run_update: runUpdate,
            rollback_on_error: rollbackOnError,
          },
        }),
      });
      const data = await resp.json();
      if (data.data?.diagnostics) {
        setServerDiags(data.data.diagnostics as AptDiagnostic[]);
      }
      const cmdOut = (data.data?.command_output as string | undefined) ?? "";
      if (cmdOut) {
        setCmdLog({
          title: `保存 ${activeFile.name} 并执行 apt-get update`,
          ok: Boolean(resp.ok && data.ok),
          text: cmdOut,
          durationMs: data.data?.duration_ms as number | undefined,
          ts: Date.now(),
        });
      }
      if (!resp.ok || !data.ok) {
        toast.error(data.error || `保存源文件失败 (HTTP ${resp.status})`);
        return;
      }
      toast.success(data.output || `已保存 ${activeFile.path}`);
      setPreviewPlan(null);
      const nextSnap = data.data?.snapshot as AptSourcesSnapshot | undefined;
      if (nextSnap) {
        setSnapshot(nextSnap);
        syncSelectionFromSnapshot(nextSnap, activeFile.path);
      } else {
        await fetchSources(activeFile.path);
      }
    } catch (err) {
      toast.error(`保存源文件异常: ${String(err)}`);
    } finally {
      setSavingFile(false);
    }
  };

  const handleDeleteFile = async (path: string) => {
    if (!isOnline) return;
    setDeletingFile(true);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "apt_sources_delete",
          params: { path },
        }),
      });
      const data = await resp.json();
      if (!resp.ok || !data.ok) {
        toast.error(data.error || `删除源文件失败 (HTTP ${resp.status})`);
        return;
      }
      toast.success(data.output || "已删除源文件");
      setConfirmDeletePath(null);
      setPreviewPlan(null);
      const nextSnap = data.data?.snapshot as AptSourcesSnapshot | undefined;
      if (nextSnap) {
        setSnapshot(nextSnap);
        syncSelectionFromSnapshot(nextSnap);
      } else {
        await fetchSources();
      }
    } catch (err) {
      toast.error(`删除异常: ${String(err)}`);
    } finally {
      setDeletingFile(false);
    }
  };

  const handleCreateDropIn = async () => {
    if (!isOnline) return;
    let name = newFileName.trim();
    if (!name) {
      toast.error("请输入配置文件名");
      return;
    }
    if (!name.endsWith(".list") && !name.endsWith(".sources")) {
      name = `${name}.${newFileFormat}`;
    }
    const targetPath = `/etc/apt/sources.list.d/${name}`;
    setSavingFile(true);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "apt_sources_save",
          params: {
            path: targetPath,
            content: newFileContent,
            run_update: false,
          },
        }),
      });
      const data = await resp.json();
      if (!resp.ok || !data.ok) {
        toast.error(data.error || `创建源文件失败 (HTTP ${resp.status})`);
        return;
      }
      toast.success(`已创建 ${targetPath}`);
      setNewFileOpen(false);
      setNewFileName("");
      setPreviewPlan(null);
      const nextSnap = data.data?.snapshot as AptSourcesSnapshot | undefined;
      if (nextSnap) {
        setSnapshot(nextSnap);
        syncSelectionFromSnapshot(nextSnap, targetPath);
      } else {
        await fetchSources(targetPath);
      }
      setViewMode("editor");
    } catch (err) {
      toast.error(`创建异常: ${String(err)}`);
    } finally {
      setSavingFile(false);
    }
  };

  const presets = snapshot?.presets ?? [];
  const busy = loading || previewing || applying || savingFile || deletingFile || updatingIndex;

  return (
    <div className="space-y-4">
      {/* Top Status & Action Header */}
      <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <Package className="h-4 w-4 text-sky-400" />
              <h2 className="text-sm font-semibold text-zinc-100">APT 软件源管理</h2>
              {snapshot?.os.pretty_name && (
                <span className="rounded bg-zinc-800 px-2 py-0.5 text-[11px] text-zinc-300">
                  {snapshot.os.pretty_name}
                </span>
              )}
              {snapshot?.os.codename && (
                <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 font-mono text-[11px] text-sky-300">
                  {snapshot.os.id}/{snapshot.os.codename}
                </span>
              )}
              {snapshot?.os.arch && (
                <span className="rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-[11px] text-zinc-300">
                  {snapshot.os.arch}
                </span>
              )}
              {snapshot?.os.has_ubuntu_ports && (
                <span className="rounded border border-violet-500/30 bg-violet-500/10 px-1.5 py-0.5 text-[10px] text-violet-300">
                  ubuntu-ports
                </span>
              )}
              {snapshot?.os.is_pve && (
                <span className="rounded border border-amber-500/35 bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-300">
                  Proxmox VE
                </span>
              )}
            </div>
            <div className="flex flex-wrap items-center gap-2 text-xs text-zinc-400">
              <span>当前活跃镜像站点：</span>
              {snapshot?.active_mirrors?.length ? (
                snapshot.active_mirrors.map((m) => (
                  <span
                    key={m}
                    className="inline-flex items-center gap-1 rounded border border-zinc-700/80 bg-zinc-950 px-1.5 py-0.5 font-mono text-[11px] text-emerald-300"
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
              onClick={() => void fetchSources(selectedPath)}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100 disabled:opacity-40"
            >
              <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
              刷新配置
            </button>

            <button
              type="button"
              disabled={!isOnline || !snapshot?.supported || busy}
              onClick={handleRunAptUpdate}
              className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/40 bg-emerald-500/15 px-3 py-1.5 text-xs font-medium text-emerald-200 hover:bg-emerald-500/25 disabled:opacity-40"
            >
              <Terminal className={clsx("h-3.5 w-3.5", updatingIndex && "animate-pulse")} />
              {updatingIndex ? "正在更新索引..." : "执行 apt-get update"}
            </button>
          </div>
        </div>
      </section>

      {errorMsg && (
        <div className="flex items-center gap-2 rounded-xl border border-red-500/40 bg-red-500/10 px-4 py-3 text-xs text-red-200">
          <AlertCircle className="h-4 w-4 shrink-0 text-red-400" />
          <span>{errorMsg}</span>
        </div>
      )}

      {snapshot && !snapshot.supported && (
        <div className="flex items-center gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 px-4 py-3 text-xs text-amber-200">
          <AlertTriangle className="h-4 w-4 shrink-0 text-amber-400" />
          <span>{snapshot.unsupported_msg || "当前节点不支持 APT 软件源管理"}</span>
        </div>
      )}

      {snapshot?.supported && (
        <>
          {/* Quick Mirror Switcher */}
          <section className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4 space-y-4">
            <div className="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 pb-3">
              <div className="flex items-center gap-2">
                <Sparkles className="h-4 w-4 text-sky-400" />
                <h3 className="text-sm font-semibold text-zinc-100">一键换源</h3>
                <span className="text-xs text-zinc-400">
                  自动识别 DEB822 (.sources) 与传统 .list 格式，保留第三方软件源不被误改
                </span>
              </div>
              <div className="flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-xs">
                <button
                  type="button"
                  onClick={() => {
                    setProtocol("https");
                    setPreviewPlan(null);
                  }}
                  className={clsx(
                    "rounded-md px-2 py-1 transition-colors",
                    protocol === "https" ? "bg-sky-600/25 text-sky-200" : "text-zinc-400 hover:text-zinc-200"
                  )}
                >
                  HTTPS
                </button>
                <button
                  type="button"
                  onClick={() => {
                    setProtocol("http");
                    setPreviewPlan(null);
                  }}
                  className={clsx(
                    "rounded-md px-2 py-1 transition-colors",
                    protocol === "http" ? "bg-sky-600/25 text-sky-200" : "text-zinc-400 hover:text-zinc-200"
                  )}
                >
                  HTTP
                </button>
              </div>
            </div>

            {/* Mirror Presets Grid */}
            <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
              {presets.map((p) => {
                const active = selectedPreset === p.id;
                return (
                  <button
                    key={p.id}
                    type="button"
                    onClick={() => {
                      setSelectedPreset(p.id);
                      setPreviewPlan(null);
                    }}
                    className={clsx(
                      "bp-btn flex flex-col justify-between rounded-lg border p-3 text-left transition-colors",
                      active
                        ? "border-sky-500/60 bg-sky-500/10 text-zinc-100"
                        : "border-zinc-800 bg-zinc-950/70 text-zinc-300 hover:border-zinc-700 hover:bg-zinc-900"
                    )}
                  >
                    <div>
                      <div className="flex items-center justify-between gap-2">
                        <span className="text-xs font-semibold">{p.name}</span>
                        {p.supports_proxmox && snapshot.os.is_pve && (
                          <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] text-amber-300">
                            含 PVE
                          </span>
                        )}
                      </div>
                      <div className="mt-1 truncate font-mono text-[11px] text-zinc-400">{p.host}</div>
                    </div>
                    <p className="mt-2 text-[11px] leading-relaxed text-zinc-500">{p.description}</p>
                  </button>
                );
              })}

              {/* Custom Mirror Option */}
              <button
                type="button"
                onClick={() => {
                  setSelectedPreset("custom");
                  setPreviewPlan(null);
                }}
                className={clsx(
                  "bp-btn flex flex-col justify-between rounded-lg border p-3 text-left transition-colors",
                  selectedPreset === "custom"
                    ? "border-sky-500/60 bg-sky-500/10 text-zinc-100"
                    : "border-zinc-800 bg-zinc-950/70 text-zinc-300 hover:border-zinc-700 hover:bg-zinc-900"
                )}
              >
                <div>
                  <span className="text-xs font-semibold">自定义镜像 / 内网源</span>
                  <div className="mt-1 truncate font-mono text-[11px] text-zinc-400">
                    {customBaseUrl || "https://mirror.internal.lan"}
                  </div>
                </div>
                <p className="mt-2 text-[11px] leading-relaxed text-zinc-500">
                  指定内网 APT 缓存代理或私有镜像根路径
                </p>
              </button>
            </div>

            {selectedPreset === "custom" && (
              <div className="rounded-lg border border-zinc-800 bg-zinc-950/70 p-3">
                <label className="block text-xs font-medium text-zinc-300">
                  自定义镜像根地址（例如 <code className="text-sky-300">https://mirror.example.com</code> 或{" "}
                  <code className="text-sky-300">http://10.0.0.10:8081/repository</code>）
                </label>
                <input
                  type="text"
                  value={customBaseUrl}
                  onChange={(e) => {
                    setCustomBaseUrl(e.target.value);
                    setPreviewPlan(null);
                  }}
                  placeholder="https://mirror.example.com"
                  className="mt-1.5 w-full rounded-lg border border-zinc-700 bg-zinc-900 px-3 py-1.5 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-sky-500 focus:outline-none"
                />
              </div>
            )}

            {/* Options & Action Buttons */}
            <div className="flex flex-wrap items-center justify-between gap-3 border-t border-zinc-800/80 pt-3">
              <div className="flex flex-wrap items-center gap-4 text-xs text-zinc-300">
                <label className="inline-flex cursor-pointer items-center gap-1.5">
                  <input
                    type="checkbox"
                    checked={includeSecurity}
                    onChange={(e) => {
                      setIncludeSecurity(e.target.checked);
                      setPreviewPlan(null);
                    }}
                    className="rounded border-zinc-700 bg-zinc-900 text-sky-500"
                  />
                  <span>同步替换 Security 安全源</span>
                </label>

                <label className="inline-flex cursor-pointer items-center gap-1.5">
                  <input
                    type="checkbox"
                    checked={includeDebSrc}
                    onChange={(e) => {
                      setIncludeDebSrc(e.target.checked);
                      setPreviewPlan(null);
                    }}
                    className="rounded border-zinc-700 bg-zinc-900 text-sky-500"
                  />
                  <span>启用 deb-src 源码源</span>
                </label>

                {snapshot.os.is_pve && (
                  <label className="inline-flex cursor-pointer items-center gap-1.5">
                    <input
                      type="checkbox"
                      checked={disableEnterprise}
                      onChange={(e) => {
                        setDisableEnterprise(e.target.checked);
                        setPreviewPlan(null);
                      }}
                      className="rounded border-zinc-700 bg-zinc-900 text-sky-500"
                    />
                    <span>禁用 PVE 企业订阅源</span>
                  </label>
                )}

                <label className="inline-flex cursor-pointer items-center gap-1.5">
                  <input
                    type="checkbox"
                    checked={rollbackOnError}
                    onChange={(e) => setRollbackOnError(e.target.checked)}
                    className="rounded border-zinc-700 bg-zinc-900 text-sky-500"
                  />
                  <span>update 失败时自动回滚</span>
                </label>

                <select
                  value={switchMode}
                  onChange={(e) => {
                    setSwitchMode(e.target.value as "rewrite" | "template");
                    setPreviewPlan(null);
                  }}
                  aria-label="换源模式"
                  className="rounded-md border border-zinc-700 bg-zinc-950 px-2 py-1 text-xs text-zinc-200 focus:border-sky-500 focus:outline-none"
                >
                  <option value="rewrite">智能替换现有源（推荐）</option>
                  <option value="template">按系统标准模板重置主源</option>
                </select>
              </div>

              <div className="flex flex-wrap items-center gap-2">
                <button
                  type="button"
                  disabled={!isOnline || busy}
                  onClick={handlePreviewMirror}
                  className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-200 hover:border-zinc-500 disabled:opacity-40"
                >
                  <Eye className="h-3.5 w-3.5" />
                  {previewing ? "生成预览..." : "预览变更"}
                </button>

                <button
                  type="button"
                  disabled={!isOnline || busy}
                  onClick={() => void handleApplyMirror(false)}
                  className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/40 bg-sky-500/15 px-3 py-1.5 text-xs font-medium text-sky-200 hover:bg-sky-500/25 disabled:opacity-40"
                >
                  <Save className="h-3.5 w-3.5" />
                  仅应用配置
                </button>

                <button
                  type="button"
                  disabled={!isOnline || busy}
                  onClick={() => void handleApplyMirror(true)}
                  className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-40"
                >
                  <ShieldCheck className="h-3.5 w-3.5" />
                  {applying ? "应用中..." : "应用并运行 apt-get update"}
                </button>
              </div>
            </div>

            {/* Mirror Preview Panel */}
            {previewPlan && (
              <div className="space-y-3 rounded-lg border border-sky-500/35 bg-zinc-950/90 p-3.5">
                <div className="flex items-center justify-between">
                  <div className="flex items-center gap-2 text-xs font-semibold text-sky-300">
                    <Eye className="h-3.5 w-3.5" />
                    <span>变更预览（共 {previewPlan.changes?.length ?? 0} 个文件）</span>
                  </div>
                  <button
                    type="button"
                    onClick={() => setPreviewPlan(null)}
                    className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
                    title="收起预览"
                  >
                    <X className="h-3.5 w-3.5" />
                  </button>
                </div>

                {previewPlan.warnings && previewPlan.warnings.length > 0 && (
                  <div className="space-y-1 rounded-md border border-amber-500/35 bg-amber-500/10 p-2.5 text-xs text-amber-200">
                    {previewPlan.warnings.map((w, idx) => (
                      <div key={idx} className="flex items-center gap-1.5">
                        <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-400" />
                        <span>{w}</span>
                      </div>
                    ))}
                  </div>
                )}

                {(previewPlan.changes?.length ?? 0) === 0 ? (
                  <p className="text-xs text-zinc-400">当前配置无需变更。</p>
                ) : (
                  <div className="space-y-3">
                    {(previewPlan.changes ?? []).map((ch) => (
                      <div key={ch.path} className="overflow-hidden rounded-lg border border-zinc-800 bg-zinc-900/70">
                        <div className="flex items-center justify-between border-b border-zinc-800 px-3 py-2 text-xs">
                          <div className="flex items-center gap-2">
                            <span className="font-mono font-medium text-zinc-200">{ch.path}</span>
                            <span className="rounded bg-sky-500/15 px-1.5 py-0.5 text-[10px] text-sky-300">
                              {ch.action === "create" ? "新建" : "修改"}
                            </span>
                          </div>
                          {ch.summary && <span className="text-[11px] text-zinc-400">{ch.summary}</span>}
                        </div>
                        <div className="grid grid-cols-1 divide-y divide-zinc-800 lg:grid-cols-2 lg:divide-x lg:divide-y-0">
                          <div className="p-2.5">
                            <div className="mb-1 text-[10px] font-semibold uppercase tracking-wider text-zinc-500">
                              变更前
                            </div>
                            <pre className="max-h-48 overflow-auto whitespace-pre-wrap break-all font-mono text-[11px] leading-relaxed text-zinc-400">
                              {ch.before_content || "(空文件)"}
                            </pre>
                          </div>
                          <div className="p-2.5">
                            <div className="mb-1 text-[10px] font-semibold uppercase tracking-wider text-emerald-400">
                              变更后
                            </div>
                            <pre className="max-h-48 overflow-auto whitespace-pre-wrap break-all font-mono text-[11px] leading-relaxed text-emerald-200">
                              {ch.after_content}
                            </pre>
                          </div>
                        </div>
                      </div>
                    ))}
                  </div>
                )}
              </div>
            )}
          </section>

          {/* Source Files Explorer & Editor */}
          <section className="grid grid-cols-1 gap-4 lg:grid-cols-12">
            {/* Left file list */}
            <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-3 lg:col-span-4 space-y-2.5">
              <div className="flex items-center justify-between border-b border-zinc-800/80 pb-2">
                <span className="text-xs font-semibold text-zinc-200">
                  配置文件 ({snapshot?.files?.length ?? 0})
                </span>
                <button
                  type="button"
                  disabled={!isOnline || busy}
                  onClick={() => {
                    setNewFileName("");
                    setNewFileFormat("sources");
                    setNewFileContent(buildDefaultDropInTemplate("sources", snapshot.os.codename));
                    setNewFileOpen((prev) => !prev);
                  }}
                  className="bp-btn inline-flex items-center gap-1 rounded-md border border-zinc-700 bg-zinc-950 px-2 py-1 text-[11px] text-zinc-300 hover:border-sky-500/50 hover:text-sky-200 disabled:opacity-40"
                >
                  <Plus className="h-3 w-3" />
                  新建源
                </button>
              </div>

              {newFileOpen && (
                <div className="space-y-2 rounded-lg border border-sky-500/35 bg-zinc-950 p-2.5 text-xs">
                  <div className="flex items-center justify-between">
                    <span className="font-medium text-sky-300">新建 sources.list.d 文件</span>
                    <button
                      type="button"
                      onClick={() => setNewFileOpen(false)}
                      className="text-zinc-500 hover:text-zinc-200"
                    >
                      <X className="h-3.5 w-3.5" />
                    </button>
                  </div>
                  <div className="flex gap-2">
                    <input
                      type="text"
                      value={newFileName}
                      onChange={(e) => setNewFileName(e.target.value)}
                      placeholder="例如 custom-repo"
                      className="min-w-0 flex-1 rounded border border-zinc-700 bg-zinc-900 px-2 py-1 font-mono text-xs text-zinc-100 focus:border-sky-500 focus:outline-none"
                    />
                    <select
                      value={newFileFormat}
                      onChange={(e) => {
                        const fmt = e.target.value as "sources" | "list";
                        setNewFileFormat(fmt);
                        setNewFileContent(buildDefaultDropInTemplate(fmt, snapshot.os.codename));
                      }}
                      className="rounded border border-zinc-700 bg-zinc-900 px-2 py-1 text-xs text-zinc-200"
                    >
                      <option value="sources">.sources</option>
                      <option value="list">.list</option>
                    </select>
                  </div>
                  <textarea
                    rows={5}
                    value={newFileContent}
                    onChange={(e) => setNewFileContent(e.target.value)}
                    spellCheck={false}
                    className="w-full rounded border border-zinc-700 bg-zinc-900 p-2 font-mono text-[11px] text-zinc-100 focus:border-sky-500 focus:outline-none"
                  />
                  <div className="flex justify-end gap-2">
                    <button
                      type="button"
                      onClick={() => setNewFileOpen(false)}
                      className="rounded border border-zinc-700 px-2.5 py-1 text-[11px] text-zinc-300 hover:bg-zinc-800"
                    >
                      取消
                    </button>
                    <button
                      type="button"
                      disabled={savingFile}
                      onClick={handleCreateDropIn}
                      className="rounded bg-sky-600 px-2.5 py-1 text-[11px] font-medium text-white hover:bg-sky-500 disabled:opacity-40"
                    >
                      创建并保存
                    </button>
                  </div>
                </div>
              )}

              <div className="space-y-1.5">
                {(snapshot?.files ?? []).map((f) => {
                  const selected = activeFile?.path === f.path;
                  const entries = f.entries ?? [];
                  const enabledCount = entries.filter((e) => e.enabled).length;
                  return (
                    <button
                      key={f.path}
                      type="button"
                      onClick={() => handleSelectFile(f)}
                      className={clsx(
                        "w-full rounded-lg border px-3 py-2 text-left transition-colors",
                        selected
                          ? "border-sky-500/50 bg-sky-500/10 text-zinc-100"
                          : "border-zinc-800/80 bg-zinc-950/60 text-zinc-300 hover:border-zinc-700 hover:bg-zinc-900"
                      )}
                    >
                      <div className="flex items-center justify-between gap-2">
                        <span className="truncate font-mono text-xs font-medium">{f.name}</span>
                        <div className="flex shrink-0 items-center gap-1">
                          <span
                            className={clsx(
                              "rounded px-1.5 py-0.5 text-[10px]",
                              f.format === "sources"
                                ? "bg-violet-500/15 text-violet-300"
                                : "bg-zinc-800 text-zinc-400"
                            )}
                          >
                            {f.format === "sources" ? "DEB822" : "LIST"}
                          </span>
                          <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-[10px] tabular-nums text-zinc-300">
                            {enabledCount}/{entries.length}
                          </span>
                        </div>
                      </div>
                      <div className="mt-1 truncate font-mono text-[10px] text-zinc-500">{f.path}</div>
                    </button>
                  );
                })}
              </div>
            </div>

            {/* Right file details / editor */}
            <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4 lg:col-span-8 space-y-3">
              {activeFile ? (
                <>
                  <div className="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 pb-3">
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-2">
                        <FileCode2 className="h-4 w-4 shrink-0 text-sky-400" />
                        <span className="truncate font-mono text-xs font-semibold text-zinc-100">
                          {activeFile.path}
                        </span>
                        {!activeFile.exists && (
                          <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-[10px] text-zinc-400">
                            尚未创建
                          </span>
                        )}
                        {dirty && (
                          <span className="rounded border border-amber-500/40 bg-amber-500/15 px-1.5 py-0.5 text-[10px] text-amber-300">
                            未保存修改
                          </span>
                        )}
                      </div>
                    </div>

                    <div className="flex flex-wrap items-center gap-2">
                      <div className="flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-xs">
                        <button
                          type="button"
                          onClick={() => setViewMode("structured")}
                          className={clsx(
                            "rounded-md px-2.5 py-1 transition-colors",
                            viewMode === "structured"
                              ? "bg-zinc-800 text-zinc-100"
                              : "text-zinc-400 hover:text-zinc-200"
                          )}
                        >
                          条目视图
                        </button>
                        <button
                          type="button"
                          onClick={() => setViewMode("editor")}
                          className={clsx(
                            "rounded-md px-2.5 py-1 transition-colors",
                            viewMode === "editor"
                              ? "bg-zinc-800 text-zinc-100"
                              : "text-zinc-400 hover:text-zinc-200"
                          )}
                        >
                          文本编辑
                        </button>
                      </div>

                      {!activeFile.is_main && activeFile.exists && (
                        confirmDeletePath === activeFile.path ? (
                          <div className="inline-flex items-center gap-1.5">
                            <button
                              type="button"
                              disabled={!isOnline || deletingFile}
                              onClick={() => void handleDeleteFile(activeFile.path)}
                              className="rounded-md bg-red-600 px-2.5 py-1 text-xs font-medium text-white hover:bg-red-500 disabled:opacity-40"
                            >
                              {deletingFile ? "删除中..." : "确认删除"}
                            </button>
                            <button
                              type="button"
                              onClick={() => setConfirmDeletePath(null)}
                              className="rounded-md border border-zinc-700 px-2 py-1 text-xs text-zinc-300 hover:bg-zinc-800"
                            >
                              取消
                            </button>
                          </div>
                        ) : (
                          <button
                            type="button"
                            disabled={!isOnline || busy}
                            onClick={() => setConfirmDeletePath(activeFile.path)}
                            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-red-500/30 bg-red-500/10 px-2.5 py-1 text-xs text-red-300 hover:bg-red-500/20 disabled:opacity-40"
                          >
                            <Trash2 className="h-3.5 w-3.5" />
                            删除文件
                          </button>
                        )
                      )}
                    </div>
                  </div>

                  {viewMode === "structured" ? (
                    (activeFile.entries?.length ?? 0) === 0 ? (
                      <div className="rounded-lg border border-dashed border-zinc-800 py-8 text-center text-xs text-zinc-500">
                        此文件暂无有效仓库条目（可切换至「文本编辑」查看或添加）
                      </div>
                    ) : (
                      <div className="overflow-x-auto rounded-lg border border-zinc-800/90">
                        <table className="w-full text-left text-xs">
                          <thead className="border-b border-zinc-800 bg-zinc-950/70 text-[11px] text-zinc-400">
                            <tr>
                              <th className="px-3 py-2 font-medium">状态</th>
                              <th className="px-3 py-2 font-medium">类型</th>
                              <th className="px-3 py-2 font-medium">镜像地址 (URI)</th>
                              <th className="px-3 py-2 font-medium">发行版 / Suites</th>
                              <th className="px-3 py-2 font-medium">组件 / Components</th>
                            </tr>
                          </thead>
                          <tbody className="divide-y divide-zinc-800/70">
                            {(activeFile.entries ?? []).map((entry, idx) => (
                              <tr
                                key={`${entry.line}-${idx}`}
                                className={clsx(
                                  "hover:bg-zinc-900/80",
                                  !entry.enabled && "opacity-55"
                                )}
                              >
                                <td className="px-3 py-2 whitespace-nowrap">
                                  {entry.enabled ? (
                                    <span className="inline-flex items-center gap-1 rounded border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-0.5 text-[10px] text-emerald-300">
                                      启用
                                    </span>
                                  ) : (
                                    <span className="inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-800 px-1.5 py-0.5 text-[10px] text-zinc-400">
                                      禁用
                                    </span>
                                  )}
                                </td>
                                <td className="px-3 py-2 font-mono text-[11px] text-sky-300 whitespace-nowrap">
                                  {(entry.types ?? []).join(" ")}
                                </td>
                                <td className="px-3 py-2 font-mono text-[11px] text-zinc-200 break-all">
                                  {(entry.uris ?? []).join(", ")}
                                  {entry.signed_by && (
                                    <div className="mt-0.5 text-[10px] text-zinc-500">
                                      signed-by: {entry.signed_by}
                                    </div>
                                  )}
                                </td>
                                <td className="px-3 py-2 font-mono text-[11px] text-zinc-300">
                                  {(entry.suites ?? []).join(" ")}
                                </td>
                                <td className="px-3 py-2 font-mono text-[11px] text-zinc-400">
                                  {entry.components?.join(" ") || "-"}
                                </td>
                              </tr>
                            ))}
                          </tbody>
                        </table>
                      </div>
                    )
                  ) : (
                    <div className="space-y-3">
                      <textarea
                        rows={14}
                        value={draftContent}
                        onChange={(e) => {
                          setDraftContent(e.target.value);
                          setServerDiags(null);
                        }}
                        spellCheck={false}
                        className="w-full rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-xs leading-relaxed text-zinc-100 focus:border-sky-500 focus:outline-none"
                      />

                      {serverDiags && serverDiags.length > 0 && (
                        <div className="space-y-1 rounded-lg border border-red-500/35 bg-red-500/10 p-2.5 text-xs text-red-200">
                          {serverDiags.map((d, i) => (
                            <div key={i} className="flex items-center gap-1.5">
                              <AlertCircle className="h-3.5 w-3.5 shrink-0 text-red-400" />
                              <span>
                                {d.line ? `第 ${d.line} 行：` : ""}
                                {d.message}
                              </span>
                            </div>
                          ))}
                        </div>
                      )}

                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <button
                          type="button"
                          disabled={!dirty || busy}
                          onClick={() => {
                            setDraftContent(activeFile.content);
                            setServerDiags(null);
                          }}
                          className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800 disabled:opacity-40"
                        >
                          <RotateCcw className="h-3.5 w-3.5" />
                          还原修改
                        </button>

                        <div className="flex flex-wrap items-center gap-2">
                          <button
                            type="button"
                            disabled={!isOnline || !dirty || busy}
                            onClick={() => void handleSaveFile(false)}
                            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/40 bg-sky-500/15 px-3 py-1.5 text-xs font-medium text-sky-200 hover:bg-sky-500/25 disabled:opacity-40"
                          >
                            <Save className="h-3.5 w-3.5" />
                            保存文件
                          </button>
                          <button
                            type="button"
                            disabled={!isOnline || (!dirty && !activeFile.exists) || busy}
                            onClick={() => void handleSaveFile(true)}
                            className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-40"
                          >
                            <CheckCircle2 className="h-3.5 w-3.5" />
                            {savingFile ? "保存中..." : "保存并运行 apt-get update"}
                          </button>
                        </div>
                      </div>
                    </div>
                  )}
                </>
              ) : (
                <div className="py-10 text-center text-xs text-zinc-500">
                  请选择左侧的 APT 配置文件
                </div>
              )}
            </div>
          </section>
        </>
      )}

      {/* Command Output Log */}
      {cmdLog && (
        <section className="rounded-xl border border-zinc-800/90 bg-zinc-950 p-4 space-y-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2 text-xs font-semibold">
              <Terminal className={clsx("h-4 w-4", cmdLog.ok ? "text-emerald-400" : "text-red-400")} />
              <span className={cmdLog.ok ? "text-emerald-300" : "text-red-300"}>{cmdLog.title}</span>
              {cmdLog.durationMs !== undefined && (
                <span className="rounded bg-zinc-900 px-1.5 py-0.5 font-mono text-[10px] text-zinc-400 tabular-nums">
                  {(cmdLog.durationMs / 1000).toFixed(1)}s
                </span>
              )}
            </div>
            <div className="flex items-center gap-2">
              <button
                type="button"
                onClick={async () => {
                  const ok = await copyTextToClipboard(cmdLog.text);
                  if (ok) toast.success("已复制命令输出");
                }}
                className="inline-flex items-center gap-1 rounded border border-zinc-800 px-2 py-1 text-[11px] text-zinc-400 hover:text-zinc-200"
              >
                <Copy className="h-3 w-3" />
                复制
              </button>
              <button
                type="button"
                onClick={() => setCmdLog(null)}
                className="rounded p-1 text-zinc-500 hover:text-zinc-200"
                title="关闭日志"
              >
                <X className="h-3.5 w-3.5" />
              </button>
            </div>
          </div>
          <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-words rounded-lg border border-zinc-800/80 bg-black/50 p-3 font-mono text-[11px] leading-relaxed text-zinc-300">
            {cmdLog.text || "(无输出)"}
          </pre>
        </section>
      )}
    </div>
  );
}
