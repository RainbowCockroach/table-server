#!/usr/bin/env bash
# A corrupt upload can never become visible: finalize is rejected on hash
# mismatch and the session is destroyed. (Edge "upload finishes but hash
# mismatches"; conformance rule 3.)
set -euo pipefail; . "$LIB"

random_file "$WORK/src" $((512 * 1024))
SIZE=$(filesize "$WORK/src")

api POST /uploads -H 'Content-Type: application/json' \
  -d "{\"name\":\"liar.bin\",\"size\":$SIZE,\"sha256\":\"$BOGUS_SHA\"}" >/dev/null
expect_status 201 "create session with wrong declared hash"
ID=$(jq -r .id "$WORK/last_body")

patch_bytes "$ID" 0 "$WORK/src"
expect_status 422 "finalize must reject mismatched hash"

api HEAD "/uploads/$ID"
expect_status 404 "session must be destroyed after rejection"

api GET /files | jq -e --arg id "$ID" 'all(.[]; .id != $id)' >/dev/null \
  || fail "rejected upload appears in listing"
