# `internal/store` — persistence layer

The package contract for calling layers: `api → core → store`; the store must
not import the transport or core packages. Data model: the entity catalogue
(E-01 … E-17 plus the cluster membership table).

## Database connections (DSN)

| Environment variable | Use | Target | Read by |
|---|---|---|---|
| `GNOT_MIGRATION_DATABASE_URL` | migrations and DDL | primary database endpoint (direct) | `cmd/migrate`, `store.MigrationDSNFromEnv` |
| `GNOT_DATABASE_URL` | runtime (API, ingest, triage) | connection pooler, **session mode** | `store.ConfigFromEnv` → `store.NewPool` |
| `GNOT_DB_MAX_CONNS` | optional pool cap (default 4) | — | `store.ConfigFromEnv` |
| `GNOT_MIGRATE_ALLOW_POOLER` | `true` deliberately allows DDL through the pooler | — | `store.NewMigrator` |
| `GNOT_MIGRATE_ON_BOOT` | `true` lets the boot guard apply missing migrations (default `false` = fail fast) | migration DSN | `store.BootMigrateGuard` |

A DSN value is never part of a log line or of a repository file; the deployment
supplies it as a sealed secret, and only the output of `store.RedactDSN`
(host, port, database name, user — no password) reaches the log.

**Why two DSNs.** DDL through a pooler is forbidden: PgBouncer holds
session-level locks, and a migration would hold a different session. Therefore
`store.NewMigrator` rejects a DSN whose host contains the pooler marker and
demands either the primary DSN or an explicit `GNOT_MIGRATE_ALLOW_POOLER=true`.

**Why session mode.** pgx v5 (prepared statements, type catalogues) is
unrestricted in session mode; transaction mode would require disabling prepared
statements and would break the watermark contract.

**Fallback.** `store.MigrationDSNFromEnv()` falls back to `GNOT_DATABASE_URL`
when `GNOT_MIGRATION_DATABASE_URL` is missing — exclusively for local
development, where no pooler exists. In a cluster both must be set.

## Migrations

`internal/store/migrations/*.sql` is embedded with `go:embed` inside the
package, so the `cmd/migrate` binary needs no files on disk. The version table
has its own name, `gnothective_schema_migrations` (`store.MigrationsTable`) —
the default `schema_migrations` would collide with other applications in the
same cluster. There are 45 migrations, each with an up and a down file.

```bash
make migrate-up          # apply all pending migrations (idempotent)
make migrate-down        # revert to version 0 (idempotent)
go run ./cmd/migrate version   # version + dirty flag + current=true/false
go run ./cmd/migrate latest    # highest version in the embedded FS (no DB)
go run ./cmd/migrate -dsn "${GNOT_MIGRATION_DATABASE_URL}" up
```

Idempotence is a property of golang-migrate versions, not of our logic: `Up()`
on the latest version returns `ErrNoChange`, `Down()` at zero returns
`ErrNoChange` or `ErrNilVersion`, and `store.Migrator` maps both to `nil`. The
dirty state (an unfinished migration) is reported by both paths: the
`MigrateUp`/`MigrateDown` helpers return it as an error, and
`cmd/migrate version` prints `dirty=true` and exits non-zero.

If the database ends up dirty, the tool does not repair it automatically
(`migrate force` is a human intervention): `cmd/migrate version` returns
`dirty=true` and a non-zero exit.

## Repository pattern

`store.NewRepos(db)` mounts the repository set on a single `store.DB`:

| Repos field | Entity | Table |
|---|---|---|
| `Events` | normalized event | `orbit_event` |
| `Problems` | problem instance | `problem_instance` |
| `Clusters` | problem cluster and membership | `problem_cluster`, `problem_cluster_member` |
| `Investigations` | investigation | `investigation` |
| `InvEvents` | investigation event | `investigation_event` |
| `Evidence` | evidence | `evidence` |
| `Hypotheses` | hypothesis | `hypothesis` |
| `Reports` | report | `report` |
| `Feedback` | investigation feedback | `investigation_feedback` |
| `KnownPatterns` | known pattern | `known_pattern` |
| `Acks` | acknowledgement | `acknowledgement` |
| `IngestSources` | ingest source cursor | `ingest_source` |
| `Notifications` | notification rules and deliveries | `notification_rule`, `notification_sent` |
| `Audit` | audit log | `audit_log` |
| `Idempotency` | idempotency key | `idempotency_key` |
| `DeadLetters` | dead letter | `dead_letter` |
| `OrbitEnv` | environment snapshot | `orbit_env_snapshot` |

Additional repository contracts cover evidence status and item-bound excerpts,
retention cleanup, correction memory, investigation memory, review queue items
and the quality-arbitration run. They are separate interfaces over the same
pool, because each caller relies on a narrower contract.

`store.DB` is the triple `Exec` / `Query` / `QueryRow` satisfied by both
`*pgxpool.Pool` and `pgx.Tx`. Repositories may therefore be called inside a
transaction — required by the watermark contract, which advances the cursor and
inserts events in the same transaction; otherwise an ingest replay would
falsely inflate recurrence:

```go
tx, err := pool.Begin(ctx)
if err != nil {
	return err
}
defer func() { _ = tx.Rollback(ctx) }()

repos := store.NewRepos(tx)
err = repos.IngestSources.AdvanceWatermark(ctx, name, wm, polledAt)
if err != nil {
	return err
}
if err := tx.Commit(ctx); err != nil {
	return err
}
```

Contracts that callers rely on:

- **not found** — always `store.ErrNotFound` (`errors.Is`), never
  `pgx.ErrNoRows`; `Update` and `Delete` on a missing row return `ErrNotFound`
  as well.
- **deduplication** — `Events.Create` and `Idempotency.Claim` return
  `(false, nil)` on a collision (`ON CONFLICT DO NOTHING`) rather than an error;
  `Clusters.AddMember` is idempotent and returns nothing.
- **append-only** — `Events`, `InvEvents` and `Audit` deliberately have no
  `Update`; `Audit` has no `Delete` either (audit-trail retention).
- **watermark** — `IngestSources.AdvanceWatermark` moves the cursor forward
  only; a decrease returns `ErrNotFound`.
- **activation gate** — `KnownPatterns.Activate` is the only path to fast-path
  eligibility and requires the identity of an editor; the schema enforces
  `activated ⇒ confirmed_by NOT NULL`.
- **lifecycle** — `Problems.UpdateState` changes only `state` and validates the
  domain `active|stale|muted|resolved` before the SQL statement (an invalid
  string is a caller error, not `ErrNotFound`); `Problems.Update` overwrites
  `last_change` only with a non-zero value (COALESCE — a zero `time.Time` would
  write year 1 and rejuvenate the staleness anchor); `Problems.Create` without
  an anchor sets `last_change = first_seen`; `ListLifecycleSweepCandidates` only
  selects candidates — the state change itself is composed by the caller
  (`triage.NextState` plus `UpdateState`), and the package runs no background
  sweep.

## Types and mapping

The schema follows the entity catalogue; the convention is written in the
header of the first migration:

- `id uuid` primary key without a database default — UUIDv7 is generated by the
  application (`store.NewID`), so migrations also run on PostgreSQL versions
  without `gen_random_uuid()` or `uuidv7()`.
- times are `timestamptz`, carried as RFC 3339 UTC on the wire; nullable times
  are `pgtype.Timestamptz` (`Valid=false` means SQL NULL — a zero `time.Time`
  would insert year 1).
- enumerations are `text` plus `CHECK` with the documented values; a PostgreSQL
  `ENUM` would take a DDL lock on a distributed relation to add a value.
- document fields are `jsonb NOT NULL DEFAULT '{}'` (arrays `'[]'`), `[]byte` in
  Go — the store never decodes the content; marshalling is the core's job.
- PostgreSQL keywords (`text`, `json`, `match`, `key`, `type`) are
  double-quoted in the DDL and in every query.

## Tests

`go test -race ./internal/store/...` starts one testcontainers
`postgres:17.10-alpine` instance (the image can be overridden with
`GNOT_TEST_POSTGRES_IMAGE`) with two databases: `gnothective_test` (the migrated
schema for CRUD round-trips) and `gnothective_mig_test` (up → down → up, because
`down` destroys the schema). Every CRUD test runs in its own transaction with a
rollback. Without Docker the database tests call `t.Skip` with a reason on
stderr instead of failing.

```bash
go test -race -count=1 ./internal/store/...
GNOT_TEST_POSTGRES_IMAGE=postgres:17.10-alpine go test -race ./internal/store/...
```





Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
