#!/usr/bin/env bash
# Two devices download the same file: both streams complete intact, the first
# ack deletes, the second ack is 404/410 and clients treat that as success.
# (Root DESIGN §1 edge case; conformance rule 9.)
set -euo pipefail; . "$LIB"

random_file "$WORK/src" $((1024 * 1024))
SUM=$(sha256_of "$WORK/src")
ID=$(upload_file "$WORK/src" popular.bin)

curl -sS --max-time 60 -o "$WORK/dl_a" \
  -H "Authorization: Bearer $API_KEY" "$BASE_URL/files/$ID" &
PID_A=$!
curl -sS --max-time 60 -o "$WORK/dl_b" \
  -H "Authorization: Bearer $API_KEY" "$BASE_URL/files/$ID" &
PID_B=$!
wait "$PID_A" || fail "download A failed"
wait "$PID_B" || fail "download B failed"

[ "$(sha256_of "$WORK/dl_a")" = "$SUM" ] || fail "download A corrupt"
[ "$(sha256_of "$WORK/dl_b")" = "$SUM" ] || fail "download B corrupt"

ack "$ID" "$SUM"
expect_status 204 "first ack deletes"
ack "$ID" "$SUM"
[ "$STATUS" = 404 ] || [ "$STATUS" = 410 ] || fail "second ack: expected 404/410, got $STATUS"
