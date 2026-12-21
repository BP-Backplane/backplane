import { useCallback, useEffect, useRef, useState } from "react";
import clsx from "clsx";
import { FitAddon } from "@xterm/addon-fit";
import { Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { Minus, Plus, RefreshCw, Terminal as TerminalIcon, Trash2, X } from "lucide-react";
import type { ExecTarget, ExecTargetType, NodeRecord } from "../types/backplane";
import { ExecTargetSelector, targetKey, useExecTargets } from "./ExecTargetSelector";

interface NodeTerminalViewProps {
  node: NodeRecord;
}

type WindowsShellKind = "powershell" | "cmd";

interface TermTab {
  id: string;
  targetType: ExecTargetType;
  targetID: string;
  title: string;
  shell?: WindowsShellKind;
  nonce: number;
}

export function NodeTerminalView({ node }: NodeTerminalViewProps) {
  const isOnline = node.status === "online";
  const isWindowsHost = (node.host?.os || "").toLowerCase().includes("windows");
  const { targets, loading: targetsLoading, refreshTargets } = useExecTargets(node.id, isOnline);

  const [winShell, setWinShell] = useState<WindowsShellKind>("powershell");
  const [tabs, setTabs] = useState<TermTab[]>([
    {
      id: "tab-1",
      targetType: "host",
      targetID: "",
      title: "宿主机",
      shell: isWindowsHost ? "powershell" : undefined,
      nonce: 0,
    },
  ]);
  const [activeTabId, setActiveTabId] = useState("tab-1");
  const [nextTargetKey, setNextTargetKey] = useState("host:");
  const [fontSize, setFontSize] = useState(13);
  const [connStates, setConnStates] = useState<Record<string, "connecting" | "connected" | "closed">>({});
  const nextIdRef = useRef(2);
  const activeTab = tabs.find((t) => t.id === activeTabId) ?? tabs[0];

  // Reset tabs when switching node
  useEffect(() => {
    setWinShell("powershell");
    setTabs([
      {
        id: "tab-1",
        targetType: "host",
        targetID: "",
        title: "宿主机",
        shell: isWindowsHost ? "powershell" : undefined,
        nonce: 0,
      },
    ]);
    setActiveTabId("tab-1");
    setNextTargetKey("host:");
    setConnStates({});
  }, [node.id, isWindowsHost]);

  const openNewTab = (tType: ExecTargetType, tID: string, label: string) => {
    const id = `tab-${nextIdRef.current++}`;
    setTabs((prev) => [
      ...prev,
      {
        id,
        targetType: tType,
        targetID: tID,
        title: label,
        shell: isWindowsHost && tType === "host" ? winShell : undefined,
        nonce: 0,
      },
    ]);
    setActiveTabId(id);
  };

  const closeTab = (id: string) => {
    setTabs((prev) => {
      if (prev.length <= 1) return prev;
      const filtered = prev.filter((t) => t.id !== id);
      if (activeTabId === id) {
        setActiveTabId(filtered[filtered.length - 1].id);
      }
      return filtered;
    });
  };

  const reconnectActive = () => {
    if (!activeTab) return;
    setTabs((prev) =>
      prev.map((t) => (t.id === activeTab.id ? { ...t, nonce: t.nonce + 1 } : t))
    );
  };

  const switchActiveTarget = (target: { type: ExecTargetType; id: string; label: string }) => {
    setNextTargetKey(targetKey(target.type, target.id));
    if (!activeTab) return;
    setTabs((prev) =>
      prev.map((t) =>
        t.id === activeTab.id
          ? {
              ...t,
              targetType: target.type,
              targetID: target.id,
              title: target.label,
              shell: isWindowsHost && target.type === "host" ? t.shell ?? winShell : undefined,
              nonce: t.nonce + 1,
            }
          : t
      )
    );
  };

  const switchWindowsShell = (nextShell: WindowsShellKind) => {
    setWinShell(nextShell);
    if (!activeTab || activeTab.targetType !== "host") return;
    if ((activeTab.shell ?? "powershell") === nextShell) return;
    setTabs((prev) =>
      prev.map((t) =>
        t.id === activeTab.id ? { ...t, shell: nextShell, nonce: t.nonce + 1 } : t
      )
    );
  };

  const runningContainers = targets.filter((t) => t.type !== "host" && t.status.toLowerCase() === "running");

  return (
    <div className="space-y-3">
      {/* Toolbar */}
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-3.5 py-2.5">
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-xs font-medium text-zinc-400">当前目标</span>
          <ExecTargetSelector
            targets={targets}
            valueKey={activeTab ? targetKey(activeTab.targetType, activeTab.targetID) : nextTargetKey}
            onChange={switchActiveTarget}
            onRefresh={() => void refreshTargets()}
            loading={targetsLoading}
            onlyRunning
          />

          <button
            type="button"
            disabled={!isOnline}
            onClick={() => {
              const found = targets.find((t) => targetKey(t.type, t.id) === nextTargetKey);
              if (found) {
                openNewTab(found.type, found.type === "host" ? "" : found.id, found.type === "host" ? "宿主机" : found.name || found.id);
              } else {
                openNewTab("host", "", "宿主机");
              }
            }}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-sky-500/35 bg-sky-500/10 px-2.5 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20 disabled:opacity-40"
          >
            <Plus className="h-3.5 w-3.5" />
            新建标签
          </button>

          {isWindowsHost && (!activeTab || activeTab.targetType === "host") && (
            <div
              className="inline-flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-[13px]"
              role="group"
              aria-label="Windows 终端 Shell 切换"
            >
              {(
                [
                  { id: "powershell", label: "PowerShell" },
                  { id: "cmd", label: "CMD" },
                ] as const
              ).map((item) => {
                const currentShell = activeTab?.shell ?? winShell;
                const selected = currentShell === item.id;
                return (
                  <button
                    key={item.id}
                    type="button"
                    disabled={!isOnline}
                    onClick={() => switchWindowsShell(item.id)}
                    className={clsx(
                      "rounded-md px-2.5 py-1 font-mono font-medium transition-colors disabled:opacity-40",
                      selected
                        ? "bg-sky-500/20 text-sky-200"
                        : "text-zinc-400 hover:text-zinc-200"
                    )}
                  >
                    {item.label}
                  </button>
                );
              })}
            </div>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          {activeTab && (
            <span
              className={clsx(
                "mr-1 inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[13px]",
                connStates[activeTab.id] === "connected"
                  ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-300"
                  : connStates[activeTab.id] === "connecting"
                    ? "border-amber-500/30 bg-amber-500/10 text-amber-300"
                    : "border-zinc-700 bg-zinc-800 text-zinc-400"
              )}
            >
              <span
                className={clsx(
                  "h-1.5 w-1.5 rounded-full",
                  connStates[activeTab.id] === "connected"
                    ? "bg-emerald-400"
                    : connStates[activeTab.id] === "connecting"
                      ? "bg-amber-400 animate-pulse"
                      : "bg-zinc-500"
                )}
              />
              {connStates[activeTab.id] === "connected"
                ? "已连接"
                : connStates[activeTab.id] === "connecting"
                  ? "连接中..."
                  : "已断开"}
            </span>
          )}

          <div className="inline-flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5">
            <button
              type="button"
              onClick={() => setFontSize((s) => Math.max(11, s - 1))}
              title="缩小字号"
              className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
            >
              <Minus className="h-3.5 w-3.5" />
            </button>
            <span className="px-1.5 font-mono text-[13px] tabular-nums text-zinc-300">{fontSize}px</span>
            <button
              type="button"
              onClick={() => setFontSize((s) => Math.min(20, s + 1))}
              title="放大字号"
              className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
            >
              <Plus className="h-3.5 w-3.5" />
            </button>
          </div>

          <button
            type="button"
            disabled={!isOnline}
            onClick={reconnectActive}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:text-zinc-100 disabled:opacity-40"
          >
            <RefreshCw className="h-3.5 w-3.5" />
            重连
          </button>
        </div>
      </div>

      {/* Quick running container chips for 1-click LXC / Docker shell */}
      {runningContainers.length > 0 && (
        <div className="flex flex-wrap items-center gap-1.5 px-1 text-[13px]">
          <span className="text-zinc-500">快捷直连容器:</span>
          {runningContainers.map((c: ExecTarget) => (
            <button
              key={targetKey(c.type, c.id)}
              type="button"
              disabled={!isOnline}
              onClick={() => openNewTab(c.type, c.id, c.name || c.id)}
              className="bp-btn inline-flex items-center gap-1.5 rounded-md border border-zinc-800 bg-zinc-900/80 px-2 py-0.5 font-mono text-[13px] text-zinc-300 hover:border-sky-500/40 hover:text-sky-200 disabled:opacity-40"
            >
              <span className="rounded bg-zinc-800 px-1 text-xs uppercase text-zinc-400">
                {c.engine === "pve-lxc" ? `LXC#${c.id}` : c.type}
              </span>
              <span>{c.name}</span>
            </button>
          ))}
        </div>
      )}

      {/* Session Tabs + Xterm Viewport */}
      <div className="overflow-hidden rounded-xl border border-zinc-800/90 bg-[#0b0b0f]">
        <div className="flex items-center gap-1 overflow-x-auto border-b border-zinc-800/80 bg-zinc-900/80 px-2.5 pt-2">
          {tabs.map((tab) => {
            const active = tab.id === activeTab?.id;
            return (
              <div
                key={tab.id}
                onClick={() => setActiveTabId(tab.id)}
                className={clsx(
                  "group flex cursor-pointer items-center gap-2 rounded-t-lg border-x border-t px-3 py-1.5 text-xs transition-colors",
                  active
                    ? "border-zinc-700/80 bg-[#0b0b0f] font-medium text-zinc-100"
                    : "border-transparent text-zinc-400 hover:bg-zinc-800/50 hover:text-zinc-200"
                )}
              >
                <TerminalIcon className={clsx("h-3.5 w-3.5", active ? "text-sky-400" : "text-zinc-500")} />
                <span className="max-w-[160px] truncate">{tab.title}</span>
                {tab.targetType === "host" && isWindowsHost && (
                  <span className="rounded bg-zinc-800 px-1 font-mono text-xs uppercase text-sky-300">
                    {tab.shell === "cmd" ? "CMD" : "PS"}
                  </span>
                )}
                {tab.targetType !== "host" && (
                  <span className="rounded bg-zinc-800 px-1 font-mono text-xs uppercase text-zinc-400">
                    {tab.targetType}
                  </span>
                )}
                {tabs.length > 1 && (
                  <button
                    type="button"
                    onClick={(e) => {
                      e.stopPropagation();
                      closeTab(tab.id);
                    }}
                    className="rounded p-0.5 text-zinc-500 hover:bg-zinc-800 hover:text-zinc-200"
                    title="关闭终端标签"
                  >
                    <X className="h-3 w-3" />
                  </button>
                )}
              </div>
            );
          })}
        </div>

        {!isOnline ? (
          <div className="flex h-[540px] items-center justify-center text-xs text-zinc-500">
            节点当前离线，Agent 重连后即可开启交互终端
          </div>
        ) : (
          <div className="relative h-[560px] w-full">
            {tabs.map((tab) => (
              <TerminalPane
                key={`${node.id}-${tab.id}-${tab.nonce}`}
                nodeId={node.id}
                tab={tab}
                active={tab.id === activeTab?.id}
                fontSize={fontSize}
                onStateChange={(st) => setConnStates((prev) => ({ ...prev, [tab.id]: st }))}
              />
            ))}
          </div>
        )}
      </div>
    </div>
  );
}

function TerminalPane({
  nodeId,
  tab,
  active,
  fontSize,
  onStateChange,
}: {
  nodeId: string;
  tab: TermTab;
  active: boolean;
  fontSize: number;
  onStateChange: (state: "connecting" | "connected" | "closed") => void;
}) {
  const rootRef = useRef<HTMLDivElement | null>(null);
  const containerRef = useRef<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const onStateRef = useRef(onStateChange);
  onStateRef.current = onStateChange;
  // WebSocket onopen 与延迟聚焦定时器都异步触发，而连接 effect 的闭包捕获的是
  // 挂载时的 active 值；用 ref 实时追踪最新激活状态，供焦点守卫判断。
  const activeRef = useRef(active);
  activeRef.current = active;

  const sendResize = useCallback((cols: number, rows: number) => {
    const ws = wsRef.current;
    if (ws && ws.readyState === WebSocket.OPEN && cols > 0 && rows > 0) {
      ws.send(JSON.stringify({ type: "resize", cols, rows }));
    }
  }, []);

  useEffect(() => {
    const el = containerRef.current;
    if (!el) return;

    const term = new Terminal({
      cursorBlink: true,
      fontSize,
      fontFamily: '"JetBrains Mono", "Cascadia Code", Consolas, Menlo, monospace',
      theme: {
        background: "#0b0b0f",
        foreground: "#e4e4e7",
        cursor: "#38bdf8",
        selectionBackground: "rgba(56, 189, 248, 0.25)",
        black: "#18181b",
        brightBlack: "#52525b",
        red: "#f87171",
        brightRed: "#fca5a5",
        green: "#34d399",
        brightGreen: "#6ee7b7",
        yellow: "#fbbf24",
        brightYellow: "#fcd34d",
        blue: "#60a5fa",
        brightBlue: "#93c5fd",
        magenta: "#c084fc",
        brightMagenta: "#d8b4fe",
        cyan: "#22d3ee",
        brightCyan: "#67e8f9",
        white: "#e4e4e7",
        brightWhite: "#fafafa",
      },
      scrollback: 5000,
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    // 拦截 DA2（CSI > c / Vim t_RV）：xterm.js 默认应答 \x1b[>0;276;0c 会触发
    // vim.basic（TERM=xterm-256color）启用高版本 xterm 扩展模式并在 WebSocket 异步链路下
    // 导致方向键与 Esc/: 无响应；拦截后退回稳健的 xterm-256color 行为。
    const da2Sub = term.parser?.registerCsiHandler?.({ prefix: ">", final: "c" }, () => true);
    term.open(el);
    try {
      fit.fit();
    } catch {
      // ignore initial layout before visible
    }
    termRef.current = term;
    fitRef.current = fit;

    onStateRef.current("connecting");
    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    const qs = new URLSearchParams({
      target_type: tab.targetType,
      target_id: tab.targetID,
      cols: String(Math.max(40, term.cols || 100)),
      rows: String(Math.max(12, term.rows || 30)),
    });
    if (tab.shell) {
      qs.set("shell", tab.shell);
    }
    const ws = new WebSocket(`${proto}//${window.location.host}/api/v1/nodes/${encodeURIComponent(nodeId)}/terminal?${qs.toString()}`);
    ws.binaryType = "arraybuffer";
    wsRef.current = ws;

    ws.onopen = () => {
      onStateRef.current("connected");
      try {
        fit.fit();
        sendResize(term.cols, term.rows);
      } catch {
        // ignore
      }
      // WebSocket onopen 可能延迟数十到数百毫秒才触发，期间用户可能已切走标签。
      // 只有当前激活的 pane 才抢占焦点，后台 pane 静默完成连接。
      if (activeRef.current) {
        term.focus();
      }
    };

    ws.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        term.write(new Uint8Array(ev.data));
        return;
      }
      if (typeof ev.data === "string") {
        try {
          const parsed = JSON.parse(ev.data);
          if (parsed?.type === "error" && parsed?.message) {
            term.writeln(`\r\n\x1b[31m[终端错误] ${String(parsed.message)}\x1b[0m`);
            return;
          }
        } catch {
          // treat as raw text
        }
        term.write(ev.data);
      }
    };

    ws.onclose = () => {
      onStateRef.current("closed");
      term.writeln("\r\n\x1b[90m[连接已关闭]\x1b[0m");
    };

    ws.onerror = () => {
      onStateRef.current("closed");
    };

    const dataSub = term.onData((d) => {
      // 后台 pane 若残留焦点（旧浏览器无 inert、焦点意外滞留），按键不得写入其会话。
      if (!activeRef.current) return;
      if (ws.readyState === WebSocket.OPEN) {
        ws.send(JSON.stringify({ type: "input", data: d }));
      }
    });

    const resizeSub = term.onResize(({ cols, rows }) => {
      sendResize(cols, rows);
    });

    const ro =
      typeof ResizeObserver !== "undefined"
        ? new ResizeObserver(() => {
            try {
              fit.fit();
            } catch {
              // ignore hidden tab resize
            }
          })
        : null;
    ro?.observe(el);

    return () => {
      ro?.disconnect();
      da2Sub?.dispose();
      dataSub.dispose();
      resizeSub.dispose();
      ws.close();
      term.dispose();
      wsRef.current = null;
      termRef.current = null;
      fitRef.current = null;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nodeId, tab.id, tab.targetType, tab.targetID, tab.shell, tab.nonce]);

  useEffect(() => {
    if (termRef.current) {
      termRef.current.options.fontSize = fontSize;
      try {
        fitRef.current?.fit();
      } catch {
        // ignore
      }
    }
  }, [fontSize]);

  // 切换到激活标签时等一拍布局再 fit 并聚焦；
  // 失活/卸载时必须取消定时器，否则延迟到点的聚焦会把后台 pane 的键盘抢走。
  useEffect(() => {
    if (!active) return;
    const timer = window.setTimeout(() => {
      try {
        fitRef.current?.fit();
        termRef.current?.focus();
      } catch {
        // ignore
      }
    }, 30);
    return () => window.clearTimeout(timer);
  }, [active]);

  // 隐藏的 pane 不得持有键盘焦点：若有焦点滞留在本 pane 内（如清屏按钮、
  // xterm textarea），切走时主动移出，避免按键落入后台终端。
  useEffect(() => {
    if (active) return;
    const root = rootRef.current;
    const focused = document.activeElement;
    if (root && focused instanceof Node && root.contains(focused)) {
      (focused as HTMLElement).blur();
    }
    termRef.current?.blur();
  }, [active]);

  return (
    <div
      ref={rootRef}
      className={clsx(
        "absolute inset-0 flex flex-col p-2",
        active ? "z-10 opacity-100" : "pointer-events-none z-0 opacity-0"
      )}
      inert={!active}
    >
      <div className="mb-1 flex items-center justify-end gap-1.5">
        <button
          type="button"
          onClick={() => {
            termRef.current?.clear();
            termRef.current?.focus();
          }}
          className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-xs text-zinc-500 hover:bg-zinc-800 hover:text-zinc-300"
          title="清屏"
        >
          <Trash2 className="h-3 w-3" />
          清屏
        </button>
      </div>
      <div
        ref={containerRef}
        onMouseDown={() => termRef.current?.focus()}
        className="min-h-0 flex-1 overflow-hidden"
      />
    </div>
  );
}
