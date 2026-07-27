#!/usr/bin/env bash
# Ack is the only download-triggered delete, and it is hash-gated:
# wrong hash → 409 + file kept; right hash → 204 + gone; repeat → 404.
# (Conformance rules 8, 9, 10.)
set -euo pipefail; . "$LIB"

random_file "$WORK/src" $((256 * 1024))
SUM=$(sha256_of "$WORK/src")
ID=$(upload_file "$WORK/src" acked.bin)

download "/files/$ID" "$WORK/dl"
expect_status 200 download

ack "$ID" "$BOGUS_SHA"
expect_status 409 "ack with wrong hash"
api GET /files | jq -e --arg id "$ID" '.[] | select(.id == $id)' >/dev/null \
  || fail "file must survive a bad ack"

ack "$ID" "$SUM"
expect_status 204 "ack with correct hash"

ack "$ID" "$SUM"
[ "$STATUS" = 404 ] || [ "$STATUS" = 410 ] || fail "second ack: expected 404/410, got $STATUS"
