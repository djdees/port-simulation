# New Orleans Port Information Service

> **SIMULATED DATA ONLY.** All vessels, barges, cargo, facilities, terminals, berths,
> events, identifiers, and schedules in this project are entirely fictional. This is an
> engineering demonstration. It has no affiliation with or endorsement by the Port of
> New Orleans or any actual port operator.

An engineering demonstration of:
- A read-only Go HTTP/JSON API server with an embedded fictional port dataset
- A separate Go CLI client with a periodic collector and local snapshot endpoint
- **SPIFFE/SPIRE** workload identity and mutual TLS (mTLS)
- Containerized deployment using Chainguard static images

## Architecture

```
┌───────────────────────────────────────────────────────────────────┐
│                         port-simulation                           │
│                                                                   │
│   ┌───────────────────────┐          ┌────────────────────────┐   │
│   │      cmd/server       │  mTLS    │       cmd/client       │   │
│   │      (port API)       │◄────────►│   (CLI + collector)    │   │
│   │                       │          │                        │   │
│   │  Embedded ref data +  │          │  6 presets (30s tick,  │   │
│   │  seeded sim (default) │          │  180s per preset)      │   │
│   │  GET /api/v1/*        │          │  Incremental cursor    │   │
│   │  GET /api/v1/events   │          │  Parquet (ZSTD) / CSV  │   │
│   │  health/live, ready   │          │  GET /latest/{query}   │   │
│   └───────────┬───────────┘          └───────────┬────────────┘   │
│               │                                  │                │
│   ┌───────────▼──────────────────────────────────▼────────────┐   │
│   │               SPIRE Agent (external)                      │   │
│   │            Workload API Unix socket                       │   │
│   │            X.509-SVID issuance + rotation                 │   │
│   └───────────────────────────────────────────────────────────┘   │
└───────────────────────────────────────────────────────────────────┘
```

The server embeds reference entities (vessels, barges, tows, cargo, facilities,
terminals, and berths) in its binary. Traffic events are generated deterministically
by a seeded discrete-event simulator (`--simulate=true`, the default) or served from
the static embedded events (`--simulate=false`). No database, external data source,
or runtime data mount is required.

## Repository Layout

```
port-simulation/
├── cmd/server/         Server entrypoint
├── cmd/client/         Client entrypoint
├── internal/
│   ├── domain/         Data models and dataset validation
│   ├── server/
│   │   ├── auth/       SPIFFE auth, mTLS, authorization policy
│   │   ├── config/     Server configuration
│   │   ├── data/       Embedded port.json + loader
│   │   ├── handler/    HTTP handlers and tests
│   │   └── sim/        Seeded discrete-event traffic simulator
│   └── client/
│       ├── config/     Client configuration
│       ├── client.go   HTTP transport (SPIFFE or plain) + paginated Query
│       ├── query.go    One-shot query commands
│       ├── collector.go Incremental 6-preset collector + cursor + polls
│       ├── sink.go     Sink interface + Poll record
│       ├── sink_csv.go CSV sink (including events.csv, polls.csv)
│       ├── sink_parquet.go ZSTD Parquet sink with UTC window rotation
│       └── snapshot.go Local snapshot endpoint
├── openapi/            openapi.yaml (canonical API contract)
├── adr/                Architectural decision records
├── docs/               Supporting documentation
├── examples/           API usage examples
├── insomnia/           Importable Insomnia collection
├── docker/             Dockerfiles and Compose
├── spire-setup.md      Optional local SPIRE lab guide
└── Makefile
```

## Prerequisites

- **Go 1.27.5+** (install from https://go.dev/dl/)
- **Docker** (for image builds and Compose)
- **make**

External development tools (installed via `make install-tools`):
- golangci-lint v2.15.0
- vacuum v0.35.4
- govulncheck v1.1.4
- gosec v2.30.0

## Quick Start (SPIFFE-off, loopback only)

> This mode is for local development only. SPIFFE/mTLS is disabled. The server and
> client are restricted to loopback addresses.

```sh
# Terminal 1: start server with live traffic simulation
make run-local-server SIM_SEED=42 SIM_TIME_SCALE=3600

# Terminal 2: run one-shot client queries (pagination followed automatically)
make run-client ARGS="query events"
make run-client ARGS="query arrivals"
make run-client ARGS="get-vessel VSL-001"
make run-client ARGS="filter-cargo commodity=petroleum"

# Terminal 3: run the incremental Parquet collector (stop with Ctrl-C / SIGTERM to flush)
make run-local-collector COLLECT_INTERVAL=5s PARQUET_ROTATE=1m OUTPUT_DIR=collector-output

# Summarize collected Parquet data (requires DuckDB CLI)
make data-summary OUTPUT_DIR=collector-output
```

## Traffic Simulation

By default, the server generates fictional traffic events using a deterministic
discrete-event simulator (`internal/server/sim`) seeded with `math/rand/v2` PCG.
Reference entities (vessels, barges, tows, cargo, facilities, terminals, and berths)
stay static from `port.json`.

- **Behavior**:
  - Commercial vessels arrive at a free berth matching their length and draft
    (cryogenic cargo targets LNG terminals only; other cargo uses non-LNG terminals).
    When no compatible berth is free, they arrive at anchorage, emit `anchor` and
    `delay` (`"Awaiting berth …"`), queue FIFO, and receive `berth_assignment` upon
    berth release. Cargo operations emit per-cargo `unload_start`/`unload_complete`
    and `load_start`/`load_complete` events (with occasional weather `delay` events),
    followed by `departure` and 1.5–5 simulated days at sea.
  - Tows arrive at anchorage, unload and load their barges' cargo, and depart.
  - Offshore service vessels (and towboats not assigned to a tow) arrive at the
    service dock, emit `service`, and depart.
  - Initial arrivals are staggered randomly over the first simulated day.
  - Note: in the embedded `port.json`, no facility has `kind=anchorage` and no
    terminal has `LNG` in its name, so anchorage falls back to the service facility
    (`FAC-003`) and all existing cargo routes to non-LNG commercial berths using only
    existing reference IDs.
- **Reproducibility**: The simulated clock is `sim_start + real_elapsed × time_scale`
  and advances lazily on each request. Because the priority queue is ordered by
  `(occurred_at, seq)`, the generated event history depends **only** on
  `(seed, sim_start)` — never on request timing or polling frequency. IDs are
  sequential (`event-0000001`), timestamps are UTC and non-decreasing, and startup
  logs `seed` (as a string), `sim_start`, and `time_scale`.
- **Memory growth**: Simulated events are appended to an in-memory slice for the
  process lifetime. Memory grows linearly with simulated elapsed time and traffic
  rate; long-running processes with very high `--time-scale` should restart or use
  a moderate scale.

### Simulation Flags and Environment

| Flag | Environment | Default | Description |
|---|---|---|---|
| `--simulate` | `PORT_SIM_ENABLED` | `true` | Enable live simulation (`false` serves static `port.json` events). Flag overrides env. |
| `--seed` | `PORT_SIM_SEED` | random (`crypto/rand`) | `uint64` PRNG seed for reproducible histories |
| `--time-scale` | `PORT_SIM_TIME_SCALE` | `60` | Simulated seconds per real second (`> 0`) |
| `--sim-start` | `PORT_SIM_START` | current minute UTC | Simulation start time (RFC3339 UTC) |

## Collector and Sinks

The collector (`client collect`) polls six presets sequentially, one per tick
(default `30s`, so each preset repeats every **180 seconds**):

1. `arrivals` *(incremental)*
2. `departures` *(incremental)*
3. `events` *(incremental)*
4. `vessels` *(full snapshot)*
5. `cargo` *(full snapshot)*
6. `berths` *(full snapshot)*

- **Pagination**: `Client.Query` fetches `limit=100` pages until `offset >= total`
  (capped at 100,000 items) instead of truncating at the server default of 20.
- **Incremental cursor**: For `arrivals`, `departures`, and `events`, the collector
  tracks an in-memory cursor (newest stored `occurred_at` plus all IDs stored at that
  exact timestamp), requests `from=<cursor>` (inclusive), and de-duplicates by ID.
  The cursor advances **only after** the sink write succeeds.
- **Polls table**: Every poll attempt — including errors and empty incremental polls —
  is recorded in `polls` with `collected_at`, `query_id`, `status` (`ok`/`error`),
  `items` (returned), `new_items` (stored), `duration_ms`, and `error`.
- **Parquet sink (default)**: Buffers rows per query and writes one ZSTD-compressed
  file per query per UTC rotation window to:
  `<dir>/<query>/<query>-<windowStartUTC YYYYMMDDTHHMMSSZ>.parquet`.
  Rotation is checked **before** buffering so every row lands in its arrival window.
  Files are written via a `.tmp` file inside `os.Root`, synced, closed, and atomically
  renamed with `0600` permissions. Failed flushes retain buffered rows for retry.
  **Files appear on disk only when a rotation window rolls over or on graceful
  shutdown (`SIGINT`/`SIGTERM`); a crash loses at most one buffered window.**
- **Typed Parquet schemas**: UTC microsecond `TIMESTAMP` columns, nullable optional
  strings for empty fields, `DOUBLE` measurements, and native string `LIST` columns
  for `cargo_ids` (events) and `handling_requirements` (cargo).
- **CSV sink (`--format csv`)**: Appends `[collected_at_rfc3339, json_item]` rows to
  `<dir>/<query>.csv`, including `events.csv` and `polls.csv` (`0600`, `os.Root`).
- **Snapshot endpoint (`GET /api/v1/latest/{query}`)**: Served by the collector
  process on loopback only (mTLS + reader allowlist when SPIFFE is enabled). Returns
  the latest poll's items — **for incremental presets (`arrivals`, `departures`,
  `events`), that is only the newly stored events from the latest poll**, not the
  full history.

## Make Variables

Empty values fall back to the application defaults.

| Variable | Target | Description |
|---|---|---|
| `SIM_SEED` | `run-local-server` | Optional `uint64` seed (random when empty) |
| `SIM_START` | `run-local-server` | Optional RFC3339 UTC start time |
| `SIM_TIME_SCALE` | `run-local-server` | Simulated seconds per real second |
| `LOCAL_SERVER_URL` | `run-local-collector` | Loopback server URL (default `http://127.0.0.1:8080`) |
| `COLLECT_INTERVAL` | `run-local-collector` | Tick interval between preset polls |
| `OUTPUT_DIR` | `run-local-collector`, `data-summary` | Output directory (default `collector-output`) |
| `OUTPUT_FORMAT` | `run-local-collector` | `parquet` (default) or `csv` |
| `PARQUET_ROTATE` | `run-local-collector` | Parquet rotation window (default `15m`) |

## Build

```sh
make build          # builds both binaries → bin/server, bin/client
make build-server   # server only
make build-client   # client only
```

## Configuration

### Server

| Variable | Flag | Default | Description |
|---|---|---|---|
| `PORT_SERVER_LISTEN` | `--listen` | `127.0.0.1:8443` | Listen address |
| `PORT_SPIFFE_ENABLED` | `--spiffe` | `true` | Enable SPIFFE/mTLS |
| `SPIFFE_ENDPOINT_SOCKET` | — | (required when SPIFFE=true) | Workload API socket |
| `PORT_AUTH_POLICY` | `--policy` | (required when SPIFFE=true) | Auth policy JSON path |
| `PORT_SIM_ENABLED` | `--simulate` | `true` | Enable live traffic simulation |
| `PORT_SIM_SEED` | `--seed` | random (`crypto/rand`) | `uint64` simulation seed |
| `PORT_SIM_TIME_SCALE` | `--time-scale` | `60` | Simulated seconds per real second |
| `PORT_SIM_START` | `--sim-start` | current minute UTC | Simulation start time (RFC3339 UTC) |

### Client

| Variable | Flag | Description |
|---|---|---|
| `PORT_SERVER_URL` | `--server` | Server base URL (required) |
| `PORT_SPIFFE_ENABLED` | `--spiffe` | Enable SPIFFE/mTLS (default: true) |
| `SPIFFE_ENDPOINT_SOCKET` | — | Workload API socket |
| `PORT_SERVER_SPIFFE_ID` | `--server-id` | Expected server SPIFFE ID |
| `PORT_OUTPUT_FORMAT` | `--format` | `parquet` or `csv` (default: `parquet`) |
| `PORT_OUTPUT_DIR` | `--output-dir` | Output directory (fallbacks: `PORT_CSV_DIR`, `PORT_COLLECTOR_OUTPUT_DIR`, default: `collector-output`) |
| `PORT_PARQUET_ROTATE` | `--rotate` | Parquet rotation window (default: `15m`) |
| `PORT_COLLECTOR_INTERVAL` | — | Collection tick interval (default: `30s`) |
| `PORT_SNAPSHOT_LISTEN` | — | Snapshot endpoint listen (default: `127.0.0.1:8081`) |
| `PORT_LOCAL_READER_SPIFFE_IDS` | — | Comma-separated reader SPIFFE IDs |

## API

See [`openapi/openapi.yaml`](openapi/openapi.yaml) for the full contract.

| Endpoint | Description |
|---|---|
| `GET /api/v1/vessels` | List vessels (filter: `kind`, `flag_country`) |
| `GET /api/v1/vessels/{id}` | Get vessel by ID |
| `GET /api/v1/events` | List all traffic events (filter: `kind`, `from`, `to`, `facility_id`, `subject_id`) |
| `GET /api/v1/arrivals` | List arrivals (filter: `facility_id`, `subject_id`, `from`/`since`, `to`/`until`) |
| `GET /api/v1/departures` | List departures (filter: `facility_id`, `subject_id`, `from`/`since`, `to`/`until`) |
| `GET /api/v1/barges` | List barges (filter: `capability`, `tow_id`) |
| `GET /api/v1/barges/{id}` | Get barge by ID |
| `GET /api/v1/tows` | List tows (filter: `towboat_id`, `barge_id`) |
| `GET /api/v1/tows/{id}` | Get tow by ID |
| `GET /api/v1/cargo` | List cargo (filter: `commodity`, `origin`, `destination`, `vessel_id`, `barge_id`) |
| `GET /api/v1/cargo/{id}` | Get cargo by ID |
| `GET /api/v1/facilities` | List facilities (filter: `kind`) |
| `GET /api/v1/facilities/{id}` | Get facility by ID |
| `GET /api/v1/terminals` | List terminals (filter: `facility_id`) |
| `GET /api/v1/terminals/{id}` | Get terminal by ID |
| `GET /api/v1/berths` | List berths (filter: `terminal_id`) |
| `GET /api/v1/berths/{id}` | Get berth by ID |
| `GET /api/v1/health/live` | Liveness (unauthenticated) |
| `GET /api/v1/health/ready` | Readiness (unauthenticated) |

Collections accept `limit` (default 20, max 100) and `offset` pagination.
Errors use `application/problem+json` (RFC 9457).

## Makefile Targets

```sh
make help           # List all targets
make fmt            # Check formatting
make vet            # go vet
make lint           # golangci-lint
make test           # Run tests (no SPIRE required)
make test-race      # Run tests with -race
make openapi-check  # Validate openapi.yaml with Vacuum
make security       # govulncheck + gosec
make check          # All checks + build
make clean          # Remove binaries and collector output
make install-tools  # Install pinned external tools
```

## Docker and Compose

```sh
# Build images (requires Chainguard registry access)
make docker-build-server
make docker-build-client

# Start server via Compose (requires SPIFFE_SOCKET, PORT_AUTH_POLICY_FILE, PORT_SERVER_SPIFFE_ID)
make compose-up

# Run one-shot client
make compose-client ARGS="query arrivals"

# Validate Compose config without starting services
SPIFFE_SOCKET=/tmp/spire-agent.sock \
PORT_AUTH_POLICY_FILE=/path/to/policy.json \
PORT_SERVER_SPIFFE_ID=spiffe://port.example.test/ns/demo/sa/server \
docker compose -f docker/docker-compose.yml config --quiet
```

## SPIFFE/SPIRE

The server and client authenticate using SPIFFE X.509-SVIDs issued by an external
SPIRE deployment. See [`docs/spire-integration.md`](docs/spire-integration.md) for:

- Trust domain and expected SPIFFE IDs
- Workload registration examples
- Authorization policy format
- Credential rotation behavior
- Integration test prerequisites

For a disposable local SPIRE lab, see [`spire-setup.md`](spire-setup.md).
**The main Compose file does not deploy SPIRE.**

## Testing

```sh
make test           # Unit and API tests — no SPIRE required
make test-race      # Same with race detector
```

SPIRE integration tests (Workload API access, real mTLS, SVID rotation) require a
live SPIRE deployment and are not part of `make test`.

## Security Checks

```sh
make security       # govulncheck + gosec
```

## Dataset

The dataset is in [`internal/server/data/port.json`](internal/server/data/port.json).
To update it:

1. Edit `port.json`
2. Run `make build-server` — validation runs at startup
3. Run `make test` — dataset integrity tests also run

All IDs use stable prefixes: `VSL-`, `BGE-`, `TOW-`, `CGO-`, `FAC-`, `TRM-`, `BTH-`, `EVT-`.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| `SPIFFE_ENDPOINT_SOCKET is required` | SPIFFE mode is on; set the env var or use `--spiffe=false` |
| `loopback listen address required` | SPIFFE-off mode does not allow non-loopback; use `--spiffe=true` or change the address |
| `403 Forbidden` on API request | Client SPIFFE ID not in authorization policy |
| `server returned 400` | Invalid query parameter (check enum values) |
| Docker build `403 Forbidden` | Chainguard registry auth issue; check registry credentials |

## Known Issues and Offline Module Notes

- **Pure-Go Parquet dependency**: `github.com/parquet-go/parquet-go v0.32.0` was added
  directly from the local Go module cache using `GOPROXY=off GOSUMDB=off` (keeping
  `CGO_ENABLED=0` static builds). No public proxy was used.
- **DuckDB CLI**: `make data-summary` requires the `duckdb` CLI in `PATH`. If not
  installed, the target prints an error and exits cleanly; you can still inspect
  Parquet files in Go or with any Parquet-capable tool.
- **Tool rebuilds for Go 1.27.5**: The pre-installed `golangci-lint` (`v2.15.0`, built
  with `go1.26.11`) and `govulncheck` (`v1.1.4`, built with `go1.22`) fail to load
  Go 1.27.5's standard library until rebuilt or upgraded with `go1.27.5` in an online
  environment.
- **Docker images**: Container builds are unverified pending Chainguard registry access.
- **SPIRE integration**: Operational SPIRE tests require a live SPIRE deployment.

## Verification State (as of 2026-12-25, Go 1.27.5)

- `go build ./...` — ✅ passes
- `go test ./...` — ✅ passes
- `go test -race ./...` — ✅ passes
- `go vet ./...` — ✅ passes
- `go fix -diff ./...` — ✅ clean
- `gosec -quiet ./...` — ✅ passes (0 issues)
- `golangci-lint` (v2.15.0) — ⚠️ pre-built with Go 1.26.11; fails to type-check Go 1.27.5 stdlib (`math/rand/v2`) until rebuilt/upgraded with Go 1.27.5
- `govulncheck` (v1.1.4) — ⚠️ pre-built with Go 1.22; fails to load Go 1.27.5 packages until rebuilt/upgraded with Go 1.27.5
- OpenAPI validation — run `make openapi-check`
- Docker image builds — not verified (pending Chainguard registry access)
- SPIRE integration — not verified (requires live SPIRE environment)
