# testdata/replay_synthetic — escrow-safe replay corpus

Compact, **100% synthetic** replay corpus for `gnothective replay-quality`
(issue #347/ESCROW-04, AK-3). It lets anyone run the deterministic quality
replay right after a clone, without the internal `tools/claim-audit/` corpus
(which is excluded from the escrow export).

## Contents

- `manifest.json` — corpus manifest with SHA-256 + byte size per case file
  (`schema_version: 1`, `semantics_version: absence-not-proof/v1`).
- `arbitration.json` — synthetic blind-arbitration labels (ground truth used by
  M2/M6/M7).
- `corpus/<investigation_id>.json` — 4 synthetic investigations:
  1. PROVEN, single passing claim (plain citation pass).
  2. PROVEN, one survivor + one eliminated rival backed by shared evidence.
  3. UNPROVEN, one passing claim + one intentionally rejected claim
     (exercises the pre-gate claim population / M1a denominator).
  4. UNRESOLVED with no evidence rows (exercises the `no_evidence` category).
- `metrics_baseline.json` — baseline `metrics.json` generated from this corpus
  with the replay-quality code at the time the corpus was added.

The corpus is immutable once published: `LoadCorpus` verifies every file
against the manifest SHA-256 and fails loud on any mismatch.

## Usage

```bash
gnothective replay-quality --corpus testdata/replay_synthetic --baseline testdata/replay_synthetic/metrics_baseline.json
```

The `--corpus` flag overrides the built-in default; the internal CI job
(`quality-replay-delta`) passes its own explicit `--corpus tools/claim-audit/...`
paths, so both workflows stay independent.

## Provenance

All hosts are RFC 2606 example names (`*.example.com`, `*.example.local`), all
IPs are RFC 5737 documentation addresses (`192.0.2.0/24`), and all identifiers
are neutral synthetic values. No production data, real hosts, real people or
real project names are present. Do not add token-shaped literals — the default
gitleaks ruleset runs over the repository.

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
