# Changelog

All notable changes to this repository are documented in this file.

The format follows [Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/),
and the project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

The release version is anchored to `helm/gnothective/Chart.yaml`: the Helm chart
is the release source of truth, and the root README, this changelog and the
release notes must state the same version.

Scope of this file: it documents the escrow release line, beginning with the
M10 escrow hardening wave. The complete pre-escrow history — the long internal
development record kept before the escrow export, entry by entry, in its
original language — is preserved verbatim in the internal changelog file
ana/changelog-pre-escrow.md, which is part of the development repository and not
of the export.

## [Unreleased]

Escrow hardening continues.

## [1.0.0] - 2026-12-10

First stable release of the escrow export line: the version the export package is
handed over under, with the verification baseline recorded in the test report
measured on the release base.

### Added

- Clean-room acceptance profile: the export is verified from `git archive` in a
  scratch directory with the CI configuration, the deployment overlays and the
  internal tooling excluded, and the same blocking gates applied to the result
  (#356).
- Release bookkeeping guards in the tag pipeline: the changelog job skips an
  already present release section and the chart-bump job treats an already
  bumped chart as a no-op, so a release merge request that carries its own
  version bump stays idempotent on the tag run (#356).

### Changed

- Release version raised to 1.0.0 across the Helm chart version and appVersion,
  the chart image tag, the retention CronJob image, this changelog, the release
  notes, the README and the test report, so every version-bearing artifact
  matches the `v1.0.0` release tag (#356).
- Supply-chain and quality evidence re-sourced from the release-base main
  pipeline: the Apache-2.0 license, the reproducible CycloneDX SBOM and the
  third-party notices, the escrow sanitization scan, the blocking lint, the
  Sonar debt ratchet, the tag gates and statement coverage at or above 90 %
  (#356).

## [0.1.0] - 2026-12-10

First release of the escrow export line. The release packages the service, its
documentation set and the supply-chain artifacts for handover, with every
verification gate blocking.

### Added

- English documentation set: an index with a page and diagram register, and
  twelve pages covering installation, quick start, configuration, usage,
  architecture, reference, operations, observability, security, testing and
  release (#351, #352, #353, #354).
- Five SVG architecture diagrams under `docs/media/` covering the layered
  system architecture, the triage and investigation pipeline, the verdict state
  machine, the Kubernetes observability path and the security and degradation
  lifecycle (#353).
- Documentation consistency gate with twelve rules (link resolution,
  backticked path existence, SVG house style, environment-variable coverage,
  OpenAPI path coverage, CLI surface coverage, pinned diagrams, README index
  coverage, version parity, negative oracles and package register coverage),
  running as a blocking CI job (#351).
- Escrow sanitization gate: a tracked-surface scan for corporate hostnames,
  internal nodes and projects, internal address literals, corporate CA
  identities and colleague user names, with a negative-sensitivity suite for
  every deny category (#351).
- Deterministic SBOM generator producing a CycloneDX 1.6 document and the
  third-party notices from the module graph, plus `make sbom` and
  `make sbom-check` targets and a CI staleness check (#346).
- Apache License 2.0 as the repository license, with a copyright statement
  (#346).
- `.env.example` template documenting every runtime environment variable in
  commented groups (#351).
- Example investigation report in Markdown under `docs/examples/` (#353).
- Synthetic replay corpus and offline `replay-quality` subcommand for quality
  replay without a database, network or model key (#347).

### Changed

- Go module path neutralized for the escrow export; imports, build metadata and
  tooling follow the new module path, and the pinned Go toolchain moved to a
  base image that resolves the current standard-library advisory (#344).
- Helm chart generalized for redistribution: values carry no deployment-specific
  endpoints, the corporate CA is consumed through an existing ConfigMap
  reference, the retention CronJob pins its image, and the dashboards are
  sanitized (#345).
- Test fixtures, corpora and UI assertions sanitized: internal hosts replaced
  with documentation names, fixtures anonymized, and the replay corpus made
  synthetic (#347).
- CI hardened: a Sonar debt and hotspot ratchet with a committed baseline and
  strict mode, SBOM verification in the pipeline, tag gating, and quote-safe
  status lines (#348).
- Coverage gate raised from 80 % to 90 % statement coverage, with real
  contract tests lifting the measured coverage above the threshold and the
  Sonar coverage exclusions aligned with the Go coverage profile (#349).
- Long functions and the adapter file split into cohesive units, a shared
  bounded HTTP body reader extracted, and stale comments refreshed — behavior
  preserving refactoring measured by the unchanged test suite (#350).
- Root README rewritten in English as the entry document of the documentation
  set, and the README index is now the authoritative map of every page, diagram
  and release artifact (#355).



Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
