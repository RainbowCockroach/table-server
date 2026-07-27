#!/usr/bin/env bash
# Shared helpers for conformance scenarios. run.sh exports BASE_URL, API_KEY,
# WORK (per-scenario scratch dir), and LIB (this file's path). Scenarios start
# with:  set -euo pipefail; . "$LIB"

fail() { echo "   FAIL: $*" >&2; exit 1; }

skip() { echo "   skip: $*"; exit 0; }

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'
  else shasum -a 256 "$1" | awk '{print $1}'; fi
}

filesize() { stat -f%z "$1" 2>/dev/null || stat -c%s "$1"; }

random_file() { head -c "$2" /dev/urandom >"$1"; }  # random_file <path> <bytes>

BOGUS_SHA=$(printf '0%.0s' {1..64})  # valid format, matches nothing

# api METHOD PATH [curl args...]
# Prints the response body; sets $STATUS; headers land in $WORK/last_headers.
api() {
  local method=$1 path=$2; shift 2
  # Separate statement: `local` expands all of its arguments before performing
  # any assignment, so a same-line `mflag=(-X "$method")` sees $method unset.
  local mflag=(-X "$method")
  [ "$method" = HEAD ] && mflag=(--head)
  STATUS=$(curl -sS -o "$WORK/last_body" -D "$WORK/last_headers" -w '%{http_code}' \
    "${mflag[@]}" -H "Authorization: Bearer $API_KEY" "$BASE_URL$path" "$@")
  [ "$method" = HEAD ] || cat "$WORK/last_body"
}

# download PATH OUTFILE [curl args...] — binary-safe GET; sets $STATUS.
download() {
  local path=$1 out=$2; shift 2
  STATUS=$(curl -sS -o "$out" -D "$WORK/last_headers" -w '%{http_code}' \
    -H "Authorization: Bearer $API_KEY" "$BASE_URL$path" "$@")
}

# hdr NAME — a header from the most recent api/download call (case-insensitive).
hdr() {
  grep -i "^$1:" "$WORK/last_headers" | tail -1 | cut -d' ' -f2- | tr -d '\r'
}

expect_status() { # expect_status CODE [what]
  [ "$STATUS" = "$1" ] || fail "${2:-request}: expected HTTP $1, got $STATUS"
}

# create_session PATH NAME — declares size+sha256 (conformance rule 1); prints id.
create_session() {
  local sum size
  sum=$(sha256_of "$1"); size=$(filesize "$1")
  api POST /uploads -H 'Content-Type: application/json' \
    -d "{\"name\":\"$2\",\"size\":$size,\"sha256\":\"$sum\"}" >/dev/null
  expect_status 201 "create upload session"
  jq -r .id "$WORK/last_body"
}

# patch_bytes ID OFFSET PATH — one PATCH; sets $STATUS (204 mid, 200 finalized).
patch_bytes() {
  api PATCH "/uploads/$1" -H "Upload-Offset: $2" \
    -H 'Content-Type: application/offset+octet-stream' --data-binary "@$3" >/dev/null
}

# upload_file PATH NAME — full happy-path upload; prints the file id.
upload_file() {
  local id
  id=$(create_session "$1" "$2")
  patch_bytes "$id" 0 "$1"
  expect_status 200 "upload bytes + finalize"
  echo "$id"
}

# ack ID SHA — sets $STATUS.
ack() {
  api POST "/files/$1/ack" -H 'Content-Type: application/json' \
    -d "{\"sha256\":\"$2\"}" >/dev/null
}
