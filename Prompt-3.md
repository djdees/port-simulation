# Project Prompt 3: Seeded Traffic Simulation and Parquet Collector Sink

Read the project's existing brief (`Prompt.md` / `Prompt-2.md`), README, ADRs, and code first.
This document is an approved scope change. Where it conflicts with earlier briefs, it wins.
In particular, it reverses "avoid random generation" and "no random generator" for traffic
events only. All security boundaries (SPIFFE defaults, loopback-only dev mode, authorization)
stay unchanged. Do not stage or commit.

## 1. Problem

The server embeds a static dataset, so every collector poll returns identical rows. The
collected CSVs only show collector timing and waste space. Make the data change over time while
staying reproducible, and store it compactly.

## 2. Server: seeded live traffic simulation

- Keep vessels, barges, tows, cargo, facilities, terminals, and berths as embedded reference
  data. Randomize traffic events only.
- Add an `internal/server/sim` package: a discrete-event simulator (priority queue ordered by
  simulated time, then insertion sequence) seeded via `math/rand/v2` PCG. Mark it with a gosec
  `#nosec G404 -- <justification>` comment, since the Makefile requires justified suppressions.
- Simulated clock = sim start + real elapsed × time scale. Advance lazily: when events are
  requested, process every queued action due by the current simulated time. The event history
  must depend only on (seed, sim start), never on request timing or frequency. Events are
  appended in non-decreasing `occurred_at` order; IDs are sequential (`event-0000001`).
- Behavior, using only existing reference IDs and the existing event kinds:
  - Commercial vessels: arrive at a free berth they fit (length and draft). Cryogenic cargo
    goes to LNG terminals only, all other cargo to non-LNG terminals. If no compatible berth is
    free, emit an arrival at the anchorage plus a `delay` ("Awaiting berth …"), queue for a
    berth, and emit `berth_assignment` once the berth is released. Then `unloading` and
    `loading` (one event per cargo record), each sometimes extended by a weather `delay`, then
    `departure`, then 1.5–5 simulated days at sea before returning.
  - Tows: arrive at the anchorage, unload and load their barges' cargo, depart.
  - Offshore service vessels and any towboats not in a tow: arrive at the service dock,
    `servicing`, depart.
  - Initial arrivals are staggered randomly over the first simulated day.
- Server flags, each with an environment variable:

| Flag | Environment | Default | Notes |
| --- | --- | --- | --- |
| `--simulate` | `PORT_SIM_ENABLED` | `true` | Same precedence rules as `--spiffe`. `false` serves the static embedded events. |
| `--seed` | `PORT_SIM_SEED` | random | `uint64`; generate with `crypto/rand` when unset. |
| `--time-scale` | `PORT_SIM_TIME_SCALE` | `60` | Simulated seconds per real second. |
| `--sim-start` | `PORT_SIM_START` | current minute | RFC3339, UTC. |

At startup, log seed (as a string), sim start, and time scale.

- The HTTP handler takes an event-source function (static or simulator) instead of reading
  `dataset.Events` directly. Keep the existing constructor working for tests.
- Add `GET /api/v1/events`: all kinds, with filters `kind` (400 on an unknown kind), `from`,
  `to`, `facility_id`, `subject_id`. Same pagination and ordering as arrivals/departures.

## 3. Client: pagination, incremental collection, sinks

- `Query` must follow pagination (`limit=100`, offset loop until total; cap total items). The
  current code silently truncates at the default page size of 20.
- Presets in order: `arrivals`, `departures`, `events`, `vessels`, `cargo`, `berths`. Mark
  `arrivals`, `departures`, and `events` as incremental. For those, keep an in-memory cursor
  (newest stored `occurred_at` plus the IDs stored at that exact time) and request
  `from=<cursor>`. `from` is inclusive, so de-duplicate by ID. Advance the cursor only after a
  successful write. Reference presets remain full snapshots.
- Record every poll in a `polls` table, including errors and empty incremental polls:
  `collected_at`, `query_id`, `status` (`ok`/`error`), `items` (returned), `new_items` (stored),
  `duration_ms`, `error`.
- Introduce `Sink { Write(Snapshot); WritePoll(Poll); Close() }` with two implementations:
  - CSV: the existing append behavior plus `events.csv` and `polls.csv`.
  - Parquet (default): buffer rows per query and write one ZSTD-compressed file per query per
    rotation window to `<dir>/<query>/<query>-<windowStartUTC YYYYMMDDTHHMMSSZ>.parquet`.
    - Check rotation before buffering, so a row lands in the window it arrived in.
    - Flush on `Close`, which is called on SIGINT/SIGTERM after the collector loop stops.
    - Write via a `.tmp` name, then rename; 0600 file permissions; use `os.Root`.
    - If a flush fails, keep the rows to retry.
    - Typed schemas: UTC microsecond `TIMESTAMP` columns, optional (NULL) strings for empty
      optional fields, `DOUBLE` for measurements, and a native string `LIST` for cargo
      `handling_requirements`.
- Client flags: `--format` / `PORT_OUTPUT_FORMAT` (`parquet`|`csv`, default `parquet`);
  `--output-dir` / `PORT_OUTPUT_DIR` (still accept `PORT_CSV_DIR` as a fallback);
  `--rotate` / `PORT_PARQUET_ROTATE` (default `15m`).
- `/api/v1/latest/{query}` now returns the latest poll's items. For incremental presets, that
  is only the newly stored events; document this.

## 4. Dependency

Use a pure-Go Parquet library so builds stay `CGO_ENABLED=0` (for example
`github.com/xitongsys/parquet-go`, or `github.com/parquet-go/parquet-go`). If the corporate Go
proxy is unavailable, check the local module cache and use `GOPROXY=off`. Do not switch to a
public proxy without approval. Run `govulncheck` and report any transitive vulnerabilities that
cannot be patched offline instead of hiding them.

## 5. Makefile and documentation

- Makefile targets:
  - `run-local-server`: SPIFFE disabled; variables `SIM_SEED`, `SIM_START`, `SIM_TIME_SCALE`.
  - `run-local-collector`: SPIFFE disabled; variables `LOCAL_SERVER_URL`, `COLLECT_INTERVAL`,
    `OUTPUT_DIR`, `OUTPUT_FORMAT`, `PARQUET_ROTATE`.
  - `data-summary`: DuckDB CLI; per-query poll/error counts and event counts by kind. Print a
    clear message if no Parquet files exist yet.
  - Empty variables must fall back to application defaults.
- README:
  - Architecture diagram and a Traffic Simulation section (behavior, flags table,
    reproducibility, memory growth).
  - Collector section: six presets at 180 seconds each, incremental cursor, polls table,
    Parquet layout and rotation. State that files appear only at rotation or graceful shutdown,
    and that a crash loses at most one window.
  - Local quick start and a Make variables table.
  - Known issues and offline-module notes.
- Update OpenAPI (the `/api/v1/events` path; `events` added to the snapshot/latest `query_id`
  enums; the dataset description), the Insomnia export, and `examples/examples.md` (with sample
  DuckDB queries). Add an ADR for the simulation and Parquet decision and mark the
  embedded-dataset ADR as amended.

## 6. Verification (report actual results)

- Tests:
  - Same seed gives an identical history whether read once or in many steps; different seeds
    give different histories.
  - Generated events pass the existing dataset cross-reference validation, have non-decreasing
    times, and cover all seven kinds over 60 simulated days.
  - A berth is never double-occupied.
  - The events endpoint: kind filter, `from`, a live source that changes between requests, and
    400 on a bad kind.
  - Client pagination; cursor de-duplication at an inclusive boundary.
  - Parquet rotation, flush on close, file names, permissions, and round-trip contents.
- Run `make fmt-check vet lint test test-race openapi-check security build`.
- Smoke test: SPIFFE-disabled server (fixed seed, high time scale) plus collector with a short
  rotation, stopped with SIGTERM. Confirm with DuckDB that every query has files, there are no
  duplicate event IDs, the polls table is complete, column types are correct, and no `.tmp`
  files remain.
