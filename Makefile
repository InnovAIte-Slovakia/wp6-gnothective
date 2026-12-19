# Makefile — gnothective backend (T-001, issue #2)
#
# Migrations (issue #2) run through cmd/migrate; the SQL pairs are go:embedded in
# internal/store/migrations, so there is no --path flag and no external
# golang-migrate binary (tool versions and DSN live in CI — docs/05 D11).
#
# DSN ladder (cmd/migrate resolves it itself; the Makefile does not interleave):
#   GNOT_MIGRATION_DATABASE_URL  migrations — postgresql-rw (primary; DDL never via pooler)
#   GNOT_DATABASE_URL            runtime — pooler-rw (fallback for local dev)
#
# Idempotency is a golang-migrate property (up to latest = no-op, down to zero =
# no-op) — the T-001 acceptance "make migrate-up/down idempotent".
#
# GO ?= is overridable for CI (image with a different GOROOT); -race stays local
# dev (the apko image has no gcc — documented by the test stage in .gitlab-ci.yml).

GO ?= go
MIGRATE_PKG ?= ./cmd/migrate

.PHONY: migrate-up migrate-down test sbom sbom-check

## migrate-up: aplikuj všetky migrácie (idempotentné — na latest = no-op)
migrate-up:
	$(GO) run $(MIGRATE_PKG) up

## migrate-down: revertuj schému na verziu 0 (idempotentné — na nule = no-op)
migrate-down:
	$(GO) run $(MIGRATE_PKG) down

## test: full race-detector test suite
test:
	$(GO) test -race ./...

## sbom: regenerate docs/sbom.cdx.json and THIRD_PARTY_NOTICES.md.
## Deterministic by design: reads go.mod, the local Go module cache and the
## Dockerfile only, and performs no network access.
sbom:
	$(GO) run ./tools/sbomgen

## sbom-check: fail when the committed supply-chain artefacts are stale.
## Regenerates into a temporary directory and diffs, so CI (or a reviewer) can
## prove the committed SBOM and notices match the module graph.
sbom-check:
	@tmp=$$(mktemp -d) && trap 'rm -rf "$$tmp"' EXIT && \
	  $(GO) run ./tools/sbomgen -outdir "$$tmp" >/dev/null && \
	  diff -u "$$tmp/docs/sbom.cdx.json" docs/sbom.cdx.json && \
	  diff -u "$$tmp/THIRD_PARTY_NOTICES.md" THIRD_PARTY_NOTICES.md && \
	  echo "sbom-check: committed artifacts are current"

# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
