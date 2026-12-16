import { useMemo } from "react";
import { AlertCircle, AlertTriangle } from "lucide-react";
import type { NodeRecord } from "../types/backplane";
import {
  computeHasPendingMirrorChange,
  detectActiveMirrorBaseline,
} from "./pkg/mirrorHelpers";
import { buildDefaultDropInTemplate } from "./pkg/dropIn";
import { CmdLogPanel } from "./pkg/CmdLogPanel";
import { MirrorSwitcher } from "./pkg/MirrorSwitcher";
import { PkgFileEditor, fileHasSectionOrName } from "./pkg/PkgFileEditor";
import { PkgFileList } from "./pkg/PkgFileList";
import { PkgSourcesHeader } from "./pkg/PkgSourcesHeader";
import { usePkgSources } from "./pkg/usePkgSources";

// Re-exported for existing consumers (pkgMirrorBaseline.test.ts) and lazy loads.
export { computeHasPendingMirrorChange, detectActiveMirrorBaseline };

interface NodePkgSourcesViewProps {
  node: NodeRecord;
}

export function NodePkgSourcesView({ node }: NodePkgSourcesViewProps) {
  const c = usePkgSources(node);
  const snapshot = c.snapshot;
  const activeFile = c.activeFile;
  const hasSectionOrName = useMemo(() => fileHasSectionOrName(activeFile), [activeFile]);

  return (
    <div className="space-y-4">
      {/* Top Status & Action Header */}
      <PkgSourcesHeader
        manager={snapshot?.manager ?? ""}
        managerLabel={snapshot?.manager_label}
        managerBadge={c.managerBadge}
        availableManagers={c.availableManagers}
        isOnline={c.isOnline}
        busy={c.busy}
        loading={c.loading}
        updatingIndex={c.updatingIndex}
        os={snapshot?.os ?? {}}
        activeMirrors={snapshot?.active_mirrors}
        updateCmd={snapshot?.update_cmd}
        supported={Boolean(snapshot?.supported)}
        onRefresh={() => void c.fetchSources(c.selectedPath, c.effectiveManager)}
        onRunUpdate={() => void c.handleRunPkgUpdate()}
        onSwitchManager={c.handleSwitchManager}
      />

      {c.errorMsg && (
        <div className="flex items-center gap-2 rounded-xl border border-red-500/40 bg-red-500/10 px-4 py-3 text-xs text-red-200">
          <AlertCircle className="h-4 w-4 shrink-0 text-red-400" />
          <span>{c.errorMsg}</span>
        </div>
      )}

      {snapshot && !snapshot.supported && (
        <div className="flex items-center gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 px-4 py-3 text-xs text-amber-200">
          <AlertTriangle className="h-4 w-4 shrink-0 text-amber-400" />
          <span>{snapshot.unsupported_msg || "当前节点不支持软件源管理"}</span>
        </div>
      )}

      {snapshot?.supported && (
        <>
          {/* Quick Mirror Switcher */}
          <MirrorSwitcher
            manager={c.effectiveManager}
            presets={c.presets}
            selectedPreset={c.selectedPreset}
            onSelectPreset={(id) => {
              c.setSelectedPreset(id);
              c.setPreviewPlan(null);
            }}
            customBaseUrl={c.customBaseUrl}
            onCustomBaseUrlChange={(url) => {
              c.setCustomBaseUrl(url);
              c.setPreviewPlan(null);
            }}
            protocol={c.protocol}
            onProtocolChange={(p) => {
              c.setProtocol(p);
              c.setPreviewPlan(null);
            }}
            supportsProtocol={Boolean(c.caps?.supports_protocol)}
            includeSecurity={c.includeSecurity}
            onIncludeSecurityChange={(v) => {
              c.setIncludeSecurity(v);
              c.setPreviewPlan(null);
            }}
            supportsSecurity={Boolean(c.caps?.supports_security_opt)}
            includeDebSrc={c.includeDebSrc}
            onIncludeDebSrcChange={(v) => {
              c.setIncludeDebSrc(v);
              c.setPreviewPlan(null);
            }}
            supportsDebSrc={Boolean(c.caps?.supports_deb_src)}
            disableEnterprise={c.disableEnterprise}
            onDisableEnterpriseChange={(v) => {
              c.setDisableEnterprise(v);
              c.setPreviewPlan(null);
            }}
            supportsEnterprise={Boolean(c.caps?.supports_enterprise)}
            rollbackOnError={c.rollbackOnError}
            onRollbackOnErrorChange={c.setRollbackOnError}
            switchMode={c.switchMode}
            onSwitchModeChange={(m) => {
              c.setSwitchMode(m);
              c.setPreviewPlan(null);
            }}
            supportsTemplate={Boolean(c.caps?.supports_template)}
            isOnline={c.isOnline}
            busy={c.busy}
            previewing={c.previewing}
            applying={c.applying}
            hasPendingChange={c.hasPendingMirrorChange}
            previewPlan={c.previewPlan}
            onClosePreview={() => c.setPreviewPlan(null)}
            onPreview={() => void c.handlePreviewMirror()}
            onApply={(runUpdate) => void c.handleApplyMirror(runUpdate)}
            updateCmd={c.updateCmd}
            isPve={Boolean(snapshot.os.is_pve)}
          />

          {/* Source Files Explorer & Editor */}
          <section className="grid grid-cols-1 gap-4 lg:grid-cols-12">
            <PkgFileList
              files={snapshot.files ?? []}
              activePath={activeFile?.path ?? ""}
              manager={c.effectiveManager}
              isOnline={c.isOnline}
              busy={c.busy}
              canCreateFile={Boolean(c.caps?.can_create_file)}
              allowedNewFormats={c.allowedNewFormats}
              newFileOpen={c.newFileOpen}
              newFileName={c.newFileName}
              newFileFormat={c.newFileFormat}
              newFileContent={c.newFileContent}
              savingFile={c.savingFile}
              onToggleNewFile={() => {
                const defaultFmt = c.allowedNewFormats[0] ?? "repo";
                c.setNewFileName("");
                c.setNewFileFormat(defaultFmt);
                c.setNewFileContent(buildDefaultDropInTemplate(defaultFmt, c.dropInCodename));
                c.setNewFileOpen((prev) => !prev);
              }}
              onCloseNewFile={() => c.setNewFileOpen(false)}
              onNewFileNameChange={c.setNewFileName}
              onNewFileFormatChange={(fmt) => {
                c.setNewFileFormat(fmt);
                c.setNewFileContent(buildDefaultDropInTemplate(fmt, c.dropInCodename));
              }}
              onNewFileContentChange={c.setNewFileContent}
              onCreateDropIn={() => void c.handleCreateDropIn()}
              onSelectFile={c.handleSelectFile}
            />

            {/* Right file details / editor */}
            {activeFile ? (
              <PkgFileEditor
                activeFile={activeFile}
                viewMode={c.viewMode}
                onViewModeChange={c.setViewMode}
                draftContent={c.draftContent}
                onDraftContentChange={(content) => {
                  c.setDraftContent(content);
                  c.setServerDiags(null);
                }}
                dirty={c.dirty}
                hasSectionOrName={hasSectionOrName}
                serverDiags={c.serverDiags}
                isOnline={c.isOnline}
                busy={c.busy}
                savingFile={c.savingFile}
                deletingFile={c.deletingFile}
                canDeleteFile={Boolean(c.caps?.can_delete_file)}
                confirmDeletePath={c.confirmDeletePath}
                onConfirmDelete={c.setConfirmDeletePath}
                onCancelDelete={() => c.setConfirmDeletePath(null)}
                onDeleteFile={(path) => void c.handleDeleteFile(path)}
                onSaveFile={(runUpdate) => void c.handleSaveFile(runUpdate)}
                onRestore={() => {
                  c.setDraftContent(activeFile.content);
                  c.setServerDiags(null);
                }}
                updateCmd={c.updateCmd}
              />
            ) : (
              <div className="py-10 text-center text-xs text-zinc-500">
                请选择左侧的软件源配置文件
              </div>
            )}
          </section>
        </>
      )}

      {/* Command Output Log */}
      {c.cmdLog && <CmdLogPanel cmdLog={c.cmdLog} onClose={() => c.setCmdLog(null)} />}
    </div>
  );
}