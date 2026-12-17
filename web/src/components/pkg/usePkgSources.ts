import { useCallback, useEffect, useMemo, useState } from "react";
import { toast } from "sonner";
import type {
  NodeRecord,
  PkgDiagnostic,
  PkgMirrorPlan,
  PkgSourceFile,
  PkgSourcesSnapshot,
} from "../../types/backplane";
import { computeHasPendingMirrorChange, detectActiveMirrorBaseline } from "./mirrorHelpers";
import { findDropInCollision, resolveNewDropInPath } from "./dropIn";
import { formatManagerBadge } from "./formatters";
import type { CommandLogState } from "./types";

/** POST a pkg_* command to the node agent and unwrap the standard response envelope. */
// eslint-disable-next-line @typescript-eslint/no-explicit-any
async function sendPkgCommand(
  nodeId: string,
  action: string,
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  params?: Record<string, any>
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
): Promise<{ ok: boolean; status: number; data: any }> {
  const resp = await fetch(`/api/v1/nodes/${nodeId}/command`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ action, params }),
  });
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const data: any = await resp.json();
  return { ok: Boolean(resp.ok && data.ok), status: resp.status, data };
}

// eslint-disable-next-line @typescript-eslint/no-explicit-any
function cmdOut(data: any): string {
  return (data.data?.command_output as string | undefined) ?? "";
}

// eslint-disable-next-line @typescript-eslint/no-explicit-any
function nextSnapshot(data: any): PkgSourcesSnapshot | undefined {
  return data.data?.snapshot as PkgSourcesSnapshot | undefined;
}

/**
 * Controller hook for the PkgSources tab: owns all snapshot/mirror/editor
 * state, the pkg_* command handlers, and derived values. The view component
 * only renders.
 */
export function usePkgSources(node: NodeRecord) {
  const [snapshot, setSnapshot] = useState<PkgSourcesSnapshot | null>(null);
  const [selectedManager, setSelectedManager] = useState<string>("");
  const [loading, setLoading] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  // Mirror switcher state
  const [selectedPreset, setSelectedPreset] = useState("");
  const [baselinePreset, setBaselinePreset] = useState("");
  const [customBaseUrl, setCustomBaseUrl] = useState("");
  const [protocol, setProtocol] = useState<"https" | "http">("https");
  const [baselineProtocol, setBaselineProtocol] = useState<"https" | "http">("https");
  const [includeSecurity, setIncludeSecurity] = useState(true);
  const [includeDebSrc, setIncludeDebSrc] = useState(false);
  const [disableEnterprise, setDisableEnterprise] = useState(true);
  const [switchMode, setSwitchMode] = useState<"rewrite" | "template">("rewrite");
  const [rollbackOnError, setRollbackOnError] = useState(true);
  const [previewPlan, setPreviewPlan] = useState<PkgMirrorPlan | null>(null);
  const [previewing, setPreviewing] = useState(false);
  const [applying, setApplying] = useState(false);

  // File manager & editor state
  const [selectedPath, setSelectedPath] = useState<string>("");
  const [viewMode, setViewMode] = useState<"structured" | "editor">("structured");
  const [draftContent, setDraftContent] = useState("");
  const [savingFile, setSavingFile] = useState(false);
  const [confirmDeletePath, setConfirmDeletePath] = useState<string | null>(null);
  const [deletingFile, setDeletingFile] = useState(false);
  const [serverDiags, setServerDiags] = useState<PkgDiagnostic[] | null>(null);

  // New drop-in modal/panel
  const [newFileOpen, setNewFileOpen] = useState(false);
  const [newFileName, setNewFileName] = useState("");
  const [newFileFormat, setNewFileFormat] = useState<string>("sources");
  const [newFileContent, setNewFileContent] = useState("");

  // Index refresh command & log output
  const [updatingIndex, setUpdatingIndex] = useState(false);
  const [cmdLog, setCmdLog] = useState<CommandLogState | null>(null);

  const isOnline = node.status === "online";

  const syncSelectionFromSnapshot = useCallback(
    (snap: PkgSourcesSnapshot, preferredPath?: string) => {
      const files = snap.files ?? [];
      if (files.length === 0) {
        setSelectedPath("");
        setDraftContent("");
      } else {
        const target =
          (preferredPath && files.find((f) => f.path === preferredPath)) ||
          files.find((f) => f.exists && (f.entries?.length ?? 0) > 0) ||
          files.find((f) => f.exists) ||
          files[0];
        setSelectedPath(target.path);
        setDraftContent(target.content);
        setServerDiags(null);
      }

      const baseline = detectActiveMirrorBaseline(snap);
      setBaselinePreset(baseline.presetId);
      setSelectedPreset(baseline.presetId);
      setBaselineProtocol(baseline.protocol);
      setProtocol(baseline.protocol);

      if (!snap.capabilities?.supports_template) {
        setSwitchMode("rewrite");
      }
    },
    []
  );

  const fetchSources = useCallback(
    async (preferredPath?: string, managerOverride?: string) => {
      if (node.status !== "online") {
        setErrorMsg("节点当前离线，无法读取实时软件源配置");
        return;
      }
      setLoading(true);
      setErrorMsg(null);
      try {
        const mgr = managerOverride !== undefined ? managerOverride : selectedManager;
        const { ok, status, data } = await sendPkgCommand(
          node.id,
          "pkg_sources_list",
          mgr ? { manager: mgr } : undefined
        );
        if (!ok) {
          setErrorMsg((data.error as string) || `读取软件源配置失败 (HTTP ${status})`);
          return;
        }
        const snap = nextSnapshot(data);
        if (!snap) {
          setErrorMsg("节点返回的软件源状态为空");
          return;
        }
        setSnapshot(snap);
        if (snap.manager) {
          setSelectedManager(snap.manager);
        }
        syncSelectionFromSnapshot(snap, preferredPath);
      } catch (err) {
        setErrorMsg(`请求节点异常: ${String(err)}`);
      } finally {
        setLoading(false);
      }
    },
    [node.id, node.status, selectedManager, syncSelectionFromSnapshot]
  );

  useEffect(() => {
    setSnapshot(null);
    setSelectedManager("");
    setPreviewPlan(null);
    setCmdLog(null);
    setErrorMsg(null);
    setNewFileOpen(false);
    setConfirmDeletePath(null);
    void fetchSources(undefined, "");
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [node.id, node.status]);

  const handleSwitchManager = (nextMgr: string) => {
    if (!nextMgr || nextMgr === snapshot?.manager) return;
    setSelectedManager(nextMgr);
    setPreviewPlan(null);
    setCmdLog(null);
    setServerDiags(null);
    setNewFileOpen(false);
    setConfirmDeletePath(null);
    void fetchSources(undefined, nextMgr);
  };

  const activeFile: PkgSourceFile | null = useMemo(() => {
    if (!snapshot?.files?.length) return null;
    return snapshot.files.find((f) => f.path === selectedPath) ?? snapshot.files[0];
  }, [snapshot, selectedPath]);

  const handleSelectFile = (f: PkgSourceFile) => {
    setSelectedPath(f.path);
    setDraftContent(f.content);
    setServerDiags(null);
    setConfirmDeletePath(null);
  };

  const dirty = activeFile !== null && draftContent !== activeFile.content;
  const effectiveManager = selectedManager || snapshot?.manager || "";
  const caps = snapshot?.capabilities;
  const updateCmd = snapshot?.update_cmd || "刷新索引";
  const managerBadge = formatManagerBadge(effectiveManager);

  const mirrorParams = useMemo(() => {
    const supportsSecurity = Boolean(caps?.supports_security_opt);
    const supportsDebSrc = Boolean(caps?.supports_deb_src);
    const supportsEnterprise = Boolean(caps?.supports_enterprise);
    const supportsTemplate = Boolean(caps?.supports_template);
    const supportsProtocol = Boolean(caps?.supports_protocol);

    return {
      ...(effectiveManager ? { manager: effectiveManager } : {}),
      preset_id: selectedPreset,
      custom_base_url: selectedPreset === "custom" ? customBaseUrl.trim() : "",
      ...(supportsProtocol ? { protocol } : {}),
      include_security: supportsSecurity ? includeSecurity : false,
      include_deb_src: supportsDebSrc ? includeDebSrc : false,
      disable_enterprise: supportsEnterprise ? disableEnterprise : false,
      mode: supportsTemplate ? switchMode : "rewrite",
      rollback_on_error: rollbackOnError,
    };
  }, [
    effectiveManager,
    caps,
    selectedPreset,
    customBaseUrl,
    protocol,
    includeSecurity,
    includeDebSrc,
    disableEnterprise,
    switchMode,
    rollbackOnError,
  ]);

  const handlePreviewMirror = async () => {
    if (!isOnline) return;
    setPreviewing(true);
    try {
      const { ok, status, data } = await sendPkgCommand(node.id, "pkg_mirror_preview", mirrorParams);
      if (!ok) {
        toast.error((data.error as string) || `生成预览失败 (HTTP ${status})`);
        return;
      }
      const plan = data.data?.plan as PkgMirrorPlan | undefined;
      if (!plan) {
        toast.error("节点未返回换源预览");
        return;
      }
      setPreviewPlan(plan);
      if (!(plan.changes ?? []).some((c) => c.changed)) {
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
      const { ok, status, data } = await sendPkgCommand(node.id, "pkg_mirror_apply", {
        ...mirrorParams,
        run_update: runUpdate,
      });
      const out = cmdOut(data);
      const durationMs = data.data?.duration_ms as number | undefined;
      if (out) {
        setCmdLog({
          title: runUpdate ? `换源并执行 ${updateCmd}` : `应用 ${managerBadge} 镜像源`,
          ok,
          text: out,
          durationMs,
          ts: Date.now(),
        });
      }
      if (!ok) {
        toast.error((data.error as string) || `应用镜像源失败 (HTTP ${status})`);
        return;
      }
      toast.success((data.output as string) || `${managerBadge} 镜像源已应用`);
      setPreviewPlan(null);
      const nextSnap = nextSnapshot(data);
      if (nextSnap) {
        setSnapshot(nextSnap);
        syncSelectionFromSnapshot(nextSnap, selectedPath);
      } else {
        await fetchSources(selectedPath, effectiveManager);
      }
    } catch (err) {
      toast.error(`应用请求异常: ${String(err)}`);
    } finally {
      setApplying(false);
    }
  };

  const handleRunPkgUpdate = async () => {
    if (!isOnline) return;
    setUpdatingIndex(true);
    try {
      const { ok, status, data } = await sendPkgCommand(
        node.id,
        "pkg_update",
        effectiveManager ? { manager: effectiveManager } : undefined
      );
      const out = cmdOut(data);
      const durationMs = data.data?.duration_ms as number | undefined;
      setCmdLog({
        title: updateCmd,
        ok,
        text: out || (data.error as string) || (data.output as string) || "",
        durationMs,
        ts: Date.now(),
      });
      if (!ok) {
        toast.error((data.error as string) || `${updateCmd} 失败 (HTTP ${status})`);
        return;
      }
      toast.success((data.output as string) || `${updateCmd} 完成`);
    } catch (err) {
      toast.error(`执行 ${updateCmd} 异常: ${String(err)}`);
    } finally {
      setUpdatingIndex(false);
    }
  };

  const handleSaveFile = async (runUpdate: boolean) => {
    if (!isOnline || !activeFile) return;
    setSavingFile(true);
    setServerDiags(null);
    try {
      const { ok, status, data } = await sendPkgCommand(node.id, "pkg_sources_save", {
        ...(effectiveManager ? { manager: effectiveManager } : {}),
        path: activeFile.path,
        content: draftContent,
        run_update: runUpdate,
        rollback_on_error: rollbackOnError,
      });
      if (data.data?.diagnostics) {
        setServerDiags(data.data.diagnostics as PkgDiagnostic[]);
      }
      const out = cmdOut(data);
      if (out) {
        setCmdLog({
          title: runUpdate ? `保存 ${activeFile.name} 并执行 ${updateCmd}` : `保存 ${activeFile.name}`,
          ok,
          text: out,
          durationMs: data.data?.duration_ms as number | undefined,
          ts: Date.now(),
        });
      }
      if (!ok) {
        toast.error((data.error as string) || `保存源文件失败 (HTTP ${status})`);
        return;
      }
      toast.success((data.output as string) || `已保存 ${activeFile.path}`);
      setPreviewPlan(null);
      const nextSnap = nextSnapshot(data);
      if (nextSnap) {
        setSnapshot(nextSnap);
        syncSelectionFromSnapshot(nextSnap, activeFile.path);
      } else {
        await fetchSources(activeFile.path, effectiveManager);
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
      const { ok, status, data } = await sendPkgCommand(node.id, "pkg_sources_delete", {
        ...(effectiveManager ? { manager: effectiveManager } : {}),
        path,
      });
      if (!ok) {
        toast.error((data.error as string) || `删除源文件失败 (HTTP ${status})`);
        return;
      }
      toast.success((data.output as string) || "已删除源文件");
      setConfirmDeletePath(null);
      setPreviewPlan(null);
      const nextSnap = nextSnapshot(data);
      if (nextSnap) {
        setSnapshot(nextSnap);
        syncSelectionFromSnapshot(nextSnap);
      } else {
        await fetchSources(undefined, effectiveManager);
      }
    } catch (err) {
      toast.error(`删除异常: ${String(err)}`);
    } finally {
      setDeletingFile(false);
    }
  };

  const allowedNewFormats = useMemo(() => {
    if (caps?.new_file_formats?.length) return caps.new_file_formats;
    return ["repo"];
  }, [caps?.new_file_formats]);

  const handleCreateDropIn = async () => {
    if (!isOnline || !snapshot) return;
    const files = snapshot.files ?? [];
    const targetPath = resolveNewDropInPath(
      effectiveManager,
      files,
      newFileName,
      newFileFormat,
      allowedNewFormats
    );
    if (!targetPath) {
      toast.error("请输入配置文件名");
      return;
    }
    // Block silent overwrite: pkg_sources_save would replace an existing file
    // at the same path without complaint, so require editing it explicitly.
    const collision = findDropInCollision(targetPath, files);
    if (collision) {
      toast.error(
        `源文件 ${collision.path} 已存在，不会覆盖；请在左侧列表中选中该文件直接编辑，或换个文件名`
      );
      return;
    }

    setSavingFile(true);
    try {
      const { ok, status, data } = await sendPkgCommand(node.id, "pkg_sources_save", {
        ...(effectiveManager ? { manager: effectiveManager } : {}),
        path: targetPath,
        content: newFileContent,
        run_update: false,
      });
      if (!ok) {
        toast.error((data.error as string) || `创建源文件失败 (HTTP ${status})`);
        return;
      }
      toast.success(`已创建 ${targetPath}`);
      setNewFileOpen(false);
      setNewFileName("");
      setPreviewPlan(null);
      const nextSnap = nextSnapshot(data);
      if (nextSnap) {
        setSnapshot(nextSnap);
        syncSelectionFromSnapshot(nextSnap, targetPath);
      } else {
        await fetchSources(targetPath, effectiveManager);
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
  const availableManagers = snapshot?.available_managers ?? [];
  const hasPendingMirrorChange = useMemo(
    () =>
      computeHasPendingMirrorChange({
        selectedPreset,
        baselinePreset,
        customBaseUrl,
        protocol,
        baselineProtocol,
        supportsProtocol: Boolean(caps?.supports_protocol),
        supportsSecurityOpt: Boolean(caps?.supports_security_opt),
        includeSecurity,
        baselineIncludeSecurity: true,
        supportsDebSrc: Boolean(caps?.supports_deb_src),
        includeDebSrc,
        baselineIncludeDebSrc: false,
        supportsEnterprise: Boolean(caps?.supports_enterprise),
        disableEnterprise,
        baselineDisableEnterprise: true,
        supportsTemplate: Boolean(caps?.supports_template),
        switchMode,
        previewPlan,
      }),
    [
      selectedPreset,
      baselinePreset,
      customBaseUrl,
      protocol,
      baselineProtocol,
      caps,
      includeSecurity,
      includeDebSrc,
      disableEnterprise,
      switchMode,
      previewPlan,
    ]
  );

  const dropInCodename = snapshot?.os.codename || snapshot?.os.version_id;

  return {
    // state
    snapshot,
    loading,
    errorMsg,
    selectedPreset,
    setSelectedPreset,
    customBaseUrl,
    setCustomBaseUrl,
    protocol,
    setProtocol,
    includeSecurity,
    setIncludeSecurity,
    includeDebSrc,
    setIncludeDebSrc,
    disableEnterprise,
    setDisableEnterprise,
    switchMode,
    setSwitchMode,
    rollbackOnError,
    setRollbackOnError,
    previewPlan,
    setPreviewPlan,
    previewing,
    applying,
    selectedPath,
    viewMode,
    setViewMode,
    draftContent,
    setDraftContent,
    savingFile,
    confirmDeletePath,
    setConfirmDeletePath,
    deletingFile,
    serverDiags,
    setServerDiags,
    newFileOpen,
    setNewFileOpen,
    newFileName,
    setNewFileName,
    newFileFormat,
    setNewFileFormat,
    newFileContent,
    setNewFileContent,
    updatingIndex,
    cmdLog,
    setCmdLog,
    // derived
    isOnline,
    busy,
    activeFile,
    dirty,
    effectiveManager,
    caps,
    updateCmd,
    managerBadge,
    presets,
    availableManagers,
    hasPendingMirrorChange,
    allowedNewFormats,
    dropInCodename,
    // handlers
    fetchSources,
    handleSwitchManager,
    handleSelectFile,
    handlePreviewMirror,
    handleApplyMirror,
    handleRunPkgUpdate,
    handleSaveFile,
    handleDeleteFile,
    handleCreateDropIn,
  };
}

export type PkgSourcesController = ReturnType<typeof usePkgSources>;