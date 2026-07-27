#!/usr/bin/env bash
# Live relay: a download started mid-upload tail-follows the writer and ends
# byte-identical. Also checks the uploading entry's listing shape.
# (Root DESIGN §2 "Live relay downloads"; conformance rule 15.)
set -euo pipefail; . "$LIB"

HALF=$((1024 * 1024))
random_file "$WORK/src" $((2 * HALF))
SUM=$(sha256_of "$WORK/src")
head -c "$HALF" "$WORK/src" > "$WORK/part1"
tail -c "$HALF" "$WORK/src" > "$WORK/part2"

ID=$(create_session "$WORK/src" live.bin)
patch_bytes "$ID" 0 "$WORK/part1"
expect_status 204 "first half"

api GET /files | jq -e --arg id "$ID" \
  '.[] | select(.id == $id and .state == "uploading"
                and .bytes_received == '"$HALF"' and .expires_at == null)' >/dev/null \
  || fail "uploading entry not listed with progress"

# Start the download while only half the bytes exist; it must block, not EOF.
curl -sS --max-time 60 -o "$WORK/dl" \
  -H "Authorization: Bearer $API_KEY" "$BASE_URL/files/$ID" &
DL_PID=$!

sleep 1
patch_bytes "$ID" "$HALF" "$WORK/part2"
expect_status 200 "second half finalizes"

wait "$DL_PID" || fail "live download did not complete cleanly"
[ "$(filesize "$WORK/dl")" = "$((2 * HALF))" ] || fail "live download short: $(filesize "$WORK/dl") bytes"
[ "$(sha256_of "$WORK/dl")" = "$SUM" ]         || fail "live download bytes differ from source"

ack "$ID" "$SUM"
expect_status 204 "ack after live-relay download"
