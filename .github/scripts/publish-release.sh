#!/usr/bin/env bash
set -euo pipefail

: "${API_URL:?API_URL is required (e.g. https://api.github.com)}"
: "${REPO:?REPO is required (owner/repo)}"
: "${TOKEN:?TOKEN is required}"
: "${TAG:?TAG is required (e.g. latest or v1.0.0)}"
: "${TARGET_SHA:?TARGET_SHA is required}"
: "${DIST_DIR:?DIST_DIR is required}"

PRERELEASE="${PRERELEASE:-true}"
RELEASE_NAME="${RELEASE_NAME:-${TAG}}"
RELEASE_BODY="${RELEASE_BODY:-Automated build for ${TAG} (${TARGET_SHA})}"

auth_header="Authorization: Bearer ${TOKEN}"

# 失败时输出出错位置与退出码，避免静默失败难以排查
trap 'code=$?; echo "publish-release.sh failed: exit=${code} line=${LINENO}" >&2; exit "$code"' ERR

json_get() {
  local expr="$1"
  node -e "
    let raw = '';
    process.stdin.on('data', c => raw += c);
    process.stdin.on('end', () => {
      try {
        const data = JSON.parse(raw);
        const val = (${expr})(data);
        if (val !== undefined && val !== null) process.stdout.write(String(val));
      } catch (_) {}
    });
  "
}

api_call() {
  local method="$1"
  local url="$2"
  shift 2
  curl -sS --connect-timeout 15 --max-time 600 --retry 3 --retry-delay 2 \
    -w "\n%{http_code}" -X "$method" \
    -H "$auth_header" \
    -H "Accept: application/vnd.github+json" \
    -H "X-GitHub-Api-Version: 2022-11-28" \
    "$url" "$@"
}

echo "Checking existing release for tag '${TAG}'..."
resp="$(api_call GET "${API_URL}/repos/${REPO}/releases/tags/${TAG}")" || {
  echo "Failed to query release for tag '${TAG}': curl/network error (see message above)" >&2
  exit 1
}
code="${resp##*$'\n'}"
body="${resp%$'\n'*}"

if [ "$code" = "200" ]; then
  old_id="$(printf '%s' "$body" | json_get 'd => d.id')"
  if [ -z "$old_id" ]; then
    # 200 但无法解析出 id（响应非法 JSON 或字段缺失），不能静默跳过
    echo "Release for tag '${TAG}' exists (HTTP 200) but response has no parseable id: ${body}" >&2
    exit 1
  fi
  echo "Deleting previous release id=${old_id} for tag '${TAG}'..."
  del_resp="$(api_call DELETE "${API_URL}/repos/${REPO}/releases/${old_id}")" || {
    echo "Failed to delete old release id=${old_id}: curl/network error (see message above)" >&2
    exit 1
  }
  del_code="${del_resp##*$'\n'}"
  if [ "$del_code" != "204" ] && [ "$del_code" != "200" ] && [ "$del_code" != "404" ]; then
    echo "Failed to delete old release (HTTP ${del_code}): ${del_resp%$'\n'*}" >&2
    exit 1
  fi
elif [ "$code" != "404" ]; then
  echo "Unexpected response checking tag '${TAG}' (HTTP ${code}): ${body}" >&2
  exit 1
fi

echo "Deleting previous tag '${TAG}' if present so it points to ${TARGET_SHA}..."
tag_del_resp="$(api_call DELETE "${API_URL}/repos/${REPO}/git/refs/tags/${TAG}")" || {
  echo "Warning: deleting old tag '${TAG}' failed: curl/network error (continuing)" >&2
  tag_del_resp=$'curl error\n000'
}
tag_del_code="${tag_del_resp##*$'\n'}"
if [ "$tag_del_code" != "204" ] && [ "$tag_del_code" != "200" ] && [ "$tag_del_code" != "404" ] && [ "$tag_del_code" != "422" ]; then
  echo "Warning: deleting old tag '${TAG}' returned HTTP ${tag_del_code}: ${tag_del_resp%$'\n'*}" >&2
fi

payload="$(node -e "
  process.stdout.write(JSON.stringify({
    tag_name: process.env.TAG,
    target_commitish: process.env.TARGET_SHA,
    name: process.env.RELEASE_NAME,
    body: process.env.RELEASE_BODY,
    draft: false,
    prerelease: process.env.PRERELEASE === 'true'
  }));
")"

echo "Creating release '${RELEASE_NAME}' (tag=${TAG}, commit=${TARGET_SHA})..."
create_resp="$(api_call POST "${API_URL}/repos/${REPO}/releases" -H "Content-Type: application/json" -d "$payload")" || {
  echo "Failed to create release '${TAG}': curl/network error (see message above)" >&2
  exit 1
}
create_code="${create_resp##*$'\n'}"
create_body="${create_resp%$'\n'*}"
if [ "$create_code" != "201" ] && [ "$create_code" != "200" ]; then
  echo "Failed to create release (HTTP ${create_code}): ${create_body}" >&2
  exit 1
fi

release_id="$(printf '%s' "$create_body" | json_get 'd => d.id')"
upload_url="$(printf '%s' "$create_body" | json_get 'd => (d.upload_url || "").replace(/\{[^}]*\}$/, "")')"
if [ -z "$release_id" ] || [ -z "$upload_url" ]; then
  echo "Release created but response missing id/upload_url: ${create_body}" >&2
  exit 1
fi
echo "Created release id=${release_id}"

shopt -s nullglob
files=("${DIST_DIR}"/*)
if [ ${#files[@]} -eq 0 ]; then
  echo "No build artifacts found in ${DIST_DIR}" >&2
  exit 1
fi

for f in "${files[@]}"; do
  [ -f "$f" ] || continue
  fname="$(basename "$f")"
  echo "Uploading asset: ${fname}..."
  up_resp="$(api_call POST "${upload_url}?name=${fname}" -H "Content-Type: application/octet-stream" --data-binary "@${f}")" || {
    echo "Failed to upload asset ${fname}: curl/network error (see message above)" >&2
    exit 1
  }
  up_code="${up_resp##*$'\n'}"
  up_body="${up_resp%$'\n'*}"
  if [ "$up_code" != "201" ] && [ "$up_code" != "200" ]; then
    echo "Failed to upload asset ${fname} (HTTP ${up_code}): ${up_body}" >&2
    exit 1
  fi
done

echo "Successfully published release '${TAG}' with ${#files[@]} assets."
