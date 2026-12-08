import type { ServicesSnapshot, ServiceUnit } from "../types/backplane";

/**
 * 跨平台服务管理前端辅助（纯函数，供 NodeServicesView 消费）。
 *
 * 消费的后端冻结契约（web/src/types/backplane.ts 不改）：
 * - ServicesSnapshot.service_manager: "systemd" | "openrc" | "launchd" | "scm" | "unsupported"
 *   （缺省按 "systemd" 渲染，保证旧版 Linux Agent 向后兼容）
 * - ServicesSnapshot.platform_supported: boolean（false 时展示平台不支持横幅）
 * - ServicesSnapshot.capabilities: { unit_editor?, start_mode?, restart?, enable_disable?, logs? }
 */

export type ServiceManagerKind = "systemd" | "openrc" | "launchd" | "scm" | "unsupported";

export interface ServiceCapabilityFlags {
  unitEditor: boolean;
  startMode: boolean;
  restart: boolean;
  enableDisable: boolean;
  logs: boolean;
}

/** 根据主机 OS（node.host.os）在 snapshot 尚未到达前推断默认服务管理器。 */
export function inferServiceManagerFromOS(os?: string): ServiceManagerKind {
  const norm = (os ?? "").trim().toLowerCase();
  if (norm === "windows" || norm.startsWith("win")) return "scm";
  if (norm === "darwin" || norm.includes("mac")) return "launchd";
  return "systemd";
}

/** manager 缺省/未知时按 hostOS 或回退 systemd（旧版 Agent 无 service_manager 字段）。 */
export function resolveServiceManager(
  snapshot?: Pick<ServicesSnapshot, "service_manager"> | null,
  hostOS?: string
): ServiceManagerKind {
  const raw = snapshot?.service_manager;
  if (raw === "systemd" || raw === "openrc" || raw === "launchd" || raw === "scm" || raw === "unsupported") {
    return raw;
  }
  return inferServiceManagerFromOS(hostOS);
}

export const SERVICE_MANAGER_LABELS: Record<
  ServiceManagerKind,
  { badge: string; name: string; tabTitle: string; columnLabel: string; unitTerm: string; cls: string }
> = {
  systemd: {
    badge: "systemd",
    name: "systemd",
    tabTitle: "Systemd 服务",
    columnLabel: "服务单元",
    unitTerm: "服务单元",
    cls: "border-sky-500/35 bg-sky-500/10 text-sky-300",
  },
  openrc: {
    badge: "OpenRC",
    name: "OpenRC",
    tabTitle: "OpenRC 服务",
    columnLabel: "OpenRC 服务",
    unitTerm: "OpenRC 服务",
    cls: "border-teal-500/35 bg-teal-500/10 text-teal-300",
  },
  launchd: {
    badge: "launchd",
    name: "macOS launchd",
    tabTitle: "macOS launchd 服务",
    columnLabel: "Launchd 服务 (Label)",
    unitTerm: "Launchd 服务",
    cls: "border-violet-500/35 bg-violet-500/10 text-violet-300",
  },
  scm: {
    badge: "SCM",
    name: "Windows 服务 (SCM)",
    tabTitle: "Windows 服务",
    columnLabel: "Windows 服务 (显示名 / 服务名)",
    unitTerm: "Windows 服务",
    cls: "border-indigo-500/35 bg-indigo-500/10 text-indigo-300",
  },
  unsupported: {
    badge: "不支持",
    name: "不支持的平台",
    tabTitle: "系统服务",
    columnLabel: "服务名称",
    unitTerm: "服务名称",
    cls: "border-zinc-700 bg-zinc-800/70 text-zinc-400",
  },
};

/** 结合平台管理器返回列表与详情中服务的主展示名与副标识。 */
export function serviceDisplayTitle(
  manager: ServiceManagerKind,
  unit: Pick<ServiceUnit, "name" | "display_name">
): { primary: string; secondary?: string } {
  const disp = (unit.display_name ?? "").trim();
  if ((manager === "scm" || manager === "launchd") && disp && disp !== unit.name) {
    return { primary: disp, secondary: unit.name };
  }
  return {
    primary: unit.name,
    secondary: disp && disp !== unit.name ? disp : undefined,
  };
}

/** 各 manager 的默认能力表（与 Agent 端 capabilities 冻结值一致，供 capabilities 缺省时回退）。 */
const DEFAULT_CAPABILITIES: Record<ServiceManagerKind, ServiceCapabilityFlags> = {
  systemd: { unitEditor: true, startMode: true, restart: true, enableDisable: true, logs: true },
  openrc: { unitEditor: false, startMode: true, restart: true, enableDisable: true, logs: false },
  launchd: { unitEditor: false, startMode: true, restart: true, enableDisable: true, logs: true },
  scm: { unitEditor: false, startMode: true, restart: true, enableDisable: true, logs: true },
  unsupported: { unitEditor: false, startMode: false, restart: false, enableDisable: false, logs: false },
};

/** 内部能力键 → 后端 capabilities 冻结的 snake_case 键名。 */
const CAPABILITY_KEYS: Record<keyof ServiceCapabilityFlags, string> = {
  unitEditor: "unit_editor",
  startMode: "start_mode",
  restart: "restart",
  enableDisable: "enable_disable",
  logs: "logs",
};

export function resolveCapabilities(
  snapshot: Pick<ServicesSnapshot, "service_manager" | "capabilities">,
  manager: ServiceManagerKind = resolveServiceManager(snapshot)
): ServiceCapabilityFlags {
  const base = DEFAULT_CAPABILITIES[manager];
  const caps = snapshot.capabilities;
  if (!caps || typeof caps !== "object") return base;
  const pick = (key: keyof ServiceCapabilityFlags, def: boolean): boolean => {
    const v = caps[CAPABILITY_KEYS[key]];
    return typeof v === "boolean" ? v : def;
  };
  return {
    unitEditor: pick("unitEditor", base.unitEditor),
    startMode: pick("startMode", base.startMode),
    restart: pick("restart", base.restart),
    enableDisable: pick("enableDisable", base.enableDisable),
    logs: pick("logs", base.logs),
  };
}

/**
 * platform_supported === false 且 service_manager === "unsupported" 时判定为
 * 「平台不支持」场景，应展示横幅而非空列表假象。
 */
export function isPlatformUnsupported(
  snapshot: Pick<ServicesSnapshot, "service_manager" | "platform_supported">
): boolean {
  return snapshot.platform_supported === false && snapshot.service_manager === "unsupported";
}

/**
 * 平台不支持横幅文案。manager 明确为 unsupported 时给出通用说明；
 * 兼容未来带具体原因文案的返回（返回 undefined 表示无需横幅）。
 */
export function unsupportedBannerMessage(manager: ServiceManagerKind): string | null {
  if (manager !== "unsupported") return null;
  return "当前平台/环境暂无受支持的服务管理器（systemd / OpenRC / launchd / Windows SCM），服务列表不可用。";
}

/** 服务面板标题中按 manager 定制的「采集/加载」提示文案。 */
export function loadingHintText(manager: ServiceManagerKind): string {
  switch (manager) {
    case "openrc":
      return "正在加载 OpenRC 服务列表...";
    case "launchd":
      return "正在加载 launchd 服务列表...";
    case "scm":
      return "正在加载 Windows 服务列表...";
    case "unsupported":
      return "当前平台不支持服务列表...";
    default:
      return "正在加载 systemd 服务列表...";
  }
}

/** 日志面板顶部的来源提示（openrc 无日志后端时提示服务运行信息）。 */
export function logSourceHint(manager: ServiceManagerKind): string {
  switch (manager) {
    case "systemd":
      return "来源：journalctl（journald）";
    case "openrc":
      return "OpenRC 无统一日志后端，以下展示服务运行信息";
    case "launchd":
      return "来源：log show（unified log）";
    case "scm":
      return "来源：Windows EventLog（系统事件日志）";
    default:
      return "";
  }
}

/**
 * Backplane 核心服务名归一：小写化 + 去除 ".service" 后缀后比对。
 * 对齐后端 isCoreBackplaneService（Windows SCM，大小写不敏感且容忍
 * ".service" 后缀）与 launchd 核心 label 集合。
 */
const BACKPLANE_CORE_BASE_NAMES = new Set([
  "bp-agent",
  "backplaned",
  "bp-agent-prod",
  "backplane",
  "cn.itouc.backplane.bp-agent",
]);

const PROTECTED_CORE_UNITS = new Set([
  "ssh.service",
  "sshd.service",
  "systemd-networkd.service",
  "networkmanager.service",
  "networking.service",
  "systemd-journald.service",
  "systemd-resolved.service",
  "docker.service",
  "containerd.service",
  "pve-cluster.service",
  "pvedaemon.service",
  "pveproxy.service",
  "corosync.service",
]);

function normalizeCoreName(name: string): string {
  const base = name.trim().toLowerCase();
  return base.endsWith(".service") ? base.slice(0, -".service".length) : base;
}

/**
 * SCM 语义的核心判定：小写 + 去 ".service" 后缀归一后比对
 * （Backplane / BP-AGENT.SERVICE / bp-agent-prod 等变体均命中）。
 * launchd label 大小写敏感场景由后端 checkLaunchdControlPolicy 兑底。
 */
export function isBackplaneCoreUnit(name: string): boolean {
  return BACKPLANE_CORE_BASE_NAMES.has(normalizeCoreName(name));
}

export function isProtectedCoreUnit(name: string): boolean {
  const lower = name.trim().toLowerCase();
  return PROTECTED_CORE_UNITS.has(lower) || isBackplaneCoreUnit(name);
}

/**
 * 路线 A（纯前端）：受保护操作被后端策略拦截时的友好 toast 文案。
 * 命中核心/受保护语义（如「禁止停止或禁用」）时改写为清晰说明，
 * 其余后端错误原样透传。返回 null 表示无需改写。
 */
export function friendlyControlErrorMessage(raw: string, unit: string): string | null {
  const msg = raw.trim();
  if (!msg) return null;
  if (msg.includes("禁止停止或禁用") && msg.includes("仅允许重启")) {
    return `${unit || "该服务"} 为核心服务受保护，禁止停止/禁用，仅允许重启`;
  }
  if (msg.includes("SIP 保护路径")) {
    return `${unit || "目标 plist"} 位于 /System/（SIP 只读保护区），禁止任何改写，仅允许重启`;
  }
  return null;
}

/**
 * launchd 保护判定：核心 Backplane label 与 /System/ 下的 SIP 只读 plist
 * 仅允许重启（kickstart），禁止启动/停止/启用/禁用。
 */
export function launchdProtectionNotice(name: string): string | null {
  const trimmed = name.trim();
  if (isBackplaneCoreUnit(trimmed)) {
    return `禁止停止或禁用 Backplane 核心服务 (${trimmed})，仅允许重启`;
  }
  if (trimmed.startsWith("/System/")) {
    return `${trimmed} 位于 /System/（SIP 只读保护区），仅允许重启，禁止任何改写`;
  }
  return null;
}

export type ServiceControlOp = "start" | "stop" | "restart" | "reload" | "enable" | "disable";

/**
 * 能力驱动的可触发操作列表：reload 仅 systemd；unit_editor 由能力开关控制；
 * 受保护服务按既有策略仅保留 restart（stop/disable 转为确认流程）。
 */
export function availableControlOps(
  manager: ServiceManagerKind,
  caps: ServiceCapabilityFlags
): ServiceControlOp[] {
  const ops: ServiceControlOp[] = ["start", "stop"];
  if (caps.restart) ops.push("restart");
  if (manager === "systemd") ops.push("reload");
  if (caps.enableDisable) ops.push("enable", "disable");
  return ops;
}

export interface RowControlAccess {
  /** 是否为 Backplane 核心/关键基础服务（核心徽标与「仅可重启」占位展示依据） */
  isProtected: boolean;
  canStart: boolean;
  /** false 且 isActive 表示核心保护：展示「禁止关闭」占位而非停止按钮 */
  canStop: boolean;
  canRestart: boolean;
  canReload: boolean;
  canToggleAutostart: boolean;
  canEditUnit: boolean;
  canViewLogs: boolean;
  /** 停止/禁用等操作需二次确认（核心/关键基础服务） */
  needsConfirmStop: boolean;
  /** 重启需二次确认（Backplane 核心服务重启会短暂断开） */
  needsConfirmRestart: boolean;
  /** 核心保护提示文案（如「禁止停止或禁用...仅允许重启」），无则 null */
  protectionNotice: string | null;
}

export function rowControlAccess(
  svc: ServiceUnit,
  manager: ServiceManagerKind,
  caps: ServiceCapabilityFlags,
  nodeOnline: boolean
): RowControlAccess {
  const name = svc.name.trim();
  const isActive = svc.active_state === "active";
  const isCore = isBackplaneCoreUnit(name);
  const isProtected = isProtectedCoreUnit(name);

  let protectionNotice: string | null = null;
  if (manager === "launchd") {
    protectionNotice = launchdProtectionNotice(name);
  } else if (isCore) {
    protectionNotice = `禁止停止或禁用 Backplane 核心服务 (${name})，仅允许重启`;
  }

  const unitFileState = svc.unit_file_state ?? "";
  // launchd 保护策略更严格：核心 label 仅允许 kickstart 重启（start/stop/enable/disable 均禁止）；
  // systemd/openrc/scm 保持既有体验：核心服务 stop/disable 走确认流程，start 不禁。
  // 注：/System/ 前缀仅出现在 plist 路径语境，服务行 name 为 launchd label，不会命中。
  const startBlocked = manager === "launchd" && isCore;
  return {
    isProtected,
    canStart: !isActive && !startBlocked && nodeOnline,
    canStop: isActive && !isCore && !isProtected && nodeOnline,
    canRestart: caps.restart && nodeOnline,
    canReload: manager === "systemd" && nodeOnline && caps.restart,
    canToggleAutostart:
      caps.enableDisable &&
      !isCore &&
      (unitFileState === "enabled" || unitFileState === "disabled") &&
      nodeOnline,
    canEditUnit: caps.unitEditor && nodeOnline,
    canViewLogs: true,
    needsConfirmStop: isActive && isProtected && nodeOnline,
    needsConfirmRestart: isCore && caps.restart && nodeOnline,
    protectionNotice,
  };
}

/**
 * 启动类型展示文案：
 * - scm：Auto (自动) / Manual (手动) / Disabled (禁用) 友好标签
 * - launchd：Disabled 键状态映射为 已启用/已禁用（Disabled 键）
 * - systemd/openrc：沿用 enabled/disabled 文案；static 只读展示
 */
export function startModeLabel(
  manager: ServiceManagerKind,
  unit: Pick<ServiceUnit, "start_mode" | "unit_file_state">
): { label: string; known: boolean } {
  const raw = (unit.start_mode ?? "").trim().toLowerCase();
  if (manager === "scm") {
    switch (raw) {
      case "auto":
        return { label: "Auto (自动)", known: true };
      case "manual":
        return { label: "Manual (手动)", known: true };
      case "disabled":
        return { label: "Disabled (禁用)", known: true };
      default:
        return raw ? { label: raw, known: false } : { label: "-", known: false };
    }
  }
  if (manager === "launchd") {
    switch (raw) {
      case "enabled":
        return { label: "已启用 (Disabled=false)", known: true };
      case "disabled":
        return { label: "已禁用 (Disabled=true)", known: true };
      default:
        return raw ? { label: raw, known: false } : { label: "-", known: false };
    }
  }
  // systemd / openrc
  const state = raw || (unit.unit_file_state ?? "").trim().toLowerCase();
  switch (state) {
    case "enabled":
      return { label: "已开启", known: true };
    case "disabled":
      return { label: "未开启", known: true };
    case "static":
      return { label: "static（随依赖）", known: true };
    case "enabled-runtime":
    case "runtime-enabled":
      return { label: "运行时自启", known: true };
    case "masked":
      return { label: "已屏蔽 masked", known: true };
    default:
      return state ? { label: state, known: false } : { label: "-", known: false };
  }
}

/** 开机自启筛选计数/过滤用的 enabled 判定：跨 manager 归一。 */
export function isStartEnabled(unit: Pick<ServiceUnit, "start_mode" | "unit_file_state">): boolean {
  const sm = (unit.start_mode ?? "").trim().toLowerCase();
  if (sm) return sm === "enabled" || sm === "auto";
  const ufs = (unit.unit_file_state ?? "").trim().toLowerCase();
  return ufs === "enabled";
}

// ---- Windows EventLog / 日志级别映射 ----

/** Windows EventLog 级别名称（LevelDisplayName 小写后）归一到日志级别词汇。 */
const WINDOWS_EVENT_LEVEL_MAP: Record<string, string> = {
  critical: "crit",
  error: "err",
  warning: "warn",
  informational: "info",
  "information": "info",
  verbose: "debug",
  "success audit": "info",
  "failure audit": "err",
};

/** 事件级别原始值归一（供 matchesLogLevel / badge 色调共享的词汇表）。 */
export function normalizeEventLogLevel(level: string): string {
  const l = level.trim().toLowerCase();
  if (WINDOWS_EVENT_LEVEL_MAP[l]) return WINDOWS_EVENT_LEVEL_MAP[l];
  return l;
}

/**
 * 日志级别筛选匹配：先经 normalizeEventLogLevel 归一（Windows EventLog
 * LevelDisplayName → journald 词汇），再比对；filter 为组件侧 LogLevelFilter。
 * 注：normalizeEventLogLevel 已将 critical→crit、error→err 等归一，故
 * matchesLogLevel/logLevelBadgeTone 的字面分支对 EventLog 原始级别同样可达。
 */
export function matchesLogLevel(level: string, filter: string): boolean {
  const l = normalizeEventLogLevel(level);
  if (filter === "all") return true;
  if (filter === "critical") return l === "emerg" || l === "alert" || l === "crit" || l === "critical";
  return l === filter;
}

export function logLevelBadgeTone(level: string): string {
  switch (normalizeEventLogLevel(level)) {
    case "emerg":
    case "alert":
    case "crit":
    case "critical":
      return "border-rose-500/40 bg-rose-500/20 text-rose-300";
    case "err":
    case "error":
      return "border-red-500/40 bg-red-500/15 text-red-300";
    case "warn":
    case "warning":
      return "border-amber-500/40 bg-amber-500/15 text-amber-300";
    case "notice":
      return "border-cyan-500/35 bg-cyan-500/10 text-cyan-300";
    case "debug":
    case "verbose":
      return "border-zinc-700 bg-zinc-800/60 text-zinc-400";
    default:
      return "border-sky-500/30 bg-sky-500/10 text-sky-300";
  }
}

/** 服务名搜索命中：覆盖 name / display_name / description / PID。 */
export function serviceMatchesSearch(
  unit: Pick<ServiceUnit, "name" | "display_name" | "description" | "main_pid">,
  query: string
): boolean {
  const kw = query.trim().toLowerCase();
  if (!kw) return true;
  return (
    unit.name.toLowerCase().includes(kw) ||
    (unit.display_name ?? "").toLowerCase().includes(kw) ||
    (unit.description ?? "").toLowerCase().includes(kw) ||
    String(unit.main_pid || "").includes(kw)
  );
}