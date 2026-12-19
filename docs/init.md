# Installation and environment setup

This page takes a machine with the required toolchain to a built, migrated and
startable installation of gnothective: an AI-assisted incident investigation
service that collects signals from logs, traces, metrics and dependency health,
runs a tool-using investigation loop, verifies claims against evidence, and
routes notifications to the responsible owners.

It covers prerequisites, building both binaries, preparing the environment
file, creating the database schema and trusting a private certificate
authority. For the shortest path to a running instance, continue with the
[quick start](quickstart.md); for the meaning of every setting, see the
[configuration reference](configuration.md).

## Prerequisites

| Component | Requirement | Notes |
|---|---|---|
| Go | 1.26.0 or newer, with the module toolchain (1.26.12) | `go.mod` declares `go 1.26.0` and `toolchain go1.26.12`; `go version` must report at least the module toolchain |
| PostgreSQL | 17 or newer | Runtime database and, through `GNOT_DATABASE_URL`, the default local endpoint |
| Docker | Any current release (optional) | Convenient local PostgreSQL and the integration-test database fixtures |
| Helm 3 and Kubernetes 1.28+ (optional) | Deployment only | The chart lives in `helm/gnothective` |

No external migration tool is required: the SQL migration pairs are embedded
in the binaries.

## Build the binaries

The repository produces two executables:

- `cmd/gnothective` — the API server, the web GUI and the operator
  subcommands.
- `cmd/migrate` — the schema migration tool.

Compile the whole module first to catch broken dependencies, then build the
binaries:

```bash
go build ./...
mkdir -p bin
go build -o bin/gnothective ./cmd/gnothective
go build -o bin/migrate ./cmd/migrate
```

Release builds inject the service version and the build commit through linker
flags; the release pipeline owns that step. A local plain build reports the
development defaults and is fully usable for evaluation.

## Prepare the environment file

All runtime settings come from the **process environment**. The service does
not parse a `.env` file by itself — the file is a convenience for operators
and developers. Start from the annotated template:

```bash
cp .env.example .env
```

Edit the copy, then export it into the current shell before starting the
service:

```bash
set -a
. ./.env
set +a
```

Two values must be non-empty for the service to start:

- `ORBIT_DB_DSN` — the Orbit database connection string.
- `GNOT_LITELLM_KEY` — the API key of the model gateway.

Both variables are marked as secrets in `.env.example`: keep real values out of
version control and out of shell history where possible.

Parsing rules worth knowing before the first start:

- A **missing** variable means "use the built-in default".
- A variable that is **present but empty** is a validation error for most
  settings. This is deliberate: an explicitly cleared value is an operator
  mistake, not a request for a silent fallback.
- Validation collects every error in one pass, so a single restart shows the
  whole list of values to fix. The error message names the variable and never
  the value.

## Create the database schema

The schema is defined by 45 embedded migration pairs, versioned `000001`
through `000045`. The SQL files are compiled into the binaries, so migrations
work without a checkout or an external tool.

The migration DSN is resolved in this order:

1. the `--dsn` flag of the migrate tool,
2. `GNOT_MIGRATION_DATABASE_URL`,
3. `GNOT_DATABASE_URL`.

Apply all migrations and confirm the recorded version:

```bash
export GNOT_DATABASE_URL='postgres://gnothective:gnothective@localhost:5432/gnothective?sslmode=disable'
export GNOT_MIGRATION_DATABASE_URL="$GNOT_DATABASE_URL"
make migrate-up
go run ./cmd/migrate version
```

`make migrate-up` is a thin wrapper around `go run ./cmd/migrate up`. The
migration tool accepts the positional commands `up`, `down`, `version` and
`latest`; see the [usage guide](usage.md) for the full command reference.

Schema changes (DDL) belong on a direct database connection, not through a
transaction pooler. If the migration DSN points at a pooler, the tool refuses
to run until `GNOT_MIGRATE_ALLOW_POOLER=true` is set explicitly after review.

### Startup schema guard

The API server checks the database schema version against the migrations
compiled into the binary before it serves traffic:

- schema **older** than the binary → startup is refused with instructions,
  unless `GNOT_MIGRATE_ON_BOOT=true` lets the service apply the pending
  migrations itself;
- schema **newer** than the binary → startup is refused; deploy the build that
  matches the schema;
- **dirty** migration state (an interrupted migration) → startup is refused;
  inspect it with `go run ./cmd/migrate version` and repair it before retrying.

The guard exists because a running binary against a mismatched schema fails
deep inside request handling, where the failure is easy to miss.

## Trust a private certificate authority

Outbound TLS calls verify certificates against the trust store of the process.
When a deployment must trust an additional certificate authority, point the Go
runtime at a PEM bundle that contains the public roots plus that authority:

```bash
export SSL_CERT_FILE=/etc/ssl/certs/private-bundle.pem
```

`SSL_CERT_DIR` selects a directory of trusted certificates instead. Both
variables are read from the environment at process start; no application
setting duplicates them.

Certificate verification is never disabled by the service. The one encrypted
transport the service configures directly — SMTP — accepts only
`GNOT_SMTP_STARTTLS=auto`, which always verifies the server certificate and
upgrades the connection only when the server advertises STARTTLS.

## Next steps

- [Quick start](quickstart.md) — a five-minute path from a clean checkout to a
  running local instance.
- [Configuration reference](configuration.md) — every environment variable
  with its type, default and secret status.
- [Usage guide](usage.md) — command-line surface, REST and stream interfaces,
  and the web screens.

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
