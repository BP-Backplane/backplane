import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  AlertCircle,
  AlertTriangle,
  CheckCircle2,
  Eye,
  FileCode2,
  Plus,
  RotateCcw,
  Save,
  Search,
  ShieldCheck,
  Trash2,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type { NodeRecord } from "../types/backplane";
import {
  SYSTEMD_DIRECTIVES,
  findDirectiveSpec,
  lintSystemdUnit,
  parseSystemdUnitText,
  removeDirectiveAtLine,
  updateDirectiveAtLine,
  upsertDirective,
  type SystemdSection,
  type UnitDiagnostic,
} from "../utils/systemdSchema";

interface UnitFileData {
  unit: string;
  mode: "direct" | "dropin";
  target_path: string;
  content: string;
  base_path?: string;
  base_content?: string;
  dropin_paths?: string[];
  exists: boolean;
}

interface SystemdUnitEditorModalProps {
  node: NodeRecord;
  unit: string;
  /** 节点当前连通状态：离线时禁用远程保存/重启/实机校验并给出提示 */
  isOnline: boolean;
  onClose: () => void;
  onSaved: () => void;
}

function renderHighlightedLine(line: string): React.ReactNode {
  if (line === "") return "\u00a0";
  const trimmed = line.trim();
  if (trimmed.startsWith("#") || trimmed.startsWith(";")) {
    return <span className="italic text-zinc-500">{line}</span>;
  }
  if (trimmed.startsWith("[") && trimmed.endsWith("]")) {
    return <span className="font-semibold text-violet-300">{line}</span>;
  }
  const eqIdx = line.indexOf("=");
  if (eqIdx > 0) {
    const rawKey = line.slice(0, eqIdx);
    const keyTrimmed = rawKey.trim();
    const spec = findDirectiveSpec(keyTrimmed);
    const restVal = line.slice(eqIdx + 1);
    return (
      <>
        <span className={spec ? "text-cyan-300" : "text-amber-300"}>{rawKey}</span>
        <span className="text-zinc-500">=</span>
        <span className={renderValueTone(restVal, spec?.kind)}>{restVal}</span>
      </>
    );
  }
  return <span className="text-red-300 underline decoration-red-500/60">{line}</span>;
}

function renderValueTone(val: string, kind?: string): string {
  const t = val.trim();
  if (!t) return "text-zinc-500";
  if (kind === "bool" || /^(yes|no|true|false)$/i.test(t)) return "text-emerald-300";
  if (kind === "enum") return "text-amber-200";
  if (t.startsWith("/") || /^[-@+!]+\//.test(t)) return "text-sky-300";
  return "text-zinc-200";
}

export function SystemdUnitEditorModal({
  node,
  unit,
  isOnline,
  onClose,
  onSaved,
}: SystemdUnitEditorModalProps) {
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [unitInfo, setUnitInfo] = useState<UnitFileData | null>(null);
  const [content, setContent] = useState("");
  const [showBaseRef, setShowBaseRef] = useState(false);

  // Left visual panel state
  const [tagSection, setTagSection] = useState<SystemdSection>("Service");
  const [tagSearch, setTagSearch] = useState("");

  // Verification & save state
  const [verifying, setVerifying] = useState(false);
  const [saving, setSaving] = useState(false);
  const [serverDiags, setServerDiags] = useState<UnitDiagnostic[] | null>(null);
  // 保存冲突确认：远端内容被外部修改时提示并要求确认，避免静默覆盖
  const [conflictOpen, setConflictOpen] = useState(false);
  const [pendingSave, setPendingSave] = useState(false);
  const [conflictRemoteContent, setConflictRemoteContent] = useState<string | null>(null);

  // 同步锁：防止同一次事件循环内多次点击触发重复提交（状态更新前按钮尚未禁用）。
  const saveBusyRef = useRef(false);
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const preRef = useRef<HTMLPreElement | null>(null);
  const gutterRef = useRef<HTMLDivElement | null>(null);

  const loadUnitFile = useCallback(async () => {
    setLoading(true);
    setLoadError(null);
    setServerDiags(null);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ action: "service_unit_read", params: { unit } }),
      });
      const data = await resp.json();
      if (!resp.ok || !data.ok) {
        setLoadError(data.error || `读取服务文件失败 (HTTP ${resp.status})`);
        return;
      }
      const info = data.data?.unit_file as UnitFileData | undefined;
      if (!info) {
        setLoadError("返回单元信息为空");
        return;
      }
      setUnitInfo(info);
      setContent(info.content);
    } catch (err) {
      setLoadError(`加载单元文件异常: ${String(err)}`);
    } finally {
      setLoading(false);
    }
  }, [node.id, unit]);

  useEffect(() => {
    void loadUnitFile();
  }, [loadUnitFile]);

  const mode = unitInfo?.mode ?? "direct";
  const dirty = unitInfo !== null && content !== unitInfo.content;

  const localDiags = useMemo(() => lintSystemdUnit(content, mode), [content, mode]);
  const allDiags = useMemo(() => {
    const merged: UnitDiagnostic[] = [...localDiags];
    if (serverDiags) {
      for (const sd of serverDiags) {
        merged.push({ ...sd, source: "systemd-analyze" });
      }
    }
    return merged;
  }, [localDiags, serverDiags]);

  const diagByLine = useMemo(() => {
    const m = new Map<number, "error" | "warning">();
    for (const d of allDiags) {
      if (!d.line) continue;
      const prev = m.get(d.line);
      if (prev !== "error") m.set(d.line, d.severity);
    }
    return m;
  }, [allDiags]);

  const errorCount = allDiags.filter((d) => d.severity === "error").length;
  const parsedEntries = useMemo(() => parseSystemdUnitText(content), [content]);
  const configuredKeys = useMemo(() => new Set(parsedEntries.map((e) => `${e.section}.${e.key}`)), [parsedEntries]);

  const lines = useMemo(() => content.replace(/\r\n/g, "\n").split("\n"), [content]);

  const jumpToLine = (lineNum: number) => {
    const ta = textareaRef.current;
    if (!ta) return;
    const arr = content.replace(/\r\n/g, "\n").split("\n");
    const targetIdx = Math.max(0, Math.min(arr.length - 1, lineNum - 1));
    let startOffset = 0;
    for (let i = 0; i < targetIdx; i++) {
      startOffset += arr[i].length + 1;
    }
    const endOffset = startOffset + arr[targetIdx].length;
    ta.focus();
    ta.setSelectionRange(startOffset, endOffset);
    ta.scrollTop = Math.max(0, targetIdx * 24 - 72);
    if (preRef.current) preRef.current.scrollTop = ta.scrollTop;
    if (gutterRef.current) gutterRef.current.scrollTop = ta.scrollTop;
  };

  const handleInsertTag = (spec: (typeof SYSTEMD_DIRECTIVES)[number]) => {
    const res = upsertDirective(content, spec.section, spec.key, spec.defaultVal, Boolean(spec.multi));
    setContent(res.text);
    setServerDiags(null);
    window.setTimeout(() => jumpToLine(res.line), 20);
  };

  const handleAppendToken = (lineNum: number, key: string, currentVal: string, token: string) => {
    const tokens = currentVal.split(/\s+/).filter(Boolean);
    if (tokens.includes(token)) return;
    const nextVal = [...tokens, token].join(" ");
    setContent(updateDirectiveAtLine(content, lineNum, key, nextVal));
    setServerDiags(null);
  };

  const runServerVerify = async () => {
    setVerifying(true);
    try {
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "service_unit_verify",
          params: { unit, content },
        }),
      });
      const data = await resp.json();
      if (!resp.ok || !data.ok) {
        toast.error(data.error || "实机校验调用失败");
        return;
      }
      const diags = Array.isArray(data.data?.diagnostics)
        ? (data.data.diagnostics as UnitDiagnostic[])
        : [];
      setServerDiags(diags);
      if (diags.length === 0) {
        toast.success("systemd-analyze verify 校验通过，无错误");
      } else {
        toast.warning(`systemd-analyze 返回 ${diags.length} 条诊断信息`);
      }
    } catch (err) {
      toast.error(`实机校验异常: ${String(err)}`);
    } finally {
      setVerifying(false);
    }
  };

  const fetchRemoteContent = async (): Promise<string> => {
    const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action: "service_unit_read", params: { unit } }),
    });
    const data = await resp.json();
    if (!resp.ok || !data.ok) {
      throw new Error(data.error || `读取远端单元文件失败 (HTTP ${resp.status})`);
    }
    return data.data?.unit_file?.content ?? "";
  };

  const doSave = async (restart: boolean, baselineContent?: string) => {
    const isCore = unit === "bp-agent.service" || unit === "backplaned.service";
    if (restart && isCore) {
      toast.info(`已保存后将触发 ${unit} 重启，节点连接将短暂恢复`);
    }
    setSaving(true);
    try {
      // 草稿在 saving 期间被冻结（textarea readOnly），基线即打开编辑器时的内容（或冲突确认时观测到的最新远端内容）。
      const expectedSha256 = sha256Hex(baselineContent ?? unitInfo?.content ?? "");
      const resp = await fetch(`/api/v1/nodes/${node.id}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "service_unit_save",
          params: { unit, content, restart, expected_sha256: expectedSha256 },
        }),
      });
      const data = await resp.json();
      if (!resp.ok || !data.ok) {
        const diags = Array.isArray(data.data?.diagnostics)
          ? (data.data.diagnostics as UnitDiagnostic[])
          : null;
        if (diags) setServerDiags(diags);
        toast.error(data.error || "保存服务配置失败");
        return;
      }
      toast.success(data.output || "保存成功");
      onSaved();
      onClose();
    } catch (err) {
      toast.error(`保存异常: ${String(err)}`);
    } finally {
      setSaving(false);
    }
  };

  const handleSave = async (restart: boolean) => {
    if (saveBusyRef.current) return;
    if (!isOnline) {
      toast.error("主机当前离线，保存配置不可用");
      return;
    }
    // 锁定 submitting 状态从最开头开始（含冲突检测的远端读取），防止双提交。
    saveBusyRef.current = true;
    setSaving(true);
    try {
      // 冲突检测：拉取远端当前生效内容与打开编辑器时加载的基线比对；
      // 外部修改过则提示并要求确认，不静默覆盖。
      let remoteContent: string;
      try {
        remoteContent = await fetchRemoteContent();
      } catch (err) {
        toast.error(`保存前读取远端配置失败: ${String(err)}`);
        return;
      }
      if (unitInfo && remoteContent !== unitInfo.content) {
        setPendingSave(restart);
        setConflictRemoteContent(remoteContent);
        setConflictOpen(true);
        return;
      }
      await doSave(restart);
    } finally {
      saveBusyRef.current = false;
      setSaving(false);
    }
  };

  const filteredTags = useMemo(() => {
    const kw = tagSearch.trim().toLowerCase();
    return SYSTEMD_DIRECTIVES.filter((d) => {
      if (!kw && d.section !== tagSection) return false;
      if (!kw) return true;
      return d.key.toLowerCase().includes(kw) || d.label.toLowerCase().includes(kw);
    });
  }, [tagSection, tagSearch]);

  const syncScroll = () => {
    const ta = textareaRef.current;
    if (!ta) return;
    if (preRef.current) {
      preRef.current.scrollTop = ta.scrollTop;
      preRef.current.scrollLeft = ta.scrollLeft;
    }
    if (gutterRef.current) {
      gutterRef.current.scrollTop = ta.scrollTop;
    }
  };

  const titleId = useId();

  // Escape 关闭弹窗；保存进行中时忽略，避免请求返回后状态错乱。
  useEffect(() => {
    if (saving) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [saving, onClose]);

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-3 backdrop-blur-xs sm:p-5">
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        className="flex max-h-[92vh] w-full max-w-6xl flex-col overflow-hidden rounded-xl border border-zinc-700/90 bg-zinc-900 shadow-2xl"
      >
        {/* Header */}
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-zinc-800 px-4 py-3">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <FileCode2 className="h-4 w-4 text-sky-400" />
              <h3 id={titleId} className="font-mono text-sm font-semibold text-zinc-100">{unit}</h3>
              {unitInfo && (
                <span
                  className={clsx(
                    "rounded border px-1.5 py-0.5 text-[13px]",
                    unitInfo.mode === "dropin"
                      ? "border-amber-500/40 bg-amber-500/15 text-amber-300"
                      : "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
                  )}
                >
                  {unitInfo.mode === "dropin" ? "Drop-in 覆盖" : "直接编辑"}
                </span>
              )}
              {dirty && (
                <span className="rounded border border-sky-500/40 bg-sky-500/15 px-1.5 py-0.5 text-xs text-sky-300">
                  未保存修改
                </span>
              )}
            </div>
            {unitInfo && (
              <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-0.5 font-mono text-[13px] text-zinc-400">
                <span>目标路径：{unitInfo.target_path}</span>
                {unitInfo.base_path && (
                  <button
                    type="button"
                    onClick={() => setShowBaseRef((v) => !v)}
                    className="inline-flex items-center gap-1 text-sky-400 hover:text-sky-300"
                  >
                    <Eye className="h-3 w-3" />
                    {showBaseRef ? "隐藏系统原文件参考" : `查看原文件 (${unitInfo.base_path})`}
                  </button>
                )}
              </div>
            )}
          </div>

          <button
            type="button"
            onClick={onClose}
            className="rounded-lg border border-zinc-800 bg-zinc-950 p-1.5 text-zinc-400 hover:text-zinc-200"
            aria-label="关闭"
            title="关闭编辑器"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Body */}
        {loading ? (
          <div className="py-20 text-center text-xs text-zinc-400">正在从主机读取 systemd 服务文件...</div>
        ) : loadError ? (
          <div className="p-6 text-center text-xs text-red-300">{loadError}</div>
        ) : (
          <div className="grid min-h-0 flex-1 overflow-hidden lg:grid-cols-12">
            {/* Left: Visual Parameters & Clickable Tag Library */}
            <div className="flex min-h-0 flex-col border-b border-zinc-800 lg:col-span-5 lg:border-b-0 lg:border-r">
              {/* Base reference preview when toggled in drop-in mode */}
              {showBaseRef && unitInfo?.base_content && (
                <div className="max-h-44 overflow-auto border-b border-zinc-800 bg-zinc-950/90 p-3">
                  <div className="mb-1 text-[13px] font-medium text-amber-300">
                    系统原文件只读参考（{unitInfo.base_path}）
                  </div>
                  <pre className="font-mono text-[13px] leading-5 text-zinc-400 whitespace-pre">
                    {unitInfo.base_content}
                  </pre>
                </div>
              )}

              {/* Configured parameters visual form */}
              <div className="flex-1 overflow-y-auto p-3.5 space-y-3">
                <div>
                  <div className="mb-2 flex items-center justify-between text-xs font-semibold text-zinc-200">
                    <span>已配置参数可视化编辑（与右侧实时同步）</span>
                    <span className="font-normal text-[13px] text-zinc-500">
                      {parsedEntries.length} 项
                    </span>
                  </div>
                  {parsedEntries.length === 0 ? (
                    <div className="rounded-lg border border-dashed border-zinc-800 bg-zinc-950/60 py-5 text-center text-[13px] text-zinc-500">
                      当前文件暂无指令，点击下方常用 Tag 快速加入
                    </div>
                  ) : (
                    <div className="space-y-2">
                      {parsedEntries.map((entry) => {
                        const spec = findDirectiveSpec(entry.key, entry.section);
                        const isCoreExec =
                          mode === "direct" &&
                          (unit === "bp-agent.service" || unit === "backplaned.service") &&
                          entry.key === "ExecStart";

                        return (
                          <div
                            key={`${entry.line}-${entry.key}`}
                            className="rounded-lg border border-zinc-800/90 bg-zinc-950/80 p-2"
                          >
                            <div className="mb-1 flex items-center justify-between gap-2">
                              <button
                                type="button"
                                onClick={() => jumpToLine(entry.line)}
                                className="flex min-w-0 items-center gap-1.5 text-left"
                                title={`定位到第 ${entry.line} 行`}
                              >
                                <span className="rounded bg-violet-500/15 px-1 text-xs text-violet-300">
                                  {entry.section || "?"}
                                </span>
                                <span className="truncate font-mono text-[13px] font-medium text-cyan-300">
                                  {entry.key}
                                </span>
                                {spec && (
                                  <span className="truncate text-xs text-zinc-500">
                                    {spec.label}
                                  </span>
                                )}
                              </button>
                              <button
                                type="button"
                                disabled={isCoreExec}
                                onClick={() => {
                                  setContent(removeDirectiveAtLine(content, entry.line));
                                  setServerDiags(null);
                                }}
                                title={isCoreExec ? "禁止删除核心服务 ExecStart" : "移除该行"}
                                className="rounded p-0.5 text-zinc-500 hover:bg-zinc-800 hover:text-red-300 disabled:opacity-30"
                              >
                                <Trash2 className="h-3 w-3" />
                              </button>
                            </div>

                            {spec?.kind === "enum" && spec.options ? (
                              <select
                                value={spec.options.includes(entry.value) ? entry.value : "__custom__"}
                                onChange={(e) => {
                                  if (e.target.value === "__custom__") return;
                                  setContent(
                                    updateDirectiveAtLine(content, entry.line, entry.key, e.target.value)
                                  );
                                  setServerDiags(null);
                                }}
                                className="w-full rounded border border-zinc-800 bg-zinc-900 px-2 py-1 font-mono text-xs text-amber-200 focus:border-blue-500 focus:outline-none"
                              >
                                {spec.options.map((opt) => (
                                  <option key={opt} value={opt}>
                                    {opt}
                                  </option>
                                ))}
                                {!spec.options.includes(entry.value) && (
                                  <option value="__custom__">自定义: {entry.value}</option>
                                )}
                              </select>
                            ) : spec?.kind === "bool" ? (
                              <div className="inline-flex rounded border border-zinc-800 bg-zinc-900 p-0.5">
                                {["yes", "no"].map((b) => (
                                  <button
                                    key={b}
                                    type="button"
                                    onClick={() => {
                                      setContent(updateDirectiveAtLine(content, entry.line, entry.key, b));
                                      setServerDiags(null);
                                    }}
                                    className={clsx(
                                      "rounded px-2.5 py-0.5 font-mono text-[13px]",
                                      entry.value.toLowerCase() === b
                                        ? "bg-emerald-500/20 text-emerald-300"
                                        : "text-zinc-400 hover:text-zinc-200"
                                    )}
                                  >
                                    {b}
                                  </button>
                                ))}
                              </div>
                            ) : (
                              <div className="space-y-1">
                                <input
                                  type="text"
                                  value={entry.value}
                                  onChange={(e) => {
                                    setContent(
                                      updateDirectiveAtLine(
                                        content,
                                        entry.line,
                                        entry.key,
                                        e.target.value
                                      )
                                    );
                                    setServerDiags(null);
                                  }}
                                  className="w-full rounded border border-zinc-800 bg-zinc-900 px-2 py-1 font-mono text-xs text-zinc-100 focus:border-blue-500 focus:outline-none"
                                />
                                {spec?.options && spec.options.length > 0 && (
                                  <div className="flex flex-wrap gap-1">
                                    {spec.options.map((opt) => (
                                      <button
                                        key={opt}
                                        type="button"
                                        onClick={() => {
                                          if (spec.kind === "tokens") {
                                            handleAppendToken(entry.line, entry.key, entry.value, opt);
                                          } else {
                                            setContent(
                                              updateDirectiveAtLine(
                                                content,
                                                entry.line,
                                                entry.key,
                                                opt
                                              )
                                            );
                                            setServerDiags(null);
                                          }
                                        }}
                                        className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 font-mono text-xs text-zinc-400 hover:border-zinc-700 hover:text-zinc-200"
                                      >
                                        {spec.kind === "tokens" ? `+ ${opt}` : opt}
                                      </button>
                                    ))}
                                  </div>
                                )}
                              </div>
                            )}
                          </div>
                        );
                      })}
                    </div>
                  )}
                </div>

                {/* Clickable Tag Palette */}
                <div className="border-t border-zinc-800/90 pt-3">
                  <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
                    <span className="text-xs font-semibold text-zinc-200">
                      常用指令 Tag（点击自动加入）
                    </span>
                    <div className="relative">
                      <Search className="pointer-events-none absolute left-2 top-1/2 h-3 w-3 -translate-y-1/2 text-zinc-500" />
                      <input
                        type="text"
                        value={tagSearch}
                        onChange={(e) => setTagSearch(e.target.value)}
                        placeholder="过滤指令..."
                        className="w-32 rounded border border-zinc-800 bg-zinc-950 py-0.5 pl-6 pr-2 text-[13px] text-zinc-200 focus:border-blue-500 focus:outline-none"
                      />
                    </div>
                  </div>

                  {!tagSearch && (
                    <div className="mb-2 flex items-center gap-1">
                      {(["Unit", "Service", "Install"] as const).map((sec) => (
                        <button
                          key={sec}
                          type="button"
                          onClick={() => setTagSection(sec)}
                          className={clsx(
                            "rounded border px-2 py-0.5 font-mono text-[13px]",
                            tagSection === sec
                              ? "border-violet-500/50 bg-violet-500/20 text-violet-200"
                              : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
                          )}
                        >
                          [{sec}]
                        </button>
                      ))}
                    </div>
                  )}

                  <div className="flex flex-wrap gap-1.5">
                    {filteredTags.map((spec) => {
                      const exists = configuredKeys.has(`${spec.section}.${spec.key}`);
                      return (
                        <button
                          key={`${spec.section}.${spec.key}`}
                          type="button"
                          onClick={() => handleInsertTag(spec)}
                          title={`${spec.section}.${spec.key}=${spec.defaultVal}`}
                          className={clsx(
                            "bp-btn inline-flex items-center gap-1 rounded-md border px-2 py-1 text-[13px] transition-colors",
                            exists && !spec.multi
                              ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-300"
                              : "border-zinc-800 bg-zinc-950 text-zinc-300 hover:border-sky-500/50 hover:text-sky-200"
                          )}
                        >
                          <Plus className="h-3 w-3 shrink-0" />
                          <span className="font-mono">{spec.key}</span>
                          <span className="text-xs text-zinc-500">{spec.label}</span>
                        </button>
                      );
                    })}
                  </div>
                </div>
              </div>
            </div>

            {/* Right: Highlighted Editor + Diagnostics */}
            <div className="flex min-h-0 flex-col lg:col-span-7">
              <div className="relative flex min-h-[300px] flex-1 overflow-hidden bg-zinc-950">
                {/* Line numbers gutter */}
                <div
                  ref={gutterRef}
                  aria-hidden="true"
                  className="w-11 shrink-0 overflow-hidden border-r border-zinc-800/80 bg-zinc-900/50 py-2.5 pr-2 text-right font-mono text-xs leading-6 text-zinc-500 select-none"
                >
                  {lines.map((_, i) => {
                    const sev = diagByLine.get(i + 1);
                    return (
                      <div
                        key={i}
                        className={clsx(
                          sev === "error" && "font-semibold text-red-400",
                          sev === "warning" && "font-semibold text-amber-400"
                        )}
                      >
                        {i + 1}
                      </div>
                    );
                  })}
                </div>

                {/* Highlight overlay + native transparent textarea */}
                <div className="relative min-w-0 flex-1 overflow-hidden">
                  <pre
                    ref={preRef}
                    aria-hidden="true"
                    className="pointer-events-none absolute inset-0 overflow-hidden px-3 py-2.5 font-mono text-xs leading-6 whitespace-pre"
                  >
                    {lines.map((line, i) => {
                      const sev = diagByLine.get(i + 1);
                      return (
                        <div
                          key={i}
                          className={clsx(
                            sev === "error" && "bg-red-500/15",
                            sev === "warning" && "bg-amber-500/10"
                          )}
                        >
                          {renderHighlightedLine(line)}
                        </div>
                      );
                    })}
                  </pre>

                  <textarea
                    ref={textareaRef}
                    value={content}
                    wrap="off"
                    spellCheck={false}
                    readOnly={saving}
                    onScroll={syncScroll}
                    onChange={(e) => {
                      setContent(e.target.value);
                      setServerDiags(null);
                    }}
                    className="relative h-full w-full resize-none overflow-auto bg-transparent px-3 py-2.5 font-mono text-xs leading-6 text-transparent caret-zinc-100 selection:bg-blue-500/35 focus:outline-none whitespace-pre"
                  />
                </div>
              </div>

              {/* Diagnostics panel */}
              <div className="max-h-36 overflow-y-auto border-t border-zinc-800 bg-zinc-900/80 px-3.5 py-2">
                <div className="mb-1 flex items-center justify-between text-[13px]">
                  <span className="font-medium text-zinc-300">
                    实时语法与配置检错（{allDiags.length === 0 ? "无问题" : `${errorCount} 错误 / ${allDiags.length - errorCount} 警告`}）
                  </span>
                  <button
                    type="button"
                    disabled={verifying || !isOnline}
                    onClick={() => void runServerVerify()}
                    className="bp-btn inline-flex items-center gap-1 rounded border border-sky-500/40 bg-sky-500/10 px-2 py-0.5 text-[13px] text-sky-300 hover:bg-sky-500/20 disabled:opacity-40"
                  >
                    <ShieldCheck className="h-3 w-3" />
                    <span>{verifying ? "校验中..." : "实机校验 (systemd-analyze)"}</span>
                  </button>
                </div>

                {allDiags.length === 0 ? (
                  <div className="flex items-center gap-1.5 text-[13px] text-emerald-400">
                    <CheckCircle2 className="h-3.5 w-3.5" />
                    <span>静态规则校验通过{serverDiags !== null ? " · systemd-analyze 实机校验通过" : ""}</span>
                  </div>
                ) : (
                  <div className="space-y-1">
                    {allDiags.map((d, i) => (
                      <button
                        key={i}
                        type="button"
                        onClick={() => d.line && jumpToLine(d.line)}
                        className={clsx(
                          "flex w-full items-start gap-1.5 rounded px-1.5 py-0.5 text-left text-[13px] hover:bg-zinc-800/70",
                          d.severity === "error" ? "text-red-300" : "text-amber-300"
                        )}
                      >
                        {d.severity === "error" ? (
                          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                        ) : (
                          <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                        )}
                        <span className="font-mono">
                          {d.line ? `第 ${d.line} 行` : "全局"}
                          {d.source === "systemd-analyze" ? " [systemd-analyze]" : ""}:
                        </span>
                        <span className="flex-1">{d.message}</span>
                      </button>
                    ))}
                  </div>
                )}
              </div>
            </div>
          </div>
        )}

        {/* Footer */}
        {conflictOpen && (
          <div className="border-t border-amber-500/40 bg-amber-500/10 px-4 py-2.5 text-xs">
            <div className="flex items-center gap-1.5 font-medium text-amber-300">
              <AlertTriangle className="h-3.5 w-3.5" />
              远端单元文件已被外部修改，与打开编辑器时加载的内容不一致；继续保存将用当前草稿覆盖远端内容。
            </div>
            <div className="mt-2 flex items-center gap-2">
              <button
                type="button"
                disabled={!isOnline || saving}
                onClick={() => {
                  if (!isOnline || saveBusyRef.current) return;
                  saveBusyRef.current = true;
                  setConflictOpen(false);
                  void doSave(pendingSave, conflictRemoteContent ?? undefined).finally(() => {
                    saveBusyRef.current = false;
                  });
                }}
                className="bp-btn rounded-lg border border-amber-500/50 bg-amber-500/20 px-3 py-1.5 font-medium text-amber-200 hover:bg-amber-500/30 disabled:opacity-40"
              >
                仍要覆盖
              </button>
              <button
                type="button"
                disabled={!isOnline}
                onClick={() => setConflictOpen(false)}
                className="bp-btn rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-zinc-300 hover:border-zinc-600 disabled:opacity-40"
              >
                取消保存
              </button>
            </div>
          </div>
        )}
        <div className="flex flex-wrap items-center justify-between gap-2 border-t border-zinc-800 bg-zinc-900/95 px-4 py-2.5 text-xs">
          <div className="text-[13px] text-zinc-500">
            {isOnline
              ? "保存时自动备份 `.bak`，执行远程 `systemd-analyze verify` 与 `systemctl daemon-reload`"
              : "主机当前离线，远程保存 / 保存并重启 / 实机校验均不可用"}
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              disabled={!dirty || saving}
              onClick={() => {
                if (unitInfo) {
                  setContent(unitInfo.content);
                  setServerDiags(null);
                }
              }}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-zinc-300 hover:border-zinc-600 disabled:opacity-40"
            >
              <RotateCcw className="h-3.5 w-3.5" />
              还原修改
            </button>
            <button
              type="button"
              onClick={onClose}
              className="bp-btn rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-zinc-300 hover:border-zinc-600"
            >
              取消
            </button>
            <button
              type="button"
              disabled={loading || Boolean(loadError) || saving || errorCount > 0 || !isOnline}
              onClick={() => void handleSave(false)}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-blue-500/50 bg-blue-500/20 px-3 py-1.5 font-medium text-blue-200 hover:bg-blue-500/30 disabled:opacity-40"
            >
              <Save className="h-3.5 w-3.5" />
              <span>{saving ? "保存中..." : "保存配置"}</span>
            </button>
            <button
              type="button"
              disabled={loading || Boolean(loadError) || saving || errorCount > 0 || !isOnline}
              onClick={() => void handleSave(true)}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-emerald-500/50 bg-emerald-500/20 px-3 py-1.5 font-medium text-emerald-200 hover:bg-emerald-500/30 disabled:opacity-40"
            >
              <Save className="h-3.5 w-3.5" />
              <span>{saving ? "执行中..." : "保存并重启服务"}</span>
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}

// --- file-based SHA-256 (pure TS, no dependencies) ---

const SHA256_K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

function sha256Bytes(data: Uint8Array): Uint8Array {
  const h = new Uint32Array([
    0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
    0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
  ]);
  const withOne = new Uint8Array((((data.length + 8) >> 6) + 1) << 6);
  withOne.set(data);
  withOne[data.length] = 0x80;
  const bitLen = data.length * 8;
  const dv = new DataView(withOne.buffer);
  dv.setUint32(withOne.length - 4, bitLen >>> 0);
  dv.setUint32(withOne.length - 8, Math.floor(bitLen / 2 ** 32));
  const w = new Uint32Array(64);
  for (let off = 0; off < withOne.length; off += 64) {
    for (let i = 0; i < 16; i++) w[i] = dv.getUint32(off + i * 4);
    for (let i = 16; i < 64; i++) {
      const s0 = ((w[i - 15] >>> 7) | (w[i - 15] << 25)) ^ ((w[i - 15] >>> 18) | (w[i - 15] << 14)) ^ (w[i - 15] >>> 3);
      const s1 = ((w[i - 2] >>> 17) | (w[i - 2] << 15)) ^ ((w[i - 2] >>> 19) | (w[i - 2] << 13)) ^ (w[i - 2] >>> 10);
      w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
    }
    let A = h[0], B = h[1], C = h[2], D = h[3], E = h[4], F = h[5], G = h[6], H = h[7];
    for (let i = 0; i < 64; i++) {
      const S1 = ((E >>> 6) | (E << 26)) ^ ((E >>> 11) | (E << 21)) ^ ((E >>> 25) | (E << 7));
      const ch = (E & F) ^ (~E & G);
      const t1 = (H + S1 + ch + SHA256_K[i] + w[i]) >>> 0;
      const S0 = ((A >>> 2) | (A << 30)) ^ ((A >>> 13) | (A << 19)) ^ ((A >>> 22) | (A << 10));
      const maj = (A & B) ^ (A & C) ^ (B & C);
      const t2 = (S0 + maj) >>> 0;
      H = G; G = F; F = E; E = (D + t1) >>> 0; D = C; C = B; B = A; A = (t1 + t2) >>> 0;
    }
    h[0] = (h[0] + A) >>> 0; h[1] = (h[1] + B) >>> 0; h[2] = (h[2] + C) >>> 0; h[3] = (h[3] + D) >>> 0;
    h[4] = (h[4] + E) >>> 0; h[5] = (h[5] + F) >>> 0; h[6] = (h[6] + G) >>> 0; h[7] = (h[7] + H) >>> 0;
  }
  const out = new Uint8Array(32);
  const odv = new DataView(out.buffer);
  for (let i = 0; i < 8; i++) odv.setUint32(i * 4, h[i]);
  return out;
}

function sha256Hex(s: string): string {
  return Array.from(sha256Bytes(new TextEncoder().encode(s)), (b) =>
    b.toString(16).padStart(2, "0")
  ).join("");
}
