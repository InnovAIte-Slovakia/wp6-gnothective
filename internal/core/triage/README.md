# `internal/core/triage` — deterministic L1–L5 triage pipeline (no model calls)

This package is the core layer: pure functions over `domain` types, no I/O and
no model calls. The only exceptions to "no I/O" are `supervisor.go` and
`flowack.go`: ticker loops that touch the outside world (problem store, alert
delivery, acknowledgement persistence, event aggregation) exclusively through
seams. The `store` and `telemetry` packages are never imported here; adapters
are wired by the composition root in `cmd/gnothective`.

## Files and layers

| File | Layer | Contract |
| --- | --- | --- |
| `l1.go` | L1 | Routing by `FlowType` (test to blacklist, condition to state tracker, LLM/other to full triage) |
| `statetracker.go` | state tracker (passive) | On/off inventory of condition flows: per-flow state, `last_seen`, counters, trend from the environment summary. Thread-safe (RWMutex: ingest writes, HTTP reads). **Creates no problem instance, investigation or notification** — anomaly transitions are a future extension |
| `flowack.go` | flow acknowledgement | Mute of noisy flows: `ACTIVE ↔ ACKNOWLEDGED_NOISE` per flow, 24-hour revalidation plus a config-hash hook, automatic re-arm, persistence through the `AckStore` seam |
| `fingerprint.go` | L2 | Anchor extraction and `FingerprintFinding` = hex(sha256)[:16], `FingerprintVersion = 5` (canonical hash/anchor definition) |
| `correlation.go` | L3 | Typed adjacency correlation, 30-minute window, merge-only, over-merge guard |
| `lifecycle.go` | lifecycle | Time-driven problem states: `NextState` (active to stale after 72 h, stale to resolved after 7 days), `StalenessPenalty` (shared with L4), `OnRecurrence` (reopen keeps `first_seen` and increments recurrence) |
| `capacity.go` | L5 (pure) | Capacity mathematics: `EWMARate` (tau = 1 h, exact `1-exp(-dt/tau)`), `ThroughputPerHour` = slider divided by average investigation length, `CapacityTracker` (EWMA plus 30-minute sustain), `CapacityAlertGate` (re-alert only on 30 % deeper queue and at least 30 minutes later), `CatchUpETA`, `DepthGauge` (atomic gauge) |
| `supervisor.go` | L5 (loop) | `RunCapacitySupervisor` — ticker loop over the `QueueView`, `ConcurrencySlider` and `CapacityNotifier` seams; administrative alert with queue depth, ETA, the three oldest items and the slider. Reads the queue, never modifies it (nothing is deleted; a backlog is drained) |

## Passive state tracker

`statetracker.go` is the target of the `L1StateTrack` channel: a passive
inventory of condition flows, exposed through `GET /api/v1/flows`. Channel
decisions stay in `l1.go`; the tracker only knows that an event belongs to the
inventory.

| Quantity | Contract |
| --- | --- |
| ON | the flow contributed within the quiet threshold |
| OFF | an explicit silence verdict (`Silence` or an environment-summary `SILENT`) newer than the last event, or silence at or beyond the threshold (boundaries inclusive) |
| quiet threshold | one ingest tick is 5 minutes; condition flows have a one-minute cadence, so a whole tick without an event is source silence rather than data lag |
| derivation | **lazy, at read time** — no ticker flips flags |
| trend | `[]json.RawMessage` kept **verbatim**; elements have an unknown shape and are never decoded; the snapshot is overwritten by the next sync, and the memory cap keeps the newest points |
| `category` field | source family (prometheus, loki, tempo) from the event source; the `category` filter reads it |
| `muted` | always `false` in the state tracker — the inventory knows nothing about mutes; the effective value is merged by the API layer from the flow acknowledgement state |

**What the state tracker does not do:** it creates no problem instance, starts
no investigation and sends no notification, and it emits no transition events
(recovery, long-term down). Those transitions belong to the anomaly channel and
are deliberately out of scope, because most daily volume flows through this
channel and a transition would change the funnel and the data model.

**Read contract `domain.FlowRecord`:** the snapshot returns a deep copy
(including the trend slice and its bytes), so the HTTP goroutine serializes a
private slice; a shared backing array would be a data race (the same reasoning
as `DepthGauge`).

## Flow acknowledgement — mute of noisy flows

`flowack.go` is a per-flow state machine:

```text
ACTIVE --acknowledge--> ACKNOWLEDGED_NOISE --re-arm--> ACTIVE (re-armed)
                         (operator via API,          ^
                          or after revalidation)     | 24 h revalidation, or
                                                     | flow config-hash change
                                                     +- when the new signature
                                                        share reaches threshold
```

The difference from the L1 blacklist: **mute loses nothing** — events of a muted
flow are still counted, fingerprinted and stored (the event write runs before
L1 routing), only problem instances, investigations and notifications are not
created. The pattern is "resolved until regression" applied at flow level rather
than event level.

| Quantity | Contract |
| --- | --- |
| mute (`ACKNOWLEDGED_NOISE`) | `Muted(flow)` is a funnel hot-path answer; expiry is evaluated **lazily at read time** (no reaper) |
| losslessness evidence | `Observe` returns "I was muted" and increments `gnothective_flow_ack_events_total{flow}` through the `AckEventCounter` seam |
| revalidation period | 24 h default, immediate on a config-hash change; `RunFlowAck` has an immediate first tick |
| mute retention | at least 95 % of the window's events on acknowledged signatures → `recheck_ok` |
| automatic re-arm | a new signature at or above 5 % of events **or** any new signature with severity at least high → `new_signature_share` / `new_signature_severity` |
| 95/5 boundary | the only place where rules overlap (both are counted additively); the decision favours **re-arm**: a wrong re-arm is cheap (events keep counting, the flow just opens), a false mute loses signal |
| severity | compared through `domain.Severity.Weight()`, never as text — `max()` or lexicographic comparison would rank `low` above `high` |
| revalidation window | from `last_recheck` (the first window starts at `created_at`); no sampling, because events are already fingerprinted |
| TTL | default 24 h, maximum 168 h (enforced by the server); `<= 0` is an error, never a silent default |
| signature baseline | **not persisted**: a query over the flow's fingerprints before the acknowledgement time (the event store is append-only with 30-day retention). After 30 days an old signature drops out of the baseline, so its return looks new and triggers re-arm; the error direction is fail-safe (it opens a mute, never closes a signal) |
| bootstrap | a mute without history cannot have a "new" signature in the threshold sense, so the first window establishes the baseline and keeps the mute (`baseline_bootstrap`); severity at least high still re-arms |
| persistence | acknowledgement row of kind `flow` through the `AckStore` seam: acknowledge is an insert, mute is the presence of an unexpired row, re-arm is a delete. The row has no `created_at`, so it is derived as `expires_at` minus `ttl_hours` |
| process restart | `Restore` runs before the funnel starts reading `Muted()`; `last_recheck` is process-local, so the first revalidation after a restart is immediate (fail-safe: it checks earlier, not later) |
| notification | only **automatic** re-arm (the `AckNotifier` seam); a manual re-arm is not announced — notifying an operator about their own action would be noise |

**Seams** (adapters are wired by the composition root): `AckStore`
(persistence, **mandatory** — without it a mute would only survive the
process), `FlowEventStats` (event aggregation over one flow in a window),
`AckNotifier` (automatic re-arm) and `AckEventCounter` (meter). A missing
`Stats` is a degradation that the state machine **reports in the log** (silent
degradation is forbidden); missing `Acks` is a wiring error — `RunFlowAck` does
not start.

**What flow acknowledgement does not do:** it creates or deletes no problem
instances, starts no investigations, sends no e-mail (the seam exists, the
transport is a follow-up task), and it does not route (the channel is decided by
`l1.go`). It keeps no lock across a database round-trip: revalidation snapshots
the state, runs the query, and applies the result in a second pass that verifies
the decision was not changed in the meantime.

Tests: `flowack_test.go` (injected clocks, no sleeps; mute counts and creates
no problems, window from `last_recheck`, the 95/5 threshold matrix including the
exact boundary, severity at least high regardless of share, config-hash hook,
TTL range plus lazy expiry, `Restore` across a "restart", bootstrap,
degradations with reporting, race smoke). The API contract lives in
`internal/api/flowack_test.go`, the aggregate query in
`internal/store/repo_flowstats_test.go`.

## L3 correlation — the merge decision

Two problems merge exactly when **all** conditions hold:

1. **Compatible category** — adjacency, directly or through one neighbouring
   hop:

   | Category | Neighbours (one hop) | Note |
   | --- | --- | --- |
   | dns, conn, http5xx | each other plus net | the originally validated flat set becomes direct edges |
   | net | dns, conn, http5xx, k8s | the canonical network-to-cluster example |
   | k8s | net (one hop to dns/conn/http5xx) | |
   | auth, certs, generic | isolated, correlate only with themselves | did not hold on real data |

   An additional rule: two `generic` problems with different flows never merge.

2. **Typed anchor pair** — only `host↔host` (exact match), `ip↔ip` (IP entity
   match, port ignored, because an IP anchor may be `ip:port`), `ip↔host`
   (through the `HostIPInventory` seam) and `k8s-pod↔k8s-svc` correlate.
   **`err:` and `svc:` anchors never correlate** — the over-merge guard: a pure
   shared-anchor union-find merged 53 distinct problems through one service
   anchor. Cross-type pairs other than `ip↔host` do not correlate.

3. **30-minute window** — `activityGap(p1, p2) <= CorrelationWindow`.

### Window decision

- **Per pair, not per anchor:** the window applies to the whole pairwise
  predicate (shared anchor and compatible category), which is the third
  conjunct.
- **Interval metric:** `activityGap` is the gap between activity intervals
  `[FirstSeen, LastSeen]`; overlap means zero. Long incidents **do not widen**
  the window — they are handled by an explicit ex-post merge operation, not by
  the window.
- **Missing times** (zero timestamps): two zero intervals give a gap of zero
  (backward compatibility for callers without times); zero against real
  activity does not correlate (conservative, under-merge only).
- **Configurability (future seam):** `DefaultCorrelationWindow = 30 min`;
  `CorrelationWindow` is a package variable that wiring may set. The pure
  variant `ShouldMergeWithin(p1, p2, window)` mutates no global state.
- **Merge-only:** `ShouldMerge` is a pairwise predicate; clustering (union-find,
  test helpers and the future scheduler) only merges decisions. A split is a
  manual operator action (`POST /api/v1/clusters/{id}/split`, atomic through the
  cluster membership foreign key) — never a correlation outcome.

### Heuristics and degradations

- **k8s-pod↔k8s-svc:** anchor extraction loses the anchor kind, and
  `FINGERPRINT_VERSION = 5` forbids changing `ExtractAnchors` output, so the
  inference happens on the consumer side: a ReplicaSet convention
  `<base>-<rs-hash 8-10>-<pod-suffix 5>` means pod, otherwise it is
  service-like (the Service name equals the Deployment name equals the pod
  base). Namespaces must match (an unknown namespace on either side does not
  correlate). **Strictly:** pod↔pod and svc↔svc never correlate, even on the
  same value — two problems about the same pod are joined only by a shared
  host/IP anchor or by an ex-post merge.
- **Host inventory degradation:** `HostIPInventory = nil` (the default)
  disables `ip↔host`; the rest of the adjacency stays active, so the result is
  under-merge only, never over-merge.
- **ip↔ip ignores port:** `198.51.100.9:5001` and `198.51.100.9` are the same
  IP entity (the port is not part of the entity).

## Golden tests

| Test | Guarantee |
| --- | --- |
| `TestGoldenDNSFourToOne` | four DNS problems inside the window produce exactly one cluster |
| `TestGoldenSvcLitellm53NotMerged` | 53 problems sharing a service anchor do not merge (53 clusters) |

Additional coverage in `correlation_test.go`: window boundaries at 29/30/31
minutes, recalibration at 15/30/60 minutes, interval semantics, the merge-only
invariant, the type matrix including the `ip↔host` degradation and Kubernetes
namespace rules, one-hop adjacency, and backward compatibility for zero times.

## Problem lifecycle

`lifecycle.go` is pure logic over `domain.ProblemState` — no I/O, no store.
Persistence and row mapping belong to the caller through the problem
repository (`UpdateState`, `ListLifecycleSweepCandidates`); periodic sweeping is
added by wiring.

| Function | Contract |
| --- | --- |
| `NextState(state, lastSeen, now)` | one step per call: `active→stale` after 72 h, `stale→resolved` after 7 days, boundaries inclusive; `muted` time does not change; `resolved` is terminal |
| `StalenessPenalty(lastChange, now)` | `min(0.6; 0.2 × days beyond the grace window)`, additive, magnitude only (the sign belongs to the caller) — **shared with L4** |
| `OnRecurrence(p, changed, now)` | reopen: `resolved|stale → active`, `first_seen` preserved, recurrence incremented, `last_change` only when `changed` (the caller decides); a muted problem does not reopen |

`ProblemSnapshot` is a value view of a persistent problem (not the store row
type). The constants `StaleAfter`, `ResolveAfter`, `StalenessGrace`,
`StalenessPerDay` and `StalenessCap` are bound to the documented contract; the
store duplicates them for layering reasons, and both sides are pinned to the
same boundaries by tests.

## L5 supervisor and capacity alert

Decisions are pure (`capacity.go`); only `supervisor.go` performs I/O, and only
through seams. Queries over the problem table belong to the store
(`CountQueue`, `ListQueueOldest`, `CountCreatedBetween`); the adapter is wired
in the composition root.

| Quantity | Contract |
| --- | --- |
| arrival rate | EWMA of queue arrivals, tau = 1 h; arrivals are `first_seen` in the window `(from, to]` |
| throughput | `GNOT_MAX_CONCURRENT` divided by `GNOT_TRIAGE_AVG_INVESTIGATION_HOURS` (default 20 minutes, so a slider of 2 gives about 6 investigations per hour) |
| alert | EWMA above throughput **continuously for at least 30 minutes** produces one administrative alert (queue depth, ETA, three oldest items, slider) |
| re-alert | only when `depth >= last_alert × 1.30` **and** at least 30 minutes have passed — no mail storm |
| queue | `state` is `active` or `stale`; `muted` is excluded (a muted problem does not wait for investigation), `resolved` is terminal |
| tick | the ingest interval (5 minutes) — L5 has no separate normative period |
| meter | `gnothective_queue_depth` (async gauge over `DepthGauge`, no labels) |

**Why the EWMA is counted here and not in the store:** an arrival is the event
of a problem being created (`first_seen`), not a change in depth — a later mute
or resolution must not subtract from it, so the count query does not filter by
state.

**Alert delivery:** the supervisor writes a structured WARN record with the
full numbers, so the alert is neither silent nor undelivered. An e-mail
transport (`core/notify`) can be attached to the `CapacityNotifier` seam without
changing the logic; SMTP was deliberately not invented here (no unknowns in the
code).

**What L5 does not do:** no quotas, no automatic concurrency changes, no
dropping of queue items. A queue stalled for more than 60 minutes while
`arrival < throughput` is a stall condition (stall reason), not a capacity
condition.

Tests: `capacity_test.go` (mathematics, EWMA boundaries, cadence),
`supervisor_test.go` (alert gate, re-alert, cursor on query error),
`capacity_acceptance_test.go` (synthetic spike produces exactly one alert;
windows tile so nothing is dropped; cadence bound to the 30-minute floor).

## Notes on the evolution of the merge predicate

`ShouldMerge` now carries the window. `SharedHostOrIP` stays exported as the
legacy exact predicate (L2 level), while the L3 decision uses
`CorrelatedAnchorPair`. Categorical compatibility moved from a flat list to the
adjacency table. The signature `ShouldMerge(p1, p2 domain.Problem) bool` did not
change, so callers without timestamps behave identically (zero times give a
zero gap).




Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
