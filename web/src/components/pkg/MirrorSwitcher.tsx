import clsx from "clsx";
import { Eye, Save, ShieldCheck, Sparkles, X, AlertTriangle } from "lucide-react";
import type { PkgMirrorPreset, PkgMirrorPlan } from "../../types/backplane";
import { mirrorSwitcherHint } from "./formatters";

interface MirrorSwitcherProps {
  manager: string;
  presets: PkgMirrorPreset[];
  selectedPreset: string;
  onSelectPreset: (id: string) => void;
  customBaseUrl: string;
  onCustomBaseUrlChange: (url: string) => void;
  protocol: "https" | "http";
  onProtocolChange: (p: "https" | "http") => void;
  supportsProtocol: boolean;
  includeSecurity: boolean;
  onIncludeSecurityChange: (v: boolean) => void;
  supportsSecurity: boolean;
  includeDebSrc: boolean;
  onIncludeDebSrcChange: (v: boolean) => void;
  supportsDebSrc: boolean;
  disableEnterprise: boolean;
  onDisableEnterpriseChange: (v: boolean) => void;
  supportsEnterprise: boolean;
  rollbackOnError: boolean;
  onRollbackOnErrorChange: (v: boolean) => void;
  switchMode: "rewrite" | "template";
  onSwitchModeChange: (m: "rewrite" | "template") => void;
  supportsTemplate: boolean;
  isOnline: boolean;
  busy: boolean;
  previewing: boolean;
  applying: boolean;
  hasPendingChange: boolean;
  previewPlan: PkgMirrorPlan | null;
  onClosePreview: () => void;
  onPreview: () => void;
  onApply: (runUpdate: boolean) => void;
  updateCmd: string;
  isPve: boolean;
}

export function MirrorSwitcher({
  manager,
  presets,
  selectedPreset,
  onSelectPreset,
  customBaseUrl,
  onCustomBaseUrlChange,
  protocol,
  onProtocolChange,
  supportsProtocol,
  includeSecurity,
  onIncludeSecurityChange,
  supportsSecurity,
  includeDebSrc,
  onIncludeDebSrcChange,
  supportsDebSrc,
  disableEnterprise,
  onDisableEnterpriseChange,
  supportsEnterprise,
  rollbackOnError,
  onRollbackOnErrorChange,
  switchMode,
  onSwitchModeChange,
  supportsTemplate,
  isOnline,
  busy,
  previewing,
  applying,
  hasPendingChange,
  previewPlan,
  onClosePreview,
  onPreview,
  onApply,
  updateCmd,
  isPve,
}: MirrorSwitcherProps) {
  return (
    <section className="space-y-4 rounded-xl border border-zinc-800/90 bg-zinc-900/60 p-4">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 pb-3">
        <div className="flex flex-wrap items-center gap-2">
          <Sparkles className="h-4 w-4 text-sky-400" />
          <h3 className="text-sm font-semibold text-zinc-100">一键换源</h3>
          <span className="text-xs text-zinc-400">{mirrorSwitcherHint(manager)}</span>
        </div>
        {supportsProtocol && (
          <div className="flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-xs">
            <button
              type="button"
              onClick={() => onProtocolChange("https")}
              className={clsx(
                "rounded-md px-2 py-1 transition-colors",
                protocol === "https"
                  ? "bg-sky-600/25 text-sky-200"
                  : "text-zinc-400 hover:text-zinc-200"
              )}
            >
              HTTPS
            </button>
            <button
              type="button"
              onClick={() => onProtocolChange("http")}
              className={clsx(
                "rounded-md px-2 py-1 transition-colors",
                protocol === "http"
                  ? "bg-sky-600/25 text-sky-200"
                  : "text-zinc-400 hover:text-zinc-200"
              )}
            >
              HTTP
            </button>
          </div>
        )}
      </div>

      {/* Mirror Presets Grid */}
      <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
        {presets.map((p) => {
          const active = selectedPreset === p.id;
          return (
            <button
              key={p.id}
              type="button"
              onClick={() => onSelectPreset(p.id)}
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
                  <div className="flex items-center gap-1">
                    {p.supports_proxmox && isPve && (
                      <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-xs text-amber-300">
                        含 PVE
                      </span>
                    )}
                    {!p.supports_tls && supportsProtocol && (
                      <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs text-zinc-400">
                        仅 HTTP
                      </span>
                    )}
                  </div>
                </div>
                <div className="mt-1 truncate font-mono text-[13px] text-zinc-400">{p.host}</div>
              </div>
              <p className="mt-2 text-[13px] leading-relaxed text-zinc-500">{p.description}</p>
            </button>
          );
        })}

        {/* Custom Mirror Option */}
        <button
          type="button"
          onClick={() => onSelectPreset("custom")}
          className={clsx(
            "bp-btn flex flex-col justify-between rounded-lg border p-3 text-left transition-colors",
            selectedPreset === "custom"
              ? "border-sky-500/60 bg-sky-500/10 text-zinc-100"
              : "border-zinc-800 bg-zinc-950/70 text-zinc-300 hover:border-zinc-700 hover:bg-zinc-900"
          )}
        >
          <div>
            <span className="text-xs font-semibold">自定义镜像 / 内网源</span>
            <div className="mt-1 truncate font-mono text-[13px] text-zinc-400">
              {customBaseUrl || "https://mirror.internal.lan"}
            </div>
          </div>
          <p className="mt-2 text-[13px] leading-relaxed text-zinc-500">
            指定内网软件源缓存代理或私有镜像根路径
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
            onChange={(e) => onCustomBaseUrlChange(e.target.value)}
            placeholder="https://mirror.example.com"
            className="mt-1.5 w-full rounded-lg border border-zinc-700 bg-zinc-900 px-3 py-1.5 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-sky-500 focus:outline-none"
          />
        </div>
      )}

      {/* Options & Action Buttons */}
      <div className="flex flex-wrap items-center justify-between gap-3 border-t border-zinc-800/80 pt-3">
        <div className="flex flex-wrap items-center gap-4 text-xs text-zinc-300">
          {supportsSecurity && (
            <label className="inline-flex cursor-pointer items-center gap-1.5">
              <input
                type="checkbox"
                checked={includeSecurity}
                onChange={(e) => onIncludeSecurityChange(e.target.checked)}
                className="rounded border-zinc-700 bg-zinc-900 text-sky-500"
              />
              <span>同步替换 Security 安全源</span>
            </label>
          )}

          {supportsDebSrc && (
            <label className="inline-flex cursor-pointer items-center gap-1.5">
              <input
                type="checkbox"
                checked={includeDebSrc}
                onChange={(e) => onIncludeDebSrcChange(e.target.checked)}
                className="rounded border-zinc-700 bg-zinc-900 text-sky-500"
              />
              <span>启用 deb-src 源码源</span>
            </label>
          )}

          {supportsEnterprise && (
            <label className="inline-flex cursor-pointer items-center gap-1.5">
              <input
                type="checkbox"
                checked={disableEnterprise}
                onChange={(e) => onDisableEnterpriseChange(e.target.checked)}
                className="rounded border-zinc-700 bg-zinc-900 text-sky-500"
              />
              <span>禁用 PVE 企业订阅源</span>
            </label>
          )}

          <label className="inline-flex cursor-pointer items-center gap-1.5">
            <input
              type="checkbox"
              checked={rollbackOnError}
              onChange={(e) => onRollbackOnErrorChange(e.target.checked)}
              className="rounded border-zinc-700 bg-zinc-900 text-sky-500"
            />
            <span>update 失败时自动回滚</span>
          </label>

          {supportsTemplate && (
            <select
              value={switchMode}
              onChange={(e) => onSwitchModeChange(e.target.value as "rewrite" | "template")}
              aria-label="换源模式"
              className="rounded-md border border-zinc-700 bg-zinc-950 px-2 py-1 text-xs text-zinc-200 focus:border-sky-500 focus:outline-none"
            >
              <option value="rewrite">智能替换现有源（推荐）</option>
              <option value="template">按系统标准模板重置主源</option>
            </select>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            disabled={!isOnline || busy || !selectedPreset}
            onClick={onPreview}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-200 hover:border-zinc-500 disabled:opacity-40"
          >
            <Eye className="h-3.5 w-3.5" />
            {previewing ? "生成预览..." : "预览变更"}
          </button>

          {hasPendingChange && (
            <>
              <button
                type="button"
                disabled={!isOnline || busy}
                onClick={() => onApply(false)}
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/40 bg-sky-500/15 px-3 py-1.5 text-xs font-medium text-sky-200 hover:bg-sky-500/25 disabled:opacity-40"
              >
                <Save className="h-3.5 w-3.5" />
                仅应用配置
              </button>

              <button
                type="button"
                disabled={!isOnline || busy}
                onClick={() => onApply(true)}
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-40"
              >
                <ShieldCheck className="h-3.5 w-3.5" />
                {applying ? "应用中..." : `应用并运行 ${updateCmd}`}
              </button>
            </>
          )}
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
              onClick={onClosePreview}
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
                <div
                  key={ch.path}
                  className="overflow-hidden rounded-lg border border-zinc-800 bg-zinc-900/70"
                >
                  <div className="flex items-center justify-between border-b border-zinc-800 px-3 py-2 text-xs">
                    <div className="flex items-center gap-2">
                      <span className="font-mono font-medium text-zinc-200">{ch.path}</span>
                      <span className="rounded bg-sky-500/15 px-1.5 py-0.5 text-xs text-sky-300">
                        {ch.action === "create" ? "新建" : "修改"}
                      </span>
                    </div>
                    {ch.summary && <span className="text-[13px] text-zinc-400">{ch.summary}</span>}
                  </div>
                  <div className="grid grid-cols-1 divide-y divide-zinc-800 lg:grid-cols-2 lg:divide-x lg:divide-y-0">
                    <div className="p-2.5">
                      <div className="mb-1 text-xs font-semibold uppercase tracking-wider text-zinc-500">
                        变更前
                      </div>
                      <pre className="max-h-48 overflow-auto whitespace-pre-wrap break-all font-mono text-[13px] leading-relaxed text-zinc-400">
                        {ch.before_content || "(空文件)"}
                      </pre>
                    </div>
                    <div className="p-2.5">
                      <div className="mb-1 text-xs font-semibold uppercase tracking-wider text-emerald-400">
                        变更后
                      </div>
                      <pre className="max-h-48 overflow-auto whitespace-pre-wrap break-all font-mono text-[13px] leading-relaxed text-emerald-200">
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
  );
}