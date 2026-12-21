import { useEffect, useId, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import { Compartment, EditorState, type Extension } from "@codemirror/state";
import {
  EditorView,
  drawSelection,
  highlightActiveLine,
  highlightActiveLineGutter,
  keymap,
  lineNumbers,
} from "@codemirror/view";
import { defaultKeymap, history, historyKeymap, indentWithTab } from "@codemirror/commands";
import { bracketMatching, foldGutter, indentOnInput, StreamLanguage } from "@codemirror/language";
import { search, searchKeymap, highlightSelectionMatches } from "@codemirror/search";
import { oneDark } from "@codemirror/theme-one-dark";
import { cpp } from "@codemirror/lang-cpp";
import { css } from "@codemirror/lang-css";
import { go } from "@codemirror/lang-go";
import { html } from "@codemirror/lang-html";
import { javascript } from "@codemirror/lang-javascript";
import { json } from "@codemirror/lang-json";
import { markdown } from "@codemirror/lang-markdown";
import { python } from "@codemirror/lang-python";
import { rust } from "@codemirror/lang-rust";
import { sql } from "@codemirror/lang-sql";
import { xml } from "@codemirror/lang-xml";
import { yaml } from "@codemirror/lang-yaml";
import { diff } from "@codemirror/legacy-modes/mode/diff";
import { dockerFile } from "@codemirror/legacy-modes/mode/dockerfile";
import { nginx } from "@codemirror/legacy-modes/mode/nginx";
import { powerShell } from "@codemirror/legacy-modes/mode/powershell";
import { properties } from "@codemirror/legacy-modes/mode/properties";
import { protobuf } from "@codemirror/legacy-modes/mode/protobuf";
import { shell } from "@codemirror/legacy-modes/mode/shell";
import { toml } from "@codemirror/legacy-modes/mode/toml";
import { Vim, vim } from "@replit/codemirror-vim";
import { Code2, Download, FileText, Loader2, Save, Terminal, WrapText, X } from "lucide-react";
import type { FileReadResult } from "../types/backplane";
import { EDITOR_LANG_OPTIONS, detectLanguageFromPath, type EditorLangId } from "../utils/fileLanguage";
import { formatBytes } from "../utils/thermal";
import { CustomSelect } from "./CustomSelect";

export type EditorMode = "standard" | "vim" | "plain";

const EDITOR_MODE_STORAGE_KEY = "backplane.files.editorMode";

function buildLanguageExtension(lang: Exclude<EditorLangId, "auto">): Extension {
  switch (lang) {
    case "yaml":
      return yaml();
    case "json":
      return json();
    case "toml":
      return StreamLanguage.define(toml);
    case "ini":
      return StreamLanguage.define(properties);
    case "nginx":
      return StreamLanguage.define(nginx);
    case "shell":
      return StreamLanguage.define(shell);
    case "dockerfile":
      return StreamLanguage.define(dockerFile);
    case "powershell":
      return StreamLanguage.define(powerShell);
    case "python":
      return python();
    case "go":
      return go();
    case "javascript":
      return javascript({ jsx: true });
    case "typescript":
      return javascript({ jsx: true, typescript: true });
    case "cpp":
      return cpp();
    case "rust":
      return rust();
    case "sql":
      return sql();
    case "html":
      return html();
    case "css":
      return css();
    case "xml":
      return xml();
    case "markdown":
      return markdown();
    case "protobuf":
      return StreamLanguage.define(protobuf);
    case "diff":
      return StreamLanguage.define(diff);
    case "plain":
    default:
      return [];
  }
}

const backplaneEditorTheme = EditorView.theme(
  {
    "&": {
      height: "100%",
      backgroundColor: "#0b0b0f",
      color: "#e4e4e7",
      fontSize: "12.5px",
    },
    ".cm-scroller": {
      overflow: "auto",
      fontFamily: '"JetBrains Mono", "Cascadia Code", Consolas, Menlo, monospace',
      lineHeight: "1.6",
    },
    ".cm-gutters": {
      backgroundColor: "#0e0e13",
      color: "#52525b",
      borderRight: "1px solid rgba(255,255,255,0.06)",
    },
    ".cm-activeLineGutter": {
      backgroundColor: "rgba(56, 189, 248, 0.08)",
      color: "#a1a1aa",
    },
    ".cm-activeLine": {
      backgroundColor: "rgba(255, 255, 255, 0.03)",
    },
    ".cm-vim-panel": {
      backgroundColor: "#141418",
      color: "#e4e4e7",
      borderTop: "1px solid rgba(255,255,255,0.08)",
      padding: "4px 10px",
      fontFamily: '"JetBrains Mono", Consolas, monospace',
      fontSize: "12px",
    },
    ".cm-vim-panel input": {
      color: "#38bdf8",
      outline: "none",
    },
    ".cm-panels": {
      backgroundColor: "#141418",
      color: "#e4e4e7",
      borderColor: "rgba(255,255,255,0.08)",
    },
  },
  { dark: true }
);

// Bind active modal callbacks for global Vim :w / :q / :wq Ex commands.
const activeVimCallbacks: {
  onSave?: () => void;
  onClose?: () => void;
  onSaveAndClose?: () => void;
} = {};

let vimExRegistered = false;
function ensureVimExCommands() {
  if (vimExRegistered) return;
  vimExRegistered = true;
  Vim.defineEx("write", "w", () => {
    activeVimCallbacks.onSave?.();
  });
  Vim.defineEx("quit", "q", () => {
    activeVimCallbacks.onClose?.();
  });
  Vim.defineEx("wq", "wq", () => {
    activeVimCallbacks.onSaveAndClose?.();
  });
  Vim.defineEx("xit", "x", () => {
    activeVimCallbacks.onSaveAndClose?.();
  });
}

interface FileEditorModalProps {
  file: FileReadResult;
  saving: boolean;
  onSave: (content: string) => Promise<boolean>;
  onDownload: (path: string) => void;
  onClose: () => void;
}

export function FileEditorModal({
  file,
  saving,
  onSave,
  onDownload,
  onClose,
}: FileEditorModalProps) {
  const [editorMode, setEditorMode] = useState<EditorMode>(() => {
    try {
      const saved = window.localStorage.getItem(EDITOR_MODE_STORAGE_KEY);
      if (saved === "standard" || saved === "vim" || saved === "plain") {
        return saved;
      }
    } catch {
      // ignore storage errors
    }
    return "standard";
  });
  const [selectedLang, setSelectedLang] = useState<EditorLangId>("auto");
  const [wordWrap, setWordWrap] = useState(false);
  const [draft, setDraft] = useState(file.content);
  const [savedSnapshot, setSavedSnapshot] = useState(file.content);

  const cmHostRef = useRef<HTMLDivElement | null>(null);
  const plainTextareaRef = useRef<HTMLTextAreaElement | null>(null);
  const viewRef = useRef<EditorView | null>(null);
  const compartmentsRef = useRef<{
    lang: Compartment;
    vim: Compartment;
    wrap: Compartment;
    readOnly: Compartment;
  } | null>(null);

  const draftRef = useRef(draft);
  draftRef.current = draft;
  const savingRef = useRef(saving);
  savingRef.current = saving;

  useEffect(() => {
    setDraft(file.content);
    setSavedSnapshot(file.content);
    setSelectedLang("auto");
  }, [file.path, file.content]);

  const detectedLang = useMemo(
    () => detectLanguageFromPath(file.path, file.content),
    [file.path, file.content]
  );
  const effectiveLang = selectedLang === "auto" ? detectedLang : selectedLang;
  const detectedLabel = EDITOR_LANG_OPTIONS.find((l) => l.id === detectedLang)?.label ?? detectedLang;
  const isDirty = draft !== savedSnapshot;

  const handleModeChange = (mode: EditorMode) => {
    setEditorMode(mode);
    try {
      window.localStorage.setItem(EDITOR_MODE_STORAGE_KEY, mode);
    } catch {
      // ignore
    }
  };

  const triggerSave = async (closeAfter = false) => {
    if (file.truncated || savingRef.current) return;
    const latest = viewRef.current ? viewRef.current.state.doc.toString() : draftRef.current;
    const ok = await onSave(latest);
    if (ok) {
      setSavedSnapshot(latest);
      if (closeAfter) {
        onClose();
      }
    }
  };

  const triggerSaveRef = useRef(triggerSave);
  triggerSaveRef.current = triggerSave;

  // Wire Vim :w / :q / :wq callbacks while modal is active
  useEffect(() => {
    if (editorMode !== "vim") return;
    ensureVimExCommands();
    activeVimCallbacks.onSave = () => void triggerSaveRef.current(false);
    activeVimCallbacks.onClose = () => onClose();
    activeVimCallbacks.onSaveAndClose = () => void triggerSaveRef.current(true);
    return () => {
      activeVimCallbacks.onSave = undefined;
      activeVimCallbacks.onClose = undefined;
      activeVimCallbacks.onSaveAndClose = undefined;
    };
  }, [editorMode, onClose]);

  // Mount/unmount CodeMirror when switching between CodeMirror ("standard"/"vim") and "plain" textarea
  useEffect(() => {
    if (editorMode === "plain") {
      return;
    }
    const host = cmHostRef.current;
    if (!host) return;

    const langComp = new Compartment();
    const vimComp = new Compartment();
    const wrapComp = new Compartment();
    const readOnlyComp = new Compartment();
    compartmentsRef.current = {
      lang: langComp,
      vim: vimComp,
      wrap: wrapComp,
      readOnly: readOnlyComp,
    };

    if (editorMode === "vim") {
      ensureVimExCommands();
    }

    const saveKeymap = keymap.of([
      {
        key: "Mod-s",
        preventDefault: true,
        run: () => {
          void triggerSaveRef.current(false);
          return true;
        },
      },
    ]);

    const state = EditorState.create({
      doc: draftRef.current,
      extensions: [
        vimComp.of(editorMode === "vim" ? vim({ status: true }) : []),
        lineNumbers(),
        highlightActiveLineGutter(),
        highlightActiveLine(),
        history(),
        foldGutter(),
        drawSelection(),
        indentOnInput(),
        bracketMatching(),
        highlightSelectionMatches(),
        search({ top: true }),
        oneDark,
        backplaneEditorTheme,
        langComp.of(buildLanguageExtension(effectiveLang)),
        wrapComp.of(wordWrap ? EditorView.lineWrapping : []),
        readOnlyComp.of(EditorState.readOnly.of(Boolean(file.truncated))),
        saveKeymap,
        keymap.of([indentWithTab, ...searchKeymap, ...defaultKeymap, ...historyKeymap]),
        EditorView.updateListener.of((update) => {
          if (update.docChanged) {
            setDraft(update.state.doc.toString());
          }
        }),
      ],
    });

    const view = new EditorView({ state, parent: host });
    viewRef.current = view;
    view.focus();

    return () => {
      view.destroy();
      viewRef.current = null;
      compartmentsRef.current = null;
    };
    // Re-create only when toggling plain <-> CodeMirror or opening another file
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [editorMode === "plain", file.path, file.content]);

  // Dynamically reconfigure CodeMirror extensions without losing cursor/undo history
  useEffect(() => {
    if (editorMode === "plain") {
      plainTextareaRef.current?.focus();
      return;
    }
    const view = viewRef.current;
    const comps = compartmentsRef.current;
    if (!view || !comps) return;
    if (editorMode === "vim") {
      ensureVimExCommands();
    }
    view.dispatch({
      effects: [
        comps.lang.reconfigure(buildLanguageExtension(effectiveLang)),
        comps.vim.reconfigure(editorMode === "vim" ? vim({ status: true }) : []),
        comps.wrap.reconfigure(wordWrap ? EditorView.lineWrapping : []),
        comps.readOnly.reconfigure(EditorState.readOnly.of(Boolean(file.truncated))),
      ],
    });
    // 切换常规/Vim 模式时主动把焦点交还给编辑器，避免停留在模式切换按钮上导致方向键/指令无响应。
    view.focus();
  }, [effectiveLang, editorMode, wordWrap, file.truncated]);

  const titleId = useId();

  // Escape 关闭弹窗；保存进行中或 Vim 模式下焦点位于编辑器内时忽略，
  // 避免 Vim 普通模式按 Esc（如退出插入/清除选区/习惯性连按）直接误关弹窗。
  useEffect(() => {
    if (saving) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      if (editorMode === "vim") {
        const target = e.target;
        const active = document.activeElement;
        if (
          (target instanceof Node && cmHostRef.current?.contains(target)) ||
          (active instanceof Node && cmHostRef.current?.contains(active))
        ) {
          return;
        }
      }
      e.preventDefault();
      onClose();
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [saving, editorMode, onClose]);

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm">
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        className="flex h-[86vh] w-full max-w-6xl flex-col rounded-2xl border border-zinc-800 bg-[#141418] p-4 shadow-2xl"
      >
        {/* Header */}
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-3 border-b border-zinc-800/80 pb-3">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <h3 id={titleId} className="truncate font-mono text-sm font-semibold text-zinc-100">
                {file.path}
              </h3>
              {isDirty && !file.truncated && (
                <span className="rounded-full border border-amber-500/35 bg-amber-500/15 px-2 py-0.5 text-xs font-medium text-amber-300">
                  未保存
                </span>
              )}
            </div>
            <p className="mt-0.5 text-[13px] text-zinc-400 tabular-nums">
              大小 {formatBytes(file.size)}
              {file.mode_octal ? ` · 权限 ${file.mode_octal}` : ""}
              {file.truncated && (
                <span className="ml-2 text-amber-300">
                  文件超过 2 MiB，仅预览前 2 MiB（只读）
                </span>
              )}
            </p>
          </div>

          {/* Controls: Editor Mode + Language + Wrap + Save/Download/Close */}
          <div className="flex flex-wrap items-center gap-2">
            {/* Editor Mode Selector */}
            <div
              className="inline-flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5"
              role="group"
              aria-label="编辑器模式"
            >
              <button
                type="button"
                onClick={() => handleModeChange("standard")}
                aria-pressed={editorMode === "standard"}
                className={clsx(
                  "inline-flex items-center gap-1 rounded-md px-2 py-1 text-[13px] font-medium transition-colors",
                  editorMode === "standard"
                    ? "bg-sky-500/20 text-sky-200"
                    : "text-zinc-400 hover:text-zinc-200"
                )}
                title="现代代码编辑器：语法高亮、Ctrl+F 搜索、Ctrl+S 保存"
              >
                <Code2 className="h-3.5 w-3.5" />
                常规
              </button>
              <button
                type="button"
                onClick={() => handleModeChange("vim")}
                aria-pressed={editorMode === "vim"}
                className={clsx(
                  "inline-flex items-center gap-1 rounded-md px-2 py-1 text-[13px] font-medium transition-colors",
                  editorMode === "vim"
                    ? "bg-emerald-500/20 text-emerald-200"
                    : "text-zinc-400 hover:text-zinc-200"
                )}
                title="Vim 键位模式：支持 i/Esc/dd/yy/搜索 以及 :w 保存、:wq 保存退出"
              >
                <Terminal className="h-3.5 w-3.5" />
                Vim
              </button>
              <button
                type="button"
                onClick={() => handleModeChange("plain")}
                aria-pressed={editorMode === "plain"}
                className={clsx(
                  "inline-flex items-center gap-1 rounded-md px-2 py-1 text-[13px] font-medium transition-colors",
                  editorMode === "plain"
                    ? "bg-zinc-800 text-zinc-100"
                    : "text-zinc-400 hover:text-zinc-200"
                )}
                title="纯文本编辑框：无语法高亮与行号，轻量直编"
              >
                <FileText className="h-3.5 w-3.5" />
                纯文本
              </button>
            </div>

            {/* Syntax Language Selector */}
            {editorMode !== "plain" && (
              <CustomSelect
                value={selectedLang}
                onChange={(v) => setSelectedLang(v as EditorLangId)}
                ariaLabel="语法高亮语言"
                className="min-w-[148px]"
                options={[
                  { value: "auto", label: `自动 (${detectedLabel})` },
                  ...EDITOR_LANG_OPTIONS.map((l) => ({ value: l.id, label: l.label })),
                ]}
              />
            )}

            <button
              type="button"
              onClick={() => setWordWrap((w) => !w)}
              aria-pressed={wordWrap}
              className={clsx(
                "inline-flex items-center gap-1 rounded-lg border px-2 py-1.5 text-[13px] transition-colors",
                wordWrap
                  ? "border-sky-500/35 bg-sky-500/10 text-sky-300"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400 hover:text-zinc-200"
              )}
              title="切换自动换行"
            >
              <WrapText className="h-3.5 w-3.5" />
              换行
            </button>

            <button
              type="button"
              onClick={() => onDownload(file.path)}
              className="inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
            >
              <Download className="h-3.5 w-3.5" />
              下载
            </button>

            {!file.truncated && (
              <button
                type="button"
                disabled={saving}
                onClick={() => void triggerSave(false)}
                className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
              >
                {saving ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Save className="h-3.5 w-3.5" />}
                {editorMode === "vim" ? "保存 (:w)" : "保存 (Ctrl+S)"}
              </button>
            )}

            <button
              type="button"
              onClick={onClose}
              className="rounded-lg p-1.5 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
              aria-label="关闭"
              title="关闭编辑器"
            >
              <X className="h-4 w-4" />
            </button>
          </div>
        </div>

        {/* Editor Body */}
        <div className="mt-3 min-h-0 flex-1 overflow-hidden rounded-xl border border-zinc-800 bg-[#0b0b0f]">
          {editorMode === "plain" ? (
            <textarea
              ref={plainTextareaRef}
              value={draft}
              readOnly={Boolean(file.truncated)}
              wrap={wordWrap ? "soft" : "off"}
              onChange={(e) => setDraft(e.target.value)}
              onKeyDown={(e) => {
                if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") {
                  e.preventDefault();
                  void triggerSave(false);
                }
              }}
              spellCheck={false}
              className="h-full w-full resize-none overflow-auto bg-[#0b0b0f] p-3.5 font-mono text-xs leading-relaxed text-zinc-200 outline-none"
            />
          ) : (
            <div ref={cmHostRef} className="h-full w-full" />
          )}
        </div>

        {/* Bottom hint bar */}
        <div className="mt-2 flex shrink-0 flex-wrap items-center justify-between gap-2 text-[13px] text-zinc-500">
          <span>
            {editorMode === "vim"
              ? "Vim 模式：i 进入编辑，Esc 返回命令模式，/ 搜索，:w 保存，:wq 保存并退出"
              : editorMode === "standard"
                ? "常规模式：Ctrl+F / Cmd+F 搜索替换，Tab 缩进，Ctrl+S 保存"
                : "纯文本模式：Ctrl+S 快速保存"}
          </span>
          <span className="font-mono tabular-nums">{draft.split("\n").length} 行</span>
        </div>
      </div>
    </div>
  );
}
