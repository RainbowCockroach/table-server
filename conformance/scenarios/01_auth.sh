#!/usr/bin/env bash
# Auth: the bearer key gates everything; failures are a bare 401.
# (Root DESIGN §2 Security; conformance rule 12.)
set -euo pipefail; . "$LIB"

STATUS=$(curl -sS -o /dev/null -w '%{http_code}' "$BASE_URL/files")
[ "$STATUS" = 401 ] || fail "missing key: expected 401, got $STATUS"

STATUS=$(curl -sS -o /dev/null -w '%{http_code}' \
  -H 'Authorization: Bearer definitely-wrong' "$BASE_URL/files")
[ "$STATUS" = 401 ] || fail "wrong key: expected 401, got $STATUS"

api GET /files >/dev/null
expect_status 200 "valid key on GET /files"
