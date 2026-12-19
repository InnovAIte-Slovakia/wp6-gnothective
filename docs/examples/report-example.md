# Example investigation report

**Demonstration output** — the real report structure produced by an end-to-end
investigation run. The content is an anonymized golden dataset from a
source-control storage incident simulation. Figures from the recorded run:
107 seconds wall clock, 3 tool calls, 12,293 tokens.

---

## Problem

**git-storage: elevated RPC failure rate**

source: replay (golden seed)  severity: high  state: closed

## Root Cause

**PROVEN** — confidence 0.86

Persistent disk latency on the git-storage-2 node caused RPC timeouts: an I/O
wait above 2 s on /dev/nvme0n1 in the 19:00–19:20 window correlates with the
error burst (42 RPC failures), compounded by sharing the same disk pool with
git-storage-worker-3 (shared cgroup limit).

## Data Coverage

loki: 18/18 queries OK · prometheus: 6/6 · evidence: 5 excerpts

## Hypotheses

1. **Disk latency on git-storage-2** — status: **proven** (evidence: E-101, E-103)
2. Restarting the git-storage process on the same host — status: eliminated — reason: health checks stayed green after the process restart and the RPC errors continued (evidence: E-102)
3. Failures were localized to git-storage-worker-3 — status: eliminated — reason: the error rate is distributed evenly across all workers; worker-3 is not an outlier (evidence: E-104)

## Claims

- I/O wait exceeded 2 s on git-storage-2 during the incident window (evidence: E-101)
- 42 RPC calls failed in correlation with the I/O wait peak (evidence: E-103)
- The error rate was even across workers (evidence: E-104)

*(Every claim carries evidence identifiers; the deterministic citation gate
verified existence, quoted-evidence match at the 0.95 threshold, and the
entity subset.)*

## History

- new → investigating (automatic, triage priority trigger)
- investigating → closed (107 s, quorum full)

## Proposed Solution

**Verification plan:**

1. Move git-storage-2 to an isolated disk pool
2. Alert on iowait > 1 s over a 15-minute window

## Open Questions

- Why did capacity planning not catch the shared cgroup limit?

## Budget Used

- tool calls: 3
- tokens: 12293
- wall clock: 107s

---

*Full API: `GET /api/v1/investigations/{id}/report` with `Accept: text/markdown`
(JSON is the default). Schema: `GET /openapi.json`.*



Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
