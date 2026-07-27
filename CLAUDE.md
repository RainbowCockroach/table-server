# table-server

Spec-first repo. Before implementing or changing anything, read in this order:

1. `../DESIGN.md` (workspace root, one level up) — §2 is this server's design; §3 is the client conformance checklist the API must uphold.
2. `openapi.yaml` — the API contract. Authoritative for wire-level behavior; if behavior must change, change the contract first and say so.
3. `conformance/` — the executable spec. A milestone is done only when `conformance/run.sh` passes against a dev server.

The spec wins over improvisation. If code and spec disagree, stop and reconcile the spec first.

## Implementation workflow

- `PROGRESS.md` is the plan of record. Work exactly one checkpoint per session, in order.
- A checkpoint is finished when its listed tests/scenarios pass locally **and** the comment sweep (see Code cleanliness) is done. Then: update `PROGRESS.md` (status + a dated log line), stage everything with `git add -A`, and **stop** — summarize what changed and wait for review.
- **Never `git commit`, never `git push`.** The user reviews the staged diff and commits.
- Do not start the next checkpoint in the same session unless the user says to continue.
- Blocked, or the code wants to deviate from the spec? Stop and ask; if agreed, change the spec first.

## Code cleanliness

- A comment must say something the code cannot: a spec constraint (cite it — "conformance rule 8", "DESIGN §2 live relay"), a non-obvious why, or an invariant warning. If it narrates what the next line does, restates a name, or justifies the change to a reviewer ("this ensures…", "now correctly…"), it doesn't belong in the code.
- If a block needs a comment to explain *what* it does, extract it into a well-named function instead.
- Go doc conventions: one-line doc comments on exported identifiers; nothing on unexported ones unless the behavior is genuinely subtle.
- No commented-out code, no section banners, no TODOs that don't name a concrete follow-up (ideally a `PROGRESS.md` checkpoint).
- **After-done sweep**: before `git add`, re-read the full diff once looking only at comments; delete every one whose removal loses no information. This sweep is part of finishing a checkpoint, same as the tests.

## Constraints

- Go, single static binary. SQLite via `modernc.org/sqlite` (pure Go — no cgo).
- Streaming only: never buffer whole files in memory; transfers are O(buffer).
- Never delete file bytes while a download stream is active (reader refcount; unlink-while-open covers POSIX).
- TTL starts at upload **finalize**, not at session creation.
- All tunables come from `TABLE_*` env vars — hardcode nothing.

## Dev loop

```sh
# dev server: short TTL for the expiry scenario, fault injection for scenario 10
TABLE_API_KEY=devkey TABLE_DATA_DIR=$(mktemp -d) TABLE_TTL=5s TABLE_TEST_FAULTS=1 TABLE_ADDR=127.0.0.1:8080 go run .

# conformance suite (requires jq)
TABLE_URL=http://127.0.0.1:8080 TABLE_API_KEY=devkey TABLE_TTL_SECONDS=5 TABLE_TEST_FAULTS=1 ./conformance/run.sh
```
