#!/usr/bin/env bash
# Sandbox unit & regression tests for scripts/backplane.sh.
# Runs entirely inside a temporary directory without touching system paths.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TARGET_SH="${SCRIPT_DIR}/backplane.sh"

bash -n "$TARGET_SH"

TMP_ROOT="$(mktemp -d)"
trap 'rm -rf "$TMP_ROOT"' EXIT

export BACKPLANE_SH_SOURCE_ONLY=1
export BACKPLANE_SANDBOX=1
export BACKPLANE_CONFIG_DIR="${TMP_ROOT}/etc/backplane"
export BACKPLANE_SYSTEMD_DIR="${TMP_ROOT}/etc/systemd/system"
export BACKPLANE_INITD_DIR="${TMP_ROOT}/etc/init.d"
export BACKPLANE_DEFAULT_BIN_DIR="${TMP_ROOT}/usr/local/bin"
export BACKPLANE_DEFAULT_MASTER_DATA="${TMP_ROOT}/var/lib/backplane/master"
export BACKPLANE_DEFAULT_AGENT_DATA="${TMP_ROOT}/var/lib/backplane/agent"

mkdir -p "$BACKPLANE_CONFIG_DIR" "$BACKPLANE_SYSTEMD_DIR" "$BACKPLANE_INITD_DIR" \
         "$BACKPLANE_DEFAULT_BIN_DIR" "$BACKPLANE_DEFAULT_MASTER_DATA" "$BACKPLANE_DEFAULT_AGENT_DATA"

# shellcheck source=scripts/backplane.sh
source "$TARGET_SH"

assert_eq() {
  local got="$1" want="$2" msg="$3"
  if [ "$got" != "$want" ]; then
    echo "FAIL: ${msg} (got=${got} want=${want})" >&2
    exit 1
  fi
}

# 1. Language prompt defaults to CN on empty input and supports EN
SCRIPT_LANG=""
select_language <<< "" >/dev/null
assert_eq "$SCRIPT_LANG" "cn" "empty input must default language to CN"

SCRIPT_LANG=""
select_language <<< "2" >/dev/null
assert_eq "$SCRIPT_LANG" "en" "choice 2 must set language to EN"

SCRIPT_LANG="cn"

# 2. IP & Port validation
is_valid_ip "0.0.0.0" || { echo "FAIL: 0.0.0.0 valid"; exit 1; }
is_valid_ip "100.69.1.1" || { echo "FAIL: 100.69.1.1 valid"; exit 1; }
is_valid_ip "::" || { echo "FAIL: :: valid"; exit 1; }
if is_valid_ip "999.1.1.1"; then echo "FAIL: 999.1.1.1 invalid"; exit 1; fi
if is_valid_ip "not-an-ip"; then echo "FAIL: not-an-ip invalid"; exit 1; fi

is_valid_port "18080" || { echo "FAIL: 18080 valid"; exit 1; }
if is_valid_port "0"; then echo "FAIL: 0 invalid"; exit 1; fi
if is_valid_port "70000"; then echo "FAIL: 70000 invalid"; exit 1; fi
if is_valid_port "abc"; then echo "FAIL: abc invalid"; exit 1; fi

# 3. systemd ExecStart parsing
cat > "${BACKPLANE_SYSTEMD_DIR}/backplaned.service" <<EOF
[Service]
ExecStart=${BACKPLANE_DEFAULT_BIN_DIR}/backplaned \\
  -listen 100.69.1.1:19090 \\
  -data-dir ${BACKPLANE_DEFAULT_MASTER_DATA}
EOF
touch "${BACKPLANE_DEFAULT_BIN_DIR}/backplaned"
chmod +x "${BACKPLANE_DEFAULT_BIN_DIR}/backplaned"

inspect_master_installation
assert_eq "$MASTER_INSTALLED" "1" "master detected"
assert_eq "$MASTER_IP" "100.69.1.1" "parsed master IP"
assert_eq "$MASTER_PORT" "19090" "parsed master port"
assert_eq "$MASTER_DATA_DIR" "$BACKPLANE_DEFAULT_MASTER_DATA" "parsed master data dir"

# 4. Master uninstall MUST be locked when local bp-agent exists
cat > "${BACKPLANE_SYSTEMD_DIR}/bp-agent.service" <<EOF
[Service]
ExecStart=${BACKPLANE_DEFAULT_BIN_DIR}/bp-agent -master http://127.0.0.1:19090 -state-dir ${BACKPLANE_DEFAULT_AGENT_DATA}
EOF
touch "${BACKPLANE_DEFAULT_BIN_DIR}/bp-agent"
chmod +x "${BACKPLANE_DEFAULT_BIN_DIR}/bp-agent"
echo "dummy-agent-data" > "${BACKPLANE_DEFAULT_AGENT_DATA}/agent.key"

check_master_uninstall_guard
assert_eq "$MASTER_UNINSTALL_LOCKED" "1" "master uninstall must lock while local bp-agent exists"
if perform_uninstall_master "service_and_bin" 2>/dev/null; then
  echo "FAIL: perform_uninstall_master should fail while locked" >&2
  exit 1
fi

# 5. Master uninstall MUST ALSO remain locked when state.json still has enrolled nodes
cat > "${BACKPLANE_DEFAULT_MASTER_DATA}/state.json" <<'EOF'
{
  "nodes": {
    "node-1": {"id": "node-1"}
  },
  "tokens": {
    "bp_testtok": {"token": "bp_testtok", "reusable": true}
  }
}
EOF
assert_eq "$(extract_token_from_state_json "${BACKPLANE_DEFAULT_MASTER_DATA}/state.json")" "bp_testtok" "extract token from state.json"

# Uninstall local agent keeping data first
perform_uninstall_agent "service_and_bin" >/dev/null
[ ! -f "${BACKPLANE_SYSTEMD_DIR}/bp-agent.service" ] || { echo "FAIL: agent service still present"; exit 1; }
[ ! -e "${BACKPLANE_DEFAULT_BIN_DIR}/bp-agent" ] || { echo "FAIL: agent bin still present"; exit 1; }
[ -f "${BACKPLANE_DEFAULT_AGENT_DATA}/agent.key" ] || { echo "FAIL: service_and_bin should keep agent data"; exit 1; }

# Guard still locked because state.json still has node-1!
check_master_uninstall_guard
assert_eq "$MASTER_UNINSTALL_LOCKED" "1" "master uninstall must stay locked while cluster nodes exist in state.json"

# Clear enrolled nodes -> Master uninstall unlocks!
cat > "${BACKPLANE_DEFAULT_MASTER_DATA}/state.json" <<'EOF'
{"nodes": {}, "tokens": {}}
EOF
check_master_uninstall_guard
assert_eq "$MASTER_UNINSTALL_LOCKED" "0" "master uninstall unlocks when no local agent and 0 cluster nodes"

# 5b. External DB while Master is stopped MUST lock Master uninstall
cat > "${BACKPLANE_DEFAULT_MASTER_DATA}/settings.json" <<'EOF'
{"database": {"driver": "mysql"}}
EOF
check_master_uninstall_guard
assert_eq "$MASTER_UNINSTALL_LOCKED" "1" "master uninstall must lock when external DB configured and Master stopped"
rm -f "${BACKPLANE_DEFAULT_MASTER_DATA}/settings.json"
check_master_uninstall_guard
assert_eq "$MASTER_UNINSTALL_LOCKED" "0" "master uninstall unlocks again after clearing external DB setting"

# 6. Master uninstall mode "service_and_bin" preserves data dir; "all" wipes data dir
echo "keep-me" > "${BACKPLANE_DEFAULT_MASTER_DATA}/settings.json"
perform_uninstall_master "service_and_bin" >/dev/null
[ ! -f "${BACKPLANE_SYSTEMD_DIR}/backplaned.service" ] || { echo "FAIL: master service not removed"; exit 1; }
[ ! -e "${BACKPLANE_DEFAULT_BIN_DIR}/backplaned" ] || { echo "FAIL: master bin not removed"; exit 1; }
[ -f "${BACKPLANE_DEFAULT_MASTER_DATA}/settings.json" ] || { echo "FAIL: master data dir should be preserved for service_and_bin"; exit 1; }

# Re-create and test full wipe ("all")
touch "${BACKPLANE_DEFAULT_BIN_DIR}/backplaned" "${BACKPLANE_SYSTEMD_DIR}/backplaned.service"
chmod +x "${BACKPLANE_DEFAULT_BIN_DIR}/backplaned"
perform_uninstall_master "all" >/dev/null
[ ! -d "$BACKPLANE_DEFAULT_MASTER_DATA" ] || { echo "FAIL: master data dir should be wiped for scope=all"; exit 1; }

# 7. Interactive uninstall menu MUST reject selecting Master uninstall ("2") while locked
touch "${BACKPLANE_DEFAULT_BIN_DIR}/bp-agent" "${BACKPLANE_SYSTEMD_DIR}/bp-agent.service"
chmod +x "${BACKPLANE_DEFAULT_BIN_DIR}/bp-agent"
touch "${BACKPLANE_DEFAULT_BIN_DIR}/backplaned" "${BACKPLANE_SYSTEMD_DIR}/backplaned.service"
chmod +x "${BACKPLANE_DEFAULT_BIN_DIR}/backplaned"

ui_out="$(BACKPLANE_SH_SOURCE_ONLY=1; printf '2\n\n0\n' | run_uninstall_menu 2>&1 || true)"
printf '%s' "$ui_out" | grep -q '锁定\|LOCKED' || {
  echo "FAIL: interactive uninstall menu must reject option 2 when locked; output=$ui_out" >&2
  exit 1
}
[ -f "${BACKPLANE_SYSTEMD_DIR}/backplaned.service" ] || {
  echo "FAIL: locked Master uninstall unexpectedly removed backplaned.service" >&2
  exit 1
}

# 8. Release URL resolver handles both Gitea and GitHub
assert_eq "$(resolve_repo_api_base "https://git.itouc.cn/Backplane/backplane.git")" \
  "gitea|https://git.itouc.cn/api/v1/repos/Backplane/backplane/releases" "gitea api base"
assert_eq "$(resolve_repo_api_base "https://github.com/BP-Backplane/backplane")" \
  "github|https://api.github.com/repos/BP-Backplane/backplane/releases" "github api base"

echo "ALL_BACKPLANE_SH_TESTS_PASSED"
