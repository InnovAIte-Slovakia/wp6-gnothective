# gnothective documentation

This directory holds the documentation for gnothective — an AI-assisted
incident investigation service: it collects signals from logs, traces, metrics
and dependency health, runs a tool-using investigation loop, verifies claims
against evidence, and routes notifications to the responsible owners.

The published documentation set is written in English. This index is the entry
point: it lists the pages of the set, the diagrams that accompany them, and the
house style those diagrams follow.

## Pages

Every page below ships with the repository and is linked from the root
[README](../README.md).

| Page | Purpose |
|---|---|
| `init.md` | Installation and first bootstrap of the service and its datastores |
| `quickstart.md` | Shortest path from a fresh checkout to a running local instance |
| `configuration.md` | Every environment variable, its type, default and secret status (see also [`.env.example`](../.env.example)) |
| `usage.md` | Command-line surface, modes and typical operator workflows |
| `architecture.md` | Component map, layering and request/investigation flows |
| `reference.md` | HTTP API surface, package map and contract notes |
| `operations.md` | Day-two operations: migrations, retention sweeps, maintenance |
| `observability.md` | Logs, metrics, traces and the identity attributes they carry |
| `security.md` | Authentication, authorization, secret handling and data boundaries |
| `testing.md` | Test strategy, suites, exit checks and local execution |
| `release.md` | Versioning, changelog, container image and deployment contract |
| `examples/report-example.md` | Annotated example of a finished investigation report |

## Diagrams

Five SVG diagrams accompany the set in the `media/` directory of this folder
and follow the house style below:

- `media/gnothective-system-architecture.svg` — component map and external dependencies
- `media/gnothective-triage-investigation-pipeline.svg` — triage funnel and investigation pipeline end to end
- `media/gnothective-verdict-state-machine.svg` — verdict automaton and honest downgrade
- `media/gnothective-kubernetes-observability.svg` — Kubernetes deployment and observability path
- `media/gnothective-security-degradation-lifecycle.svg` — security boundary and degradation lifecycle

## SVG style guide

All diagrams follow one six-colour palette. Colour carries meaning: a reader who
learns the legend once can read every diagram in this documentation set.

| Class | Fill | Stroke | Meaning |
|---|---|---|---|
| `.part` | `#dae8fc` | `#6c8ebf` | Participating component of the system |
| `.det` | `#d5e8d4` | `#82b366` | Deterministic step or stored data |
| `.ai` | `#fff2cc` | `#d6b656` | Model-backed step or judgement |
| `.journal` | `#f8cecc` | `#b85450` | Durable record or audit journal |
| `.poly` | `#e1d5e7` | `#9673a6` | External provider or policy boundary |
| `.repo` | `#f5f5f5` | `#666666` | Repository, image or build artifact |

Rules for every SVG in this documentation set:

- Use a four-component numeric `viewBox` (for example, `viewBox="0 0 320 120"`).
- Every diagram has a `<title>` and a `<desc>` describing what the reader sees.
- The root `<svg>` element carries `role="img"` and an accessible label.
- The AI-marking notice is an XML comment, never visible geometry.
- Forbidden: external `<image>` references, `<script>` elements and
  `<foreignObject>` content. Diagrams are self-contained and static.
- Reference the palette through the classes above instead of inline fills, so
  a palette change is a one-line edit.

A minimal conforming diagram:

```xml
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 320 120" role="img" aria-labelledby="t d">
  <title id="t">Example diagram</title>
  <desc id="d">Minimal shape conforming to the house style.</desc>
  <!-- Generated/modified by AI <assistant name>, used model <model id> -->
  <rect class="part" x="16" y="16" width="128" height="48" rx="6"/>
  <rect class="ai" x="176" y="16" width="128" height="48" rx="6"/>
</svg>
```

## Related documents

Repository-level documents:

- [README](../README.md) — project overview and build instructions
- [CHANGELOG](../CHANGELOG.md) — released changes
- [RELEASE_NOTES](../RELEASE_NOTES.md) — what is inside the current release
- [THIRD_PARTY_NOTICES](../THIRD_PARTY_NOTICES.md) — dependency notices
- [`.env.example`](../.env.example) — environment variable template
- [SBOM](sbom.cdx.json) — software bill of materials (CycloneDX)

Examples:

- [Example investigation report](examples/report-example.md)

Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
