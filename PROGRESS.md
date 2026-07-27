# Progress — table-server

Plan of record for implementation sessions. Working rules are in `CLAUDE.md`:
one checkpoint at a time → tests green → update this file → `git add -A` →
**stop for review. Never commit, never push.**

Checkpoints are ordered by dependency and sized for one review round. "Proves"
lists the conformance scenarios that must go green (`conformance/run.sh`).

| # | Checkpoint | Proves | Status |
|---|---|---|---|
| C1 | Scaffold: `go.mod`, `TABLE_*` config, HTTP server, constant-time auth middleware, `GET /files` returning `[]` | 01 | done |
| C2 | Upload sessions: `POST /uploads`, `HEAD`, `PATCH` streaming append into `tmp/`, abort, finalize (size + SHA-256 verify, atomic rename into `store/`), SQLite metadata, listing | 04 | done |
| C3 | Download path: `GET /files/{id}` streaming with `Range`, ack (hash-gated delete), manual `DELETE`, reader refcounts + deferred byte removal | 02 03 05 06 09 | staged for review |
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
- **2026-07-27 — C2 upload sessions staged.** New `internal/store/` (SQLite via `modernc.org/sqlite`, the first dependency): `store.go` (schema, session/file queries, listing), `upload.go` (streaming append, finalize, verify), `id.go` (UUIDv4 + a per-id keyed mutex so concurrent `PATCH`es on one session can't interleave). `internal/api/uploads.go` adds `POST /uploads`, `HEAD`/`PATCH`/`DELETE /uploads/{id}`, and `GET /files` now reads the store. Conformance 04 passes (01 still does); 02/03/05–10 now fail only at `GET /files/{id}`, which is C3 — scenario 03's upload half (resume + stale-offset 409) passes end to end. **Reviewer, two judgement calls:** (1) a missing or unparseable `Upload-Offset` on `PATCH` returns `409` + the committed offset rather than `400` — `400` isn't in the contract for that operation and `409` is the response that tells a client where to resume; say the word if you'd rather extend `openapi.yaml`. (2) `PATCH` commits and fsyncs whatever arrived before a mid-body failure, then reports the error — the client resumes from that offset, per conformance rule 2. Restart persistence spot-checked by hand (listing survives a restart); the boot sweep of expired rows is C4, so an expired file is still listed after a restart today.
- **2026-07-27 — C3 download path staged.** New `internal/store/download.go` (in-memory reader refcount table; `OpenDownload` registers the reader before the row lookup and opens the FD before serving; `Remove` deletes the row immediately and defers byte removal to the last reader's release) and `internal/api/files.go` (`GET /files/{id}` with Range, `POST /files/{id}/ack`, `DELETE /files/{id}`). Conformance 02/03/05/06/09 pass (01/04 still green); 08 fails until C6 live relay; 07/10 skip without the short-TTL/faults dev server. **Reviewer, judgement calls:** (1) Refcounts live in `internal/store`, not the DESIGN-suggested `internal/lifecycle` package — deferred byte removal is filesystem work the store already owns, and a separate package would only call back into it. (2) Range is handled manually rather than via `http.ServeContent`: keeps the 416 body in the contract's JSON error shape, and C6 needs manual handling anyway (ranges capped at committed bytes; a tail-follow reader isn't an `io.ReadSeeker`). Unsupported or malformed Range headers are ignored (full 200) as RFC 9110 permits; only a valid range starting past EOF is 416. (3) Ack has no contracted 400, so a malformed body counts as a hash mismatch — 409, file kept. (4) All `/files/{id}` operations on a still-uploading id return 404: download until C6, and abort belongs to `DELETE /uploads/{id}`. (5) 410 appears only during the drain window (deleted while readers are active); once the row is gone the id is indistinguishable from unknown → 404. Scenarios accept either.
