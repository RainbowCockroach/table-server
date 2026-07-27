#!/usr/bin/env bash
# The core loop: upload → listed as available → download byte-identical →
# ack → gone. (Root DESIGN §1; conformance rules 1, 2, 6, 8.)
set -euo pipefail; . "$LIB"

random_file "$WORK/src" $((1024 * 1024))
SUM=$(sha256_of "$WORK/src")
ID=$(upload_file "$WORK/src" roundtrip.bin)

api GET /files | jq -e --arg id "$ID" --arg sum "$SUM" \
  '.[] | select(.id == $id and .state == "available" and .sha256 == $sum
                and .bytes_received == .size and .expires_at != null)' >/dev/null \
  || fail "finalized file not listed correctly"

download "/files/$ID" "$WORK/dl"
expect_status 200 download
[ "$(hdr X-Checksum-SHA256)" = "$SUM" ] || fail "X-Checksum-SHA256 header mismatch"
[ "$(sha256_of "$WORK/dl")" = "$SUM" ]  || fail "downloaded bytes differ from source"

ack "$ID" "$SUM"
expect_status 204 "ack with verified hash"

download "/files/$ID" "$WORK/again"
[ "$STATUS" = 404 ] || [ "$STATUS" = 410 ] || fail "file should be gone after ack, got $STATUS"
api GET /files | jq -e --arg id "$ID" 'all(.[]; .id != $id)' >/dev/null \
  || fail "acked file still listed"
