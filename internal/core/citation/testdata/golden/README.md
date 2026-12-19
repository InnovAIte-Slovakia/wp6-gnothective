# Citation gate — SYNTHETIC golden set (issue #388 / escrow-137-1)

Deterministic, fully **synthetic** golden set of claim ↔ evidence pairs for the
F-403 citation gate (three-step validation: existence → usable basis → quoted
snippet ≥ 0.95 → entity subset, where the entity subset = entities of the
excerpt ∪ the evidence source identity — `evidence_sources`, issue #167/T-923).
The file is **frozen and committed**; tests only read it — no `-update` flag, no
regeneration inside tests (fail-loud on malformed JSON).

This directory is the **export-bound** copy: it ships in the escrow export and
runs on a clean checkout. The internal, real-mined set lives in
`../golden-internal/` (development repository only); the citation test selects
the internal set when that directory exists and falls back to this synthetic
set otherwise (os.Stat fallback, issue #388 dual-track).

Usage: `internal/core/citation/citation_golden_set_test.go`
(`TestGoldenSetCitationGateFPFN`) counts FP/FN and requires
**FP < 0.10 ∧ FN < 0.05** (ana/10 §3, ana/04:198 CR-11 release gate).

## Files

- `citation_golden_set.json` — the single data file: `pairs[]` + `evidence{}` + `evidence_sources{}` + `evidence_tools{}`.

## Format

```json
{
  "_attribution": "…AI marking…",
  "_format": "…",
  "threshold": 0.95,
  "pairs": [
    {
      "id": "GS-001",
      "label": "expect_pass | expect_fail",
      "failure_component": "existence | no_usable_evidence | quoted | entity | number",
      "claim": {
        "text": "…",
        "evidence_ids": ["…"],
        "quoted_evidence": ["…"]
      },
      "source": "[synthetic] …",
      "annotation": "construction rationale"
    }
  ],
  "evidence": { "<evidence_id>": "comparison base" },
  "evidence_sources": { "<evidence_id>": "evidence source query" },
  "evidence_tools": { "<evidence_id>": "canonical tool name" }
}
```

- `failure_component` is mandatory only for `expect_fail` and names the first
  violated gate component in gate order: `evidence_not_found` >
  `no_usable_evidence` > `excerpt_mismatch` > `entity_mismatch` >
  `number_mismatch`.
- `evidence{}` is the in-memory store content **as the gate sees it** — exactly
  what `citation.EvidenceStore.Get` returns (head view). An id **absent** from
  `evidence{}` does not exist in the store (existence FAIL).
- `threshold` is a consistency guard: the test fails when it differs from
  `citation.DefaultThreshold`.

## Composition (frozen, 169 pairs)

| class | pairs |
|---|---|
| expect_pass | 84 |
| expect_fail — quoted | 30 |
| expect_fail — no_usable_evidence | 22 |
| expect_fail — entity | 21 |
| expect_fail — existence | 10 |
| expect_fail — number | 2 |
| **total** | **169** (84 pass / 85 fail) |

Measured by `TestGoldenSetCitationGateFPFN` on this set: **FP=0, FN=0,
component-mismatch=0** (secondary sensitivity curve at 0.90: FP=0/FN=0).

## Provenance and generation

Translated from the escrow-safe replay corpus `testdata/replay_synthetic/`
(issue #347/ESCROW-04) by the committed generator `tools/goldengen`:

```bash
go run ./tools/goldengen -corpus testdata/replay_synthetic \
  -out internal/core/citation/testdata/golden/citation_golden_set.json
```

The generator harvests the neutral service/host/IP/node names already present in
that corpus (`payments-service`, `worker-node-1`, `db-node-1`,
`api.example.com`, RFC 5737 documentation addresses), composes the comparison
bases and pair classes from them, and **self-verifies by running the real
`citation.Gate`** over every pair — a label or `failure_component` mismatch
aborts the run, so a drifted artifact cannot be committed.

All hosts are RFC 2606 example names (`*.example.com`), all IPs are RFC 5737
documentation addresses (`192.0.2.0/24`, `198.51.100.0/24`). No production data,
no real hosts, no real project or namespace names, no internal service inventory
and no internal-mined pair marker is present. The internal, real-mined set
(including its namespace/service inventory coverage) stays in
`../golden-internal/` and never leaves the development repository.

## AI marking

The JSON testdata carries the canonical substring in its `_attribution` field
(repo precedent: `dashboards/APP-GNOTHECTIVE.json`) — JSON has no comments, so
the field is the only possible carrier; the test validates it (fail-loud).

Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
