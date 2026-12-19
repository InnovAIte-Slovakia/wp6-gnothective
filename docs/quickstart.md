# Quick start: five minutes to a running instance

This page is the shortest reproducible path from a clean checkout to a running
local gnothective instance. It assumes the toolchain from the
[installation page](init.md): Go 1.26.0 or newer and either a local PostgreSQL
17 server or Docker to run one.

The result is an API server on port 8080 with working health endpoints, a
browsable API reference, and a successful offline quality replay.

## 1. Start PostgreSQL

Run a disposable local database in Docker:

```bash
docker run --name gnothective-postgres --rm \
  -e POSTGRES_USER=gnothective \
  -e POSTGRES_PASSWORD=gnothective \
  -e POSTGRES_DB=gnothective \
  -p 5432:5432 \
  -d postgres:17
```

Wait until the server accepts connections:

```bash
until docker exec gnothective-postgres pg_isready -U gnothective; do sleep 1; done
```

If a PostgreSQL 17 server already runs locally, skip both commands and reuse
its connection string below.

## 2. Create the schema

Export the database connection strings and apply the embedded migrations:

```bash
cd gnothective
export GNOT_DATABASE_URL='postgres://gnothective:gnothective@localhost:5432/gnothective?sslmode=disable'
export GNOT_MIGRATION_DATABASE_URL="$GNOT_DATABASE_URL"
make migrate-up
```

`make migrate-up` runs `go run ./cmd/migrate up` and applies all 45 embedded
migration pairs. The command is idempotent: running it again on an up-to-date
schema is a no-op.

## 3. Export the minimal environment

Two secrets must be non-empty before the server starts. The database DSN also
serves as the Orbit data-source DSN for this local run — Orbit ingestion will
simply find no Orbit events in this database.

```bash
export ORBIT_DB_DSN="$GNOT_DATABASE_URL"
export GNOT_LITELLM_KEY='local-development-placeholder'
```

Everything else has a built-in default; the full list is in the
[configuration reference](configuration.md). The service reads the process
environment only — it does not parse a `.env` file on its own.

## 4. Start the server

```bash
go run ./cmd/gnothective
```

The process logs JSON lines to standard output and serves on port 8080. Leave
it running in this terminal and use a second terminal for the next steps.

## 5. Check health and readiness

Liveness always answers 200 while the process is up; readiness stays 200 only
while the database dependency is healthy:

```bash
curl -sS -o /dev/null -w 'healthz: %{http_code}\n' http://localhost:8080/healthz
curl -sS -o /dev/null -w 'readyz:  %{http_code}\n' http://localhost:8080/readyz
```

Both should print `200`.

## 6. Open the API reference

The service serves an interactive Swagger UI and the raw OpenAPI document:

- `http://localhost:8080/docs` — interactive API reference.
- `http://localhost:8080/openapi.json` — the OpenAPI document.

Both are available without authentication, so they work before an identity
provider is configured.

## 7. Call the API

The API is authenticated by default: bearer tokens issued by the configured
OpenID Connect provider are enforced on every `/api/v1` route. Without a
token, a protected route answers `401` — that is the expected fail-closed
answer, not a broken installation:

```bash
curl -sS -o /dev/null -w 'problems: %{http_code}\n' http://localhost:8080/api/v1/problems
```

To read data, present an access token issued by your identity provider for the
`gnothective-api` audience:

```bash
export GNOT_API_TOKEN='paste-your-access-token-here'
curl -sS -H "Authorization: Bearer ${GNOT_API_TOKEN}" http://localhost:8080/api/v1/problems
```

The problem list uses signed-cursor pagination: follow the `next_cursor` value
from one response as the `cursor` query parameter of the next request. The
[usage guide](usage.md) documents pagination, conditional requests and the
investigation event stream.

The web GUI follows the same authentication: open `http://localhost:8080/` and
sign in through the configured provider.

## 8. Run the offline quality replay

The replay subcommand needs no database, no network and no model key. It
replays the frozen synthetic corpus and prints the quality metrics table:

```bash
unset GNOT_DATABASE_URL
go run ./cmd/gnothective replay-quality --corpus testdata/replay_synthetic
```

Unsetting the database URL keeps the run fully offline; when the variable is
set, the subcommand additionally hydrates recorded arbitration results from the
database. The corpus under `testdata/replay_synthetic` ships with the
repository, so the command works on a fresh checkout.

## Troubleshooting

| Symptom | Likely cause | Fix |
|---|---|---|
| Startup logs `config: ... is required but is not set` | `ORBIT_DB_DSN` or `GNOT_LITELLM_KEY` is missing | Export both values, then start again |
| Startup logs `schema version ... < binary requires ...` | Migrations were not applied | Run `make migrate-up` and start again |
| `readyz` returns 503 | The database dependency is down | Check the PostgreSQL container and `GNOT_DATABASE_URL` |
| `/api/v1/...` returns `401` | No bearer token was presented | Send `Authorization: Bearer` with a valid access token |
| Port 8080 is already in use | Another process holds the port | Stop it, or run the server in a different network namespace |

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
