export type SystemdSection = "Unit" | "Service" | "Install";

export type DirectiveKind = "enum" | "bool" | "number" | "text" | "tokens";

export interface SystemdDirectiveSpec {
  section: SystemdSection;
  key: string;
  label: string;
  kind: DirectiveKind;
  options?: string[];
  multi?: boolean;
  defaultVal: string;
  hint?: string;
}

export interface ParsedDirective {
  line: number; // 1-based
  section: string;
  key: string;
  value: string;
  raw: string;
}

export interface UnitDiagnostic {
  line?: number;
  severity: "error" | "warning";
  message: string;
  source?: "local" | "systemd-analyze";
}

export const SYSTEMD_DIRECTIVES: SystemdDirectiveSpec[] = [
  // [Unit]
  { section: "Unit", key: "Description", label: "服务描述", kind: "text", defaultVal: "Custom service description" },
  {
    section: "Unit",
    key: "After",
    label: "启动顺序晚于",
    kind: "tokens",
    multi: true,
    options: ["network-online.target", "network.target", "local-fs.target", "docker.service", "nvidia-persistenced.service"],
    defaultVal: "network-online.target",
  },
  {
    section: "Unit",
    key: "Wants",
    label: "弱依赖单元",
    kind: "tokens",
    multi: true,
    options: ["network-online.target", "network.target", "docker.service"],
    defaultVal: "network-online.target",
  },
  {
    section: "Unit",
    key: "Requires",
    label: "强依赖单元",
    kind: "tokens",
    multi: true,
    options: ["network.target", "local-fs.target", "docker.service"],
    defaultVal: "network.target",
  },
  { section: "Unit", key: "ConditionPathExists", label: "路径存在条件", kind: "text", defaultVal: "/usr/local/bin/app" },
  { section: "Unit", key: "StartLimitIntervalSec", label: "启动限流窗口", kind: "text", defaultVal: "60s" },
  { section: "Unit", key: "StartLimitBurst", label: "窗口最大启动次数", kind: "number", defaultVal: "5" },

  // [Service]
  {
    section: "Service",
    key: "Type",
    label: "进程类型",
    kind: "enum",
    options: ["simple", "exec", "forking", "oneshot", "dbus", "notify", "notify-reload", "idle"],
    defaultVal: "simple",
  },
  { section: "Service", key: "User", label: "运行用户", kind: "text", options: ["root", "nobody", "www-data"], defaultVal: "root" },
  { section: "Service", key: "Group", label: "运行用户组", kind: "text", options: ["root", "nogroup"], defaultVal: "root" },
  { section: "Service", key: "WorkingDirectory", label: "工作目录", kind: "text", defaultVal: "/opt/app" },
  { section: "Service", key: "Environment", label: "环境变量", kind: "text", multi: true, defaultVal: "KEY=VALUE" },
  { section: "Service", key: "EnvironmentFile", label: "环境变量文件", kind: "text", multi: true, defaultVal: "/etc/default/app" },
  { section: "Service", key: "ExecStartPre", label: "启动前命令", kind: "text", multi: true, defaultVal: "/usr/bin/true" },
  { section: "Service", key: "ExecStart", label: "主启动命令", kind: "text", defaultVal: "/usr/local/bin/app" },
  { section: "Service", key: "ExecReload", label: "重载命令", kind: "text", defaultVal: "/bin/kill -HUP $MAINPID" },
  { section: "Service", key: "ExecStop", label: "停止命令", kind: "text", defaultVal: "/bin/kill -TERM $MAINPID" },
  {
    section: "Service",
    key: "Restart",
    label: "自动重启策略",
    kind: "enum",
    options: ["no", "always", "on-success", "on-failure", "on-abnormal", "on-abort", "on-watchdog"],
    defaultVal: "on-failure",
  },
  { section: "Service", key: "RestartSec", label: "重启间隔", kind: "text", options: ["1s", "3s", "5s", "10s", "30s"], defaultVal: "3s" },
  { section: "Service", key: "TimeoutStartSec", label: "启动超时", kind: "text", options: ["30s", "60s", "120s", "infinity"], defaultVal: "60s" },
  { section: "Service", key: "TimeoutStopSec", label: "停止超时", kind: "text", options: ["15s", "30s", "60s", "90s"], defaultVal: "30s" },
  {
    section: "Service",
    key: "KillMode",
    label: "停止信号范围",
    kind: "enum",
    options: ["control-group", "mixed", "process", "none"],
    defaultVal: "control-group",
  },
  {
    section: "Service",
    key: "KillSignal",
    label: "停止信号",
    kind: "text",
    options: ["SIGTERM", "SIGINT", "SIGQUIT", "SIGKILL", "SIGHUP", "SIGUSR1", "SIGUSR2", "SIGCONT", "SIGWINCH"],
    defaultVal: "SIGTERM",
  },
  { section: "Service", key: "LimitNOFILE", label: "最大文件句柄数", kind: "text", options: ["65535", "1048576", "infinity"], defaultVal: "65535" },
  { section: "Service", key: "LimitMEMLOCK", label: "锁定内存上限", kind: "text", options: ["infinity", "64M"], defaultVal: "infinity" },
  { section: "Service", key: "MemoryMax", label: "最大内存限制", kind: "text", options: ["4G", "16G", "64G", "80%"], defaultVal: "8G" },
  { section: "Service", key: "CPUQuota", label: "CPU 配额百分比", kind: "text", options: ["100%", "200%", "400%"], defaultVal: "200%" },
  {
    section: "Service",
    key: "StandardOutput",
    label: "标准输出目标",
    kind: "enum",
    options: ["journal", "inherit", "null", "kmsg"],
    defaultVal: "journal",
  },
  {
    section: "Service",
    key: "StandardError",
    label: "标准错误目标",
    kind: "enum",
    options: ["journal", "inherit", "null", "kmsg"],
    defaultVal: "journal",
  },
  { section: "Service", key: "SyslogIdentifier", label: "日志标识名", kind: "text", defaultVal: "my-service" },
  { section: "Service", key: "RemainAfterExit", label: "退出后保持 active", kind: "bool", options: ["yes", "no"], defaultVal: "yes" },
  { section: "Service", key: "PrivateTmp", label: "隔离 /tmp 目录", kind: "bool", options: ["yes", "no"], defaultVal: "yes" },
  { section: "Service", key: "NoNewPrivileges", label: "禁止提权", kind: "bool", options: ["yes", "no"], defaultVal: "yes" },

  // [Install]
  {
    section: "Install",
    key: "WantedBy",
    label: "开机目标依赖",
    kind: "tokens",
    options: ["multi-user.target", "graphical.target", "default.target", "network-online.target"],
    defaultVal: "multi-user.target",
  },
  {
    section: "Install",
    key: "RequiredBy",
    label: "强拉起目标",
    kind: "tokens",
    options: ["multi-user.target", "default.target"],
    defaultVal: "multi-user.target",
  },
  { section: "Install", key: "Alias", label: "服务别名", kind: "text", defaultVal: "alias.service" },
];

const DIRECTIVE_MAP = new Map<string, SystemdDirectiveSpec>();
for (const spec of SYSTEMD_DIRECTIVES) {
  DIRECTIVE_MAP.set(`${spec.section}.${spec.key}`, spec);
  if (!DIRECTIVE_MAP.has(spec.key)) {
    DIRECTIVE_MAP.set(spec.key, spec);
  }
}

export function findDirectiveSpec(key: string, section?: string): SystemdDirectiveSpec | undefined {
  if (section) {
    const exact = DIRECTIVE_MAP.get(`${section}.${key}`);
    if (exact) return exact;
  }
  return DIRECTIVE_MAP.get(key);
}

const KNOWN_SECTIONS = new Set(["Unit", "Service", "Install", "Socket", "Timer", "Mount"]);
const KNOWN_BOOLS = new Set(["yes", "no", "true", "false", "on", "off", "1", "0"]);
const PATH_DIRECTIVES = new Set([
  "ExecStart",
  "ExecStartPre",
  "ExecStartPost",
  "ExecReload",
  "ExecStop",
  "ExecStopPost",
  "WorkingDirectory",
  "EnvironmentFile",
  "ConditionPathExists",
]);

export function parseSystemdUnitText(text: string): ParsedDirective[] {
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  const out: ParsedDirective[] = [];
  let currentSection = "";

  lines.forEach((rawLine, idx) => {
    const trimmed = rawLine.trim();
    if (!trimmed || trimmed.startsWith("#") || trimmed.startsWith(";")) return;
    if (trimmed.startsWith("[") && trimmed.endsWith("]") && trimmed.length >= 3) {
      currentSection = trimmed.slice(1, -1).trim();
      return;
    }
    const eq = rawLine.indexOf("=");
    if (eq <= 0) return;
    const key = rawLine.slice(0, eq).trim();
    const value = rawLine.slice(eq + 1).trim();
    out.push({
      line: idx + 1,
      section: currentSection,
      key,
      value,
      raw: rawLine,
    });
  });
  return out;
}

export function upsertDirective(
  text: string,
  section: SystemdSection,
  key: string,
  value: string,
  multi = false
): { text: string; line: number } {
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  const header = `[${section}]`;

  let sectionStart = -1;
  let sectionEnd = lines.length;
  for (let i = 0; i < lines.length; i++) {
    const t = lines[i].trim();
    if (t.startsWith("[") && t.endsWith("]")) {
      if (sectionStart < 0 && t === header) {
        sectionStart = i;
      } else if (sectionStart >= 0) {
        sectionEnd = i;
        break;
      }
    }
  }

  if (sectionStart < 0) {
    const next = [...lines];
    if (next.length > 0 && next[next.length - 1].trim() !== "") {
      next.push("");
    }
    next.push(header);
    next.push(`${key}=${value}`);
    return { text: next.join("\n"), line: next.length };
  }

  if (!multi) {
    for (let i = sectionStart + 1; i < sectionEnd; i++) {
      const t = lines[i].trim();
      if (!t || t.startsWith("#") || t.startsWith(";")) continue;
      const eq = lines[i].indexOf("=");
      if (eq > 0 && lines[i].slice(0, eq).trim() === key) {
        const next = [...lines];
        next[i] = `${key}=${value}`;
        return { text: next.join("\n"), line: i + 1 };
      }
    }
  }

  // Insert right after the last non-empty line in that section
  let insertAt = sectionStart + 1;
  for (let i = sectionStart + 1; i < sectionEnd; i++) {
    if (lines[i].trim() !== "") {
      insertAt = i + 1;
    }
  }
  const next = [...lines];
  next.splice(insertAt, 0, `${key}=${value}`);
  return { text: next.join("\n"), line: insertAt + 1 };
}

export function updateDirectiveAtLine(
  text: string,
  lineNum: number,
  key: string,
  value: string
): string {
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  const idx = lineNum - 1;
  if (idx < 0 || idx >= lines.length) return text;
  lines[idx] = `${key}=${value}`;
  return lines.join("\n");
}

export function removeDirectiveAtLine(text: string, lineNum: number): string {
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  const idx = lineNum - 1;
  if (idx < 0 || idx >= lines.length) return text;
  lines.splice(idx, 1);
  return lines.join("\n");
}

export function lintSystemdUnit(text: string, mode: "direct" | "dropin"): UnitDiagnostic[] {
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  const diags: UnitDiagnostic[] = [];
  let currentSection = "";
  let hasExecStart = false;

  lines.forEach((rawLine, idx) => {
    const lineNum = idx + 1;
    const trimmed = rawLine.trim();
    if (!trimmed || trimmed.startsWith("#") || trimmed.startsWith(";")) return;

    if (trimmed.startsWith("[")) {
      if (!trimmed.endsWith("]") || trimmed.length < 3) {
        diags.push({
          line: lineNum,
          severity: "error",
          message: `Section 语法不完整，缺少右括号 "]": ${trimmed}`,
          source: "local",
        });
        return;
      }
      const secName = trimmed.slice(1, -1).trim();
      currentSection = secName;
      if (!KNOWN_SECTIONS.has(secName)) {
        diags.push({
          line: lineNum,
          severity: "warning",
          message: `非常见 Section [${secName}]，标准服务通常使用 [Unit] / [Service] / [Install]`,
          source: "local",
        });
      }
      return;
    }

    if (!currentSection) {
      diags.push({
        line: lineNum,
        severity: "error",
        message: `指令 "${trimmed}" 必须位于 [Unit] / [Service] / [Install] 区块内`,
        source: "local",
      });
      return;
    }

    const eq = rawLine.indexOf("=");
    if (eq <= 0) {
      diags.push({
        line: lineNum,
        severity: "error",
        message: `无效语法（缺少 "=" 赋值）: ${trimmed}`,
        source: "local",
      });
      return;
    }

    const key = rawLine.slice(0, eq).trim();
    const val = rawLine.slice(eq + 1).trim();
    if (!/^[A-Za-z][A-Za-z0-9_-]*$/.test(key)) {
      diags.push({
        line: lineNum,
        severity: "error",
        message: `非法指令名称 "${key}"`,
        source: "local",
      });
      return;
    }

    if (currentSection === "Service" && (key === "ExecStart" || key === "ExecStop") && val !== "") {
      hasExecStart = true;
    }

    const spec = findDirectiveSpec(key, currentSection);
    if (spec && spec.section !== currentSection && KNOWN_SECTIONS.has(currentSection)) {
      diags.push({
        line: lineNum,
        severity: "warning",
        message: `${key}= 属于 [${spec.section}] 区块，不应写在 [${currentSection}] 中`,
        source: "local",
      });
    }

    if (spec?.kind === "enum" && spec.options && val !== "") {
      const okStd =
        (key === "StandardOutput" || key === "StandardError") &&
        (val.startsWith("file:") || val.startsWith("append:") || val.startsWith("fd:"));
      if (!okStd && !spec.options.includes(val)) {
        // The local option list is a hint, not the authority: newer systemd versions accept more
        // values. Remote `systemd-analyze verify` is the blocking check.
        diags.push({
          line: lineNum,
          severity: "warning",
          message: `${key}=${val} 不是有效选项，可选值：${spec.options.join(" | ")}`,
          source: "local",
        });
      }
    }

    if (spec?.kind === "bool" && val !== "" && !KNOWN_BOOLS.has(val.toLowerCase())) {
      diags.push({
        line: lineNum,
        severity: "warning",
        message: `${key}=${val} 应为布尔值 (yes / no)`,
        source: "local",
      });
    }

    if (PATH_DIRECTIVES.has(key) && val !== "") {
      const cleanVal = val.replace(/^[-@+!:]+/, "").trim();
      // systemd also accepts "~" (WorkingDirectory), specifiers like %h, and (since v239) bare
      // command names resolved via PATH, so a non-absolute value is only a hint here.
      const allowed = cleanVal === "~" || cleanVal.startsWith("%") || cleanVal.startsWith("$");
      if (cleanVal !== "" && !cleanVal.startsWith("/") && !allowed) {
        diags.push({
          line: lineNum,
          severity: "warning",
          message: `${key}= 路径必须为以 "/" 开头的绝对路径`,
          source: "local",
        });
      }
    }
  });

  if (mode === "direct" && !hasExecStart) {
    diags.push({
      severity: "warning",
      message: "[Service] 未设置 ExecStart= / ExecStop=（模板实例或特殊单元可忽略，最终以远端 systemd-analyze 为准）",
      source: "local",
    });
  }

  return diags;
}
