# gnothective UI test suite (Playwright)

End-to-end UI tests for the web interface (dashboard / problems / details /
config / admin / theme / shortcuts) against a running demo stack. They cover
the functionality verified by a manual click-through on 2026-09-28 and serve as
a regression gate for further interface changes.

## Requirements

- Python 3.9+, `pip install -r requirements.txt` (playwright, pytest,
  pytest-asyncio — without the pytest-playwright plugin, see the comment in
  requirements.txt)
- `playwright install chromium` (one-off)
- a running demo stack: gnothective on `:8081` plus PostgreSQL and Keycloak on
  `:8082` (the complete verified procedure, including the database reset, is
  the "One green environment" section below)

## Configuration (env)

| Variable | Default | Meaning |
|---|---|---|
| `GNOT_UI_BASE` | `http://localhost:8081` | Base URL of the instance under test |
| `GNOT_UI_USER` | `demo` | Identity-provider user (demo realm) |
| `GNOT_UI_PASS` | `demo1234` | Password (local demo provider only) |
| `GNOT_UI_HEADLESS` | `1` | `0` shows a visible browser |

The password default exists only for the local demo identity provider — always
override it through the environment in CI or staging. Never use real
credentials.

## Running

```bash
cd tests/ui
python3 -m pytest -v
python3 -m pytest test_20_dashboard.py -v
```

The session logs in once through the identity-provider UI, caches
`storage_state` in `tmp/` and shares it between tests. Mutating tests (mute
CRUD, maintenance toggle, feedback) are reversible and run sequentially in file
name order (`test_10_` … `test_95_`).

## Scope and conventions

- Tests do not start real LLM investigations. The Investigate click (test_30,
  test_70) requires the worker ENABLED (`GNOT_INVESTIGATE_ENABLED=true`;
  without it the route does not exist at all), but row 1 carries an active
  problem acknowledgement in the seed, so the gate answers 409 muted and no
  run — and no model call — is created.
- Every test is a self-contained page flow. Seed identifiers are deterministic
  UUIDs from `fixtures/m7_seed.sql`, so tests may use them directly (test_64,
  test_69, test_70) and never need to search a list for "the first closed
  investigation".
- The suite requires the M7 seed (`fixtures/m7_seed.sql`, applied by the
  `m7_seed` fixture through `GNOT_TEST_DSN`): at least one P1 problem, 55
  pending review points, and — since seed section 9 — closed investigations as
  well (a PROVEN one with a markdown report and an UNPROVEN one with hypotheses
  and counter-evidence).

## One green environment

Goal: the whole suite green in one documented environment, twice in a row. The
order of the steps is binding — above all the database reset before every full
run.

### 1. Prerequisites

- local PostgreSQL (reference: container `postgres:16-alpine`, host port
  `5433`),
- Keycloak with the demo realm (reference: `quay.io/keycloak/keycloak:26.2`,
  `start-dev --http-port=8082`, `KC_HOSTNAME=http://host.docker.internal:8082`,
  user `demo` / `demo1234`, public client `gnothective-gui` with PKCE),
- the application from this repository — binary and image (the Dockerfile
  copies only `dist/gnothective`, the `.dockerignore` scopes the context):

```bash
CGO_ENABLED=0 go build -o dist/gnothective ./cmd/gnothective
docker build -t gnot-verify:local .
```

The identity provider is NEVER recreated — realm, user and client live in the
container filesystem (no volume). When reusing an existing container, just keep
it running and restart the application with the new image.

### 2. Application environment (worker on, isolation on)

| Variable | Value (container reference) |
|---|---|
| `GNOT_DATABASE_URL` | `postgres://postgres@host.docker.internal:5433/gnothective?sslmode=disable` |
| `GNOT_MIGRATE_ON_BOOT` | `true` |
| `GNOT_INVESTIGATE_ENABLED` | `true` |
| `GNOT_OIDC_ISSUER` | `http://host.docker.internal:8082/realms/demo` |
| `GNOT_OIDC_AUDIENCE` | `gnothective-api` |
| `GNOT_GUI_OIDC_CLIENT` | `gnothective-gui` |
| `GNOT_DEPLOY_ENV` | `local-dev` |

`GNOT_INVESTIGATE_ENABLED=true` is REQUIRED for the suite: the investigation
manager is only built with it, and without the manager the interface route
`POST /problems/{id}/investigate` is not registered at all (404), so test_30
and test_70 would have nothing to verify. The model is still not consumed: the
seeded row 1 carries an active problem acknowledgement, so the investigate gate
answers 409 muted (a 200 error toast for htmx) and no new run is created; the
model gateway is additionally out of reach because its TLS certificate is not
trusted in this environment.

**Isolation is part of the procedure:** no live dependency database, log store
or mail relay. Funnel ingest runs INDEPENDENTLY of the investigation worker and
changes row counts — exactly what caused 12 failures during the audit on
2026-11-18. A scratch PostgreSQL without dependency data ingests nothing.

### 3. Database reset before every run

```bash
docker exec gnot-ui6-pg psql -U postgres -c 'DROP DATABASE IF EXISTS gnothective WITH (FORCE)'
docker exec gnot-ui6-pg psql -U postgres -c 'CREATE DATABASE gnothective'
```

Migrations come either from `GNOT_MIGRATE_ON_BOOT=true` on the application, or
separately:

```bash
GNOT_MIGRATION_DATABASE_URL='postgres://postgres@localhost:5433/gnothective?sslmode=disable' go run ./cmd/migrate up
```

Apply the seed explicitly BEFORE the run — the `m7_seed` fixture is LAZY (it is
applied only by the first test that requests it), so test_10 and test_20 would
otherwise run against an empty database, with no KPI data and no outbox badge:

```bash
psql -h localhost -p 5433 -U postgres -d gnothective -v ON_ERROR_STOP=1 -1 -f tests/ui/fixtures/m7_seed.sql
```

The fixtures re-apply the seed idempotently during the session (deterministic
UUIDs plus `ON CONFLICT DO NOTHING`), so running it twice changes nothing.

### 4. Fresh login state

```bash
rm -f tests/ui/tmp/kc-state.json
```

A `storage_state` cache from a previous run would otherwise skip the
identity-provider login and mask login errors.

### 5. Virtual environment and suite

```bash
cd tests/ui
python3 -m venv tmp/venv
tmp/venv/bin/pip install -r requirements.txt
tmp/venv/bin/python -m playwright install chromium
```

```bash
cd tests/ui
GNOT_UI_BASE=http://localhost:8081 \
GNOT_TEST_DSN='postgres://postgres@localhost:5433/gnothective?sslmode=disable' \
GNOT_UI_USER=demo GNOT_UI_PASS=demo1234 GNOT_UI_HEADLESS=1 \
tmp/venv/bin/python -m pytest -v
```

Repeat steps 3 and 4 before the second run as well: test_30 and test_70 click
Investigate and create a real `new` run — without a reset the second run would
hit anti-redundancy (429) and test_67 would see shifted queue counts.

### 6. File numbering

- numeric prefix collisions are tolerated (pytest does not combine them):
  `test_60_admin.py` and `test_60_tokens_contrast.py`,
  `test_70_interactions.py` and `test_70_citations.py`,
- new test files are numbered from `test_75`; `test_74` is reserved for the wall
  display.

<!-- Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (issue #310: README — nová sekcia „Jeden zelený env" (prerekvizity, app env s worker OFF a izoláciou od živých zdrojov, reset DB pred každým behom, fresh kc-state, venv+suite príkaz, číslovanie od test_75); stale riadky opravené — Python 3.9+ (overený venv 3.9.6), demo-stack odkaz na sekciu, investigate klik pravda (worker ON + seed ack ⇒ 409 muted, žiadny LLM beh) a seed kontrakt vrátane CLOSED investigácií zo sekcie 9; Step C: GNOT_INVESTIGATE_ENABLED=true — route investigate sa bez Managera neregistruje (404), row-1 ack drží test_30/test_70 na gate odpovedi bez založenia behu) -->

<!-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash -->
