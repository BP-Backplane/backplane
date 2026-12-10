package master

// server_install.go 承载 Agent 二进制分发与一键安装脚本（从 server.go 纯结构搬迁，签名与行为零变化）：
// 托管二进制路径解析/下载分发（resolveAgentBinaryPath / ParseAgentDownloadFilename /
// AgentBinaryCandidates / handleDownloadAgentBinary）、install-agent.sh / install-agent.ps1
// 脚本生成（handleInstallAgentScript / handleInstallAgentPS1 及 inferRequestOrigin 与
// shell/PS 单引号转义辅助）。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (s *Server) resolveAgentBinaryPath(fileName string, fallbackNames ...string) string {
	var dirs []string
	if strings.TrimSpace(s.cfg.AgentBinDir) != "" {
		dirs = append(dirs, strings.TrimSpace(s.cfg.AgentBinDir))
	}
	if strings.TrimSpace(s.cfg.DataDir) != "" {
		dirs = append(dirs, filepath.Join(strings.TrimSpace(s.cfg.DataDir), "agents"))
	}
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	dirs = append(dirs, "/var/lib/backplane/master/agents", "/usr/local/share/backplane/agents")

	seen := make(map[string]struct{}, len(dirs))
	for _, dir := range dirs {
		cleanDir := filepath.Clean(dir)
		if _, dup := seen[cleanDir]; dup {
			continue
		}
		seen[cleanDir] = struct{}{}
		for _, cand := range append([]string{fileName}, fallbackNames...) {
			p := filepath.Join(cleanDir, cand)
			if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
				return p
			}
		}
	}
	return ""
}

// parseAgentDownloadFilename 解析受托管的 Agent 二进制文件名。
// 支持 bp-agent-{linux,darwin,windows}-{amd64,arm64}[.exe][.sha256] 组合；
// 同时兼容旧命名 bp-agent-linux-{amd64,arm64}（等价于 linux 平台且无 .exe 后缀）。
func ParseAgentDownloadFilename(filename string) (osName, arch string, wantSHA bool, ok bool) {
	if strings.HasSuffix(filename, ".sha256") {
		wantSHA = true
		filename = strings.TrimSuffix(filename, ".sha256")
	}
	exe := false
	if strings.HasSuffix(filename, ".exe") {
		exe = true
		filename = strings.TrimSuffix(filename, ".exe")
	}

	const prefix = "bp-agent-"
	if !strings.HasPrefix(filename, prefix) {
		return "", "", false, false
	}
	rest := strings.TrimPrefix(filename, prefix)

	// 旧名兼容：bp-agent-linux-{amd64,arm64} 等价 linux 平台；旧 Linux 名不允许携带 .exe（Windows 目标必须走 bp-agent-windows-* 命名）。
	const legacyPrefix = "linux-"
	if strings.HasPrefix(rest, legacyPrefix) {
		switch arch := strings.TrimPrefix(rest, legacyPrefix); arch {
		case "amd64", "arm64":
			if exe {
				return "", "", false, false
			}
			return "linux", arch, wantSHA, true
		default:
			return "", "", false, false
		}
	}

	parts := strings.SplitN(rest, "-", 2)
	if len(parts) != 2 {
		return "", "", false, false
	}
	osName, arch = parts[0], parts[1]
	switch osName {
	case "linux", "darwin", "windows":
	default:
		return "", "", false, false
	}
	switch arch {
	case "amd64", "arm64":
	default:
		return "", "", false, false
	}
	if exe && osName != "windows" {
		return "", "", false, false
	}
	return osName, arch, wantSHA, true
}

// agentBinaryCandidates 返回某平台/架构二进制的磁盘候选文件名：
// 首选新命名（如 bp-agent-darwin-arm64）；仅 linux 平台回退旧命名 bp-agent-linux-* 保证升级兼容，
// darwin/windows 严禁回退到 linux 旧名（跨平台二进制不可互用）。
func AgentBinaryCandidates(osName, arch string) []string {
	prefix := "bp-agent-"
	suffix := ""
	if osName == "windows" {
		suffix = ".exe"
	}
	primary := prefix + osName + "-" + arch + suffix
	if osName == "linux" {
		return []string{primary, "bp-agent-linux-" + arch}
	}
	return []string{primary}
}

func (s *Server) handleDownloadAgentBinary(w http.ResponseWriter, r *http.Request) {
	filename := r.PathValue("filename")
	osName, arch, wantSHA, ok := ParseAgentDownloadFilename(filename)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "不支持的 Agent 二进制文件名")
		return
	}
	candidates := AgentBinaryCandidates(osName, arch)
	binPath := s.resolveAgentBinaryPath(candidates[0], candidates[1:]...)
	if binPath == "" {
		hintDir := "/var/lib/backplane/master/agents"
		if strings.TrimSpace(s.cfg.AgentBinDir) != "" {
			hintDir = s.cfg.AgentBinDir
		} else if strings.TrimSpace(s.cfg.DataDir) != "" {
			hintDir = filepath.Join(s.cfg.DataDir, "agents")
		}
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("Master 尚未托管 bp-agent-%s-%s（请将对应架构二进制放置到 %s）", osName, arch, hintDir))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if wantSHA {
		f, err := os.Open(binPath)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "读取 Agent 二进制校验失败")
			return
		}
		defer func() { _ = f.Close() }()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "计算 Agent SHA-256 失败")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(h.Sum(nil)), candidates[0])
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", candidates[0]))
	http.ServeFile(w, r, binPath)
}

func inferRequestOrigin(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return ""
	}
	for _, c := range host {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != ':' && c != '-' && c != '[' && c != ']' {
			return ""
		}
	}
	scheme := "http"
	if proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); proto == "https" || proto == "http" {
		scheme = proto
	} else if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + host
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (s *Server) handleInstallAgentScript(w http.ResponseWriter, r *http.Request) {
	defaultMaster := inferRequestOrigin(r)
	script := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail

MASTER_URL=%s
TOKEN=""
STATE_DIR="/var/lib/backplane/agent"
BIN_PATH="/usr/local/bin/bp-agent"
SERVICE_NAME="bp-agent.service"

while [ $# -gt 0 ]; do
  case "$1" in
    --master|-master)
      MASTER_URL="${2:-}"; shift 2 ;;
    --master=*)
      MASTER_URL="${1#*=}"; shift ;;
    --token|-token)
      TOKEN="${2:-}"; shift 2 ;;
    --token=*)
      TOKEN="${1#*=}"; shift ;;
    --state-dir|-state-dir)
      STATE_DIR="${2:-}"; shift 2 ;;
    --state-dir=*)
      STATE_DIR="${1#*=}"; shift ;;
    -h|--help)
      echo "用法: install-agent.sh --master <URL> --token <ENROLL_TOKEN> [--state-dir /var/lib/backplane/agent]"
      exit 0 ;;
    *)
      echo "未知参数: $1" >&2
      exit 1 ;;
  esac
done

if [ "$(id -u)" -ne 0 ]; then
  echo "[bp-agent] 错误: 请使用 root 或 sudo 运行安装脚本" >&2
  exit 1
fi

MASTER_URL="${MASTER_URL%%/}"
if [ -z "$MASTER_URL" ]; then
  echo "[bp-agent] 错误: 请通过 --master 指定 Master 地址" >&2
  exit 1
fi
if [ -z "$TOKEN" ]; then
  echo "[bp-agent] 错误: 请通过 --token 指定注册口令" >&2
  exit 1
fi

UNAME_S="$(uname -s)"
UNAME_M="$(uname -m)"
case "$UNAME_M" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "[bp-agent] 错误: 暂不支持的 CPU 架构: $UNAME_M (仅支持 amd64/arm64)" >&2
    exit 1 ;;
esac
case "$UNAME_S" in
  Linux)  OS="linux" ;;
  Darwin) OS="darwin" ;;
  *)
    echo "[bp-agent] 错误: 暂不支持的操作系统: $UNAME_S (仅支持 Linux/macOS)" >&2
    exit 1 ;;
esac

fetch_file() {
  local url="$1" dest="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$dest"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$dest" "$url"
  else
    echo "[bp-agent] 错误: 系统中既无 curl 也无 wget，无法下载二进制" >&2
    exit 1
  fi
}

BIN_URL="${MASTER_URL}/downloads/bp-agent-${OS}-${ARCH}"
SHA_URL="${BIN_URL}.sha256"

TMP_BIN="$(mktemp /usr/local/bin/.bp-agent.tmp.XXXXXX)"
TMP_SHA="$(mktemp /tmp/.bp-agent-sha.XXXXXX)"
cleanup() {
  rm -f "$TMP_BIN" "$TMP_SHA"
}
trap cleanup EXIT

echo "[bp-agent] 正在从 ${BIN_URL} 下载 (${ARCH})..."
fetch_file "$BIN_URL" "$TMP_BIN"

if command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1; then
  if fetch_file "$SHA_URL" "$TMP_SHA" 2>/dev/null; then
    EXPECTED="$(awk 'NR==1 {print $1}' "$TMP_SHA")"
    # GNU coreutils 用 sha256sum；macOS 用 shasum -a 256
    if command -v sha256sum >/dev/null 2>&1; then
      ACTUAL="$(sha256sum "$TMP_BIN" | awk '{print $1}')"
    else
      ACTUAL="$(shasum -a 256 "$TMP_BIN" | awk '{print $1}')"
    fi
    if [ -n "$EXPECTED" ] && [ "$EXPECTED" != "$ACTUAL" ]; then
      echo "[bp-agent] 错误: SHA-256 校验失败 (期望 $EXPECTED, 实际 $ACTUAL)" >&2
      exit 1
    fi
    echo "[bp-agent] SHA-256 校验通过: ${ACTUAL:0:16}"
  fi
fi

chmod 0755 "$TMP_BIN"
mv -f "$TMP_BIN" "$BIN_PATH"
if command -v restorecon >/dev/null 2>&1; then
  restorecon "$BIN_PATH" >/dev/null 2>&1 || true
fi

mkdir -p "$STATE_DIR"

if [ "$OS" = "darwin" ]; then
  # ---- macOS：注册 launchd 系统级 LaunchDaemon（开机自启 + 崩溃自拉起） ----
  PLIST_LABEL="cn.itouc.backplane.bp-agent"
  PLIST_PATH="/Library/LaunchDaemons/${PLIST_LABEL}.plist"
  log_path="/var/log/bp-agent.log"
  xml_escape() { sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g'; }
  plist_master="$(printf %%s "$MASTER_URL" | xml_escape)"
  plist_token="$(printf %%s "$TOKEN" | xml_escape)"
  plist_state="$(printf %%s "$STATE_DIR" | xml_escape)"
  mkdir -p /Library/LaunchDaemons
  cat > "$PLIST_PATH" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>${PLIST_LABEL}</string>
  <key>ProgramArguments</key>
  <array>
    <string>${BIN_PATH}</string>
    <string>-master</string>
    <string>${plist_master}</string>
    <string>-token</string>
    <string>${plist_token}</string>
    <string>-state-dir</string>
    <string>${plist_state}</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>${log_path}</string>
  <key>StandardErrorPath</key>
  <string>${log_path}</string>
</dict>
</plist>
EOF
  chmod 0644 "$PLIST_PATH"
  touch "$log_path" 2>/dev/null || true
  # 清理旧实例（首次安装无旧实例时 launchctl bootout 会报错，忽略即可）
  launchctl bootout system/"${PLIST_LABEL}" >/dev/null 2>&1 || true
  if launchctl bootstrap system "$PLIST_PATH" 2>/dev/null; then
    launchctl kickstart -k "system/${PLIST_LABEL}" >/dev/null 2>&1 || true
  else
    # 旧版 macOS 回退：launchctl load -w
    launchctl load -w "$PLIST_PATH"
  fi
  sleep 1
  if launchctl list | grep -q "${PLIST_LABEL}"; then
    echo "[bp-agent] 安装并启动成功 (launchd ${PLIST_LABEL} 已注册，日志 ${log_path})"
  else
    echo "[bp-agent] 警告: launchd 未加载 ${PLIST_LABEL}，请执行 log show --predicate 'process == \"bp-agent\"' --last 5m 排查" >&2
    exit 1
  fi
elif command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  cat > "/etc/systemd/system/${SERVICE_NAME}" <<EOF
[Unit]
Description=Backplane Node Probe Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=${BIN_PATH} -master ${MASTER_URL} -token ${TOKEN} -state-dir ${STATE_DIR}
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF
  chmod 0644 "/etc/systemd/system/${SERVICE_NAME}"
  systemctl daemon-reload
  systemctl enable --now "${SERVICE_NAME}"
  systemctl restart "${SERVICE_NAME}"
  sleep 1
  if systemctl is-active --quiet "${SERVICE_NAME}"; then
    echo "[bp-agent] 安装并启动成功 (${SERVICE_NAME} active)"
  else
    echo "[bp-agent] 警告: ${SERVICE_NAME} 未处于 active，请执行 journalctl -u ${SERVICE_NAME} -n 30 排查" >&2
    exit 1
  fi
elif command -v rc-service >/dev/null 2>&1; then
  # ---- Linux 无 systemd：OpenRC（rc-service / /etc/init.d） ----
  cat > /etc/init.d/bp-agent <<EOF
#!/sbin/openrc-run
# Backplane Node Probe Agent (OpenRC)
name="bp-agent"
description="Backplane Node Probe Agent"
command="${BIN_PATH}"
command_args="-master ${MASTER_URL} -token ${TOKEN} -state-dir ${STATE_DIR}"
command_background=true
pidfile="/run/bp-agent.pid"
supervisor="supervise-daemon"
respawn_delay=3
EOF
  chmod 0755 /etc/init.d/bp-agent
  rc-update add bp-agent default
  rc-service bp-agent start
  sleep 1
  if [ "$(rc-service bp-agent status 2>/dev/null || true)" = "running" ]; then
    echo "[bp-agent] 安装并启动成功 (OpenRC bp-agent running)"
  else
    echo "[bp-agent] 警告: OpenRC bp-agent 未处于 running，请执行 rc-service bp-agent status 排查" >&2
    exit 1
  fi
else
  # ---- Linux 无 systemd/OpenRC：SysVinit 通用封装 + 手动前台运行提示 ----
  cat > /etc/init.d/bp-agent <<EOF
#!/bin/sh
# chkconfig: 2345 90 10
# description: Backplane Node Probe Agent
BIN=${BIN_PATH}
ARGS="-master ${MASTER_URL} -token ${TOKEN} -state-dir ${STATE_DIR}"
PIDFILE=/var/run/bp-agent.pid
case "\$1" in
  start)
    echo "Starting bp-agent..."
    nohup "\$BIN" \$ARGS >>/var/log/bp-agent.log 2>&1 &
    echo \$! > "\$PIDFILE"
    ;;
  stop)
    if [ -f "\$PIDFILE" ]; then
      kill "\$(cat \"\$PIDFILE\")" 2>/dev/null || true
      rm -f "\$PIDFILE"
    fi
    ;;
  status)
    if [ -f "\$PIDFILE" ] && kill -0 "\$(cat \"\$PIDFILE\")" 2>/dev/null; then
      echo "bp-agent running (pid \$(cat \"\$PIDFILE\")"
    else
      echo "bp-agent stopped"
      exit 3
    fi
    ;;
  *)
    echo "用法: \$0 {start|stop|status}" >&2
    exit 1 ;;
esac
exit 0
EOF
  chmod 0755 /etc/init.d/bp-agent
  if command -v service >/dev/null 2>&1 && [ -d /etc/init.d ]; then
    service bp-agent start || true
  fi
  echo "[bp-agent] 二进制已安装至 ${BIN_PATH}，当前环境未运行 systemd/OpenRC；已提供 SysVinit 脚本 /etc/init.d/bp-agent"
  echo "  前台调试运行: ${BIN_PATH} -master '${MASTER_URL}' -token '${TOKEN}' -state-dir '${STATE_DIR}'"
fi
`, shellSingleQuote(defaultMaster))

	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(script))
}

// handleInstallAgentPS1 返回 Windows PowerShell 一键安装脚本（GET /install-agent.ps1）。
// 脚本负责：管理员权限检查 → 按 PROCESSOR_ARCHITECTURE 识别 AMD64/ARM64 →
// 下载 bp-agent-windows-{arch}.exe 与 .sha256 并 Get-FileHash SHA-256 校验 →
// bp-agent.exe -install-service 注册 SCM 服务并 Start-Service。
// Master 注入点统一经 PowerShell 单引号字面量转义（内部单引号双写）且参数按数组展开，防止命令注入。
func (s *Server) handleInstallAgentPS1(w http.ResponseWriter, r *http.Request) {
	defaultMaster := inferRequestOrigin(r)
	script := fmt.Sprintf(`# Backplane bp-agent Windows 一键安装脚本（需以管理员身份运行 PowerShell）
[CmdletBinding()]
param(
  [string]$Master = %s,
  [string]$Token = "",
  [string]$StateDir = "C:\ProgramData\Backplane\agent"
)

$ErrorActionPreference = "Stop"

# ---- 管理员权限检查 ----
$identity = [Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()
if (-not $identity.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  Write-Error "[bp-agent] 需要管理员权限：请以管理员身份运行 PowerShell 后重试"
  exit 1
}

if ([string]::IsNullOrWhiteSpace($Master)) {
  Write-Error "[bp-agent] 请通过 -Master 指定 Master 地址"
  exit 1
}
if ([string]::IsNullOrWhiteSpace($Token)) {
  Write-Error "[bp-agent] 请通过 -Token 指定注册口令"
  exit 1
}

# ---- 平台架构识别（amd64/arm64 之外一律拒绝） ----
switch ($env:PROCESSOR_ARCHITECTURE) {
  "AMD64" { $arch = "amd64" }
  "ARM64" { $arch = "arm64" }
  default {
    Write-Error "[bp-agent] 暂不支持的 CPU 架构: $($env:PROCESSOR_ARCHITECTURE) (仅支持 AMD64/ARM64)"
    exit 1
  }
}

$Master = $Master.TrimEnd("/")
$binName = "bp-agent-windows-$arch.exe"
$binUrl = "$Master/downloads/$binName"
$shaUrl = "$Master/downloads/$binName.sha256"
$installDir = Join-Path $env:ProgramFiles "Backplane"
$binPath = Join-Path $installDir "bp-agent.exe"
$tmpSha = Join-Path $env:TEMP "$binName.sha256"

New-Item -ItemType Directory -Path $installDir -Force | Out-Null
New-Item -ItemType Directory -Path $StateDir -Force | Out-Null

# ---- 若已有旧服务正在运行，先停止并卸载以释放 bp-agent.exe 文件锁 ----
$existingSvc = Get-Service -Name bp-agent -ErrorAction SilentlyContinue
if ($existingSvc) {
  if ($existingSvc.Status -ne "Stopped") {
    Write-Host "[bp-agent] 正在停止已有服务以更新可执行文件..."
    Stop-Service -Name bp-agent -Force -ErrorAction SilentlyContinue
  }
  if (Test-Path $binPath) {
    & $binPath -uninstall-service 2>$null | Out-Null
  } else {
    & sc.exe delete bp-agent 2>$null | Out-Null
  }
}
$lingeringProcs = Get-Process -Name bp-agent -ErrorAction SilentlyContinue
if ($lingeringProcs) {
  Write-Host "[bp-agent] 等待旧进程退出以释放文件锁..."
  $lingeringProcs | Stop-Process -Force -ErrorAction SilentlyContinue
  Start-Sleep -Seconds 2
}

# ---- 下载二进制与 SHA-256 校验文件 ----
try {
  Write-Host "[bp-agent] 正在从 $binUrl 下载 ($arch)..."
  [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
  Invoke-WebRequest -Uri $binUrl -OutFile $binPath -UseBasicParsing
  Invoke-WebRequest -Uri $shaUrl -OutFile $tmpSha -UseBasicParsing
} catch {
  Write-Error "[bp-agent] 下载失败: $_"
  exit 1
}

# ---- Get-FileHash SHA-256 校验 ----
$shaLine = (Get-Content $tmpSha -TotalCount 1) -split '\s+' | Where-Object { $_ }
if (-not $shaLine -or $shaLine.Count -lt 1) {
  Write-Error "[bp-agent] 无法解析 SHA-256 校验文件"
  exit 1
}
$expected = $shaLine[0].ToLower()
$actual = (Get-FileHash -Path $binPath -Algorithm SHA256).Hash.ToLower()
if ($expected -ne $actual) {
  Write-Error "[bp-agent] SHA-256 校验失败 (期望 $expected, 实际 $actual)"
  Remove-Item -Force $binPath -ErrorAction SilentlyContinue
  exit 1
}
Write-Host "[bp-agent] SHA-256 校验通过: $($actual.Substring(0, 16))..."
Remove-Item -Force $tmpSha -ErrorAction SilentlyContinue

# ---- 注册并启动 Windows 服务 ----
$svc = Get-Service -Name bp-agent -ErrorAction SilentlyContinue
if ($svc) {
  & $binPath -uninstall-service | Out-Null
}
& $binPath -install-service -master $Master -token $Token -state-dir $StateDir
if ($LASTEXITCODE -ne 0) {
  Write-Error "[bp-agent] 服务安装失败 (exit $LASTEXITCODE)"
  exit 1
}
Start-Service -Name bp-agent
Write-Host "[bp-agent] 安装完成：服务 bp-agent 已安装并启动（数据目录 $StateDir）"
`, psSingleQuote(defaultMaster))

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("\xef\xbb\xbf" + script))
}

// psSingleQuote 将字符串包装为 PowerShell 单引号字面量：内部单引号按 PowerShell 规则
// 双写（单引号 → 两个单引号）转义，保证拼入命令的参数不可能逃逸出字面量（防注入）。
func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
