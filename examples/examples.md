# API Examples

All examples use the fictional New Orleans Port Information Service dataset.
In SPIFFE-off development mode, replace `https://localhost:8443` with
`http://localhost:8080`.

## Health

```sh
# Liveness
curl http://localhost:8080/api/v1/health/live

# Readiness
curl http://localhost:8080/api/v1/health/ready
```

## Vessels

```sh
# List all vessels
curl http://localhost:8080/api/v1/vessels

# Filter by kind
curl "http://localhost:8080/api/v1/vessels?kind=tanker"

# Filter by flag country
curl "http://localhost:8080/api/v1/vessels?flag_country=US"

# Pagination
curl "http://localhost:8080/api/v1/vessels?limit=2&offset=0"

# Get vessel by ID
curl http://localhost:8080/api/v1/vessels/VSL-001
```

## Events, Arrivals, and Departures

```sh
# List all traffic events
curl http://localhost:8080/api/v1/events

# Filter events by kind and subject
curl "http://localhost:8080/api/v1/events?kind=berth_assignment&subject_id=VSL-001"

# Filter events with inclusive RFC3339 bounds
curl "http://localhost:8080/api/v1/events?from=2026-12-25T00:00:00Z&to=2026-12-26T00:00:00Z"

# List arrivals
curl http://localhost:8080/api/v1/arrivals

# Arrivals at a specific facility
curl "http://localhost:8080/api/v1/arrivals?facility_id=FAC-001"

# Arrivals in a time range (from/to; since/until remain as aliases)
curl "http://localhost:8080/api/v1/arrivals?from=2026-10-20T00:00:00Z&to=2026-10-21T23:59:59Z"

# List departures
curl http://localhost:8080/api/v1/departures
```

## Barges

```sh
# List all barges
curl http://localhost:8080/api/v1/barges

# Filter by capability
curl "http://localhost:8080/api/v1/barges?capability=dry_bulk"

# Barges in a tow
curl "http://localhost:8080/api/v1/barges?tow_id=TOW-001"

# Get barge by ID
curl http://localhost:8080/api/v1/barges/BGE-001
```

## Tows

```sh
# List tows
curl http://localhost:8080/api/v1/tows

# Filter by towboat
curl "http://localhost:8080/api/v1/tows?towboat_id=VSL-005"

# Get tow by ID
curl http://localhost:8080/api/v1/tows/TOW-001
```

## Cargo

```sh
# List all cargo
curl http://localhost:8080/api/v1/cargo

# Filter by commodity
curl "http://localhost:8080/api/v1/cargo?commodity=petroleum"

# Filter by vessel
curl "http://localhost:8080/api/v1/cargo?vessel_id=VSL-001"

# Filter by barge
curl "http://localhost:8080/api/v1/cargo?barge_id=BGE-001"

# Get cargo by ID
curl http://localhost:8080/api/v1/cargo/CGO-001
```

## Facilities, Terminals, Berths

```sh
# List facilities
curl http://localhost:8080/api/v1/facilities

# List commercial facilities
curl "http://localhost:8080/api/v1/facilities?kind=commercial"

# Get facility by ID
curl http://localhost:8080/api/v1/facilities/FAC-001

# Terminals in a facility
curl "http://localhost:8080/api/v1/terminals?facility_id=FAC-001"

# Get terminal by ID
curl http://localhost:8080/api/v1/terminals/TRM-001

# Berths in a terminal
curl "http://localhost:8080/api/v1/berths?terminal_id=TRM-001"

# Get berth by ID
curl http://localhost:8080/api/v1/berths/BTH-001
```

## Client CLI

```sh
# SPIFFE-off mode (development only)
export PORT_SPIFFE_ENABLED=false
export PORT_SERVER_URL=http://localhost:8080

# One-shot queries (follow pagination automatically)
./bin/client query arrivals
./bin/client query departures
./bin/client query events
./bin/client query vessels
./bin/client get-vessel VSL-001
./bin/client filter-cargo commodity=petroleum

# Start the periodic collector (default: ZSTD Parquet, 15m rotation)
./bin/client collect --format parquet --output-dir collector-output --rotate 15m

# Or write CSV instead (includes events.csv and polls.csv)
./bin/client collect --format csv --output-dir collector-output

# Check a snapshot (while collector is running)
# For arrivals/departures/events, items contains only newly stored events from the latest poll.
curl http://127.0.0.1:8081/api/v1/latest/arrivals
curl http://127.0.0.1:8081/api/v1/latest/events
```

## DuckDB Queries Over Collected Parquet Files

```sql
-- Per-query poll and error counts
SELECT query_id,
       COUNT(*) AS polls,
       SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) AS errors,
       SUM(items) AS returned_items,
       SUM(new_items) AS stored_new_items
FROM read_parquet('collector-output/polls/*.parquet')
GROUP BY query_id
ORDER BY query_id;

-- Event counts by kind
SELECT event_type, COUNT(*) AS count
FROM read_parquet('collector-output/events/*.parquet')
GROUP BY event_type
ORDER BY event_type;

-- Check for duplicate event IDs
SELECT id, COUNT(*) AS n
FROM read_parquet('collector-output/events/*.parquet')
GROUP BY id
HAVING n > 1;

-- Inspect Parquet schema and UTC microsecond timestamp types
DESCRIBE SELECT * FROM read_parquet('collector-output/events/*.parquet');
```

## Error Cases

```sh
# Not found
curl http://localhost:8080/api/v1/vessels/VSL-999
# → 404 application/problem+json

# Invalid filter value
curl "http://localhost:8080/api/v1/vessels?kind=zeppelin"
# → 400 application/problem+json

# Invalid pagination
curl "http://localhost:8080/api/v1/vessels?limit=-1"
# → 400 application/problem+json
```
