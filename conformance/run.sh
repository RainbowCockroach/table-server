#!/usr/bin/env bash
# Executable conformance suite for table-server.
#
# Usage:
#   TABLE_URL=http://127.0.0.1:8080 TABLE_API_KEY=devkey ./run.sh [scenarios/NN_*.sh ...]
#
# The TTL scenario needs a dev server running with a short TTL, e.g.:
#   TABLE_API_KEY=devkey TABLE_TTL=5s go run .
#   TABLE_URL=... TABLE_API_KEY=devkey TABLE_TTL_SECONDS=5 ./run.sh
# It is skipped when TABLE_TTL_SECONDS is unset or > 60.
#
# Scenarios are independent; each gets a fresh scratch dir, and all server
# files are swept between scenarios. Exit code is the number of failures.
set -u
cd "$(dirname "$0")"

: "${TABLE_URL:?set TABLE_URL to the dev server, e.g. http://127.0.0.1:8080}"
: "${TABLE_API_KEY:?set TABLE_API_KEY to the dev server API key}"
command -v jq >/dev/null 2>&1 || { echo "jq is required" >&2; exit 1; }
command -v curl >/dev/null 2>&1 || { echo "curl is required" >&2; exit 1; }

export BASE_URL="${TABLE_URL%/}/api/v1"
export API_KEY="$TABLE_API_KEY"
export LIB="$PWD/lib.sh"

# Best-effort: delete every file on the server so scenarios stay isolated.
sweep() {
  curl -sS -H "Authorization: Bearer $API_KEY" "$BASE_URL/files" 2>/dev/null \
    | jq -r '.[].id' 2>/dev/null \
    | while read -r id; do
        curl -sS -o /dev/null -X DELETE -H "Authorization: Bearer $API_KEY" "$BASE_URL/files/$id"
      done
}

pass=0 failed=0
[ $# -eq 0 ] && set -- scenarios/*.sh

for scenario in "$@"; do
  echo "== $(basename "$scenario")"
  WORK=$(mktemp -d) || exit 1
  if (export WORK; bash "$scenario"); then
    echo "   ok"
    pass=$((pass + 1))
  else
    failed=$((failed + 1))
  fi
  rm -rf "$WORK"
  sweep
done

echo
echo "passed: $pass  failed: $failed"
exit "$failed"
