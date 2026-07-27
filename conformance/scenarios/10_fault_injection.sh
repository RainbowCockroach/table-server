#!/usr/bin/env bash
# Test-only fault injection: X-Test-Drop-After cuts the connection at an
# exact byte, both directions, and the standard resume paths recover.
# Needs the dev server running with TABLE_TEST_FAULTS=1 and the same var
# exported here. (Root DESIGN §2 "Test-only fault injection".)
set -euo pipefail; . "$LIB"

[ "${TABLE_TEST_FAULTS:-}" = 1 ] || skip "TABLE_TEST_FAULTS not set (dev server must also run with TABLE_TEST_FAULTS=1)"

SIZE=$((1024 * 1024))
DROP=300000

# --- Download drop → Range resume -------------------------------------------
random_file "$WORK/src" "$SIZE"
SUM=$(sha256_of "$WORK/src")
ID=$(upload_file "$WORK/src" fault_dl.bin)

# The abrupt close makes curl exit non-zero; the partial body is the point.
curl -s -o "$WORK/part1" -H "Authorization: Bearer $API_KEY" \
  -H "X-Test-Drop-After: $DROP" "$BASE_URL/files/$ID" || true
GOT=$(filesize "$WORK/part1")
[ "$GOT" = "$DROP" ] || fail "download drop: expected exactly $DROP bytes, got $GOT"

download "/files/$ID" "$WORK/part2" -r "$GOT-"
expect_status 206 "Range resume after drop"
cat "$WORK/part1" "$WORK/part2" > "$WORK/dl"
[ "$(sha256_of "$WORK/dl")" = "$SUM" ] || fail "resumed download differs from source"
ack "$ID" "$SUM"
expect_status 204 "ack after fault-recovered download"

# --- Upload drop → HEAD offset resume ----------------------------------------
random_file "$WORK/src2" "$SIZE"
SUM2=$(sha256_of "$WORK/src2")
ID2=$(create_session "$WORK/src2" fault_ul.bin)

curl -s -o /dev/null -X PATCH -H "Authorization: Bearer $API_KEY" \
  -H 'Upload-Offset: 0' -H 'Content-Type: application/offset+octet-stream' \
  -H "X-Test-Drop-After: $DROP" --data-binary "@$WORK/src2" \
  "$BASE_URL/uploads/$ID2" || true

api HEAD "/uploads/$ID2"
expect_status 200 "HEAD after upload drop"
OFF=$(hdr Upload-Offset)
[ "$OFF" = "$DROP" ] || fail "upload drop: expected committed offset $DROP, got $OFF"

tail -c "$((SIZE - DROP))" "$WORK/src2" > "$WORK/rest"
patch_bytes "$ID2" "$DROP" "$WORK/rest"
expect_status 200 "resume finalizes after drop"

download "/files/$ID2" "$WORK/dl2"
[ "$(sha256_of "$WORK/dl2")" = "$SUM2" ] || fail "fault-recovered upload produced different bytes"
ack "$ID2" "$SUM2"
expect_status 204 "ack after fault-recovered upload"
