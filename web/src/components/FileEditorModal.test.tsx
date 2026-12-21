// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { FileReadResult } from "../types/backplane";
import { FileEditorModal } from "./FileEditorModal";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

const { editorFocusSpy, dispatchSpy } = vi.hoisted(() => ({
  editorFocusSpy: vi.fn(),
  dispatchSpy: vi.fn(),
}));

vi.mock("@codemirror/view", () => {
  class MockEditorView {
    static lineWrapping = {};
    static updateListener = { of: () => ({}) };
    static theme = () => ({});
    state = { doc: { toString: () => "line1\nline2" } };
    dom: HTMLElement;
    contentDOM: HTMLElement;

    constructor(cfg: { parent?: HTMLElement }) {
      this.dom = document.createElement("div");
      this.dom.className = "cm-editor";
      this.contentDOM = document.createElement("div");
      this.contentDOM.className = "cm-content";
      this.contentDOM.tabIndex = 0;
      this.dom.appendChild(this.contentDOM);
      cfg.parent?.appendChild(this.dom);
    }
    focus() {
      editorFocusSpy();
      this.contentDOM.focus();
    }
    dispatch(spec: unknown) {
      dispatchSpy(spec);
    }
    destroy() {
      this.dom.remove();
    }
  }
  return {
    EditorView: MockEditorView,
    drawSelection: () => ({}),
    highlightActiveLine: () => ({}),
    highlightActiveLineGutter: () => ({}),
    keymap: { of: () => ({}) },
    lineNumbers: () => ({}),
  };
});

vi.mock("@codemirror/state", () => ({
  Compartment: class {
    of(ext: unknown) {
      return ext;
    }
    reconfigure(ext: unknown) {
      return ext;
    }
  },
  EditorState: {
    create: (cfg: unknown) => cfg,
    readOnly: { of: () => ({}) },
  },
}));

vi.mock("@codemirror/commands", () => ({
  defaultKeymap: [],
  history: () => ({}),
  historyKeymap: [],
  indentWithTab: {},
}));
vi.mock("@codemirror/language", () => ({
  bracketMatching: () => ({}),
  foldGutter: () => ({}),
  indentOnInput: () => ({}),
  StreamLanguage: { define: () => ({}) },
}));
vi.mock("@codemirror/search", () => ({
  search: () => ({}),
  searchKeymap: [],
  highlightSelectionMatches: () => ({}),
}));
vi.mock("@codemirror/theme-one-dark", () => ({ oneDark: {} }));
vi.mock("@codemirror/lang-cpp", () => ({ cpp: () => ({}) }));
vi.mock("@codemirror/lang-css", () => ({ css: () => ({}) }));
vi.mock("@codemirror/lang-go", () => ({ go: () => ({}) }));
vi.mock("@codemirror/lang-html", () => ({ html: () => ({}) }));
vi.mock("@codemirror/lang-javascript", () => ({ javascript: () => ({}) }));
vi.mock("@codemirror/lang-json", () => ({ json: () => ({}) }));
vi.mock("@codemirror/lang-markdown", () => ({ markdown: () => ({}) }));
vi.mock("@codemirror/lang-python", () => ({ python: () => ({}) }));
vi.mock("@codemirror/lang-rust", () => ({ rust: () => ({}) }));
vi.mock("@codemirror/lang-sql", () => ({ sql: () => ({}) }));
vi.mock("@codemirror/lang-xml", () => ({ xml: () => ({}) }));
vi.mock("@codemirror/lang-yaml", () => ({ yaml: () => ({}) }));
vi.mock("@codemirror/legacy-modes/mode/diff", () => ({ diff: {} }));
vi.mock("@codemirror/legacy-modes/mode/dockerfile", () => ({ dockerFile: {} }));
vi.mock("@codemirror/legacy-modes/mode/nginx", () => ({ nginx: {} }));
vi.mock("@codemirror/legacy-modes/mode/powershell", () => ({ powerShell: {} }));
vi.mock("@codemirror/legacy-modes/mode/properties", () => ({ properties: {} }));
vi.mock("@codemirror/legacy-modes/mode/protobuf", () => ({ protobuf: {} }));
vi.mock("@codemirror/legacy-modes/mode/shell", () => ({ shell: {} }));
vi.mock("@codemirror/legacy-modes/mode/toml", () => ({ toml: {} }));
vi.mock("@replit/codemirror-vim", () => ({
  Vim: { defineEx: vi.fn() },
  vim: () => ({}),
}));

const sampleFile: FileReadResult = {
  path: "/etc/hosts",
  size: 12,
  mode_octal: "0644",
  content: "line1\nline2",
  is_binary: false,
};

let root: Root | null = null;
let container: HTMLElement | null = null;

beforeEach(() => {
  editorFocusSpy.mockClear();
  dispatchSpy.mockClear();
  window.localStorage.clear();
});

afterEach(() => {
  if (root) {
    act(() => root!.unmount());
    root = null;
  }
  container?.remove();
  container = null;
});

describe("FileEditorModal Vim 模式焦点与 Escape 行为", () => {
  it("点击切换到 Vim 模式后自动将焦点交还给编辑器，且编辑器内按 Esc 不关闭弹窗", async () => {
    const onClose = vi.fn();
    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root!.render(
        createElement(FileEditorModal, {
          file: sampleFile,
          saving: false,
          onSave: async () => true,
          onDownload: () => {},
          onClose,
        })
      );
    });

    const vimBtn = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent?.trim() === "Vim"
    ) as HTMLButtonElement;
    expect(vimBtn).toBeDefined();

    const callsBeforeSwitch = editorFocusSpy.mock.calls.length;
    await act(async () => {
      vimBtn.focus();
      vimBtn.click();
    });
    expect(editorFocusSpy.mock.calls.length).toBeGreaterThan(callsBeforeSwitch);
    const cmContent = container.querySelector(".cm-content") as HTMLElement;
    expect(document.activeElement).toBe(cmContent);

    // Vim 模式下焦点在编辑器内按 Esc 不关闭弹窗
    act(() => {
      cmContent.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    });
    expect(onClose).not.toHaveBeenCalled();

    // 焦点移出编辑器（如顶栏关闭按钮）时按 Esc 仍可关闭弹窗
    const closeBtn = container.querySelector('button[aria-label="关闭"]') as HTMLButtonElement;
    act(() => {
      closeBtn.focus();
      closeBtn.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    });
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});
