# table-server

The server half of **table**, an ephemeral personal file drop: push a file from
one device, pull it on another, and it disappears — after its TTL or immediately
after a verified download, whichever comes first.

A single static Go binary. HTTP + JSON on localhost, SQLite metadata and file
bytes under one data directory, TLS terminated by Caddy in front.

- Protocol and lifecycle rules: [`../DESIGN.md`](../DESIGN.md) (§2 is this server)
- Wire contract: [`openapi.yaml`](openapi.yaml) — authoritative for status
  codes, headers, and schemas
- Executable spec: [`conformance/`](conformance) — ten scenarios over a running
  server
- Plan of record: [`PROGRESS.md`](PROGRESS.md)

## What it does

- **Resumable uploads.** A session declares name, size, and SHA-256 up front;
  bytes arrive via `PATCH` at a server-tracked offset, so an interrupted upload
  resumes from exactly where the server committed — never from zero.
- **Verified finalize.** The server rehashes the received bytes and only then
  atomically moves them into place. A corrupt upload never becomes visible.
- **Deletion on acknowledgement.** Files are deleted when a client says it has a
  complete, hash-verified copy — never because the server finished writing to a
  socket. The TTL is the safety net for everything else.
- **Live relay.** A download of a file that is still uploading streams as the
  bytes arrive, with the full declared `Content-Length` from the first byte.
- **Range support**, so an interrupted download resumes instead of restarting.
- **Streaming throughout.** Transfers are O(buffer); a multi-GB file never sits
  in memory.

## Build and run

```sh
go build -o table-server .
TABLE_API_KEY=$(openssl rand -hex 32) TABLE_DATA_DIR=/var/lib/table ./table-server
```

Go 1.26+ (see `go.mod`). The only dependency is `modernc.org/sqlite` (pure Go — no cgo, so
cross-compiling stays trivial):

```sh
GOOS=linux GOARCH=amd64 go build -o table-server-linux-amd64 .
GOOS=linux GOARCH=arm64 go build -o table-server-linux-arm64 .
```

## Configuration

Every tunable is a `TABLE_*` environment variable, each with a same-named flag
that overrides it (`TABLE_TTL` → `-ttl`).

| Variable | Default | Meaning |
|---|---|---|
| `TABLE_API_KEY` | — | **Required.** The shared bearer key. |
| `TABLE_DATA_DIR` | `/var/lib/table` | Holds `table.db`, `store/`, `tmp/`. |
| `TABLE_ADDR` | `127.0.0.1:8080` | Listen address. Keep it on localhost. |
| `TABLE_MAX_FILE_SIZE` | `10GiB` | Largest declared upload size; bigger sessions are refused with `413`. |
| `TABLE_TTL` | `10m` | Lifetime from **finalize**, not from upload start. |
| `TABLE_SWEEP_INTERVAL` | `15s` | How often expired files and idle sessions are swept. |
| `TABLE_STALL_TIMEOUT` | `60s` | How long a live-relay reader waits for new upload bytes before its stream is cut. |
| `TABLE_UPLOAD_IDLE_TIMEOUT` | `1h` | How long an upload session survives without new bytes. |
| `TABLE_AUTH_THROTTLE_BASE` | `250ms` | Delay on a source's first failed authentication, doubling per consecutive failure. `0` disables the throttle. |
| `TABLE_AUTH_THROTTLE_MAX` | `15s` | Cap on that delay. |
| `TABLE_TEST_FAULTS` | off | Arms `X-Test-Drop-After` fault injection. **Never enable in production.** |

Sizes take a plain byte count or a suffix (`10GiB`, `512MB`); durations are Go
durations (`10m`, `90s`).

## Running it on a server

The binary is a plain foreground process that logs to stderr — wire it into
whatever service manager and reverse proxy you already run. It needs:

- `TABLE_API_KEY` from the environment, not the command line, where it would be
  world-readable in `/proc`.
- A writable `TABLE_DATA_DIR` it owns, ideally mode `0700`. Nothing else on the
  host should be in there.
- No inbound access of its own: it listens on localhost and expects TLS to be
  terminated in front of it.

Endpoints are served at the host root (`/files`, `/uploads`) with no version or
`/api` prefix, so give the server its own hostname rather than mounting it under
a subpath — clients build request paths from the host URL alone and do not strip
a base path.

Two proxy settings matter, whichever proxy you use. Response buffering must be
off (in Caddy, `flush_interval -1`) or live-relay downloads sit in the proxy's
buffer instead of streaming; and the request body limit must be at or above
`TABLE_MAX_FILE_SIZE` or large uploads are rejected before the server sees them.

State survives restarts: metadata is in SQLite, and on boot the server removes
files already past their TTL, abandoned upload sessions, and any bytes on disk
with no matching row. Restarting mid-transfer is safe — clients resume uploads
from the committed offset and downloads with `Range`.

## Development

```sh
go test ./...
go vet ./...
```

The conformance suite runs against a live server. It needs `jq` and `curl`; the
short TTL and fault injection below are what scenarios 07 and 10 require:

```sh
# terminal 1
TABLE_API_KEY=devkey TABLE_DATA_DIR=$(mktemp -d) TABLE_TTL=5s \
  TABLE_TEST_FAULTS=1 TABLE_ADDR=127.0.0.1:8080 go run .

# terminal 2
TABLE_URL=http://127.0.0.1:8080 TABLE_API_KEY=devkey TABLE_TTL_SECONDS=5 \
  TABLE_TEST_FAULTS=1 ./conformance/run.sh
```

Pass single scenarios as arguments: `./conformance/run.sh scenarios/08_live_relay.sh`.

## Layout

```
main.go              wiring: config, data dir, boot sweep, routes, sweeper, shutdown
config.go            TABLE_* environment variables and flag overrides
internal/api/        routing, the bearer gate and its 401 throttle, handlers
internal/store/      SQLite metadata, streaming upload/finalize, downloads,
                     reader refcounts, live relay, sweepers
conformance/         the executable spec: run.sh + one script per scenario
```
