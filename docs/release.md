# Release

Versioning, build identity, container packaging, clean-room acceptance and the
export boundary of this repository.

## Versioning

The project follows semantic versioning. Three artifacts must agree at a
release:

| Artifact | Field |
|---|---|
| Chart metadata | `version` and `appVersion` in `helm/gnothective/Chart.yaml` |
| Image pin | `image.tag` in `helm/gnothective/values.yaml` |
| Binary identity | Linker variables `ServiceVersion`, `ServiceBuildSHA`, `ServiceBuildTime` |

The chart-bump contract keeps them consistent: a release sets `image.tag` to
the released `vX.Y.Z` and `version` / `appVersion` to the same value without the
leading `v`. Never leave `image.tag` empty — an empty tag renders the mutable
`:latest`, which destroys rollback and audit meaning.

## Build identity

Three linker targets in `internal/core/domain` carry the identity of the
running binary:

| Variable | Content | Default when not injected |
|---|---|---|
| `ServiceVersion` | Version reported by `/version`, `/healthz` and the telemetry `service.version` attribute | `1.0.0-dev` |
| `ServiceBuildSHA` | Full commit SHA of the build | `unknown` |
| `ServiceBuildTime` | Build timestamp, RFC 3339 | `unknown` |

The default `unknown` is a measurable state, not a hidden one: a binary that
was never given a build SHA reports exactly that, and the post-deploy check
fails rather than passing silently. `service.version` has no environment
override by design, so the binary version and the identity attribute cannot
drift.

Build the binary with identity injected:

```bash
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w \
    -X github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain.ServiceVersion=v1.0.0 \
    -X github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain.ServiceBuildSHA=$(git rev-parse HEAD) \
    -X github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain.ServiceBuildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -o dist/gnothective ./cmd/gnothective
```

Verify what the binary will report by starting it and reading `GET /version`,
which returns the same `version`, `build_sha` and `build_time` values that
telemetry attaches to every signal. A binary built without linker flags reports
`1.0.0-dev` and `unknown`, and the post-deploy check treats that as a failure —
a build without identity is never accepted silently.

Continuous integration does not inject the released tag. The CI `build` job of
`.gitlab-ci.yml` overrides `ServiceVersion` with `${CI_COMMIT_SHORT_SHA}`, so
`/version`, `/healthz` and the telemetry `service.version` attribute of a
CI-built image name the commit that produced it instead of a semantic version —
release tag pipelines included. The release identity of such an image therefore
comes from `image.tag` and from the chart `version` / `appVersion`, which the
chart-bump contract keeps at the released value; run the identity-injected build
above when a binary must report the semantic version.

## Container image

The image is binary-first: the Dockerfile only copies the prebuilt static
binary onto a distroless base, pinned by digest, and runs as a non-root user.
There is no build step inside the image and no shell in the runtime layer.

```bash
CGO_ENABLED=0 go build -o dist/gnothective ./cmd/gnothective
docker build -t gnothective:v1.0.0 .
```

The base image is a `static-debian13:nonroot` distroless image referenced by
`@sha256` digest, so a rebuild of the same commit resolves the same base. The
copy source is `dist/gnothective`; the container runs as `nonroot:nonroot` with
the binary as its entrypoint. The base ships the time-zone database, which the
notification digest schedule depends on.

## Supply-chain artifacts

Two committed artifacts describe the dependency surface:

- `docs/sbom.cdx.json` — CycloneDX software bill of materials.
- `THIRD_PARTY_NOTICES.md` — license notices.

Both are generated deterministically from `go.mod`, the local module cache and
the Dockerfile, with no network access.

Regenerate after any dependency change:

```bash
make sbom
```

Verify that the committed artifacts are current — the target regenerates into a
temporary directory and diffs, so a stale artifact fails instead of being
silently overwritten:

```bash
make sbom-check
```

The equivalent explicit sequence, when working without make:

```bash
TMP=$(mktemp -d)
go run ./tools/sbomgen -outdir "$TMP"
diff -u "$TMP/docs/sbom.cdx.json" docs/sbom.cdx.json
diff -u "$TMP/THIRD_PARTY_NOTICES.md" THIRD_PARTY_NOTICES.md
rm -rf "$TMP"
```

An empty diff is the acceptance condition. A non-empty diff means the change
touched dependencies (or the generator) without regenerating the artifacts;
regenerate, review the delta, commit it with the change.

## Clean-room acceptance

Acceptance runs from a `git archive` export of the committed tree, not from a
developer working copy. That proves the delivered subset builds and passes its
gates on its own — no untracked file, no stale build output, no local
configuration.

```bash
WORK=$(mktemp -d)
cd "$(git rev-parse --show-toplevel)"
git archive --format=tar HEAD | tar -x -C "$WORK"
cd "$WORK"
go build ./...
go test ./...
go test ./tests/docs/...
go run ./cmd/migrate latest
make sbom-check
CGO_ENABLED=0 go build -o dist/gnothective ./cmd/gnothective
docker build -t gnothective:acceptance .
```

Notes on the procedure:

- `mktemp -d` yields a unique directory per run, so two acceptances never
  collide and nothing from a previous run can mask a missing file.
- `git archive` exports exactly the committed tree; a dirty working copy cannot
  contribute to the result.
- `go test ./tests/docs/...` runs the documentation gates against the exported
  tree. The gate detects that there is no repository metadata and scans the
  exported files instead, which is precisely the surface a customer receives.
- The last two commands build the runtime artifact from the exported tree, so
  the image is proven to build from the export and not only from the
  development checkout.
- The temporary directory stays until you remove it; it is the evidence of the
  run (`rm -rf "$WORK"` after review).

A clean-room acceptance is complete when every command exits 0 and
`docker run --rm gnothective:acceptance post-deploy-check --help` prints the
usage of the verification subcommand.

## Escrow Export Boundary

The export is a filtered subset of the repository: the product, its
documentation, its tests and its build inputs. Everything that exists only to
operate the development environment is excluded.

### Included

| Path | Why it is delivered |
|---|---|
| `cmd/` | Service entrypoints: API server, migration CLI |
| `internal/` | All implementation packages |
| `web/` | Templates and vendored static assets of the web interface |
| `deploy/` | Standalone deployment manifests (retention CronJob) |
| `helm/gnothective/` | Helm chart, values reference, templates |
| `dashboards/` | Grafana dashboard and its README |
| `ci/` | In-repo gates: English UI baseline, invariant ratchet, OpenAPI validation |
| `tools/sbomgen` | Deterministic SBOM and notices generator |
| `tools/goldengen` | Citation golden-set translator: regenerates the synthetic claim-evidence set from the shipped replay corpus |
| `tests/` | Documentation gates and the browser UI suite |
| `testdata/` | Shipped sample corpus and synthetic log fixtures used by the documented commands |
| `docs/` | English documentation set, example report, diagrams, SBOM |
| `go.mod`, `go.sum` | Module graph |
| `Dockerfile`, `.dockerignore`, `Makefile` | Build inputs |
| `.golangci.yml`, `.golangci.advisory.yml` | Lint configuration |
| `.gitleaks.toml` | Secret-scan configuration and allowlist |
| `.env.example` | Environment variable reference |
| `.gitignore` | Ignore rules of the tracked tree, so a receiving checkout keeps the source layout |
| `SECURITY.md` | Security policy — supported versions, vulnerability reporting and scope |
| `README.md`, `CHANGELOG.md`, `LICENSE` | Project entry points and license |
| `RELEASE_NOTES.md` | What the current release contains |
| `THIRD_PARTY_NOTICES.md` | License notices |

### Excluded

| Path | Why it is excluded |
|---|---|
| .gitlab-ci.yml | Continuous-integration definition bound to one runner environment |
| .gitlab/ | Issue and merge-request templates |
| sonar-project.properties | Code-quality service configuration |
| ana/ | Internal implementation analytics, including the legacy design set, the quality records, the UI design artifacts and the runbook under ana/legacy-docs/ |
| tools/claim-audit/ | Internal claim-audit corpus |
| helm/gnothective/values-dev.yaml | Environment overlay for one deployment |
| cliff.toml | Changelog generator configuration |
| ci/approval-gate | Internal approval gate |
| ci/sonar-ratchet | Internal quality ratchet |
| AGENTS.md | Repository governance and working agreements for maintainers |
| TEST_REPORT.md | Internal engineering and QA verification record; its numbers are not reproducible from the delivered tree |

Paths in the excluded table are plain text on purpose: they must not become
links or code spans in the delivered documentation, because their targets do
not exist in the export.

### Producing the export

The export is produced by the `innovaite-escrow-tools` export engine with the
`wp6-gnothective` profile. That profile is the only supported export path: it
owns the boundary above together with the sanitization pass that runs on the
landed tree, so the delivered content cannot drift from the two tables without
the profile changing first.

Run the engine from that repository against the release commit and take the
directory it produces as the export. Do not assemble the export by hand: a
manual copy plus a removal list duplicates the profile, and a removal list that
lags behind the profile ships a path the boundary says is not delivered.

The exclusion is complete once ana/ is removed: every internal document (legacy
design pages, quality records, UI design artifacts and the runbook) lives under
ana/legacy-docs/ and leaves with that single removal.

Then re-run the pipeline-equivalent checks inside the directory the engine
produced:

```bash
go build ./...
go vet ./...
go test ./...
go test ./tests/docs/...
go run ./cmd/migrate latest
make sbom-check
```

If any of these fails, the export is not deliverable: a failure here means the
delivered subset references something that only exists in the development
repository.

### Handover checklist

1. Produce the export directory with the export engine and the wp6-gnothective
   profile (see above).
2. Run the re-check block inside it and archive the output as acceptance
   evidence.
3. Record the commit SHA of the exported tree (`git rev-parse HEAD` before the
   export) in the handover note.
4. Record the SBOM diff result — it must be empty.
5. Deliver the export directory and the acceptance evidence together. The
   evidence is what makes the boundary auditable later.

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
