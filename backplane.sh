#!/usr/bin/env bash
# Backplane Master & Agent Plain-Text Interactive Installer, Updater & Uninstaller
# Supports CN / EN bilingual UI, source builds or release downloads, local bp-agent
# co-installation, optional enhanced tools detection/installation, upstream updates
# (git main / rolling latest / stable release), and guarded uninstall.

set -euo pipefail

# ==============================================================================
# Paths & Environment Overrides (sandbox-friendly for automated tests)
# ==============================================================================
BACKPLANE_CONFIG_DIR="${BACKPLANE_CONFIG_DIR:-/etc/backplane}"
BACKPLANE_SYSTEMD_DIR="${BACKPLANE_SYSTEMD_DIR:-/etc/systemd/system}"
BACKPLANE_INITD_DIR="${BACKPLANE_INITD_DIR:-/etc/init.d}"
BACKPLANE_DEFAULT_BIN_DIR="${BACKPLANE_DEFAULT_BIN_DIR:-/usr/local/bin}"
BACKPLANE_DEFAULT_MASTER_DATA="${BACKPLANE_DEFAULT_MASTER_DATA:-/var/lib/backplane/master}"
BACKPLANE_DEFAULT_AGENT_DATA="${BACKPLANE_DEFAULT_AGENT_DATA:-/var/lib/backplane/agent}"
BACKPLANE_DEFAULT_PORT="${BACKPLANE_DEFAULT_PORT:-18080}"
BACKPLANE_DEFAULT_IP="${BACKPLANE_DEFAULT_IP:-0.0.0.0}"

DEFAULT_GITEA_BASE="https://git.itouc.cn"
DEFAULT_GITEA_OWNER="Backplane"
DEFAULT_GITHUB_BASE="https://github.com"
DEFAULT_GITHUB_OWNER="BP-Backplane"
DEFAULT_REPO_NAME="backplane"

SCRIPT_LANG=""
REPO_DIR=""

# Temp dirs/files created by this script; removed on EXIT via cleanup trap.
TMP_CLEANUP_PATHS=()

# Detect repo root if invoked inside a git checkout
detect_repo_dir() {
  local script_dir=""
  script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" 2>/dev/null && pwd || true)"
  if [ -n "$script_dir" ] && [ -f "${script_dir}/go.mod" ] && [ -d "${script_dir}/cmd/backplaned" ]; then
    REPO_DIR="$script_dir"
  elif [ -n "$script_dir" ] && [ -f "${script_dir}/../go.mod" ] && [ -d "${script_dir}/../cmd/backplaned" ]; then
    REPO_DIR="$(cd "${script_dir}/.." && pwd)"
  elif [ -f "$(pwd)/go.mod" ] && [ -d "$(pwd)/cmd/backplaned" ]; then
    REPO_DIR="$(pwd)"
  fi
}

# ==============================================================================
# Plain-Text Styling Helpers
# ==============================================================================
if [ -t 1 ] && [ -z "${NO_COLOR:-}" ]; then
  C_RESET='\033[0m'
  C_BOLD='\033[1m'
  C_DIM='\033[2m'
  C_RED='\033[91m'
  C_GREEN='\033[92m'
  C_YELLOW='\033[93m'
  C_BLUE='\033[94m'
  C_CYAN='\033[96m'
else
  C_RESET=''
  C_BOLD=''
  C_DIM=''
  C_RED=''
  C_GREEN=''
  C_YELLOW=''
  C_BLUE=''
  C_CYAN=''
fi

hr() {
  printf "%b------------------------------------------------------------------------%b\n" "$C_DIM" "$C_RESET"
}

banner() {
  echo ""
  printf "%b========================================================================%b\n" "$C_CYAN" "$C_RESET"
  printf "  %b%b%s%b\n" "$C_BOLD" "$C_CYAN" "$1" "$C_RESET"
  printf "%b========================================================================%b\n" "$C_CYAN" "$C_RESET"
}

section_hdr() {
  printf "%b%b%s%b\n" "$C_BOLD" "$C_BLUE" "$1" "$C_RESET"
}

menu_opt() {
  local num="$1"
  local label="$2"
  printf "  %b%s)%b %s\n" "$C_CYAN" "$num" "$C_RESET" "$label"
}

info()  { printf "%b[INFO]%b %s\n" "$C_CYAN" "$C_RESET" "$*"; }
ok()    { printf "%b[ OK ]%b %s\n" "$C_GREEN" "$C_RESET" "$*"; }
warn()  { printf "%b[WARN]%b %s\n" "$C_YELLOW" "$C_RESET" "$*"; }
err()   { printf "%b[ERR ]%b %s\n" "$C_RED" "$C_RESET" "$*" >&2; }

# Bilingual text lookup: t "中文文案" "English text"
t() {
  if [ "${SCRIPT_LANG:-cn}" = "en" ]; then
    printf '%s' "$2"
  else
    printf '%s' "$1"
  fi
}

prompt_line() {
  local prompt="$1"
  local default_val="${2:-}"
  local reply=""
  if [ -n "$default_val" ]; then
    printf "%b?%b %b%s%b %b[%s]%b: " "$C_CYAN" "$C_RESET" "$C_BOLD" "$prompt" "$C_RESET" "$C_YELLOW" "$default_val" "$C_RESET" >&2
  else
    printf "%b?%b %b%s%b: " "$C_CYAN" "$C_RESET" "$C_BOLD" "$prompt" "$C_RESET" >&2
  fi
  if ! IFS= read -r reply; then
    reply=""
  fi
  if [ -z "$reply" ]; then
    printf '%s' "$default_val"
  else
    printf '%s' "$reply"
  fi
}

prompt_yes_no() {
  local prompt="$1"
  local default_yn="${2:-y}"
  local hint="Y/n"
  if [ "$default_yn" = "n" ]; then
    hint="y/N"
  fi
  while true; do
    local ans=""
    printf "%b?%b %b%s%b %b[%s]%b: " "$C_CYAN" "$C_RESET" "$C_BOLD" "$prompt" "$C_RESET" "$C_YELLOW" "$hint" "$C_RESET" >&2
    if ! IFS= read -r ans; then
      ans=""
    fi
    ans="${ans:-$default_yn}"
    case "$(printf '%s' "$ans" | tr '[:upper:]' '[:lower:]')" in
      y|yes) return 0 ;;
      n|no)  return 1 ;;
      *) printf "%b%s%b\n" "$C_RED" "$(t '请输入 y 或 n。' 'Please enter y or n.')" "$C_RESET" >&2 ;;
    esac
  done
}

pause_enter() {
  echo ""
  printf "%b%s%b" "$C_DIM" "$(t '按回车键继续...' 'Press Enter to continue...')" "$C_RESET"
  IFS= read -r _ || true
}

# Read a secret (token/password) from stdin without echoing it to the terminal.
prompt_secret_line() {
  local prompt="$1"
  local reply=""
  printf "%b?%b %b%s%b: " "$C_CYAN" "$C_RESET" "$C_BOLD" "$prompt" "$C_RESET" >&2
  if ! IFS= read -r -s reply 2>/dev/null; then
    reply=""
  fi
  printf '\n' >&2
  printf '%s' "$reply"
}

# ==============================================================================
# Safety Helpers (guarded recursive delete, checksums, temp files)
# ==============================================================================

# Validate that a path is safe as a recursive-delete target:
#   - non-empty, absolute, not "/" or "."
#   - at least one path component below root (rejects /usr, /var, /opt, ...)
#   - not a well-known critical system directory
# Usage: is_safe_delete_target "$path"; returns 0 when safe.
is_safe_delete_target() {
  local p="${1:-}"
  p="${p%/}"
  case "$p" in
    ""|"/"|".") return 1 ;;
    /*) ;;
    *) return 1 ;;
  esac
  case "$p" in
    /*/*) ;;
    *) return 1 ;;
  esac
  case "$p" in
    /bin|/boot|/dev|/etc|/home|/lib|/lib32|/lib64|/libx32|/media|/mnt|/opt|/proc|/root|/run|/sbin|/srv|/sys|/tmp|/usr|/var)
      return 1 ;;
  esac
  return 0
}

# Guarded recursive delete: refuses empty or dangerous paths, then rm -rf --.
safe_rm_rf() {
  local p="${1:-}"
  if ! is_safe_delete_target "$p"; then
    err "$(t "拒绝执行递归删除：路径不安全 '${p}'。" "Refusing recursive delete: unsafe path '${p}'.")"
    return 1
  fi
  rm -rf -- "$p"
}

# Compute lowercase SHA-256 of a file via sha256sum or shasum fallback.
sha256_of_file() {
  local f="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$f" | awk '{print tolower($1)}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$f" | awk '{print tolower($1)}'
  else
    return 1
  fi
}

register_tmp_path() {
  local p="${1:-}"
  [ -n "$p" ] || return 0
  TMP_CLEANUP_PATHS+=("$p")
}

cleanup_tmp_paths() {
  local p
  for p in "${TMP_CLEANUP_PATHS[@]:-}"; do
    [ -n "$p" ] || continue
    rm -rf -- "$p" 2>/dev/null || true
  done
}
trap cleanup_tmp_paths EXIT

# Create a temp dir under ${TMPDIR:-/tmp} and register it for exit cleanup.
make_tmp_dir() {
  local dir
  dir="$(mktemp -d "${TMPDIR:-/tmp}/${1:-backplane.XXXXXX}")"
  register_tmp_path "$dir"
  printf '%s' "$dir"
}

# Create a temp file under ${TMPDIR:-/tmp} and register it for exit cleanup.
make_tmp_file() {
  local f
  f="$(mktemp "${TMPDIR:-/tmp}/${1:-backplane.XXXXXX}")"
  register_tmp_path "$f"
  printf '%s' "$f"
}

# ==============================================================================
# Language Selection (Bilingual prompt, defaults to CN)
# ==============================================================================
select_language() {
  if [ -n "${SCRIPT_LANG:-}" ]; then
    return 0
  fi
  echo ""
  printf "%b========================================================================%b\n" "$C_CYAN" "$C_RESET"
  printf "  %b%bBackplane 控制面安装与运维工具 / Backplane Setup & Management CLI%b\n" "$C_BOLD" "$C_CYAN" "$C_RESET"
  printf "%b========================================================================%b\n" "$C_CYAN" "$C_RESET"
  section_hdr "请选择界面语言 / Select interface language:"
  printf "  %b1)%b 简体中文 (CN) %b[默认 / Default]%b\n" "$C_CYAN" "$C_RESET" "$C_GREEN" "$C_RESET"
  printf "  %b2)%b English (EN)\n" "$C_CYAN" "$C_RESET"
  local choice=""
  printf "%b?%b %b请输入选项 / Enter choice%b %b[默认/Default: 1]%b: " "$C_CYAN" "$C_RESET" "$C_BOLD" "$C_RESET" "$C_YELLOW" "$C_RESET"
  if ! IFS= read -r choice; then
    choice=""
  fi
  choice="$(printf '%s' "$choice" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]')"
  case "$choice" in
    2|en|english) SCRIPT_LANG="en" ;;
    ""|1|cn|zh|zh-cn|chinese) SCRIPT_LANG="cn" ;;
    *)
      warn "未识别输入 '${choice}'，已使用默认语言 中文(CN) / Unrecognized input, defaulting to CN."
      SCRIPT_LANG="cn"
      ;;
  esac
}

# ==============================================================================
# System Detection & Validation Helpers
# ==============================================================================
require_root() {
  if [ "$(id -u)" -eq 0 ]; then
    return 0
  fi
  err "$(t '此操作需要 root 权限，请使用 sudo 运行：sudo bash '"$0" 'Root privileges required. Please run with sudo: sudo bash '"$0")"
  return 1
}

detect_arch() {
  local m
  m="$(uname -m)"
  case "$m" in
    x86_64|amd64)  echo "amd64" ;;
    aarch64|arm64) echo "arm64" ;;
    *) echo "$m" ;;
  esac
}

detect_os_info() {
  OS_ID="unknown"
  OS_PRETTY="$(uname -s) $(uname -m)"
  if [ -r /etc/os-release ]; then
    # shellcheck disable=SC1091
    OS_ID="$(. /etc/os-release && printf '%s' "${ID:-unknown}")"
    OS_PRETTY="$(. /etc/os-release && printf '%s' "${PRETTY_NAME:-$OS_ID}")"
  fi
}

detect_pkg_manager() {
  if command -v apt-get >/dev/null 2>&1; then
    echo "apt"
  elif command -v dnf >/dev/null 2>&1; then
    echo "dnf"
  elif command -v yum >/dev/null 2>&1; then
    echo "yum"
  elif command -v pacman >/dev/null 2>&1; then
    echo "pacman"
  elif command -v zypper >/dev/null 2>&1; then
    echo "zypper"
  elif command -v apk >/dev/null 2>&1; then
    echo "apk"
  else
    echo "none"
  fi
}

detect_init_system() {
  if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    echo "systemd"
  elif command -v rc-service >/dev/null 2>&1; then
    echo "openrc"
  else
    echo "sysv"
  fi
}

is_valid_port() {
  local p="${1:-}"
  case "$p" in
    ""|*[!0-9]*) return 1 ;;
  esac
  [ "$p" -ge 1 ] && [ "$p" -le 65535 ]
}

is_valid_ip() {
  local ip="${1:-}"
  if [ -z "$ip" ]; then
    return 1
  fi
  # Allow IPv4 dotted quad (0.0.0.0 .. 255.255.255.255)
  if printf '%s' "$ip" | grep -Eq '^([0-9]{1,3}\.){3}[0-9]{1,3}$'; then
    local IFS='.'
    # shellcheck disable=SC2206
    local octets=($ip)
    local o
    for o in "${octets[@]}"; do
      [ "$o" -le 255 ] 2>/dev/null || return 1
    done
    return 0
  fi
  # Allow IPv6 literals (with optional brackets stripped outside) such as :: or ::1 or 2001:db8::1
  if printf '%s' "$ip" | grep -Eq '^[0-9a-fA-F:]+$' && printf '%s' "$ip" | grep -q ':'; then
    return 0
  fi
  return 1
}

normalize_ip_input() {
  local raw="$1"
  raw="${raw#[}"
  raw="${raw%]}"
  printf '%s' "$raw"
}

list_host_ips() {
  if command -v ip >/dev/null 2>&1; then
    ip -4 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | sort -u
  elif command -v hostname >/dev/null 2>&1; then
    hostname -I 2>/dev/null | tr ' ' '\n' | grep -E '^[0-9]+\.' | sort -u || true
  fi
}

is_port_in_use() {
  local port="$1"
  if command -v ss >/dev/null 2>&1; then
    ss -ltn 2>/dev/null | awk '{print $4}' | grep -Eq "(:|\])${port}$"
    return $?
  fi
  return 1
}

format_listen_addr() {
  local ip="$1"
  local port="$2"
  if printf '%s' "$ip" | grep -q ':'; then
    printf '[%s]:%s' "$ip" "$port"
  else
    printf '%s:%s' "$ip" "$port"
  fi
}

# ==============================================================================
# Discovery of Existing Installations (Metadata + systemd unit ExecStart parsing)
# ==============================================================================
extract_flag_value() {
  local line="$1"
  local flag="$2"
  # Matches `-flag=val` or `-flag val` (quoted or unquoted)
  printf '%s' "$line" | awk -v f="$flag" '
    {
      for (i = 1; i <= NF; i++) {
        tok = $i
        gsub(/^["'\'']|["'\'']$/, "", tok)
        if (index(tok, f "=") == 1) {
          val = substr(tok, length(f) + 2)
          gsub(/^["'\'']|["'\'']$/, "", val)
          print val
          exit
        }
        if (tok == f && i < NF) {
          val = $(i + 1)
          gsub(/^["'\'']|["'\'']$/, "", val)
          print val
          exit
        }
      }
    }
  '
}

read_systemd_execstart() {
  local unit_file="$1"
  [ -r "$unit_file" ] || return 1
  # Join backslash line continuations before grabbing ExecStart=
  awk '
    /\\$/ {
      sub(/\\$/, " ")
      buf = buf $0
      next
    }
    {
      line = buf $0
      buf = ""
      if (line ~ /^ExecStart=/) {
        sub(/^ExecStart=/, "", line)
        print line
        exit
      }
    }
  ' "$unit_file"
}

load_kv_file() {
  local file="$1"
  [ -r "$file" ] || return 0
  while IFS='=' read -r k v; do
    case "$k" in
      ""|\#*) continue ;;
    esac
    v="${v%\"}"
    v="${v#\"}"
    case "$k" in
      MASTER_BIN)        MASTER_BIN="$v" ;;
      MASTER_LISTEN)     MASTER_LISTEN="$v" ;;
      MASTER_IP)         MASTER_IP="$v" ;;
      MASTER_PORT)       MASTER_PORT="$v" ;;
      MASTER_DATA_DIR)   MASTER_DATA_DIR="$v" ;;
      MASTER_SRC_DIR)    MASTER_SRC_DIR="$v" ;;
      MASTER_REPO_URL)   MASTER_REPO_URL="$v" ;;
      MASTER_VERSION)    MASTER_VERSION="$v" ;;
      AGENT_BIN)         AGENT_BIN="$v" ;;
      AGENT_STATE_DIR)   AGENT_STATE_DIR="$v" ;;
      AGENT_MASTER_URL)  AGENT_MASTER_URL="$v" ;;
    esac
  done < "$file"
}

save_master_meta() {
  mkdir -p "$BACKPLANE_CONFIG_DIR"
  chmod 0700 "$BACKPLANE_CONFIG_DIR" 2>/dev/null || true
  (
    umask 077
    cat > "${BACKPLANE_CONFIG_DIR}/master.conf" <<EOF
MASTER_BIN="${MASTER_BIN}"
MASTER_LISTEN="${MASTER_LISTEN}"
MASTER_IP="${MASTER_IP}"
MASTER_PORT="${MASTER_PORT}"
MASTER_DATA_DIR="${MASTER_DATA_DIR}"
MASTER_SRC_DIR="${MASTER_SRC_DIR:-}"
MASTER_REPO_URL="${MASTER_REPO_URL:-}"
MASTER_VERSION="${MASTER_VERSION:-}"
EOF
  )
  chmod 0600 "${BACKPLANE_CONFIG_DIR}/master.conf" 2>/dev/null || true
}

save_agent_meta() {
  mkdir -p "$BACKPLANE_CONFIG_DIR"
  chmod 0700 "$BACKPLANE_CONFIG_DIR" 2>/dev/null || true
  (
    umask 077
    cat > "${BACKPLANE_CONFIG_DIR}/agent.conf" <<EOF
AGENT_BIN="${AGENT_BIN}"
AGENT_STATE_DIR="${AGENT_STATE_DIR}"
AGENT_MASTER_URL="${AGENT_MASTER_URL:-}"
EOF
  )
  chmod 0600 "${BACKPLANE_CONFIG_DIR}/agent.conf" 2>/dev/null || true
}

inspect_master_installation() {
  MASTER_INSTALLED=0
  MASTER_RUNNING=0
  MASTER_BIN=""
  MASTER_LISTEN=""
  MASTER_IP="$BACKPLANE_DEFAULT_IP"
  MASTER_PORT="$BACKPLANE_DEFAULT_PORT"
  MASTER_DATA_DIR="$BACKPLANE_DEFAULT_MASTER_DATA"
  MASTER_SRC_DIR="${REPO_DIR:-}"
  MASTER_REPO_URL="${DEFAULT_GITEA_BASE}/${DEFAULT_GITEA_OWNER}/${DEFAULT_REPO_NAME}"
  MASTER_VERSION=""

  load_kv_file "${BACKPLANE_CONFIG_DIR}/master.conf"

  local unit="${BACKPLANE_SYSTEMD_DIR}/backplaned.service"
  if [ -f "$unit" ]; then
    MASTER_INSTALLED=1
    local exec_line=""
    exec_line="$(read_systemd_execstart "$unit" || true)"
    if [ -n "$exec_line" ]; then
      local first_tok="${exec_line%% *}"
      [ -n "$first_tok" ] && MASTER_BIN="$first_tok"
      local l="" d=""
      l="$(extract_flag_value "$exec_line" "-listen")"
      d="$(extract_flag_value "$exec_line" "-data-dir")"
      [ -n "$l" ] && MASTER_LISTEN="$l"
      [ -n "$d" ] && MASTER_DATA_DIR="$d"
    fi
  elif [ -f "${BACKPLANE_INITD_DIR}/backplaned" ]; then
    MASTER_INSTALLED=1
  fi

  if [ -n "$MASTER_LISTEN" ]; then
    MASTER_PORT="${MASTER_LISTEN##*:}"
    local host_part="${MASTER_LISTEN%:*}"
    host_part="${host_part#[}"
    host_part="${host_part%]}"
    [ -n "$host_part" ] && MASTER_IP="$host_part"
  fi

  if [ -z "$MASTER_BIN" ]; then
    if [ -x "${BACKPLANE_DEFAULT_BIN_DIR}/backplaned" ]; then
      MASTER_BIN="${BACKPLANE_DEFAULT_BIN_DIR}/backplaned"
      MASTER_INSTALLED=1
    elif [ "${BACKPLANE_SANDBOX:-0}" != "1" ] && command -v backplaned >/dev/null 2>&1; then
      MASTER_BIN="$(command -v backplaned)"
      MASTER_INSTALLED=1
    fi
  elif [ -e "$MASTER_BIN" ]; then
    MASTER_INSTALLED=1
  fi

  if [ "${BACKPLANE_SANDBOX:-0}" != "1" ]; then
    if command -v pgrep >/dev/null 2>&1 && pgrep -x backplaned >/dev/null 2>&1; then
      MASTER_RUNNING=1
      MASTER_INSTALLED=1
    elif command -v systemctl >/dev/null 2>&1 && systemctl is-active --quiet backplaned 2>/dev/null; then
      MASTER_RUNNING=1
      MASTER_INSTALLED=1
    elif command -v rc-service >/dev/null 2>&1 && rc-service backplaned status >/dev/null 2>&1; then
      MASTER_RUNNING=1
      MASTER_INSTALLED=1
    fi
  fi

  if [ -z "$MASTER_BIN" ]; then
    MASTER_BIN="${BACKPLANE_DEFAULT_BIN_DIR}/backplaned"
  fi
}

inspect_agent_installation() {
  AGENT_INSTALLED=0
  AGENT_RUNNING=0
  AGENT_BIN=""
  AGENT_STATE_DIR="$BACKPLANE_DEFAULT_AGENT_DATA"
  AGENT_MASTER_URL=""

  load_kv_file "${BACKPLANE_CONFIG_DIR}/agent.conf"

  local unit="${BACKPLANE_SYSTEMD_DIR}/bp-agent.service"
  if [ -f "$unit" ]; then
    AGENT_INSTALLED=1
    local exec_line=""
    exec_line="$(read_systemd_execstart "$unit" || true)"
    if [ -n "$exec_line" ]; then
      local first_tok="${exec_line%% *}"
      [ -n "$first_tok" ] && AGENT_BIN="$first_tok"
      local s="" m=""
      s="$(extract_flag_value "$exec_line" "-state-dir")"
      m="$(extract_flag_value "$exec_line" "-master")"
      [ -n "$s" ] && AGENT_STATE_DIR="$s"
      [ -n "$m" ] && AGENT_MASTER_URL="$m"
    fi
  elif [ -f "${BACKPLANE_INITD_DIR}/bp-agent" ]; then
    AGENT_INSTALLED=1
  fi

  if [ -z "$AGENT_BIN" ]; then
    if [ -x "${BACKPLANE_DEFAULT_BIN_DIR}/bp-agent" ]; then
      AGENT_BIN="${BACKPLANE_DEFAULT_BIN_DIR}/bp-agent"
      AGENT_INSTALLED=1
    elif [ "${BACKPLANE_SANDBOX:-0}" != "1" ] && command -v bp-agent >/dev/null 2>&1; then
      AGENT_BIN="$(command -v bp-agent)"
      AGENT_INSTALLED=1
    fi
  elif [ -e "$AGENT_BIN" ]; then
    AGENT_INSTALLED=1
  fi

  if [ "${BACKPLANE_SANDBOX:-0}" != "1" ]; then
    if command -v pgrep >/dev/null 2>&1 && pgrep -x bp-agent >/dev/null 2>&1; then
      AGENT_RUNNING=1
      AGENT_INSTALLED=1
    elif command -v systemctl >/dev/null 2>&1 && systemctl is-active --quiet bp-agent 2>/dev/null; then
      AGENT_RUNNING=1
      AGENT_INSTALLED=1
    elif command -v rc-service >/dev/null 2>&1 && rc-service bp-agent status >/dev/null 2>&1; then
      AGENT_RUNNING=1
      AGENT_INSTALLED=1
    fi
  fi

  if [ -z "$AGENT_BIN" ]; then
    AGENT_BIN="${BACKPLANE_DEFAULT_BIN_DIR}/bp-agent"
  fi
}

# ==============================================================================
# JSON Extraction Helpers (python3 -> node -> jq -> grep/sed fallback)
# ==============================================================================
# Extract a single string/scalar field from JSON safely via python3, node, jq, or sed.
json_get_str() {
  local json="$1"
  local key="$2"
  local def="${3:-}"
  local out=""
  if command -v python3 >/dev/null 2>&1; then
    out="$(printf '%s' "$json" | python3 -c "
import json, sys
try:
    d = json.load(sys.stdin)
    v = d.get(sys.argv[1]) if isinstance(d, dict) else None
    if v is not None:
        sys.stdout.write(str(v))
except Exception:
    pass
" "$key" 2>/dev/null || true)"
  elif command -v node >/dev/null 2>&1; then
    out="$(printf '%s' "$json" | node -e "
let raw = '';
process.stdin.on('data', c => raw += c);
process.stdin.on('end', () => {
  try {
    const d = JSON.parse(raw);
    const k = process.argv[1];
    if (d && typeof d === 'object' && d[k] !== undefined && d[k] !== null) {
      process.stdout.write(String(d[k]));
    }
  } catch (_) {}
});
" "$key" 2>/dev/null || true)"
  elif command -v jq >/dev/null 2>&1; then
    out="$(printf '%s' "$json" | jq -r --arg k "$key" '.[$k] // empty' 2>/dev/null || true)"
  else
    out="$(printf '%s' "$json" | sed -n "s/.*\"${key}\"[[:space:]]*:[[:space:]]*\"\{0,1\}\([^\",}]*\)\"\{0,1\}.*/\1/p" | head -n 1 || true)"
  fi
  if [ -z "$out" ]; then
    printf '%s' "$def"
  else
    printf '%s' "$out"
  fi
}

count_nodes_in_state_json() {
  local state_file="$1"
  [ -r "$state_file" ] || { echo "0"; return 0; }
  if command -v python3 >/dev/null 2>&1; then
    python3 -c "
import json, sys
try:
    with open(sys.argv[1], 'r', encoding='utf-8') as f:
        d = json.load(f)
    nodes = d.get('nodes') or {}
    print(len(nodes) if isinstance(nodes, dict) else 0)
except Exception:
    print(0)
" "$state_file" 2>/dev/null || echo "0"
    return 0
  fi
  if command -v node >/dev/null 2>&1; then
    node -e "
const fs = require('fs');
try {
  const d = JSON.parse(fs.readFileSync(process.argv[1], 'utf8'));
  const n = d && d.nodes && typeof d.nodes === 'object' ? Object.keys(d.nodes).length : 0;
  console.log(n);
} catch { console.log(0); }
" "$state_file" 2>/dev/null || echo "0"
    return 0
  fi
  # Lightweight POSIX fallback: count `"id":` occurrences inside `"nodes"` block if python/node unavailable
  local cnt=""
  cnt="$(grep -o '"id"[[:space:]]*:' "$state_file" 2>/dev/null | wc -l | tr -d '[:space:]' || echo 0)"
  echo "${cnt:-0}"
}

extract_token_from_state_json() {
  local state_file="$1"
  [ -r "$state_file" ] || return 0
  if command -v python3 >/dev/null 2>&1; then
    python3 -c "
import json, sys
try:
    with open(sys.argv[1], 'r', encoding='utf-8') as f:
        d = json.load(f)
    tokens = d.get('tokens') or {}
    for k, v in tokens.items():
        if isinstance(v, dict) and (v.get('reusable') or not v.get('used')):
            print(v.get('token') or k)
            break
except Exception:
    pass
" "$state_file" 2>/dev/null || true
  elif command -v node >/dev/null 2>&1; then
    node -e "
const fs = require('fs');
try {
  const d = JSON.parse(fs.readFileSync(process.argv[1], 'utf8'));
  const t = d.tokens || {};
  for (const [k, v] of Object.entries(t)) {
    if (v && (v.reusable || !v.used)) { console.log(v.token || k); break; }
  }
} catch {}
" "$state_file" 2>/dev/null || true
  fi
}

query_master_health_nodes() {
  local port="${1:-18080}"
  local raw=""
  if command -v curl >/dev/null 2>&1; then
    raw="$(curl -fsS --max-time 2 "http://127.0.0.1:${port}/api/v1/health" 2>/dev/null || true)"
  fi
  if [ -z "$raw" ]; then
    return 1
  fi
  local total="" online=""
  total="$(json_get_str "$raw" "total_nodes" "0")"
  online="$(json_get_str "$raw" "online_nodes" "0")"
  echo "${total:-0}:${online:-0}"
}

# Computes whether Master uninstall MUST remain locked because bp-agent is not
# completely removed (either local bp-agent exists or Master still tracks nodes).
# Sets:
#   MASTER_UNINSTALL_LOCKED=1|0
#   MASTER_UNINSTALL_REASON="..."
check_master_uninstall_guard() {
  inspect_master_installation
  inspect_agent_installation

  MASTER_UNINSTALL_LOCKED=0
  MASTER_UNINSTALL_REASON=""
  CLUSTER_TOTAL_NODES=0
  CLUSTER_ONLINE_NODES=0

  local reasons=()

  if [ "$AGENT_INSTALLED" -eq 1 ]; then
    reasons+=("$(t \
      "本机仍存在 bp-agent（服务/进程/二进制未卸载）" \
      "Local bp-agent is still installed or running on this host")")
  fi

  local health_pair=""
  if health_pair="$(query_master_health_nodes "$MASTER_PORT")"; then
    CLUSTER_TOTAL_NODES="${health_pair%%:*}"
    CLUSTER_ONLINE_NODES="${health_pair##*:}"
    if [ "${CLUSTER_TOTAL_NODES:-0}" -gt 0 ] 2>/dev/null; then
      reasons+=("$(t \
        "Master 当前仍有 ${CLUSTER_TOTAL_NODES} 个已注册节点（其中 ${CLUSTER_ONLINE_NODES} 个在线），请先卸载并清理所有节点的 bp-agent" \
        "Master still has ${CLUSTER_TOTAL_NODES} registered node(s) (${CLUSTER_ONLINE_NODES} online); remove all bp-agent nodes first")")
    fi
  elif [ -f "${MASTER_DATA_DIR}/settings.json" ]; then
    local cfg_driver=""
    cfg_driver="$(grep -o '"driver"[[:space:]]*:[[:space:]]*"[^"]*"' "${MASTER_DATA_DIR}/settings.json" 2>/dev/null | head -n 1 | sed -E 's/.*"([^"]+)"$/\1/' || true)"
    if [ "$cfg_driver" = "mysql" ] || [ "$cfg_driver" = "postgres" ]; then
      reasons+=("$(t \
        "Master 使用外部数据库 (${cfg_driver}) 且服务当前未启动，无法离线确认节点是否已全部清除，请先启动 Master 服务" \
        "Master uses external DB (${cfg_driver}) while stopped; start Master first to verify 0 remaining bp-agent nodes")")
    elif [ -f "${MASTER_DATA_DIR}/state.json" ]; then
      CLUSTER_TOTAL_NODES="$(count_nodes_in_state_json "${MASTER_DATA_DIR}/state.json")"
      if [ "${CLUSTER_TOTAL_NODES:-0}" -gt 0 ] 2>/dev/null; then
        reasons+=("$(t \
          "数据目录 ${MASTER_DATA_DIR}/state.json 中仍保留 ${CLUSTER_TOTAL_NODES} 个已注册节点记录，说明集群中仍有 bp-agent 未清理" \
          "${MASTER_DATA_DIR}/state.json still contains ${CLUSTER_TOTAL_NODES} registered node(s)")")
      fi
    fi
  elif [ -f "${MASTER_DATA_DIR}/state.json" ]; then
    CLUSTER_TOTAL_NODES="$(count_nodes_in_state_json "${MASTER_DATA_DIR}/state.json")"
    if [ "${CLUSTER_TOTAL_NODES:-0}" -gt 0 ] 2>/dev/null; then
      reasons+=("$(t \
        "数据目录 ${MASTER_DATA_DIR}/state.json 中仍保留 ${CLUSTER_TOTAL_NODES} 个已注册节点记录，说明集群中仍有 bp-agent 未清理" \
        "${MASTER_DATA_DIR}/state.json still contains ${CLUSTER_TOTAL_NODES} registered node(s)")")
    fi
  fi

  if [ "${#reasons[@]}" -gt 0 ]; then
    MASTER_UNINSTALL_LOCKED=1
    local joined=""
    local r
    for r in "${reasons[@]}"; do
      if [ -z "$joined" ]; then
        joined="$r"
      else
        joined="${joined}; ${r}"
      fi
    done
    MASTER_UNINSTALL_REASON="$joined"
  fi
}

# ==============================================================================
# Enhanced Tools Detection & Installation
# ==============================================================================
# Detect discrete GPUs / NPUs via sysfs PCI class & vendor IDs (zero bridge/IOMMU false positives).
# Emits "<needed_smi>|<description>" lines only for supported compute accelerator vendors:
#   0x10de -> nvidia-smi
#   0x1002 -> rocm-smi (only display/3D/accel classes, never AMD CPU bridges/IOMMU)
#   0x9999 -> mx-smi
#   0x19e5 -> npu-smi (skipping Hi171x BMC VGA 0x1711)
detect_gpu_npu_hardware_hints() {
  local dev cls vendor devid bdf needed label desc
  for dev in /sys/bus/pci/devices/*; do
    [ -r "${dev}/class" ] && [ -r "${dev}/vendor" ] && [ -r "${dev}/device" ] || continue
    cls="$(tr '[:upper:]' '[:lower:]' < "${dev}/class" 2>/dev/null || true)"
    vendor="$(tr '[:upper:]' '[:lower:]' < "${dev}/vendor" 2>/dev/null || true)"
    devid="$(tr '[:upper:]' '[:lower:]' < "${dev}/device" 2>/dev/null || true)"

    case "$cls" in
      0x0300*|0x0302*|0x0380*|0x1200*) ;;
      *) continue ;;
    esac

    needed=""
    label=""
    case "$vendor" in
      0x10de) needed="nvidia-smi"; label="NVIDIA GPU" ;;
      0x1002) needed="rocm-smi"; label="AMD Radeon/Instinct GPU" ;;
      0x9999) needed="mx-smi"; label="MetaX GPU" ;;
      0x19e5)
        if [ "$devid" != "0x1711" ]; then
          needed="npu-smi"
          label="Huawei Ascend NPU"
        fi
        ;;
    esac
    [ -n "$needed" ] || continue

    bdf="$(basename "$dev")"
    desc="${label} (${bdf})"
    if command -v lspci >/dev/null 2>&1; then
      local line=""
      line="$(lspci -s "$bdf" 2>/dev/null | head -n 1 || true)"
      [ -n "$line" ] && desc="$line"
    fi
    echo "${needed}|${desc}"
  done
}

pkg_install_packages() {
  local pm="$1"
  shift
  local pkgs=("$@")
  [ "${#pkgs[@]}" -gt 0 ] || return 0

  case "$pm" in
    apt)
      DEBIAN_FRONTEND=noninteractive apt-get update -y
      DEBIAN_FRONTEND=noninteractive apt-get install -y "${pkgs[@]}"
      ;;
    dnf)
      dnf install -y "${pkgs[@]}"
      ;;
    yum)
      yum install -y "${pkgs[@]}"
      ;;
    pacman)
      pacman -Sy --noconfirm "${pkgs[@]}"
      ;;
    zypper)
      zypper --non-interactive install "${pkgs[@]}"
      ;;
    apk)
      apk add --no-cache "${pkgs[@]}"
      ;;
    *)
      err "$(t '未检测到受支持的系统包管理器，无法自动安装。' 'No supported OS package manager found.')"
      return 1
      ;;
  esac
}

run_enhanced_tools_wizard() {
  banner "$(t '增强工具包检测' 'Hardware Tools Check')"

  local pm
  pm="$(detect_pkg_manager)"

  local has_smart=0 has_ipmi=0 has_lldp=0
  command -v smartctl >/dev/null 2>&1 && has_smart=1
  command -v ipmitool >/dev/null 2>&1 && has_ipmi=1
  command -v lldpctl  >/dev/null 2>&1 && has_lldp=1

  local easy_missing=()
  if [ "$has_smart" -eq 1 ]; then
    printf "  %b[OK]%b smartmontools (smartctl) - %s\n" "$C_GREEN" "$C_RESET" "$(t '磁盘 S.M.A.R.T. 检测' 'Disk S.M.A.R.T. diagnostics')"
  else
    printf "  %b[!!]%b smartmontools (smartctl) - %b%s%b\n" "$C_YELLOW" "$C_RESET" "$C_DIM" "$(t '未安装（磁盘 S.M.A.R.T. 检测）' 'Not installed (Disk S.M.A.R.T.)')" "$C_RESET"
    easy_missing+=("smartmontools")
  fi

  if [ "$has_ipmi" -eq 1 ]; then
    printf "  %b[OK]%b ipmitool                 - %s\n" "$C_GREEN" "$C_RESET" "$(t '本机带外 BMC / UID 定位灯' 'Local BMC / UID LED')"
  else
    printf "  %b[!!]%b ipmitool                 - %b%s%b\n" "$C_YELLOW" "$C_RESET" "$C_DIM" "$(t '未安装（本机带外 BMC / UID 定位灯）' 'Not installed (Local BMC / UID LED)')" "$C_RESET"
    easy_missing+=("ipmitool")
  fi

  if [ "$has_lldp" -eq 1 ]; then
    printf "  %b[OK]%b lldpd (lldpctl)          - %s\n" "$C_GREEN" "$C_RESET" "$(t '交换机链路邻居发现' 'Switch neighbor discovery')"
  else
    printf "  %b[!!]%b lldpd (lldpctl)          - %b%s%b\n" "$C_YELLOW" "$C_RESET" "$C_DIM" "$(t '未安装（交换机链路邻居发现）' 'Not installed (Switch neighbor discovery)')" "$C_RESET"
    easy_missing+=("lldpd")
  fi

  # Only report GPU/NPU SMI tools if actually present OR real accelerator PCI hardware is detected.
  local smi_cmd
  for smi_cmd in nvidia-smi rocm-smi mx-smi npu-smi; do
    if command -v "$smi_cmd" >/dev/null 2>&1; then
      printf "  %b[OK]%b %-24s - %s\n" "$C_GREEN" "$C_RESET" "$smi_cmd" "$(t '已就绪' 'Ready')"
    fi
  done

  local hw_hints="" missing_gpu_notices=()
  hw_hints="$(detect_gpu_npu_hardware_hints || true)"
  if [ -n "$hw_hints" ]; then
    local needed desc
    while IFS='|' read -r needed desc; do
      [ -n "$needed" ] || continue
      if ! command -v "$needed" >/dev/null 2>&1; then
        missing_gpu_notices+=("${desc} -> ${needed}")
      fi
    done <<< "$hw_hints"
  fi
  if [ "${#missing_gpu_notices[@]}" -gt 0 ]; then
    echo ""
    warn "$(t '检测到硬件加速卡，需自行按厂商文档安装对应驱动与工具后才可采集显卡/NPU 指标：' 'Detected accelerator hardware; please install vendor drivers/tools manually:')"
    local item
    for item in "${missing_gpu_notices[@]}"; do
      echo "    - ${item}"
    done
  fi

  if [ "${#easy_missing[@]}" -eq 0 ]; then
    echo ""
    ok "$(t '系统增强工具包已全部就绪。' 'Hardware tools are ready.')"
    return 0
  fi

  if [ "$pm" = "none" ]; then
    echo ""
    warn "$(t '未检测到系统包管理器，如需上述缺失工具请手动安装：' 'No OS package manager detected; install manually if needed: ') ${easy_missing[*]}"
    return 0
  fi

  echo ""
  if prompt_yes_no "$(t "是否通过 ${pm} 安装缺失工具 [${easy_missing[*]}]？" "Install missing packages [${easy_missing[*]}] via ${pm}?")" "y"; then
    require_root || return 1
    menu_opt "1" "$(t '全部安装' 'Install all'): ${easy_missing[*]}"
    menu_opt "2" "$(t '逐个选择' 'Select one by one')"
    menu_opt "3" "$(t '跳过' 'Skip')"
    local mode=""
    mode="$(prompt_line "$(t '请选择' 'Choice')" "1")"
    local to_install=()
    case "$mode" in
      1) to_install=("${easy_missing[@]}") ;;
      2)
        local p
        for p in "${easy_missing[@]}"; do
          if prompt_yes_no "$(t "安装 ${p}？" "Install ${p}?")" "y"; then
            to_install+=("$p")
          fi
        done
        ;;
      *)
        info "$(t '已跳过。' 'Skipped.')"
        return 0
        ;;
    esac

    if [ "${#to_install[@]}" -gt 0 ]; then
      info "$(t "正在安装: ${to_install[*]} ..." "Installing: ${to_install[*]} ...")"
      if pkg_install_packages "$pm" "${to_install[@]}"; then
        local p
        for p in "${to_install[@]}"; do
          if [ "$p" = "lldpd" ] && command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
            systemctl enable --now lldpd >/dev/null 2>&1 || true
          fi
        done
        ok "$(t "安装完成: ${to_install[*]}" "Installed: ${to_install[*]}")"
      else
        warn "$(t '部分工具安装失败，不影响 Backplane 主体运行。' 'Some packages failed to install; core Backplane features remain unaffected.')"
      fi
    fi
  fi
}

# ==============================================================================
# Build & Release Download Helpers
# ==============================================================================
check_build_dependencies() {
  local need_go=1 need_node=1 need_git=1
  command -v go   >/dev/null 2>&1 && need_go=0
  command -v node >/dev/null 2>&1 && command -v npm >/dev/null 2>&1 && need_node=0
  command -v git  >/dev/null 2>&1 && need_git=0

  local go_ver="" node_ver=""
  [ "$need_go" -eq 0 ] && go_ver="$(go version 2>/dev/null || true)"
  [ "$need_node" -eq 0 ] && node_ver="$(node -v 2>/dev/null || true)"

  section_hdr "$(t '构建环境检测：' 'Build toolchain check:')"
  [ "$need_git" -eq 0 ]  && printf "  %b[OK]%b git  (%s)\n" "$C_GREEN" "$C_RESET" "$(git --version)" || printf "  %b[!!]%b git  %b%s%b\n" "$C_YELLOW" "$C_RESET" "$C_RED" "$(t '未安装' 'missing')" "$C_RESET"
  [ "$need_go" -eq 0 ]   && printf "  %b[OK]%b go   (%s)\n" "$C_GREEN" "$C_RESET" "$go_ver" || printf "  %b[!!]%b go   %b%s%b\n" "$C_YELLOW" "$C_RESET" "$C_RED" "$(t '未安装 (需 1.24+)' 'missing (need 1.24+)')" "$C_RESET"
  [ "$need_node" -eq 0 ] && printf "  %b[OK]%b node (%s) + npm\n" "$C_GREEN" "$C_RESET" "$node_ver" || printf "  %b[!!]%b node/npm %b%s%b\n" "$C_YELLOW" "$C_RESET" "$C_RED" "$(t '未安装 (需 Node 20+)' 'missing (need Node 20+)')" "$C_RESET"

  if [ "$need_go" -eq 1 ] || [ "$need_node" -eq 1 ] || [ "$need_git" -eq 1 ]; then
    warn "$(t '当前缺少部分源码编译工具。如不想在本机配置 Go/Node，可返回选择「从 Release 下载预编译二进制安装」。' 'Some build tools are missing. You can install them or choose prebuilt Release download instead.')"
    return 1
  fi

  # Check Node major >= 20
  local node_major=""
  node_major="$(printf '%s' "$node_ver" | sed -E 's/^v([0-9]+).*/\1/')"
  if [ -n "$node_major" ] && [ "$node_major" -lt 20 ] 2>/dev/null; then
    warn "$(t "当前 Node.js 版本为 ${node_ver}，建议使用 Node.js 20+。" "Node.js ${node_ver} detected; Node.js 20+ is recommended.")"
  fi
  return 0
}

build_from_source_dir() {
  local src_dir="$1"
  local arch="$2"
  local use_cn_mirror="${3:-1}"

  if [ ! -f "${src_dir}/go.mod" ] || [ ! -d "${src_dir}/web" ]; then
    err "$(t "无效源码目录: ${src_dir}" "Invalid source directory: ${src_dir}")"
    return 1
  fi

  check_build_dependencies || return 1

  local go_mod="" short_sha="" build_ver="" build_ts="" ld_flags=""
  short_sha="$(git -C "$src_dir" rev-parse --short=7 HEAD 2>/dev/null || echo 'local')"
  build_ver="source-${short_sha}"
  build_ts="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  MASTER_VERSION="$build_ver"

  info "$(t '步骤 1/3：编译前端资源 (web/dist)...' 'Step 1/3: Building frontend assets (web/dist)...')"
  (
    cd "${src_dir}/web"
    if [ "$use_cn_mirror" -eq 1 ]; then
      export npm_config_registry="https://registry.npmmirror.com"
    fi
    npm ci --no-audit --no-fund || npm install --no-audit --no-fund
    npm run build
  )

  info "$(t "步骤 2/3：编译 Master (backplaned-linux-${arch})..." "Step 2/3: Building Master (backplaned-linux-${arch})...")"
  mkdir -p "${src_dir}/bin"
  (
    cd "$src_dir"
    if [ "$use_cn_mirror" -eq 1 ]; then
      export GOPROXY="https://goproxy.cn,direct"
      export GOSUMDB="sum.golang.google.cn"
    fi
    go_mod="$(go list -m)"
    ld_flags="-s -w -X main.version=${build_ver} -X ${go_mod}/pkg/buildinfo.Version=${build_ver} -X ${go_mod}/pkg/buildinfo.Commit=${short_sha} -X ${go_mod}/pkg/buildinfo.BuildTime=${build_ts}"
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "$ld_flags" -o "bin/backplaned-linux-${arch}" ./cmd/backplaned

    info "$(t '步骤 3/3：编译全平台托管 bp-agent 二进制...' 'Step 3/3: Building hosted bp-agent binaries...')"
    local platform goos goarch suffix
    for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
      goos="${platform%/*}"
      goarch="${platform#*/}"
      suffix=""
      [ "$goos" = "windows" ] && suffix=".exe"
      CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build -trimpath -ldflags "$ld_flags" -o "bin/bp-agent-${goos}-${goarch}${suffix}" ./cmd/bp-agent
    done
  )
  ok "$(t "源码编译完成 (${build_ver})。" "Source build complete (${build_ver}).")"
}

# Detect whether base URL is GitHub or Gitea/Forgejo
is_github_url() {
  case "$1" in
    *github.com*) return 0 ;;
    *) return 1 ;;
  esac
}

# Build Release API URL from repo URL + mode (latest | stable)
resolve_repo_api_base() {
  local repo_url="$1"
  repo_url="${repo_url%.git}"
  repo_url="${repo_url%/}"
  local scheme_host="" owner="" repo=""
  scheme_host="$(printf '%s' "$repo_url" | sed -E 's#^(https?://[^/]+)/.*#\1#')"
  local path_part="${repo_url#${scheme_host}/}"
  owner="${path_part%%/*}"
  repo="${path_part#*/}"
  repo="${repo%%/*}"
  if is_github_url "$scheme_host"; then
    echo "github|https://api.github.com/repos/${owner}/${repo}/releases"
  else
    echo "gitea|${scheme_host}/api/v1/repos/${owner}/${repo}/releases"
  fi
}

fetch_release_metadata() {
  local repo_url="$1"
  local channel="$2" # "latest" or "stable"
  local spec provider api_prefix raw=""

  spec="$(resolve_repo_api_base "$repo_url")"
  provider="${spec%%|*}"
  api_prefix="${spec#*|}"

  if [ "$channel" = "latest" ]; then
    raw="$(curl -fsSL -H "Accept: application/json" "${api_prefix}/tags/latest" 2>/dev/null || true)"
  else
    raw="$(curl -fsSL -H "Accept: application/json" "${api_prefix}/latest" 2>/dev/null || true)"
    local tag_check=""
    tag_check="$(json_get_str "$raw" "tag_name" "")"
    local pre_check=""
    pre_check="$(json_get_str "$raw" "prerelease" "false")"
    if [ -z "$raw" ] || [ "$tag_check" = "latest" ] || [ "$pre_check" = "True" ] || [ "$pre_check" = "true" ]; then
      local list_url="${api_prefix}?limit=20"
      [ "$provider" = "github" ] && list_url="${api_prefix}?per_page=20"
      local list_raw=""
      list_raw="$(curl -fsSL -H "Accept: application/json" "$list_url" 2>/dev/null || true)"
      if [ -n "$list_raw" ] && command -v python3 >/dev/null 2>&1; then
        raw="$(printf '%s' "$list_raw" | python3 -c "
import json, sys
try:
    items = json.load(sys.stdin)
    for it in items:
        if not it.get('draft') and not it.get('prerelease') and it.get('tag_name') != 'latest':
            json.dump(it, sys.stdout)
            break
except Exception:
    pass
" 2>/dev/null || true)"
      fi
    fi
  fi
  printf '%s' "$raw"
}

download_release_artifacts() {
  local rel_json="$1"
  local out_dir="$2"
  local arch="$3"

  if [ -z "$rel_json" ]; then
    err "$(t '未获取到 Release 元数据。' 'Failed to fetch release metadata.')"
    return 1
  fi
  if ! command -v python3 >/dev/null 2>&1; then
    err "$(t '解析 Release 资产列表需要 python3，请先安装 python3 或使用源码构建。' 'python3 is required to parse release assets.')"
    return 1
  fi

  safe_rm_rf "$out_dir" || return 1
  mkdir -p "$out_dir"

  local asset_lines=""
  asset_lines="$(printf '%s' "$rel_json" | python3 -c "
import json, sys
d = json.load(sys.stdin)
for a in d.get('assets') or []:
    name = a.get('name', '')
    url = a.get('browser_download_url', '')
    if name and url:
        print(f'{name}|{url}')
" 2>/dev/null || true)"

  if [ -z "$asset_lines" ]; then
    err "$(t '该 Release 中没有任何可下载资产。' 'No downloadable assets found in release.')"
    return 1
  fi

  local need_master="backplaned-linux-${arch}"
  local downloaded_master=0
  local -a downloaded=()
  local name url
  while IFS='|' read -r name url; do
    case "$name" in
      "$need_master"|bp-agent-*|SHA256SUMS.txt)
        # Only accept HTTPS download URLs to prevent MITM/tampered assets.
        case "$url" in
          https://*) ;;
          *)
            warn "$(t "跳过非 HTTPS 资产 URL: ${name}" "Skipping non-HTTPS asset URL: ${name}")"
            continue
            ;;
        esac
        info "$(t "下载 ${name} ..." "Downloading ${name} ...")"
        curl -fL --retry 3 --proto '=https' --proto-redir '=https' -o "${out_dir}/${name}" "$url"
        downloaded+=("$name")
        [ "$name" = "$need_master" ] && downloaded_master=1
        ;;
    esac
  done <<< "$asset_lines"

  if [ "$downloaded_master" -eq 0 ]; then
    err "$(t "Release 中未找到 ${need_master}。" "Missing ${need_master} in release assets.")"
    return 1
  fi

  # Mandatory SHA-256 verification: releases always publish SHA256SUMS.txt and
  # every downloaded binary must have a matching entry, otherwise we refuse.
  local sum_file="${out_dir}/SHA256SUMS.txt"
  if [ ! -s "$sum_file" ]; then
    err "$(t 'Release 未提供 SHA256SUMS.txt，拒绝安装未校验的二进制。' 'Release does not provide SHA256SUMS.txt; refusing unverified binaries.')"
    return 1
  fi
  if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
    err "$(t '需要 sha256sum 或 shasum 校验二进制完整性，请先安装其一。' 'sha256sum or shasum is required to verify binaries; please install one.')"
    return 1
  fi

  info "$(t '校验 SHA-256...' 'Verifying SHA-256 checksums...')"
  local f expected actual
  for f in "${downloaded[@]}"; do
    [ "$f" = "SHA256SUMS.txt" ] && continue
    expected="$(awk -v fn="$f" '{b=$2; sub(/.*\//,"",b); if (b==fn || $2==fn) print tolower($1)}' "$sum_file" | head -n 1)"
    if [ -z "$expected" ]; then
      err "$(t "SHA256SUMS.txt 缺少 ${f} 的校验条目。" "SHA256SUMS.txt has no checksum entry for ${f}.")"
      return 1
    fi
    actual="$(sha256_of_file "${out_dir}/${f}")"
    if [ "$actual" != "$expected" ]; then
      err "SHA-256 mismatch for $f (expected=$expected got=$actual)"
      return 1
    fi
  done
  ok "$(t 'SHA-256 校验通过。' 'SHA-256 verification passed.')"
}

# ==============================================================================
# Service Installation & Deployment Helpers
# ==============================================================================
stage_master_binaries() {
  local artifact_dir="$1"
  local arch="$2"
  local master_bin="$3"
  local data_dir="$4"

  local master_src="${artifact_dir}/backplaned-linux-${arch}"
  if [ ! -f "$master_src" ] && [ -f "${artifact_dir}/backplaned" ]; then
    master_src="${artifact_dir}/backplaned"
  fi
  if [ ! -f "$master_src" ]; then
    err "$(t "未找到构建产物 ${master_src}" "Master binary not found: ${master_src}")"
    return 1
  fi

  mkdir -p "$(dirname "$master_bin")" "${data_dir}/agents"
  # Stop service briefly if replacing active binary on Linux (avoid ETXTBSY if needed, though install -m atomic unlink works)
  install -m 0755 "$master_src" "$master_bin"

  local f base staged=0
  for f in "${artifact_dir}"/bp-agent-*; do
    [ -f "$f" ] || continue
    case "$f" in *.sha256) continue ;; esac
    base="$(basename "$f")"
    install -m 0755 "$f" "${data_dir}/agents/${base}"
    staged=$((staged + 1))
  done
  ok "$(t "已安装 Master 至 ${master_bin}，并托管 ${staged} 个 Agent 二进制至 ${data_dir}/agents/" "Installed Master to ${master_bin} and staged ${staged} agent binaries to ${data_dir}/agents/")"
}

write_and_start_master_service() {
  local master_bin="$1"
  local listen_addr="$2"
  local data_dir="$3"
  local fixed_token="${4:-}"
  local admin_pass="${5:-}"
  local init_sys
  init_sys="$(detect_init_system)"

  local exec_cmd="${master_bin} -listen ${listen_addr} -data-dir ${data_dir} -reusable-token=true"
  if [ -n "$fixed_token" ]; then
    exec_cmd="${exec_cmd} -token ${fixed_token}"
  fi

  case "$init_sys" in
    systemd)
      mkdir -p "$BACKPLANE_SYSTEMD_DIR"
      {
        cat <<EOF
[Unit]
Description=Backplane Master Control Plane
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
EOF
        if [ -n "$admin_pass" ]; then
          echo "Environment=\"BACKPLANE_ADMIN_PASSWORD=${admin_pass}\""
        fi
        cat <<EOF
ExecStart=${exec_cmd}
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF
      } > "${BACKPLANE_SYSTEMD_DIR}/backplaned.service"
      # Unit file embeds token/admin password; restrict to root only.
      chmod 0600 "${BACKPLANE_SYSTEMD_DIR}/backplaned.service"
      systemctl daemon-reload
      systemctl enable backplaned >/dev/null 2>&1 || true
      systemctl restart backplaned
      ;;
    openrc)
      mkdir -p "$BACKPLANE_INITD_DIR"
      local openrc_args="-listen ${listen_addr} -data-dir ${data_dir} -reusable-token=true"
      [ -n "$fixed_token" ] && openrc_args="${openrc_args} -token ${fixed_token}"
      cat > "${BACKPLANE_INITD_DIR}/backplaned" <<EOF
#!/sbin/openrc-run
name="backplaned"
description="Backplane Master Control Plane"
command="${master_bin}"
command_args="${openrc_args}"
command_background=true
pidfile="/run/backplaned.pid"
EOF
      # Init script embeds enrollment token; restrict to root only.
      chmod 0700 "${BACKPLANE_INITD_DIR}/backplaned"
      rc-update add backplaned default >/dev/null 2>&1 || true
      rc-service backplaned restart
      ;;
    *)
      mkdir -p "$BACKPLANE_INITD_DIR"
      local sysv_args="-listen ${listen_addr} -data-dir ${data_dir} -reusable-token=true"
      [ -n "$fixed_token" ] && sysv_args="${sysv_args} -token ${fixed_token}"
      cat > "${BACKPLANE_INITD_DIR}/backplaned" <<EOF
#!/bin/sh
BIN="${master_bin}"
ARGS="${sysv_args}"
PIDFILE=/var/run/backplaned.pid
case "\$1" in
  start) nohup "\$BIN" \$ARGS >>/var/log/backplaned.log 2>&1 & echo \$! > "\$PIDFILE" ;;
  stop)  [ -f "\$PIDFILE" ] && kill "\$(cat "\$PIDFILE")" 2>/dev/null || true; rm -f "\$PIDFILE" ;;
  restart) "\$0" stop; sleep 1; "\$0" start ;;
esac
EOF
      chmod 0700 "${BACKPLANE_INITD_DIR}/backplaned"
      "${BACKPLANE_INITD_DIR}/backplaned" restart
      ;;
  esac
}

wait_master_healthy() {
  local port="$1"
  local i=0
  while [ "$i" -lt 20 ]; do
    if query_master_health_nodes "$port" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.5
    i=$((i + 1))
  done
  return 1
}

install_local_agent_service() {
  local master_url="$1"
  local token="$2"
  local agent_bin="$3"
  local state_dir="$4"
  local src_bin="$5"

  if [ ! -f "$src_bin" ]; then
    err "$(t "未找到 Agent 二进制: ${src_bin}" "Agent binary not found: ${src_bin}")"
    return 1
  fi

  mkdir -p "$(dirname "$agent_bin")" "$state_dir"
  install -m 0755 "$src_bin" "$agent_bin"

  # Clear stale credentials if pointing at a different Master URL.
  if [ -f "${state_dir}/credentials.json" ]; then
    local old_cred_raw="" old_cred_url=""
    old_cred_raw="$(cat "${state_dir}/credentials.json" 2>/dev/null || true)"
    old_cred_url="$(json_get_str "$old_cred_raw" "master_url" "")"
    old_cred_url="${old_cred_url%/}"
    if [ -n "$old_cred_url" ] && [ "$old_cred_url" != "${master_url%/}" ]; then
      info "$(t "检测到旧 credentials.json 指向不同 Master (${old_cred_url})，已清理以便重新注册到 ${master_url}。" "Existing credentials.json points to ${old_cred_url}; clearing to re-enroll with ${master_url}.")"
      rm -f "${state_dir}/credentials.json"
    fi
  fi

  local init_sys
  init_sys="$(detect_init_system)"
  case "$init_sys" in
    systemd)
      mkdir -p "$BACKPLANE_SYSTEMD_DIR"
      cat > "${BACKPLANE_SYSTEMD_DIR}/bp-agent.service" <<EOF
[Unit]
Description=Backplane Node Probe Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=${agent_bin} -master ${master_url} -token ${token} -state-dir ${state_dir}
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF
      # Unit file embeds enrollment token; restrict to root only.
      chmod 0600 "${BACKPLANE_SYSTEMD_DIR}/bp-agent.service"
      systemctl daemon-reload
      systemctl enable bp-agent >/dev/null 2>&1 || true
      systemctl restart bp-agent
      ;;
    openrc)
      mkdir -p "$BACKPLANE_INITD_DIR"
      cat > "${BACKPLANE_INITD_DIR}/bp-agent" <<EOF
#!/sbin/openrc-run
name="bp-agent"
description="Backplane Node Probe Agent"
command="${agent_bin}"
command_args="-master ${master_url} -token ${token} -state-dir ${state_dir}"
command_background=true
pidfile="/run/bp-agent.pid"
EOF
      chmod 0700 "${BACKPLANE_INITD_DIR}/bp-agent"
      rc-update add bp-agent default >/dev/null 2>&1 || true
      rc-service bp-agent restart
      ;;
    *)
      mkdir -p "$BACKPLANE_INITD_DIR"
      cat > "${BACKPLANE_INITD_DIR}/bp-agent" <<EOF
#!/bin/sh
BIN="${agent_bin}"
ARGS="-master ${master_url} -token ${token} -state-dir ${state_dir}"
PIDFILE=/var/run/bp-agent.pid
case "\$1" in
  start) nohup "\$BIN" \$ARGS >>/var/log/bp-agent.log 2>&1 & echo \$! > "\$PIDFILE" ;;
  stop)  [ -f "\$PIDFILE" ] && kill "\$(cat "\$PIDFILE")" 2>/dev/null || true; rm -f "\$PIDFILE" ;;
  restart) "\$0" stop; sleep 1; "\$0" start ;;
esac
EOF
      chmod 0700 "${BACKPLANE_INITD_DIR}/bp-agent"
      "${BACKPLANE_INITD_DIR}/bp-agent" restart
      ;;
  esac

  AGENT_BIN="$agent_bin"
  AGENT_STATE_DIR="$state_dir"
  AGENT_MASTER_URL="$master_url"
  save_agent_meta
  ok "$(t "本机 bp-agent 已安装至 ${agent_bin} 并启动注册到 ${master_url}。" "Local bp-agent installed to ${agent_bin} and registered to ${master_url}.")"

  if [ "${BACKPLANE_SANDBOX:-0}" != "1" ] && [ "$init_sys" = "systemd" ] && command -v journalctl >/dev/null 2>&1; then
    sleep 2
    local recent_log=""
    recent_log="$(journalctl -u bp-agent -n 15 --no-pager 2>/dev/null || true)"
    if printf '%s' "$recent_log" | grep -q 'enroll rejected\|status 401'; then
      warn "$(t "bp-agent 注册或鉴权失败，请检查 Token / Master 地址或旧节点凭证：" "bp-agent registration/auth failed; check Token, Master URL, or stale credentials:")"
      printf '%s\n' "$recent_log" | grep -E 'enroll rejected|status 401|loaded existing credentials' | tail -n 3 || true
    elif printf '%s' "$recent_log" | grep -q 'connected to master'; then
      ok "$(t "bp-agent 已成功连接并注册到 Master (${master_url})。" "bp-agent connected and enrolled to Master (${master_url}).")"
    fi
  fi
}

# ==============================================================================
# Menu Action 1: Interactive Master Setup / Reconfigure Wizard
# ==============================================================================
choose_repo_url_prompt() {
  local current="${1:-${DEFAULT_GITEA_BASE}/${DEFAULT_GITEA_OWNER}/${DEFAULT_REPO_NAME}}"
  section_hdr "$(t '选择仓库源：' 'Select repository source:')" >&2
  printf "  %b1)%b Gitea (%b%s/%s/%s%b)\n" "$C_CYAN" "$C_RESET" "$C_DIM" "$DEFAULT_GITEA_BASE" "$DEFAULT_GITEA_OWNER" "$DEFAULT_REPO_NAME" "$C_RESET" >&2
  printf "  %b2)%b GitHub (%b%s/%s/%s%b)\n" "$C_CYAN" "$C_RESET" "$C_DIM" "$DEFAULT_GITHUB_BASE" "$DEFAULT_GITHUB_OWNER" "$DEFAULT_REPO_NAME" "$C_RESET" >&2
  printf "  %b3)%b %s\n" "$C_CYAN" "$C_RESET" "$(t '自定义 Git 仓库地址 (如个人 Fork)' 'Custom Git repository URL (e.g. Fork)')" >&2
  local c=""
  c="$(prompt_line "$(t '请选择仓库源' 'Repository source')" "1")"
  case "$c" in
    2) echo "${DEFAULT_GITHUB_BASE}/${DEFAULT_GITHUB_OWNER}/${DEFAULT_REPO_NAME}" ;;
    3)
      local u=""
      u="$(prompt_line "$(t '输入仓库 HTTPS 地址' 'Enter repository HTTPS URL')" "$current")"
      u="${u%.git}"
      echo "${u%/}"
      ;;
    *) echo "${DEFAULT_GITEA_BASE}/${DEFAULT_GITEA_OWNER}/${DEFAULT_REPO_NAME}" ;;
  esac
}

run_master_install_wizard() {
  require_root || return 1
  inspect_master_installation
  inspect_agent_installation

  local arch
  arch="$(detect_arch)"
  banner "$(t "Backplane Master 安装与配置向导 (${arch})" "Backplane Master Setup Wizard (${arch})")"

  # 1. Source or Release
  section_hdr "$(t '请选择 Master 安装方式：' 'Select Master installation method:')"
  menu_opt "1" "$(t '从本地/远端 Git 源码构建安装 (需 Go 1.24+ & Node.js 20+)' 'Build from source (requires Go 1.24+ & Node.js 20+)')"
  menu_opt "2" "$(t '从上游 Release 下载预编译二进制安装 (无需 Go/Node)' 'Download prebuilt Release binary (no Go/Node required)')"
  local install_mode=""
  install_mode="$(prompt_line "$(t '请选择安装方式' 'Installation method')" "1")"

  local repo_url="$MASTER_REPO_URL"
  local release_channel="latest"
  local use_cn_mirror=1
  local src_dir="${MASTER_SRC_DIR:-$REPO_DIR}"

  if [ "$install_mode" = "1" ]; then
    if [ -n "$src_dir" ] && [ -f "${src_dir}/go.mod" ]; then
      info "$(t "检测到本地源码目录: ${src_dir}" "Detected local source repository: ${src_dir}")"
      if ! prompt_yes_no "$(t '是否使用此目录进行构建？' 'Use this directory to build?')" "y"; then
        src_dir=""
      fi
    fi
    if [ -z "$src_dir" ]; then
      repo_url="$(choose_repo_url_prompt "$MASTER_REPO_URL")"
      src_dir="$(prompt_line "$(t '输入克隆源码的目标路径' 'Target directory to clone source')" "/opt/backplane-src")"
    fi
    if [ "${SCRIPT_LANG:-cn}" = "cn" ]; then
      if ! prompt_yes_no "$(t '构建时是否启用国内 Go/npm 镜像加速 (goproxy.cn / npmmirror)？' 'Enable China Go/npm mirrors during build?')" "y"; then
        use_cn_mirror=0
      fi
    else
      if ! prompt_yes_no "Use China Go/npm mirrors (goproxy.cn / npmmirror)?" "n"; then
        use_cn_mirror=0
      fi
    fi
  else
    repo_url="$(choose_repo_url_prompt "$MASTER_REPO_URL")"
    section_hdr "$(t '选择下载版本通道：' 'Select release channel:')"
    menu_opt "1" "$(t '最新构建 (Rolling latest)' 'Rolling latest build')"
    menu_opt "2" "$(t '最新正式版 (Stable v* Release)' 'Latest stable v* Release')"
    local ch_choice=""
    ch_choice="$(prompt_line "$(t '版本通道' 'Channel')" "1")"
    [ "$ch_choice" = "2" ] && release_channel="stable" || release_channel="latest"
  fi

  # 2. Listen IP
  echo ""
  local detected_ips=""
  detected_ips="$(list_host_ips || true)"
  if [ -n "$detected_ips" ]; then
    echo "$(t '检测到本机可用 IP 地址：' 'Detected local IP addresses:')"
    printf '%s\n' "$detected_ips" | sed 's/^/  - /'
  fi
  local listen_ip=""
  while true; do
    listen_ip="$(prompt_line "$(t '请输入 Master 监听/挂载 IP (0.0.0.0 表示所有网卡)' 'Master listen IP (0.0.0.0 for all interfaces)')" "$MASTER_IP")"
    listen_ip="$(normalize_ip_input "$listen_ip")"
    if is_valid_ip "$listen_ip"; then
      break
    fi
    err "$(t "无效的 IP 地址: ${listen_ip}" "Invalid IP address: ${listen_ip}")"
  done

  # 3. Listen Port
  local listen_port=""
  while true; do
    listen_port="$(prompt_line "$(t '请输入 Master HTTP/WebSocket 监听端口 (1-65535)' 'Master HTTP/WebSocket port (1-65535)')" "$MASTER_PORT")"
    if ! is_valid_port "$listen_port"; then
      err "$(t "无效端口: ${listen_port}" "Invalid port: ${listen_port}")"
      continue
    fi
    if is_port_in_use "$listen_port" && { [ "$listen_port" != "$MASTER_PORT" ] || [ "$MASTER_INSTALLED" -eq 0 ]; }; then
      warn "$(t "端口 ${listen_port} 当前似乎已被占用！" "Port ${listen_port} appears to be in use!")"
      if ! prompt_yes_no "$(t '仍要使用该端口吗？' 'Use this port anyway?')" "n"; then
        continue
      fi
    fi
    break
  done

  # 4. Install Path & Data Dir
  echo ""
  local install_dir=""
  install_dir="$(prompt_line "$(t '请输入二进制程序安装目录 (backplaned / bp-agent 将安装至此目录)' 'Binary installation directory (for backplaned / bp-agent)')" "$(dirname "$MASTER_BIN")")"
  install_dir="${install_dir%/}"
  [ -z "$install_dir" ] && install_dir="$BACKPLANE_DEFAULT_BIN_DIR"
  local target_master_bin="${install_dir}/backplaned"

  local target_data_dir=""
  target_data_dir="$(prompt_line "$(t '请输入 Master 数据持久化目录 (-data-dir)' 'Master persistence data directory (-data-dir)')" "$MASTER_DATA_DIR")"
  target_data_dir="${target_data_dir%/}"

  # 5. Optional fixed token & admin password
  local fixed_token=""
  fixed_token="$(prompt_secret_line "$(t '初始节点注册 Token (留空由 Master 自动生成，输入不回显)' 'Initial enrollment token (blank = auto-generate; input hidden)')")"

  local admin_pass=""
  if [ ! -f "${target_data_dir}/console-users.json" ]; then
    admin_pass="$(prompt_secret_line "$(t '初始管理员 admin 密码 (留空则随机生成至 console-initial-password，自设需>=12字节，输入不回显)' 'Initial admin password (optional, >=12 bytes; blank = random; input hidden)')")"
    if [ -n "$admin_pass" ] && [ "${#admin_pass}" -lt 12 ]; then
      warn "$(t '密码不足 12 位，已忽略自定义密码，将由 Master 自动生成随机密码。' 'Password < 12 chars; ignoring so Master will auto-generate one.')"
      admin_pass=""
    fi
  fi

  # 6. Co-install local bp-agent?
  echo ""
  local install_local_agent=0
  local target_agent_state="$AGENT_STATE_DIR"
  local target_agent_bin="${install_dir}/bp-agent"
  if prompt_yes_no "$(t '是否顺便在本机安装并注册 bp-agent (将本机纳入监控节点)？' 'Also install bp-agent on this host and enroll it to Master?')" "y"; then
    install_local_agent=1
    target_agent_state="$(prompt_line "$(t '请输入本机 bp-agent 状态目录 (-state-dir)' 'Local bp-agent state directory (-state-dir)')" "$AGENT_STATE_DIR")"
  fi

  # 7. Enhanced tools detection
  echo ""
  run_enhanced_tools_wizard

  # 8. Confirmation summary
  local listen_addr
  listen_addr="$(format_listen_addr "$listen_ip" "$listen_port")"
  echo ""
  hr
  section_hdr "$(t '即将按以下配置部署 Backplane Master：' 'Deployment Summary:')"
  printf "  %-14s : %b%s%b\n" "$(t '安装方式' 'Method')" "$C_CYAN" "$([ "$install_mode" = "1" ] && echo "$(t '源码编译' 'Build from source')" || echo "Release (${release_channel})")" "$C_RESET"
  printf "  %-14s : %b%s%b\n" "$(t '监听地址' 'Listen')" "$C_GREEN" "${listen_addr}" "$C_RESET"
  printf "  %-14s : %b%s%b\n" "$(t '安装路径' 'Master Bin')" "$C_CYAN" "${target_master_bin}" "$C_RESET"
  printf "  %-14s : %b%s%b\n" "$(t '数据目录' 'Data Dir')" "$C_CYAN" "${target_data_dir}" "$C_RESET"
  printf "  %-14s : %s\n" "$(t '本机 Agent' 'Local Agent')" "$([ "$install_local_agent" -eq 1 ] && echo "$(t "是 (${target_agent_bin}, ${target_agent_state})" "Yes (${target_agent_bin}, ${target_agent_state})")" || echo "$(t '否' 'No')")"
  hr
  if ! prompt_yes_no "$(t '确认开始安装？' 'Proceed with installation?')" "y"; then
    info "$(t '已取消安装。' 'Installation cancelled.')"
    return 0
  fi

  # Execute build or download
  local artifact_dir=""
  if [ "$install_mode" = "1" ]; then
    if [ ! -d "${src_dir}/.git" ] && [ ! -f "${src_dir}/go.mod" ]; then
      info "$(t "正在克隆源码 ${repo_url} -> ${src_dir} ..." "Cloning ${repo_url} -> ${src_dir} ...")"
      mkdir -p "$(dirname "$src_dir")"
      git clone "$repo_url" "$src_dir"
    fi
    build_from_source_dir "$src_dir" "$arch" "$use_cn_mirror"
    artifact_dir="${src_dir}/bin"
    MASTER_SRC_DIR="$src_dir"
  else
    artifact_dir="$(make_tmp_dir backplane-rel.XXXXXX)"
    register_tmp_path "$artifact_dir"
    info "$(t "正在从 ${repo_url} 获取 ${release_channel} Release 信息..." "Fetching ${release_channel} release from ${repo_url}...")"
    local rel_json=""
    rel_json="$(fetch_release_metadata "$repo_url" "$release_channel")"
    MASTER_VERSION="$(json_get_str "$rel_json" "tag_name" "")"
    download_release_artifacts "$rel_json" "$artifact_dir" "$arch"
  fi

  # Stage & start Master
  stage_master_binaries "$artifact_dir" "$arch" "$target_master_bin" "$target_data_dir"

  MASTER_BIN="$target_master_bin"
  MASTER_LISTEN="$listen_addr"
  MASTER_IP="$listen_ip"
  MASTER_PORT="$listen_port"
  MASTER_DATA_DIR="$target_data_dir"
  MASTER_REPO_URL="$repo_url"
  save_master_meta

  # If local agent will be installed and user didn't supply a fixed token and state.json doesn't yet have one,
  # prepare a token before starting OR extract from state.json / journal after startup.
  write_and_start_master_service "$target_master_bin" "$listen_addr" "$target_data_dir" "$fixed_token" "$admin_pass"

  info "$(t '等待 Master 服务就绪...' 'Waiting for Master health check...')"
  if wait_master_healthy "$listen_port"; then
    ok "$(t "Master 已启动并健康响应 (http://127.0.0.1:${listen_port}/api/v1/health)" "Master is up and healthy (http://127.0.0.1:${listen_port}/api/v1/health)")"
  else
    warn "$(t '等待健康检查超时，请检查 journalctl -u backplaned。' 'Health check timed out; please inspect journalctl -u backplaned.')"
  fi

  # Local bp-agent installation
  if [ "$install_local_agent" -eq 1 ]; then
    local agent_token="$fixed_token"
    if [ -z "$agent_token" ]; then
      agent_token="$(extract_token_from_state_json "${target_data_dir}/state.json")"
    fi
    if [ -z "$agent_token" ] && command -v journalctl >/dev/null 2>&1; then
      agent_token="$(journalctl -u backplaned -n 50 --no-pager 2>/dev/null | sed -n 's/.*enrollment token[^:]*:[[:space:]]*\([A-Za-z0-9_-][A-Za-z0-9_-]*\).*/\1/p' | tail -n 1 || true)"
    fi
    if [ -z "$agent_token" ]; then
      warn "$(t '未能自动读取到初始 Token，请手动输入节点注册 Token。' 'Could not read initial token automatically; please enter enrollment token.')"
      agent_token="$(prompt_secret_line "$(t '节点注册 Token (输入不回显)' 'Enrollment token (input hidden)')")"
    fi
    if [ -n "$agent_token" ]; then
      local connect_ip="$listen_ip"
      if [ "$connect_ip" = "0.0.0.0" ] || [ "$connect_ip" = "::" ]; then
        connect_ip="127.0.0.1"
      fi
      local master_connect_url
      master_connect_url="http://$(format_listen_addr "$connect_ip" "$listen_port")"
      local local_agent_src="${target_data_dir}/agents/bp-agent-linux-${arch}"
      install_local_agent_service "$master_connect_url" "$agent_token" "$target_agent_bin" "$target_agent_state" "$local_agent_src"
    else
      warn "$(t '未提供 Token，已跳过本机 bp-agent 安装。' 'No token provided; skipped local bp-agent setup.')"
    fi
  fi

  echo ""
  banner "$(t '安装完成' 'Installation Complete')"
  local show_ip="$listen_ip"
  if [ "$show_ip" = "0.0.0.0" ]; then
    show_ip="$(printf '%s\n' "$detected_ips" | head -n 1 || true)"
    [ -z "$show_ip" ] && show_ip="127.0.0.1"
  fi
  printf "  %-14s : %bhttp://%s%b\n" "$(t '控制台访问地址' 'Console URL')" "$C_CYAN" "$(format_listen_addr "$show_ip" "$listen_port")" "$C_RESET"
  if [ -r "${target_data_dir}/console-initial-password" ]; then
    local init_pwd=""
    init_pwd="$(tr -d '\r\n' < "${target_data_dir}/console-initial-password" 2>/dev/null || true)"
    printf "  %-14s : %badmin%b\n" "$(t '初始管理员账号' 'Admin User')" "$C_GREEN" "$C_RESET"
    if [ -n "$init_pwd" ]; then
      printf "  %-14s : %b%b%s%b\n" "$(t '初始管理员密码' 'Admin Pass')" "$C_BOLD" "$C_GREEN" "${init_pwd}" "$C_RESET"
    fi
    printf "  %-14s : %b%s%b\n" "$(t '密码保存路径' 'Passwd File')" "$C_DIM" "${target_data_dir}/console-initial-password" "$C_RESET"
  elif [ -n "$admin_pass" ]; then
    printf "  %-14s : %badmin%b\n" "$(t '初始管理员账号' 'Admin User')" "$C_GREEN" "$C_RESET"
    printf "  %-14s : %b%b%s%b\n" "$(t '初始管理员密码' 'Admin Pass')" "$C_BOLD" "$C_GREEN" "${admin_pass}" "$C_RESET"
  fi
  printf "  %-14s : %b%s%b\n" "$(t '配置元信息' 'Metadata')" "$C_DIM" "${BACKPLANE_CONFIG_DIR}/master.conf" "$C_RESET"
}

# ==============================================================================
# Menu Action 2: Standalone Local bp-agent Setup
# ==============================================================================
run_local_agent_wizard() {
  require_root || return 1
  inspect_master_installation
  inspect_agent_installation
  local arch
  arch="$(detect_arch)"

  banner "$(t "本机 bp-agent 安装与配置 (${arch})" "Local bp-agent Setup (${arch})")"

  local default_master="http://127.0.0.1:${MASTER_PORT}"
  [ -n "$AGENT_MASTER_URL" ] && default_master="$AGENT_MASTER_URL"

  local master_url=""
  master_url="$(prompt_line "$(t '请输入 Master 控制面 URL' 'Master URL')" "$default_master")"
  master_url="${master_url%/}"

  local agent_bin=""
  agent_bin="$(prompt_line "$(t '请输入 bp-agent 二进制安装路径' 'bp-agent binary path')" "$AGENT_BIN")"

  local state_dir=""
  state_dir="$(prompt_line "$(t '请输入 bp-agent 状态目录 (-state-dir)' 'bp-agent state directory (-state-dir)')" "$AGENT_STATE_DIR")"

  local default_tok=""
  if [ -f "${MASTER_DATA_DIR}/state.json" ]; then
    local url_host="${master_url#*://}"
    url_host="${url_host%%/*}"
    url_host="${url_host%%:*}"
    url_host="${url_host#[}"
    url_host="${url_host%]}"
    local is_local_master=0
    case "$url_host" in
      127.0.0.1|localhost|::1|0.0.0.0) is_local_master=1 ;;
      *)
        if [ -n "$MASTER_IP" ] && [ "$url_host" = "$MASTER_IP" ]; then
          is_local_master=1
        elif command -v hostname >/dev/null 2>&1 && hostname -I 2>/dev/null | tr ' ' '\n' | grep -Fxq "$url_host"; then
          is_local_master=1
        fi
        ;;
    esac
    if [ "$is_local_master" -eq 1 ]; then
      default_tok="$(extract_token_from_state_json "${MASTER_DATA_DIR}/state.json")"
    fi
  fi
  local token=""
  token="$(prompt_secret_line "$(t '请输入节点注册 Token (留空则使用检测到的本机默认 Token，输入不回显)' 'Enter enrollment token (blank = detected local default; input hidden)')")"
  [ -z "$token" ] && token="$default_tok"
  if [ -z "$token" ]; then
    err "$(t 'Token 不能为空。' 'Token cannot be empty.')"
    return 1
  fi

  local tmp_bin=""
  local src_bin=""
  if [ -f "${MASTER_DATA_DIR}/agents/bp-agent-linux-${arch}" ]; then
    src_bin="${MASTER_DATA_DIR}/agents/bp-agent-linux-${arch}"
  elif [ -n "$REPO_DIR" ] && [ -f "${REPO_DIR}/bin/bp-agent-linux-${arch}" ]; then
    src_bin="${REPO_DIR}/bin/bp-agent-linux-${arch}"
  else
    tmp_bin="$(make_tmp_file bp-agent.XXXXXX)"
    register_tmp_path "$tmp_bin"
    info "$(t "正在从 ${master_url}/downloads/bp-agent-linux-${arch} 下载..." "Downloading from ${master_url}/downloads/bp-agent-linux-${arch}...")"
    if ! curl -fL --retry 3 -o "$tmp_bin" "${master_url}/downloads/bp-agent-linux-${arch}"; then
      rm -f "$tmp_bin"
      err "$(t '从 Master 下载 bp-agent 失败。' 'Failed to download bp-agent from Master.')"
      return 1
    fi
    # Verify SHA-256 against Master-provided checksum when available.
    local bin_sha="" sum_sha=""
    bin_sha="$(sha256_of_file "$tmp_bin" 2>/dev/null || true)"
    sum_sha="$(curl -fsSL --retry 3 "${master_url}/downloads/bp-agent-linux-${arch}.sha256" 2>/dev/null | awk '{print tolower($1)}' | head -n 1 || true)"
    if [ -n "$sum_sha" ] && [ -n "$bin_sha" ]; then
      if [ "$bin_sha" != "$sum_sha" ]; then
        rm -f "$tmp_bin"
        err "SHA-256 mismatch for bp-agent-linux-${arch} (expected=$sum_sha got=$bin_sha)"
        return 1
      fi
      ok "$(t 'bp-agent 下载 SHA-256 校验通过。' 'bp-agent download SHA-256 verification passed.')"
    elif [ -z "$bin_sha" ]; then
      rm -f "$tmp_bin"
      err "$(t '需要 sha256sum 或 shasum 校验下载完整性，请先安装其一。' 'sha256sum or shasum is required to verify the download; please install one.')"
      return 1
    else
      warn "$(t 'Master 未提供 .sha256 校验文件，已跳过下载校验。' 'Master did not provide a .sha256 checksum; skipping download verification.')"
    fi
    src_bin="$tmp_bin"
  fi

  install_local_agent_service "$master_url" "$token" "$agent_bin" "$state_dir" "$src_bin"
  [ -n "$tmp_bin" ] && rm -f "$tmp_bin"

  echo ""
  run_enhanced_tools_wizard
}

# ==============================================================================
# Menu Action 3: Check Upstream & Update (3 Modes)
# ==============================================================================
run_update_wizard() {
  require_root || return 1
  inspect_master_installation
  inspect_agent_installation
  local arch
  arch="$(detect_arch)"

  banner "$(t '检测上游更新与升级' 'Check Upstream Updates & Upgrade')"

  echo "$(t '当前环境摘要：' 'Current installation summary:')"
  echo "  Master : $([ "$MASTER_INSTALLED" -eq 1 ] && echo "${MASTER_BIN} (${MASTER_VERSION:-unknown})" || echo "$(t '未安装' 'not installed')")"
  echo "  Agent  : $([ "$AGENT_INSTALLED" -eq 1 ] && echo "${AGENT_BIN}" || echo "$(t '未安装' 'not installed')")"
  echo ""

  local repo_url="$MASTER_REPO_URL"
  local src_dir="${MASTER_SRC_DIR:-$REPO_DIR}"
  if [ -n "$src_dir" ] && [ -d "${src_dir}/.git" ]; then
    local git_origin="" git_upstream=""
    git_origin="$(git -C "$src_dir" remote get-url origin 2>/dev/null || true)"
    git_upstream="$(git -C "$src_dir" remote get-url upstream 2>/dev/null || true)"
    [ -n "$git_origin" ] && echo "  git origin   : ${git_origin}"
    [ -n "$git_upstream" ] && echo "  git upstream : ${git_upstream}"
  fi

  echo ""
  section_hdr "$(t '请选择更新方式：' 'Select update mode:')"
  menu_opt "1" "$(t '从 main 最新 commit 直接 git pull 更新并编译' 'Git pull latest commit on main and rebuild')"
  menu_opt "2" "$(t '从最新构建拉取预编译包更新' 'Pull from latest rolling build')"
  menu_opt "3" "$(t '从正式发布的 Release 更新' 'Update from official release')"
  menu_opt "0" "$(t '返回主菜单' 'Back to main menu')"

  local mode=""
  mode="$(prompt_line "$(t '请选择更新方式' 'Update mode')" "0")"
  case "$mode" in
    0|"") return 0 ;;
    1)
      if [ -z "$src_dir" ] || [ ! -d "${src_dir}/.git" ]; then
        repo_url="$(choose_repo_url_prompt "$repo_url")"
        src_dir="$(prompt_line "$(t '输入源码目录路径（不存在则克隆）' 'Source directory (clone if missing)')" "/opt/backplane-src")"
        if [ ! -d "${src_dir}/.git" ]; then
          mkdir -p "$(dirname "$src_dir")"
          git clone "$repo_url" "$src_dir"
        fi
      fi

      local remote_name="origin"
      if git -C "$src_dir" remote | grep -qx "upstream"; then
        echo "$(t '检测到多个 Git 远端，请选择拉取目标：' 'Multiple git remotes detected; choose remote to pull:')"
        echo "  1) upstream ($(git -C "$src_dir" remote get-url upstream))"
        echo "  2) origin   ($(git -C "$src_dir" remote get-url origin))"
        local rc=""
        rc="$(prompt_line "$(t '远端仓库' 'Remote')" "1")"
        [ "$rc" = "2" ] && remote_name="origin" || remote_name="upstream"
      fi

      info "$(t "正在检测 ${remote_name}/main 最新提交..." "Checking latest commits on ${remote_name}/main...")"
      git -C "$src_dir" fetch "$remote_name" main
      local local_sha="" remote_sha=""
      local_sha="$(git -C "$src_dir" rev-parse --short HEAD)"
      remote_sha="$(git -C "$src_dir" rev-parse --short "${remote_name}/main")"
      echo "  $(t '当前 Commit' 'Local Commit') : ${local_sha}"
      echo "  $(t '远端最新' 'Remote Head')   : ${remote_sha}"
      if [ "$local_sha" != "$remote_sha" ]; then
        echo "$(t '待合入提交预览：' 'Incoming commits:')"
        git -C "$src_dir" log --oneline -n 10 "HEAD..${remote_name}/main" | sed 's/^/  - /'
      else
        ok "$(t '当前源码已是最新 commit。' 'Local source is already at the latest commit.')"
      fi

      if ! prompt_yes_no "$(t '确认拉取并编译安装更新？' 'Pull, rebuild, and apply update now?')" "y"; then
        return 0
      fi
      git -C "$src_dir" checkout main >/dev/null 2>&1 || true
      git -C "$src_dir" pull --ff-only "$remote_name" main || git -C "$src_dir" merge "${remote_name}/main"

      local use_cn=1
      [ "${SCRIPT_LANG:-cn}" = "en" ] && ! prompt_yes_no "Use China Go/npm mirrors (goproxy.cn / npmmirror)?" "n" && use_cn=0
      build_from_source_dir "$src_dir" "$arch" "$use_cn"
      MASTER_SRC_DIR="$src_dir"
      apply_built_or_downloaded_update "${src_dir}/bin" "$arch"
      ;;
    2|3)
      local channel="latest"
      [ "$mode" = "3" ] && channel="stable"
      repo_url="$(choose_repo_url_prompt "$repo_url")"
      info "$(t "正在查询 ${repo_url} (${channel}) ..." "Checking ${repo_url} (${channel}) ...")"
      local rel_json=""
      rel_json="$(fetch_release_metadata "$repo_url" "$channel")"
      if [ -z "$rel_json" ]; then
        err "$(t "未能从 ${repo_url} 获取 ${channel} Release（如为 stable 渠道请确认是否已发布 v* 正式版）。" "Failed to fetch ${channel} release from ${repo_url}.")"
        return 1
      fi
      local r_tag r_name r_pub
      r_tag="$(json_get_str "$rel_json" "tag_name" "")"
      r_name="$(json_get_str "$rel_json" "name" "")"
      r_pub="$(json_get_str "$rel_json" "published_at" "")"
      echo "  $(t '版本标签' 'Tag')      : ${r_tag}"
      echo "  $(t '发布名称' 'Name')     : ${r_name}"
      echo "  $(t '发布时间' 'Published'): ${r_pub}"

      if ! prompt_yes_no "$(t '确认下载并更新到此版本？' 'Download and update to this release?')" "y"; then
        return 0
      fi
      local tmp_rel=""
      tmp_rel="$(make_tmp_dir backplane-upd.XXXXXX)"
      register_tmp_path "$tmp_rel"
      download_release_artifacts "$rel_json" "$tmp_rel" "$arch"
      MASTER_VERSION="${r_tag}"
      MASTER_REPO_URL="$repo_url"
      apply_built_or_downloaded_update "$tmp_rel" "$arch"
      safe_rm_rf "$tmp_rel" || true
      ;;
    *)
      err "$(t '无效选项。' 'Invalid choice.')"
      return 1
      ;;
  esac
}

apply_built_or_downloaded_update() {
  local artifact_dir="$1"
  local arch="$2"

  if [ "$MASTER_INSTALLED" -eq 1 ]; then
    stage_master_binaries "$artifact_dir" "$arch" "$MASTER_BIN" "$MASTER_DATA_DIR"
    save_master_meta
    local init_sys
    init_sys="$(detect_init_system)"
    info "$(t '正在重启 backplaned 服务...' 'Restarting backplaned service...')"
    case "$init_sys" in
      systemd) systemctl restart backplaned ;;
      openrc)  rc-service backplaned restart ;;
      *)       "${BACKPLANE_INITD_DIR}/backplaned" restart 2>/dev/null || true ;;
    esac
    if wait_master_healthy "$MASTER_PORT"; then
      ok "$(t 'Master 更新并重启成功。' 'Master updated and restarted successfully.')"
    else
      warn "$(t 'Master 已替换并重启，请检查服务状态确认就绪。' 'Master replaced and restarted; please verify service status.')"
    fi
  fi

  if [ "$AGENT_INSTALLED" -eq 1 ]; then
    local agent_src="${artifact_dir}/bp-agent-linux-${arch}"
    if [ -f "$agent_src" ]; then
      install -m 0755 "$agent_src" "$AGENT_BIN"
      local init_sys
      init_sys="$(detect_init_system)"
      case "$init_sys" in
        systemd) systemctl restart bp-agent 2>/dev/null || true ;;
        openrc)  rc-service bp-agent restart 2>/dev/null || true ;;
        *)       "${BACKPLANE_INITD_DIR}/bp-agent" restart 2>/dev/null || true ;;
      esac
      ok "$(t "本机 bp-agent 已同步更新并重启 (${AGENT_BIN})。" "Local bp-agent updated and restarted (${AGENT_BIN}).")"
    fi
  fi

  if [ "$MASTER_INSTALLED" -eq 1 ]; then
    info "$(t '提示：托管目录中的全平台 Agent 包已更新，如需更新集群中其他主机，请在 Web 控制台「系统设置 -> 检查更新与升级」一键下发。' 'Tip: Hosted agent packages are updated. Use Web Console Settings -> Updates to push updates to remote nodes.')"
  fi
}

# ==============================================================================
# Menu Action 4: Service Status & Control
# ==============================================================================
run_status_menu() {
  inspect_master_installation
  inspect_agent_installation
  banner "$(t '服务状态与控制' 'Service Status & Control')"

  echo "Master ($(t '二进制' 'Binary'): ${MASTER_BIN}):"
  if [ "$MASTER_INSTALLED" -eq 1 ]; then
    echo "  $(t '监听' 'Listen')  : ${MASTER_LISTEN:-unknown}"
    echo "  $(t '数据目录' 'Data Dir'): ${MASTER_DATA_DIR}"
    if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
      echo "  systemd   : $(systemctl is-active backplaned 2>/dev/null || echo 'inactive')"
    fi
    local health_pair=""
    if health_pair="$(query_master_health_nodes "$MASTER_PORT")"; then
      echo "  health    : OK (online=${health_pair##*:} / total=${health_pair%%:*})"
    else
      echo "  health    : $(t '未响应' 'unreachable')"
    fi
    if [ -r "${MASTER_DATA_DIR}/console-initial-password" ]; then
      local init_pwd=""
      init_pwd="$(tr -d '\r\n' < "${MASTER_DATA_DIR}/console-initial-password" 2>/dev/null || true)"
      if [ -n "$init_pwd" ]; then
        printf "  %s : %badmin / %s%b\n" "$(t '初始密码' 'Init Passwd')" "$C_GREEN" "${init_pwd}" "$C_RESET"
      fi
      printf "  %s : %b%s%b\n" "$(t '密码文件' 'Passwd File')" "$C_DIM" "${MASTER_DATA_DIR}/console-initial-password" "$C_RESET"
    fi
  else
    echo "  $(t '未安装' 'Not installed')"
  fi

  echo ""
  echo "Agent ($(t '二进制' 'Binary'): ${AGENT_BIN}):"
  if [ "$AGENT_INSTALLED" -eq 1 ]; then
    echo "  Master URL: ${AGENT_MASTER_URL:-unknown}"
    echo "  $(t '状态目录' 'State Dir'): ${AGENT_STATE_DIR}"
    if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
      echo "  systemd   : $(systemctl is-active bp-agent 2>/dev/null || echo 'inactive')"
    fi
  else
    echo "  $(t '未安装' 'Not installed')"
  fi
}

# ==============================================================================
# Menu Action 5: Guarded One-Click Uninstall (Core Functions + UI)
# ==============================================================================
stop_and_remove_service() {
  local svc_name="$1"
  local unit_file="${BACKPLANE_SYSTEMD_DIR}/${svc_name}.service"
  local initd_file="${BACKPLANE_INITD_DIR}/${svc_name}"

  if [ "${BACKPLANE_SANDBOX:-0}" != "1" ] && command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    systemctl stop "$svc_name" 2>/dev/null || true
    systemctl disable "$svc_name" 2>/dev/null || true
  fi
  rm -f "$unit_file"
  if [ "${BACKPLANE_SANDBOX:-0}" != "1" ] && command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    systemctl daemon-reload 2>/dev/null || true
  fi

  if [ -f "$initd_file" ]; then
    if [ "${BACKPLANE_SANDBOX:-0}" != "1" ]; then
      if command -v rc-service >/dev/null 2>&1; then
        rc-service "$svc_name" stop 2>/dev/null || true
        rc-update del "$svc_name" default 2>/dev/null || true
      else
        "$initd_file" stop 2>/dev/null || true
      fi
    fi
    rm -f "$initd_file"
  fi
}

# Reads node_id / node_secret / master_url from credentials.json (passed in)
# and calls POST /api/v1/agent/deregister so Master removes this host's registration.
# Returns:
#   0 -> removed on Master (or already absent on Master)
#   1 -> could not verify removal on Master
deregister_agent_from_master() {
  local master_url="$1"
  local node_id="$2"
  local node_secret="$3"

  if [ -z "$node_id" ] || [ -z "$node_secret" ]; then
    warn "$(t '未在 credentials.json 中检测到有效的节点凭据，跳过 Master 自动注销。' 'No valid node credentials found in credentials.json; skipping Master deregistration.')"
    return 1
  fi
  if [ -z "$master_url" ]; then
    warn "$(t "未检测到 Master 地址，无法自动从 Master 注销节点 ${node_id}。" "Master URL is unknown; cannot automatically deregister node ${node_id} from Master.")"
    return 1
  fi
  if [ "${BACKPLANE_SANDBOX:-0}" = "1" ] && [ "${BACKPLANE_ALLOW_SANDBOX_DEREGISTER:-0}" != "1" ]; then
    info "$(t "[Sandbox] 跳过向 Master (${master_url}) 注销节点 ${node_id}。" "[Sandbox] Skipping Master (${master_url}) deregistration for ${node_id}.")"
    return 0
  fi

  local endpoint="${master_url%/}/api/v1/agent/deregister"
  local body_file=""
  local http_code=""
  body_file="$(make_tmp_file backplane-dereg.XXXXXX)"
  register_tmp_path "$body_file"

  if command -v curl >/dev/null 2>&1; then
    http_code="$(curl -sS -o "$body_file" -w '%{http_code}' --max-time 5 \
      -X POST \
      -H "X-Backplane-Node-ID: ${node_id}" \
      -H "X-Backplane-Node-Secret: ${node_secret}" \
      "$endpoint" 2>/dev/null || echo "000")"
  elif command -v python3 >/dev/null 2>&1; then
    http_code="$(python3 -c '
import sys, urllib.request, urllib.error
url, nid, sec, out = sys.argv[1:5]
req = urllib.request.Request(url, method="POST", headers={
    "X-Backplane-Node-ID": nid,
    "X-Backplane-Node-Secret": sec,
})
try:
    with urllib.request.urlopen(req, timeout=5) as resp:
        with open(out, "wb") as f:
            f.write(resp.read())
        print(resp.status)
except urllib.error.HTTPError as e:
    with open(out, "wb") as f:
        f.write(e.read())
    print(e.code)
except Exception:
    print("000")
' "$endpoint" "$node_id" "$node_secret" "$body_file" 2>/dev/null || echo "000")"
  else
    rm -f "$body_file"
    warn "$(t '缺少 curl / python3，无法自动向 Master 请求注销该节点。' 'Neither curl nor python3 is available; cannot automatically deregister from Master.')"
    return 1
  fi

  local body=""
  body="$(cat "$body_file" 2>/dev/null || true)"
  rm -f "$body_file"

  case "$http_code" in
    200)
      ok "$(t "已自动从 Master (${master_url}) 删除主机注册记录: ${node_id}" "Automatically removed host registration ${node_id} from Master (${master_url}).")"
      return 0
      ;;
    404)
      if printf '%s' "$body" | grep -q '"error"'; then
        info "$(t "Master (${master_url}) 上已不存在节点 ${node_id}，无需重复清理。" "Node ${node_id} is already absent on Master (${master_url}).")"
        return 0
      fi
      warn "$(t "Master (${master_url}) 返回 404，可能尚未升级到支持自动注销的版本，请在控制台手动删除节点 ${node_id}。" "Master (${master_url}) returned 404 (Master may not support /api/v1/agent/deregister yet); remove ${node_id} manually in console if still listed.")"
      return 1
      ;;
    401)
      warn "$(t "Master (${master_url}) 拒绝注销凭证 (401)：该节点可能已被删除或凭证已失效。" "Master (${master_url}) rejected credentials (401): node may already be removed or secret invalid.")"
      return 1
      ;;
    *)
      warn "$(t "无法从 Master (${master_url}) 自动注销节点 ${node_id} (HTTP ${http_code})，若主机仍留在列表中请在控制台手动删除。" "Failed to deregister ${node_id} from Master (${master_url}) (HTTP ${http_code}); remove it manually in console if still listed.")"
      return 1
      ;;
  esac
}

perform_uninstall_agent() {
  local scope="$1" # "service_and_bin" | "all"
  inspect_agent_installation

  # Capture credentials BEFORE removing service/state so we can deregister on Master.
  local cred_file="${AGENT_STATE_DIR}/credentials.json"
  local cred_raw="" reg_master_url="$AGENT_MASTER_URL" reg_node_id="" reg_node_secret=""
  if [ -n "$AGENT_STATE_DIR" ] && [ -r "$cred_file" ]; then
    cred_raw="$(cat "$cred_file" 2>/dev/null || true)"
    if [ -n "$cred_raw" ]; then
      local parsed_url=""
      parsed_url="$(json_get_str "$cred_raw" "master_url" "")"
      [ -n "$parsed_url" ] && reg_master_url="$parsed_url"
      reg_node_id="$(json_get_str "$cred_raw" "node_id" "")"
      reg_node_secret="$(json_get_str "$cred_raw" "node_secret" "")"
    fi
  fi

  stop_and_remove_service "bp-agent"
  if [ -n "$AGENT_BIN" ] && [ -e "$AGENT_BIN" ]; then
    rm -f "$AGENT_BIN"
  fi
  rm -f "${BACKPLANE_CONFIG_DIR}/agent.conf"

  local dereg_ok=0
  if [ -n "$reg_node_id" ] && [ -n "$reg_node_secret" ]; then
    if deregister_agent_from_master "$reg_master_url" "$reg_node_id" "$reg_node_secret"; then
      dereg_ok=1
    fi
  fi

  if [ "$scope" = "all" ]; then
    if [ -n "$AGENT_STATE_DIR" ] && [ -d "$AGENT_STATE_DIR" ]; then
      safe_rm_rf "$AGENT_STATE_DIR" || warn "$(t "数据目录删除失败，请手动清理: ${AGENT_STATE_DIR}" "Failed to remove data dir; clean up manually: ${AGENT_STATE_DIR}")"
    fi
    ok "$(t '已卸载本机 bp-agent（已删除：服务、程序与状态数据）。' 'Uninstalled local bp-agent (removed service, binary, and state/data).')"
  else
    if [ "$dereg_ok" -eq 1 ] && [ -f "$cred_file" ]; then
      rm -f "$cred_file"
    fi
    ok "$(t "已卸载本机 bp-agent（已删除：服务与程序；已保留数据目录 ${AGENT_STATE_DIR}）。" "Uninstalled local bp-agent (removed service & binary; preserved data dir ${AGENT_STATE_DIR}).")"
  fi
}

perform_uninstall_master() {
  local scope="$1" # "service_and_bin" | "all"

  # Hard safety guard even when called programmatically: NEVER uninstall Master while bp-agent remains
  check_master_uninstall_guard
  if [ "$MASTER_UNINSTALL_LOCKED" -eq 1 ]; then
    err "$(t "拒绝卸载 Master：${MASTER_UNINSTALL_REASON}" "Refusing to uninstall Master: ${MASTER_UNINSTALL_REASON}")"
    return 1
  fi

  stop_and_remove_service "backplaned"
  if [ -n "$MASTER_BIN" ] && [ -e "$MASTER_BIN" ]; then
    rm -f "$MASTER_BIN"
  fi
  rm -f "${BACKPLANE_CONFIG_DIR}/master.conf"
  rmdir "$BACKPLANE_CONFIG_DIR" 2>/dev/null || true

  if [ "$scope" = "all" ]; then
    if [ -n "$MASTER_DATA_DIR" ] && [ -d "$MASTER_DATA_DIR" ]; then
      safe_rm_rf "$MASTER_DATA_DIR" || warn "$(t "数据目录删除失败，请手动清理: ${MASTER_DATA_DIR}" "Failed to remove data dir; clean up manually: ${MASTER_DATA_DIR}")"
    fi
    ok "$(t '已卸载 Master（已删除：服务、数据与程序）。' 'Uninstalled Master (removed service, data, and binary).')"
  else
    ok "$(t "已卸载 Master（已删除：服务与程序；已保留数据目录 ${MASTER_DATA_DIR}）。" "Uninstalled Master (removed service & binary; preserved data dir ${MASTER_DATA_DIR}).")"
  fi
}

ask_uninstall_scope() {
  section_hdr "$(t '请选择卸载清理范围：' 'Select uninstall scope:')" >&2
  printf "  %b1)%b %s\n" "$C_CYAN" "$C_RESET" "$(t '仅删除服务和程序' 'Service & binaries only')" >&2
  printf "  %b2)%b %b%s%b\n" "$C_RED" "$C_RESET" "$C_YELLOW" "$(t '删除服务、数据和程序' 'Service, data & binaries')" "$C_RESET" >&2
  local c=""
  c="$(prompt_line "$(t '请输入范围选项' 'Select scope')" "1")"
  if [ "$c" = "2" ]; then
    echo "all"
  else
    echo "service_and_bin"
  fi
}

run_uninstall_menu() {
  require_root || return 1

  while true; do
    check_master_uninstall_guard
    banner "$(t '一键卸载 Master / bp-agent' 'One-Click Uninstall (Master / bp-agent)')"

    echo "$(t '当前环境卸载前检测：' 'Pre-uninstall environment check:')"
    if [ "$AGENT_INSTALLED" -eq 1 ]; then
      printf "  %b[存在]%b 本机 bp-agent : %s (%s: %s)\n" \
        "$C_YELLOW" "$C_RESET" "$AGENT_BIN" "$(t '数据目录' 'data')" "$AGENT_STATE_DIR"
    else
      printf "  %b[已清]%b 本机 bp-agent : %s\n" \
        "$C_GREEN" "$C_RESET" "$(t '未检测到本机 bp-agent' 'Not present on this host')"
    fi

    if [ "$MASTER_INSTALLED" -eq 1 ]; then
      printf "  %b[存在]%b 本机 Master   : %s (%s: %s, %s=%s)\n" \
        "$C_CYAN" "$C_RESET" "$MASTER_BIN" "$(t '数据目录' 'data')" "$MASTER_DATA_DIR" \
        "$(t '已纳管节点' 'enrolled nodes')" "${CLUSTER_TOTAL_NODES}"
    else
      printf "  %b[无  ]%b 本机 Master   : %s\n" \
        "$C_DIM" "$C_RESET" "$(t '未检测到 Master 安装' 'Not installed')"
    fi

    echo ""
    section_hdr "$(t '请选择卸载操作：' 'Select uninstall action:')"
    if [ "$AGENT_INSTALLED" -eq 1 ]; then
      menu_opt "1" "$(t '卸载本机 bp-agent' 'Uninstall local bp-agent')"
    else
      printf "  %b1) %s%b\n" "$C_DIM" "$(t '卸载本机 bp-agent [未安装]' 'Uninstall local bp-agent [not installed]')" "$C_RESET"
    fi

    if [ "$MASTER_UNINSTALL_LOCKED" -eq 1 ]; then
      printf "  %b2) [不可选 / LOCKED] %s%b\n" "$C_RED" "$(t '卸载 Master' 'Uninstall Master')" "$C_RESET"
      printf "     %b↳ %s: %s%b\n" "$C_YELLOW" "$(t '锁定原因' 'Locked reason')" "$MASTER_UNINSTALL_REASON" "$C_RESET"
    elif [ "$MASTER_INSTALLED" -eq 1 ]; then
      printf "  %b2)%b %b%s%b\n" "$C_CYAN" "$C_RESET" "$C_GREEN" "$(t '卸载 Master' 'Uninstall Master')" "$C_RESET"
    else
      printf "  %b2) %s%b\n" "$C_DIM" "$(t '卸载 Master [未安装]' 'Uninstall Master [not installed]')" "$C_RESET"
    fi
    menu_opt "3" "$(t '刷新检测状态' 'Refresh detection status')"
    menu_opt "0" "$(t '返回主菜单' 'Back to main menu')"

    local choice=""
    choice="$(prompt_line "$(t '请输入选项' 'Enter choice')" "0")"
    case "$choice" in
      0|"") return 0 ;;
      3) continue ;;
      1)
        if [ "$AGENT_INSTALLED" -eq 0 ]; then
          info "$(t '本机未检测到 bp-agent，无需卸载。' 'No local bp-agent detected.')"
          pause_enter
          continue
        fi
        local scope=""
        scope="$(ask_uninstall_scope)"
        local desc=""
        [ "$scope" = "all" ] && desc="$(t '服务、数据与程序' 'service, data & binary')" || desc="$(t '仅服务与程序（保留数据）' 'service & binary only (keep data)')"
        if prompt_yes_no "$(t "确认卸载本机 bp-agent [${desc}]？" "Confirm uninstalling local bp-agent [${desc}]?")" "n"; then
          perform_uninstall_agent "$scope"
          pause_enter
        fi
        ;;
      2)
        if [ "$MASTER_UNINSTALL_LOCKED" -eq 1 ]; then
          echo ""
          err "$(t '「卸载 Master」按钮当前处于锁定状态，不允许选中！' 'Uninstall Master is LOCKED and cannot be selected!')"
          echo "  $(t '原因' 'Reason'): ${MASTER_UNINSTALL_REASON}"
          echo "  $(t '提示：请先卸载本机及其他主机上的 bp-agent，并在控制台移除在线/离线节点记录后点「3 刷新检测状态」。' 'Hint: Remove bp-agent on all hosts and delete node entries in Master first, then refresh status.')"
          pause_enter
          continue
        fi
        if [ "$MASTER_INSTALLED" -eq 0 ]; then
          info "$(t '本机未检测到 Master 安装。' 'No Master installation detected.')"
          pause_enter
          continue
        fi
        local scope=""
        scope="$(ask_uninstall_scope)"
        local desc=""
        [ "$scope" = "all" ] && desc="$(t '服务、数据与程序' 'service, data & binary')" || desc="$(t '仅服务与程序（保留数据）' 'service & binary only (keep data)')"
        if prompt_yes_no "$(t "确认卸载 Backplane Master [${desc}]？" "Confirm uninstalling Backplane Master [${desc}]?")" "n"; then
          perform_uninstall_master "$scope"
          pause_enter
        fi
        ;;
      *)
        warn "$(t '无效选项。' 'Invalid option.')"
        ;;
    esac
  done
}

# ==============================================================================
# Main Menu & Entrypoint
# ==============================================================================
show_help() {
  cat <<EOF
Backplane Master & Agent Management Script

Usage:
  sudo bash backplane.sh [--lang cn|en] [-h|--help]

Options:
  --lang cn|en   Pre-select interface language (defaults to bilingual prompt, Enter=CN)
  -h, --help     Show this help message
EOF
}

parse_cli_args() {
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --lang)
        shift
        case "$(printf '%s' "${1:-}" | tr '[:upper:]' '[:lower:]')" in
          en|english) SCRIPT_LANG="en" ;;
          cn|zh|zh-cn|chinese) SCRIPT_LANG="cn" ;;
          *) err "Invalid --lang value: ${1:-}"; exit 2 ;;
        esac
        ;;
      -h|--help)
        show_help
        exit 0
        ;;
      *)
        err "Unknown argument: $1"
        show_help
        exit 2
        ;;
    esac
    shift
  done
}

main_menu_loop() {
  detect_os_info
  local arch
  arch="$(detect_arch)"

  while true; do
    inspect_master_installation
    inspect_agent_installation
    banner "$(t "Backplane 控制面管理向导 (${OS_PRETTY} / ${arch})" "Backplane Management CLI (${OS_PRETTY} / ${arch})")"
    if [ "$MASTER_INSTALLED" -eq 1 ]; then
      if [ "$MASTER_RUNNING" -eq 1 ]; then
        printf "  %-13s : %b[%s]%b %s (%s)\n" "$(t 'Master 状态' 'Master Status')" "$C_GREEN" "$(t '运行中' 'Running')" "$C_RESET" "$MASTER_BIN" "${MASTER_LISTEN:-?}"
      else
        printf "  %-13s : %b[%s]%b %s (%s)\n" "$(t 'Master 状态' 'Master Status')" "$C_YELLOW" "$(t '已停止' 'Stopped')" "$C_RESET" "$MASTER_BIN" "${MASTER_LISTEN:-?}"
      fi
    else
      printf "  %-13s : %b[%s]%b\n" "$(t 'Master 状态' 'Master Status')" "$C_DIM" "$(t '未安装' 'Not installed')" "$C_RESET"
    fi
    if [ "$AGENT_INSTALLED" -eq 1 ]; then
      if [ "$AGENT_RUNNING" -eq 1 ]; then
        printf "  %-13s : %b[%s]%b %s\n" "$(t 'Agent 状态' 'Agent Status')" "$C_GREEN" "$(t '运行中' 'Running')" "$C_RESET" "$AGENT_BIN"
      else
        printf "  %-13s : %b[%s]%b %s\n" "$(t 'Agent 状态' 'Agent Status')" "$C_YELLOW" "$(t '已停止' 'Stopped')" "$C_RESET" "$AGENT_BIN"
      fi
    else
      printf "  %-13s : %b[%s]%b\n" "$(t 'Agent 状态' 'Agent Status')" "$C_DIM" "$(t '未安装' 'Not installed')" "$C_RESET"
    fi
    hr
    menu_opt "1" "$(t '安装 / 重新配置 Master' 'Install / Reconfigure Master')"
    menu_opt "2" "$(t '单独安装 / 配置本机 bp-agent' 'Install / Configure local bp-agent')"
    menu_opt "3" "$(t '检测上游更新与升级' 'Check upstream updates & upgrade')"
    menu_opt "4" "$(t '检测并安装增强硬件工具包' 'Check & install enhanced hardware tools')"
    menu_opt "5" "$(t '查看服务运行状态与初始化信息' 'Show service status & bootstrap info')"
    menu_opt "6" "$(t '一键卸载 Master / bp-agent' 'Uninstall Master / bp-agent')"
    menu_opt "7" "$(t '切换语言 / Switch to EN' 'Switch Language / 切到中文')"
    menu_opt "0" "$(t '退出' 'Exit')"
    echo ""

    local choice=""
    choice="$(prompt_line "$(t '请选择操作 [0-7]' 'Select action [0-7]')" "0")"
    case "$choice" in
      1) run_master_install_wizard; pause_enter ;;
      2) run_local_agent_wizard; pause_enter ;;
      3) run_update_wizard; pause_enter ;;
      4) run_enhanced_tools_wizard; pause_enter ;;
      5) run_status_menu; pause_enter ;;
      6) run_uninstall_menu ;;
      7)
        if [ "${SCRIPT_LANG:-cn}" = "cn" ]; then
          SCRIPT_LANG="en"
        else
          SCRIPT_LANG="cn"
        fi
        ;;
      0|"")
        echo "$(t '已退出。' 'Bye.')"
        return 0
        ;;
      *)
        warn "$(t '无效选项，请输入 0-7。' 'Invalid option, enter 0-7.')"
        ;;
    esac
  done
}

main() {
  detect_repo_dir
  parse_cli_args "$@"
  select_language
  main_menu_loop
}

if [ "${BACKPLANE_SH_SOURCE_ONLY:-0}" != "1" ]; then
  main "$@"
fi
