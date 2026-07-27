# Progress — table-server

Plan of record for implementation sessions. Working rules are in `CLAUDE.md`:
one checkpoint at a time → tests green → update this file → `git add -A` →
**stop for review. Never commit, never push.**

Checkpoints are ordered by dependency and sized for one review round. "Proves"
lists the conformance scenarios that must go green (`conformance/run.sh`).

| # | Checkpoint | Proves | Status |
|---|---|---|---|
| C1 | Scaffold: `go.mod`, `TABLE_*` config, HTTP server, constant-time auth middleware, `GET /files` returning `[]` | 01 | staged for review |
| C2 | Upload sessions: `POST /uploads`, `HEAD`, `PATCH` streaming append into `tmp/`, abort, finalize (size + SHA-256 verify, atomic rename into `store/`), SQLite metadata, listing | 04 | not started |
| C3 | Download path: `GET /files/{id}` streaming with `Range`, ack (hash-gated delete), manual `DELETE`, reader refcounts + deferred byte removal | 02 03 05 06 09 | not started |
| C4 | TTL: sweeper goroutine, boot sweep (expired files + orphan `tmp/`), expiry-vs-active-reader safety | 07 | not started |
| C5 | Test-only fault injection (`TABLE_TEST_FAULTS` + `X-Test-Drop-After`, both directions) | 10 | not started |
| C6 | Live relay: tail-follow reader, uploading entries in listing, stall timeout, `416` beyond committed bytes | 08 | not started |
| C7 | Hardening + ops: 401 throttle, max-size enforcement, restart-persistence check by hand, README, systemd unit, Caddyfile | full suite | not started |
| C8 | CI: GitHub Actions — build, `go vet`, unit tests, then boot a dev server and run the conformance suite | — | not started |
| C9 | Release automation (deferred to the deploy milestone): cross-compiled linux amd64/arm64 binaries attached to `v*` tag releases | — | not started |

Status values: `not started` → `in progress` → `staged for review` → `done` (user committed).

## Log

*(append one dated line per session: what changed, what's staged, anything the reviewer should look at first)*

- **2026-07-27 — C1 scaffold staged.** `go.mod` (module `github.com/RainbowCockroach/table-server`, no dependencies yet), `config.go` (`TABLE_*` env vars with same-named flag overrides, size suffixes, fail-fast on a missing key), `main.go` (data-dir layout, HTTP server without read/write timeouts so multi-GB streams aren't cut, signal-driven graceful shutdown), `internal/api/` (routing under the fixed `/api/v1` prefix, bearer gate over the whole mux, `GET /files` → `[]`). Unit tests cover config parsing and the auth matrix; conformance 01 passes, 02–10 fail at `POST /uploads` as expected at this checkpoint. **Reviewer: one non-server change** — `conformance/lib.sh` `api()` had a bash bug (`local m=$1 x=(-X "$m")` expands `$m` before assigning, so every scenario died on `method: unbound variable` under `set -u`); split into two statements. Harness-only, no contract change.
