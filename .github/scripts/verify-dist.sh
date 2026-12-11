#!/usr/bin/env bash
# 发布前自检：校验 dist/ 产物完整性与可用性。
# 1) sha256sum -c SHA256SUMS.txt 全部通过（含逐文件 .sha256）
# 2) backplaned-linux-* 可执行且为 ELF
# 3) bp-agent-* 非空且大小 > 5MB
set -euo pipefail

DIST_DIR="${DIST_DIR:-dist}"
MIN_SIZE=$((5 * 1024 * 1024))  # 5MB

fail() {
  echo "SELF-VERIFY FAIL: $*" >&2
  exit 1
}

[ -d "$DIST_DIR" ] || fail "dist directory '${DIST_DIR}' not found"
cd "$DIST_DIR"

file_size() {
  # 兼容 GNU(coreutils) 与 BSD(macOS) 的 stat
  stat -c%s "$1" 2>/dev/null || stat -f%z "$1"
}

is_elf() {
  local f="$1"
  if command -v file >/dev/null 2>&1; then
    case "$(file -b "$f")" in
      ELF*) return 0 ;;
      *) return 1 ;;
    esac
  else
    # file 命令不可用时回退为魔数校验
    [ "$(head -c 4 "$f" | od -An -tx1 | tr -d ' \n')" = "7f454c46" ]
  fi
}

echo "== Release self-verification: ${DIST_DIR} =="

# 1. 校验和
[ -s SHA256SUMS.txt ] || fail "SHA256SUMS.txt missing or empty"
echo "-- checking SHA256SUMS.txt"
sha256sum -c SHA256SUMS.txt || fail "sha256sum -c SHA256SUMS.txt failed"

# 2. backplaned-linux-*：可执行 + ELF（排除 .sha256 校验文件）
shopt -s nullglob
master_files=()
for f in backplaned-linux-*; do
  [[ "$f" == *.sha256 ]] || master_files+=("$f")
done
[ ${#master_files[@]} -gt 0 ] || fail "no backplaned-linux-* binaries found"
for f in "${master_files[@]}"; do
  [ -x "$f" ] || fail "${f} is not executable"
  is_elf "$f" || fail "${f} is not an ELF binary"
  echo "OK master: ${f} ($(file_size "$f") bytes, ELF, executable)"
done

# 3. bp-agent-*：非空且大小合理（排除 .sha256 校验文件）
agent_files=()
for f in bp-agent-*; do
  [[ "$f" == *.sha256 ]] || agent_files+=("$f")
done
[ ${#agent_files[@]} -gt 0 ] || fail "no bp-agent-* binaries found"
for f in "${agent_files[@]}"; do
  size="$(file_size "$f")"
  [ "$size" -gt 0 ] || fail "${f} is empty"
  [ "$size" -gt "$MIN_SIZE" ] || fail "${f} too small: ${size} bytes (expected > ${MIN_SIZE})"
  echo "OK agent: ${f} (${size} bytes)"
done

# 4. 逐文件 .sha256 完整性
for f in "${master_files[@]}" "${agent_files[@]}"; do
  [ -s "${f}.sha256" ] || fail "missing or empty ${f}.sha256"
  sha256sum -c "${f}.sha256" >/dev/null 2>&1 || fail "${f}.sha256 verification failed"
done

echo "SELF-VERIFY PASS: ${#master_files[@]} master + ${#agent_files[@]} agent binaries verified."