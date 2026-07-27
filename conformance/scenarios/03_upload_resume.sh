#!/usr/bin/env bash
# Interrupted upload resumes from the server's committed offset; a wrong
# offset is rejected with 409. (Conformance rule 2; edge "connection drops
# mid-upload".)
set -euo pipefail; . "$LIB"

HALF=$((1024 * 1024))
random_file "$WORK/src" $((2 * HALF))
SUM=$(sha256_of "$WORK/src")
head -c "$HALF" "$WORK/src" > "$WORK/part1"
tail -c "$HALF" "$WORK/src" > "$WORK/part2"

ID=$(create_session "$WORK/src" resume.bin)

patch_bytes "$ID" 0 "$WORK/part1"
expect_status 204 "first half"
[ "$(hdr Upload-Offset)" = "$HALF" ] || fail "committed offset after first half: $(hdr Upload-Offset)"

api HEAD "/uploads/$ID"
expect_status 200 "HEAD for offset"
[ "$(hdr Upload-Offset)" = "$HALF" ] || fail "HEAD offset: $(hdr Upload-Offset)"

patch_bytes "$ID" 0 "$WORK/part1"   # replay from zero must be refused
expect_status 409 "stale-offset PATCH"

patch_bytes "$ID" "$HALF" "$WORK/part2"
expect_status 200 "second half finalizes"

download "/files/$ID" "$WORK/dl"
[ "$(sha256_of "$WORK/dl")" = "$SUM" ] || fail "resumed upload produced different bytes"
ack "$ID" "$SUM"
