// DLQ + health-probe gate testy (requirement). Interný test balík
// (package investigate) — opakovane používa fake z manager_test.go
// (newFakeInvestigations, newFakeEvents, fakeExecutor, fakeStallClassifier,
// errLlm, newTestClock, seeded, mustRetryPayload).
package investigate

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// fakeDLQSink — in-memory DeadLetterSink (track entries; voliteľná chyba).
type fakeDLQSink struct {
	entries []DeadLetterEntry
	err     error
}

func (s *fakeDLQSink) WriteDLQ(_ context.Context, e DeadLetterEntry) error {
	s.entries = append(s.entries, e)
	return s.err
}

// TestDLQ_WrittenOnExhaust (requirement AK: DLQ záznam s dôvodom): llm_unavailable ×
// retry exhaust → práve 1 dead_letter entry s E-17 poliami (entity_type,
// entity_id, reason, attempts=3, failed_at, payload snapshot).
func TestDEP04_DLQ_WrittenOnExhaust(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	dlq := &fakeDLQSink{}
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errLlm},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{errLlm: StallReasonLLMUnavailable}},
		DLQSink:         dlq,
		Now:             clock.Now,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	// tick A/B/C: claim→stall→requeue→stall→requeue→stall (attempt 1→2→3).
	for i := 0; i < 3; i++ {
		clock.Advance(time.Hour) // > DelayFor(llm_unavailable)=5min → due
		if err := m.processDue(ctx); err != nil {
			t.Fatalf("tick %d = %v", i+1, err)
		}
		// review finding: chain beží v gorutine — pred ďalším tickom ho join-ni
		// (inak by tick videl investigating a slot by bol obsadený).
		m.wg.Wait()
	}
	// po 3. stalle: attempt 3, stalled.
	cur, _ := inv.Get(ctx, created.ID)
	if cur.State != StateStalled || cur.Attempt != 3 {
		t.Fatalf("pred exhaust: state=%s attempt=%d, čakám stalled/3", cur.State, cur.Attempt)
	}
	if len(dlq.entries) != 0 {
		t.Fatalf("DLQ sa nemá zapísať pred exhaust: %d entries", len(dlq.entries))
	}

	// tick D: exhaust → failed + DLQ zápis.
	clock.Advance(time.Hour)
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickD(exhaust) = %v", err)
	}
	m.wg.Wait()
	fin, _ := inv.Get(ctx, created.ID)
	if fin.State != StateFailed {
		t.Fatalf("exhaust: state=%s, čakám failed", fin.State)
	}
	// práve 1 DLQ entry.
	if len(dlq.entries) != 1 {
		t.Fatalf("DLQ entries=%d, čakám 1 (na exhaust)", len(dlq.entries))
	}
	e := dlq.entries[0]
	if e.EntityType != "investigation" {
		t.Fatalf("entity_type=%q, čakám investigation", e.EntityType)
	}
	if e.EntityID != created.ID {
		t.Fatalf("entity_id=%q, čakám %q", e.EntityID, created.ID)
	}
	if e.Reason != StallReasonLLMUnavailable {
		t.Fatalf("reason=%q, čakám llm_unavailable", e.Reason)
	}
	if e.Attempts != 3 {
		t.Fatalf("attempts=%d, čakám 3 (1 initial + 2 retry)", e.Attempts)
	}
	if e.FailedAt.IsZero() {
		t.Fatalf("failed_at je nulový čas")
	}
	// payload snapshot: id + cluster_id + stall_reason + attempt + started_at.
	var snap map[string]any
	if err := json.Unmarshal(e.Payload, &snap); err != nil {
		t.Fatalf("payload nie je JSON: %v (%q)", err, e.Payload)
	}
	if snap["investigation_id"] != created.ID || snap["cluster_id"] != "c1" ||
		snap["stall_reason"] != "llm_unavailable" {
		t.Fatalf("payload snapshot=%v", snap)
	}
	if int(snap["attempt"].(float64)) != 3 {
		t.Fatalf("payload attempt=%v, čakám 3", snap["attempt"])
	}
}

// TestDLQ_ErrorSwallowed: WriteDLQ zlyhá → exhaust aj tak dokončí (investigácia
// je failed), chyba sa nepropaguje (best-effort, DLQ never blocks the queue).
func TestDEP07_DLQ_ErrorSwallowed(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	dlq := &fakeDLQSink{err: errors.New("db down: dead_letter insert failed")}
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errLlm},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{errLlm: StallReasonLLMUnavailable}},
		DLQSink:         dlq,
		Now:             clock.Now,
	})
	created, _ := m.Trigger(ctx, "c1")
	for i := 0; i < 3; i++ {
		clock.Advance(time.Hour)
		if err := m.processDue(ctx); err != nil {
			t.Fatalf("tick %d = %v (exhaust sa nesmie prerušiť chybou DLQ)", i+1, err)
		}
		m.wg.Wait()
	}
	clock.Advance(time.Hour)
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("exhaust tick = %v (DLQ chyba sa nemala propagovať)", err)
	}
	m.wg.Wait()
	fin, _ := inv.Get(ctx, created.ID)
	if fin.State != StateFailed {
		t.Fatalf("po DLQ chybe: state=%s, čakám failed (exhaust dokončený)", fin.State)
	}
	// entry bola pokúsená (sink ju prijal pred vrátením chyby).
	if len(dlq.entries) != 1 {
		t.Fatalf("DLQ entries=%d, čakám 1 (pokuse o zápis)", len(dlq.entries))
	}
}

// TestDLQ_NilSinkNoop: bez DLQSink → exhaust prebehne, žiadny panic.
func TestDLQ_NilSinkNoop(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errLlm},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{errLlm: StallReasonLLMUnavailable}},
		Now:             clock.Now,
	})
	created, _ := m.Trigger(ctx, "c1")
	for i := 0; i < 3; i++ {
		clock.Advance(time.Hour)
		if err := m.processDue(ctx); err != nil {
			t.Fatalf("tick %d = %v", i+1, err)
		}
		m.wg.Wait()
	}
	clock.Advance(time.Hour)
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("exhaust = %v", err)
	}
	m.wg.Wait()
	if fin, _ := inv.Get(ctx, created.ID); fin.State != StateFailed {
		t.Fatalf("nil DLQ sink: state=%s, čakám failed", fin.State)
	}
}

// TestClaim_LLMHealthProbeGate (requirement): queued investigácia so stall_reason=
// llm_unavailable sa neclaimne kým health-probe hlási nedostupnosť (probe false
// → zostane queued; probe true → claim prebehne). Datasource reason nie je
// gateovaný (probe false + datasource → claim prebehne; requirement deps).
func TestClaim_LLMHealthProbeGate(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)

	probeFlag := true
	probe := func() bool { return probeFlag }

	t.Run("llm_unavailable + probe false → skip (stays queued)", func(t *testing.T) {
		inv := seeded(&Investigation{ID: "q1", ClusterID: "cq1", State: StateQueued,
			Attempt: 1, StallReason: StallReasonLLMUnavailable, StartedAt: base})
		ev := newFakeEvents()
		ev.seedEvent("q1", EventRecord{Seq: 1, EventType: EventTypeStateTransition,
			Payload: mustRetryPayload(t, RetryPayload{NextRetryAt: base.Add(-time.Minute), Attempt: 2})})
		m := NewManager(Options{Investigations: inv, Events: ev, Executor: &fakeExecutor{},
			LLMHealthProbe: probe})
		probeFlag = false

		cur, _ := inv.Get(ctx, "q1")
		out, err := m.claim(ctx, cur)
		if err != nil {
			t.Fatalf("claim (skip) = %v", err)
		}
		if out.State != StateQueued {
			t.Fatalf("skip claim: state=%s, čakám queued (žiadna zmena)", out.State)
		}
		// executor sa NEmal spustiť (skip pred Run).
		if fe, ok := m.executor.(*fakeExecutor); !ok || fe.callCount() != 0 {
			t.Fatalf("executor sa spustil pri skipnutom claime")
		}
	})

	t.Run("llm_unavailable + probe true → claimed", func(t *testing.T) {
		inv := seeded(&Investigation{ID: "q2", ClusterID: "cq2", State: StateQueued,
			Attempt: 1, StallReason: StallReasonLLMUnavailable, StartedAt: base})
		ev := newFakeEvents()
		m := NewManager(Options{Investigations: inv, Events: ev, Executor: &fakeExecutor{},
			LLMHealthProbe: probe})
		probeFlag = true

		cur, _ := inv.Get(ctx, "q2")
		out, err := m.claim(ctx, cur)
		if err != nil {
			t.Fatalf("claim = %v", err)
		}
		if out.State == StateQueued {
			t.Fatalf("probe true: claim sa preskočil (state stále queued)")
		}
		if out.State != StateClosed {
			t.Fatalf("probe true: state=%s, čakám closed (úspešný claim)", out.State)
		}
	})

	t.Run("datasource reason + probe false → claimed (ungated)", func(t *testing.T) {
		inv := seeded(&Investigation{ID: "q3", ClusterID: "cq3", State: StateQueued,
			Attempt: 1, StallReason: StallReasonDatasourceUnavailable, StartedAt: base})
		ev := newFakeEvents()
		m := NewManager(Options{Investigations: inv, Events: ev, Executor: &fakeExecutor{},
			LLMHealthProbe: probe})
		probeFlag = false // LLM nedostupný, ale reason je datasource → gate sa netýka

		cur, _ := inv.Get(ctx, "q3")
		out, err := m.claim(ctx, cur)
		if err != nil {
			t.Fatalf("claim (datasource) = %v", err)
		}
		if out.State == StateQueued {
			t.Fatalf("datasource reason + probe false: claim preskočený (state queued)")
		}
		if out.State != StateClosed {
			t.Fatalf("datasource reason: state=%s, čakám closed", out.State)
		}
	})
}

// TestManager_HealthProbeDefaultOpen: bez LLMHealthProbe (nil) → default vždy
// true → llm_unavailable queued investigácia sa claimne normálne.
func TestManager_HealthProbeDefaultOpen(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	inv := seeded(&Investigation{ID: "q4", ClusterID: "cq4", State: StateQueued,
		Attempt: 1, StallReason: StallReasonLLMUnavailable, StartedAt: base})
	ev := newFakeEvents()
	m := NewManager(Options{Investigations: inv, Events: ev, Executor: &fakeExecutor{}})
	// nil probe → default open; claim prebehne.
	cur, _ := inv.Get(ctx, "q4")
	out, err := m.claim(ctx, cur)
	if err != nil {
		t.Fatalf("claim (default probe) = %v", err)
	}
	if out.State != StateClosed {
		t.Fatalf("default probe: state=%s, čakám closed", out.State)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: wg.Wait join chain gorutín medzi tickmi — async processDue)
