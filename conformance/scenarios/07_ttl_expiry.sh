#!/usr/bin/env bash
# Unacked files vanish after the TTL. Needs a dev server with a short TTL
# (e.g. TABLE_TTL=5s) and TABLE_TTL_SECONDS exported to match; the sweeper
# runs every 15 s, so we wait TTL + 20 s. (Root DESIGN §1/§2.)
set -euo pipefail; . "$LIB"

[ -n "${TABLE_TTL_SECONDS:-}" ] || skip "TABLE_TTL_SECONDS not set (run the dev server with a short TABLE_TTL)"
[ "$TABLE_TTL_SECONDS" -le 60 ] || skip "TABLE_TTL_SECONDS=$TABLE_TTL_SECONDS too long for a test run"

random_file "$WORK/src" $((64 * 1024))
ID=$(upload_file "$WORK/src" doomed.bin)
api GET /files | jq -e --arg id "$ID" '.[] | select(.id == $id)' >/dev/null \
  || fail "file not listed right after upload"

sleep $((TABLE_TTL_SECONDS + 20))

api GET /files | jq -e --arg id "$ID" 'all(.[]; .id != $id)' >/dev/null \
  || fail "expired file still listed"
download "/files/$ID" "$WORK/dl"
[ "$STATUS" = 404 ] || [ "$STATUS" = 410 ] || fail "expired file still downloadable, got $STATUS"
