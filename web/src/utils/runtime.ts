import type {
  RuntimeEngine,
  RuntimeEngineInfo,
  RuntimeInstance,
  RuntimeOp,
} from "../types/backplane";

// ---------------------------------------------------------------------------
// 容器与 VM 运行时视图纯函数（T6 前端，第 3 轮 Wave 2）。
//
// 与 Go 侧 pkg/protocol/runtime.go 的校验器对齐（前端提前收敛参数尽早给出中文
// 错误提示，Agent 侧仍会二次裁决——两边规则不一致时以 Go 侧为准）：
//   - ValidateRuntimeInstanceID 正则 ^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$；
//   - ValidateRuntimeLogsRequest：engine 仅 docker/podman、tail 0 或缺省用 100、
//     负数或 >500 拒绝；
//   - ValidateRuntimeControlRequest：engine 5 枚举 + op 3 枚举 + 实例 ID 白名单。
//
// 请求辅助类型 RuntimeLogsRequest / RuntimeControlRequest 按任务边界声明在本
// 文件（冻结契约 types/backplane.ts 只含结果类型，禁止改动）。
// ---------------------------------------------------------------------------

/** runtime_logs 请求体（Go: protocol.RuntimeLogsRequest，snake_case json tag 对齐）。 */
export interface RuntimeLogsRequest {
  engine: RuntimeEngine; // 仅允许 docker/podman（VM 引擎不支持日志拉取）
  container: string;
  tail: number; // 0 或缺省用 100；负数或 >500 拒绝
}

/** runtime_control 请求体（Go: protocol.RuntimeControlRequest，snake_case json tag 对齐）。 */
export interface RuntimeControlRequest {
  engine: RuntimeEngine; // 5 引擎枚举白名单
  op: RuntimeOp; // 仅 start/stop/restart
  instance: string;
}

// 与 Go runtimeDefaultLogsTail / runtimeMaxLogsTail 对齐
export const RUNTIME_LOGS_TAIL_DEFAULT = 100;
export const RUNTIME_LOGS_TAIL_MIN = 1;
export const RUNTIME_LOGS_TAIL_MAX = 500;

/** 日志抽屉 tail 档位（UI 快选按钮）。 */
export const RUNTIME_TAIL_OPTIONS = [100, 200, 500] as const;

/** 运行时引擎 5 枚举白名单（Go: RuntimeEngine* 常量，大小写敏感）。 */
export const RUNTIME_ENGINES: RuntimeEngine[] = ["docker", "podman", "virsh", "qm", "pct"];

/** 仅 docker/podman 有容器日志语义（Go: ValidateRuntimeLogsRequest）。 */
export const RUNTIME_LOG_ENGINES: RuntimeEngine[] = ["docker", "podman"];

/** 控制动作 3 枚举（Go: RuntimeOp* 常量；rm/destroy/exec 等永不入列）。 */
export const RUNTIME_OPS: RuntimeOp[] = ["start", "stop", "restart"];

/** 引擎中文短标签（引擎卡片/徽章展示用）。 */
export const RUNTIME_ENGINE_LABELS: Record<RuntimeEngine, string> = {
  docker: "Docker 容器",
  podman: "Podman 容器",
  virsh: "libvirt/KVM",
  qm: "PVE QEMU 虚拟机",
  pct: "PVE LXC 容器",
};

// ----------------------------------------------------------------------------
// 引擎可用性 / 日志支持判断
// ----------------------------------------------------------------------------

/** 引擎是否支持日志拉取（仅 docker/podman）。 */
export function runtimeEngineSupportsLogs(engine: string): boolean {
  return engine === "docker" || engine === "podman";
}

/** 引擎是否在 5 枚举白名单内（大小写敏感，"Docker" 亦拒绝）。 */
export function isRuntimeEngine(value: string): value is RuntimeEngine {
  return (RUNTIME_ENGINES as string[]).includes(value);
}

/** 控制动作是否合法（3 枚举白名单）。 */
export function isRuntimeOp(value: string): value is RuntimeOp {
  return (RUNTIME_OPS as string[]).includes(value);
}

/**
 * 引擎展示态归一化："available" 可用 / "unavailable" 未安装或不可用。
 * 供引擎卡片徽章分类使用（区别于实例状态归一化）。
 */
export type RuntimeEngineAvailState = "available" | "unavailable";

export function runtimeEngineAvailState(info: Pick<RuntimeEngineInfo, "available">): RuntimeEngineAvailState {
  return info.available ? "available" : "unavailable";
}

/** 引擎可用态中文短标签。 */
export function runtimeEngineAvailStateText(state: RuntimeEngineAvailState): string {
  return state === "available" ? "可用" : "未检测到";
}

/** 引擎可用态徽章/卡片 Tailwind 配色（不可用必须灰色弱化、区别于错误态）。 */
export function runtimeEngineAvailStateTone(state: RuntimeEngineAvailState): string {
  return state === "available"
    ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
    : "border-zinc-700 bg-zinc-800/60 text-zinc-500";
}

/**
 * 空态判定：全部引擎 available===false 时视为「未检测到任何容器/虚拟化运行时」。
 * engines 为空数组同样按空态处理（节点未返回引擎信息）。
 */
export function runtimeAllEnginesUnavailable(engines: RuntimeEngineInfo[] | null | undefined): boolean {
  if (!engines || engines.length === 0) return true;
  return engines.every((e) => !e.available);
}

/**
 * 引擎状态展示表：固定 5 枚举顺序输出，Agent 未返回的引擎补 available=false
 * 且版本为空（避免列表顺序抖动、缺失引擎无展示）。
 */
export function runtimeEngineDisplayList(engines: RuntimeEngineInfo[] | null | undefined): RuntimeEngineInfo[] {
  const byEngine = new Map<string, RuntimeEngineInfo>();
  for (const info of engines ?? []) {
    if (isRuntimeEngine(info.engine) && !byEngine.has(info.engine)) {
      byEngine.set(info.engine, info);
    }
  }
  return RUNTIME_ENGINES.map(
    (engine) => byEngine.get(engine) ?? { engine, available: false, version: "" }
  );
}

// ----------------------------------------------------------------------------
// 实例状态归一化
// ----------------------------------------------------------------------------

/** 实例状态三态："running" 运行中 / "stopped" 已停止 / "other" 其他（暂停/僵尸/未知等）。 */
export type RuntimeInstanceState = "running" | "stopped" | "other";

/**
 * 实例原始状态串归一化（小写匹配，覆盖 docker/podman/libvirt/PVE 常见状态词）：
 *   - running：running / up / active / running 变体
 *   - stopped：stopped / exited / dead / inactive / not-running / shutoff
 *   - other：paused（含 paused (user) 变体）/ 其他一切未知状态
 */
export function runtimeInstanceState(raw?: string | null): RuntimeInstanceState {
  const s = (raw ?? "").trim().toLowerCase();
  if (!s) return "other";
  switch (s) {
    case "running":
    case "up":
    case "active":
    case "running (ephemeral)":
      return "running";
    case "stopped":
    case "exited":
    case "dead":
    case "inactive":
    case "not-running":
    case "shutoff":
      return "stopped";
    default:
      return "other";
  }
}

/** 三态中文短标签。 */
export function runtimeInstanceStateText(state: RuntimeInstanceState): string {
  switch (state) {
    case "running":
      return "运行中";
    case "stopped":
      return "已停止";
    default:
      return "其他";
  }
}

/** 三态徽章 Tailwind 配色（未知态必须灰色，避免误导为异常）。 */
export function runtimeInstanceStateTone(state: RuntimeInstanceState): string {
  switch (state) {
    case "running":
      return "border-emerald-500/40 bg-emerald-500/15 text-emerald-300";
    case "stopped":
      return "border-zinc-600 bg-zinc-800/70 text-zinc-400";
    default:
      return "border-amber-500/40 bg-amber-500/15 text-amber-300";
  }
}

/**
 * 控制按钮可用性：start 仅对非运行态开放；stop/restart 仅对运行中/其他
 * （暂停等）状态开放——已停止实例不再重复 stop/restart。返回 null 表示可
 * 下发，否则为禁用原因（中文提示）。
 */
export function runtimeControlHint(instance: RuntimeInstance, op: RuntimeOp): string | null {
  const state = runtimeInstanceState(instance.status);
  if (op === "start") {
    return state === "running" ? "实例已在运行中" : null;
  }
  if (state === "stopped") return "实例已停止，无法执行该动作";
  return null; // stop / restart 对 running/other 均可下发
}

// ----------------------------------------------------------------------------
// 参数安全校验（与 Go ValidateRuntime* 同语义的前端预检）
// ----------------------------------------------------------------------------

// Go runtimeInstanceIDPattern 同款正则：首字符字母/数字，后续仅
// [a-zA-Z0-9_.-]，总长 1..128。"-"/"--" 开头被首字符规则天然拒绝（防注入
// 引擎选项如 "-rf"），正则外任何字符（shell 元字符/空白/CR/LF/中文等）亦拒绝。
const RUNTIME_INSTANCE_ID_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$/;

/**
 * 实例 ID 预检（对齐 Go ValidateRuntimeInstanceID）：返回中文错误信息，
 * 合法返回 null。
 */
export function validateRuntimeInstanceId(raw: string): string | null {
  if (!raw) return "实例 ID 不能为空";
  if (raw.startsWith("-")) return `非法实例 ID "${raw}"：不得以 - 开头（防止被当作引擎选项）`;
  if (!RUNTIME_INSTANCE_ID_PATTERN.test(raw)) {
    return `非法实例 ID "${raw}"：须匹配 ^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$（禁止危险字符/空白/超长）`;
  }
  return null;
}

/**
 * tail 校验/收敛（对齐 Go ValidateRuntimeLogsRequest 语义）：
 *   - undefined / null / 0 / 空串 → 默认 100（收敛，不报错）；
 *   - 非有限数、负数、>500 → 中文错误（拒绝，不静默截断）。
 */
export function validateRuntimeLogsTail(raw: number | string | undefined | null): number | { error: string } {
  if (raw === undefined || raw === null) return RUNTIME_LOGS_TAIL_DEFAULT;
  const s = String(raw).trim();
  if (s === "" || s === "0") return RUNTIME_LOGS_TAIL_DEFAULT;
  if (!/^-?\d+$/.test(s)) return { error: `tail 必须是整数（收到 "${s}"）` };
  const t = Number(s);
  if (t < 0 || t > RUNTIME_LOGS_TAIL_MAX) {
    return { error: `非法 tail=${t}：合法范围 0..${RUNTIME_LOGS_TAIL_MAX}（0 或缺省用 ${RUNTIME_LOGS_TAIL_DEFAULT}）` };
  }
  return t;
}

/** buildRuntimeLogsRequest 的返回形态。 */
export type BuildLogsRequestResult =
  | { ok: false; error: string }
  | { ok: true; params: RuntimeLogsRequest };

/**
 * 校验并构造 runtime_logs 的 params（与 Go ValidateRuntimeLogsRequest 同语义）：
 * engine 仅 docker/podman、container 过实例 ID 白名单、tail 0/缺省归一 100、
 * 越界拒绝。
 */
export function buildRuntimeLogsRequest(input: {
  engine: string;
  container: string;
  tail?: number | string | null;
}): BuildLogsRequestResult {
  if (!runtimeEngineSupportsLogs(input.engine)) {
    return { ok: false, error: `日志拉取仅支持 docker/podman（${input.engine || "(空)"} 引擎不支持容器日志）` };
  }
  const container = input.container.trim();
  const idErr = validateRuntimeInstanceId(container);
  if (idErr) return { ok: false, error: idErr };
  const tail = validateRuntimeLogsTail(input.tail);
  if (typeof tail !== "number") return { ok: false, error: tail.error };
  return { ok: true, params: { engine: input.engine as RuntimeEngine, container, tail } };
}

/** buildRuntimeControlRequest 的返回形态。 */
export type BuildControlRequestResult =
  | { ok: false; error: string }
  | { ok: true; params: RuntimeControlRequest };

/**
 * 校验并构造 runtime_control 的 params（与 Go ValidateRuntimeControlRequest 同语义）：
 * engine 5 枚举 + op 3 枚举 + instance 过实例 ID 白名单。
 */
export function buildRuntimeControlRequest(input: {
  engine: string;
  op: string;
  instance: string;
}): BuildControlRequestResult {
  if (!isRuntimeEngine(input.engine)) {
    return { ok: false, error: `非法运行时引擎 "${input.engine}"：仅允许 docker/podman/virsh/qm/pct` };
  }
  if (!isRuntimeOp(input.op)) {
    return { ok: false, error: `非法控制动作 "${input.op}"：仅允许 start/stop/restart` };
  }
  const instance = input.instance.trim();
  const idErr = validateRuntimeInstanceId(instance);
  if (idErr) return { ok: false, error: idErr };
  return { ok: true, params: { engine: input.engine, op: input.op, instance } };
}

// ----------------------------------------------------------------------------
// 实例筛选 / 排序 / 内存格式化
// ----------------------------------------------------------------------------

export type RuntimeEngineFilter = "all" | RuntimeEngine;

/** 引擎筛选下拉元数据（全部 + 5 枚举）。 */
export const RUNTIME_ENGINE_FILTERS: Array<{ id: RuntimeEngineFilter; label: string }> = [
  { id: "all", label: "全部引擎" },
  { id: "docker", label: "Docker" },
  { id: "podman", label: "Podman" },
  { id: "virsh", label: "libvirt" },
  { id: "qm", label: "QEMU" },
  { id: "pct", label: "LXC" },
];

/** 状态筛选下拉元数据。 */
export const RUNTIME_STATE_FILTERS: Array<{ id: RuntimeInstanceState | "all"; label: string }> = [
  { id: "all", label: "全部状态" },
  { id: "running", label: "运行中" },
  { id: "stopped", label: "已停止" },
  { id: "other", label: "其他" },
];

/** 运行中优先的排序权重：running=0、other=1、stopped=2。 */
function stateSortWeight(state: RuntimeInstanceState): number {
  switch (state) {
    case "running":
      return 0;
    case "other":
      return 1;
    default:
      return 2;
  }
}

/**
 * 实例筛选与排序：引擎筛选 + 状态筛选 + 关键词（name/id/image/status 原始串，
 * 大小写不敏感，空关键词全放行）；排序固定为 运行中优先 → 引擎枚举序 →
 * 名称字典序（显式比较避免 locale 差异导致顺序不稳定）。
 */
export function filterAndSortInstances(
  instances: RuntimeInstance[],
  opts: {
    engine?: RuntimeEngineFilter;
    state?: RuntimeInstanceState | "all";
    keyword?: string;
  }
): RuntimeInstance[] {
  const engine = opts.engine ?? "all";
  const state = opts.state ?? "all";
  const q = (opts.keyword ?? "").trim().toLowerCase();
  const filtered = instances.filter((inst) => {
    if (engine !== "all" && inst.engine !== engine) return false;
    if (state !== "all" && runtimeInstanceState(inst.status) !== state) return false;
    if (!q) return true;
    return (
      inst.name.toLowerCase().includes(q) ||
      inst.id.toLowerCase().includes(q) ||
      (inst.image ?? "").toLowerCase().includes(q) ||
      (inst.status ?? "").toLowerCase().includes(q)
    );
  });
  const engineOrder = new Map(RUNTIME_ENGINES.map((e, i) => [e, i]));
  return filtered.slice().sort((a, b) => {
    const sw = stateSortWeight(runtimeInstanceState(a.status)) - stateSortWeight(runtimeInstanceState(b.status));
    if (sw !== 0) return sw;
    const ew = (engineOrder.get(a.engine) ?? 99) - (engineOrder.get(b.engine) ?? 99);
    if (ew !== 0) return ew;
    return a.name < b.name ? -1 : a.name > b.name ? 1 : 0;
  });
}

/** 实例内存展示串：mem_used_mb / mem_limit_mb（limit 0 = 未设限）。 */
export function formatRuntimeMem(usedMb: number, limitMb: number): string {
  const used = formatMb(usedMb);
  if (!Number.isFinite(limitMb) || limitMb <= 0) return `${used} / 未设限`;
  return `${used} / ${formatMb(limitMb)}`;
}

function formatMb(mb: number): string {
  if (!Number.isFinite(mb) || mb <= 0) return "0 MB";
  if (mb >= 1024) return `${(mb / 1024).toFixed(1)} GB`;
  return `${mb >= 100 ? Math.round(mb) : mb.toFixed(1)} MB`;
}

/**
 * 内存占用百分比（used/limit）：limit<=0（未设限）或非有限数返回 null；
 * 超过 100% 收敛到 100。
 */
export function runtimeMemUsagePct(usedMb: number, limitMb: number): number | null {
  if (!Number.isFinite(limitMb) || limitMb <= 0) return null;
  if (!Number.isFinite(usedMb) || usedMb <= 0) return 0;
  return Math.min(100, (usedMb / limitMb) * 100);
}

/** 内存占比语气：>=90 红 / >=75 琥珀 / 其余正常。 */
export function runtimeMemPctTone(pct: number | null): "bad" | "warn" | "normal" {
  if (pct === null) return "normal";
  if (pct >= 90) return "bad";
  if (pct >= 75) return "warn";
  return "normal";
}