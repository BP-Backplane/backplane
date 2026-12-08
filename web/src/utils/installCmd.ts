/**
 * Agent 一键纳管命令构造纯函数（供 EnrollAgentPanel 使用）。
 * 与 Master 侧端点对齐：
 *   GET /install-agent.sh   — Linux/macOS 安装脚本（uname 自动识别平台）
 *   GET /install-agent.ps1  — Windows PowerShell 安装脚本（需管理员运行）
 *   GET /downloads/bp-agent-{linux,darwin,windows}-{amd64,arm64}[.exe][.sha256]
 *
 * 所有拼接进 shell/PowerShell 命令的 token 均经引号转义，防止命令注入。
 */

/** 支持的纳管平台 Tab。 */
export type InstallPlatform = "linux" | "darwin" | "windows";

/** 离线下载的二进制条目（filename 直接作为 /downloads/ 链接）。 */
export interface AgentDownloadEntry {
  label: string;
  filename: string;
}

/**
 * 离线下载区 6 平台二进制清单（与 ParseAgentDownloadFilename 支持的命名一致）。
 * 每个二进制对应的校验文件为 filename + ".sha256"。
 */
export const AGENT_DOWNLOADS: readonly AgentDownloadEntry[] = [
  { label: "Linux AMD64 (x86_64)", filename: "bp-agent-linux-amd64" },
  { label: "Linux ARM64", filename: "bp-agent-linux-arm64" },
  { label: "macOS AMD64", filename: "bp-agent-darwin-amd64" },
  { label: "macOS ARM64 (Apple Silicon)", filename: "bp-agent-darwin-arm64" },
  { label: "Windows AMD64 (x86_64)", filename: "bp-agent-windows-amd64.exe" },
  { label: "Windows ARM64", filename: "bp-agent-windows-arm64.exe" },
] as const;

/** shell（POSIX sh/bash）单引号转义：内部单引号按 '\'' 惯例拆拼，保证 token 无法逃逸出引号。 */
export function shellSingleQuote(s: string): string {
  return `'${s.replace(/'/g, `'\\''`)}'`;
}

/**
 * PowerShell 单引号字面量转义：内部单引号双写（' → ''），
 * 与 Go 侧 psSingleQuote 语义一致，防止恶意 token 逃逸出参数字面量。
 */
export function psSingleQuote(s: string): string {
  return `'${s.replace(/'/g, `''`)}'`;
}

/**
 * Linux/macOS 一键纳管命令：
 * curl 拉取 /install-agent.sh 后以 root 执行，token 经 POSIX 单引号转义。
 * 注意：`curl ... | bash` 以字面 stdin 执行脚本，`sudo bash -s -- <args>` 的参数
 * 无法安全携带未受信的 token，故统一走「先下载脚本到临时文件再执行」的方式。
 */
export function buildUnixInstallCmd(origin: string, token: string | null): string {
  const tok = token ?? "<ENROLL_TOKEN>";
  const script = `${origin.replace(/\/+$/, "")}/install-agent.sh`;
  return [
    `curl -fsSL ${script} -o /tmp/install-agent.sh &&`,
    `sudo bash /tmp/install-agent.sh --master ${shellSingleQuote(origin)} --token ${shellSingleQuote(tok)}`,
  ].join(" ");
}

/**
 * Windows 管理员 PowerShell 一键纳管命令：
 * irm 拉取 /install-agent.ps1 到临时目录后执行；Master/Token 走 PowerShell
 * 单引号字面量（含 '' 双写转义），防止命令注入。
 */
export function buildWindowsInstallCmd(origin: string, token: string | null): string {
  const tok = token ?? "<ENROLL_TOKEN>";
  const script = `${origin.replace(/\/+$/, "")}/install-agent.ps1`;
  return [
    `irm ${script} -OutFile "$env:TEMP\\install-agent.ps1";`,
    `powershell -ExecutionPolicy Bypass -File "$env:TEMP\\install-agent.ps1" -Master ${psSingleQuote(origin)} -Token ${psSingleQuote(tok)}`,
  ].join(" ");
}

/** 按平台选择一键纳管命令文案。 */
export function buildInstallCmd(platform: InstallPlatform, origin: string, token: string | null): string {
  return platform === "windows" ? buildWindowsInstallCmd(origin, token) : buildUnixInstallCmd(origin, token);
}