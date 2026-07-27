#!/usr/bin/env bash
# Interrupted download resumes with Range; stitched parts hash-verify.
# (Conformance rule 5; edge "connection drops mid-download".)
set -euo pipefail; . "$LIB"

random_file "$WORK/src" $((1024 * 1024))
SUM=$(sha256_of "$WORK/src")
CUT=500000
ID=$(upload_file "$WORK/src" ranged.bin)

download "/files/$ID" "$WORK/part1" -r "0-$((CUT - 1))"
expect_status 206 "first range"
download "/files/$ID" "$WORK/part2" -r "$CUT-"
expect_status 206 "resume range"
case "$(hdr Content-Range)" in
  "bytes $CUT-"*) ;;
  *) fail "Content-Range: $(hdr Content-Range)" ;;
esac

cat "$WORK/part1" "$WORK/part2" > "$WORK/dl"
[ "$(sha256_of "$WORK/dl")" = "$SUM" ] || fail "stitched download differs from source"

download "/files/$ID" "$WORK/nope" -r "$((10 * 1024 * 1024))-"
expect_status 416 "range beyond EOF"

ack "$ID" "$SUM"
expect_status 204 "ack after stitched verify"
