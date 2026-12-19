package investigate

import (
	"context"
	"errors"
	"testing"
	"time"
)

// cancelTestNow — pevný čas pre Cancel testy (FinishedAt deterministický).
func cancelTestNow() func() time.Time {
	return func() time.Time { return time.Date(2026, 9, 17, 9, 0, 0, 0, time.UTC) }
}

// lastTransition — posledný inv.state_transition event pre id (test helper).
func lastTransition(t *testing.T, ev *fakeEvents, id string) (TransitionPayload, bool) {
	t.Helper()
	evs, err := ev.ListAfter(context.Background(), id, 0)
	if err != nil {
		t.Fatalf("ListAfter = %v", err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].EventType != EventTypeStateTransition {
			continue
		}
		tp, decErr := UnmarshalTransitionPayload(evs[i].Payload)
		if decErr != nil {
			t.Fatalf("UnmarshalTransitionPayload = %v", decErr)
		}
		return tp, true
	}
	return TransitionPayload{}, false
}

// (a) cancel queued → state canceled, FinishedAt set, event appended.
func TestCancelQueued(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	m := NewManager(Options{
		Investigations: inv,
		Events:         ev,
		Executor:       &fakeExecutor{},
		Now:            cancelTestNow(),
	})

	created, err := m.Trigger(ctx, "c1") // new→queued (1 event)
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	before := ev.countFor(created.ID)

	result, err := m.Cancel(ctx, created.ID)
	if err != nil {
		t.Fatalf("Cancel = %v", err)
	}
	got, _ := inv.Get(ctx, created.ID)
	if got.State != StateCanceled {
		t.Fatalf("state=%s, want canceled", got.State)
	}
	if result.State != StateCanceled {
		t.Fatalf("vrátený stav=%s, want canceled", result.State)
	}
	if got.FinishedAt.IsZero() {
		t.Fatalf("canceled investigácia musí mať FinishedAt (terminálny cieľ)")
	}
	if got := ev.countFor(created.ID); got != before+1 {
		t.Fatalf("eventov %d, want %d (práve jeden state_transition navyše)", got, before+1)
	}
	tp, ok := lastTransition(t, ev, created.ID)
	if !ok {
		t.Fatalf("chýba state_transition event po Cancel")
	}
	if tp.From != StateQueued || tp.To != StateCanceled {
		t.Fatalf("prechod %s->%s, want queued->canceled", tp.From, tp.To)
	}
	if tp.Reason != "operator_cancel" {
		t.Fatalf("reason=%q, want \"operator_cancel\"", tp.Reason)
	}
}

// (b) cancel canceled → idempotent 200-ekvivalent (žiaden error), bez duplicitného eventu.
func TestCancelAlreadyCanceled(t *testing.T) {
	ctx := context.Background()
	now := cancelTestNow()()
	inv := seeded(&Investigation{ID: "done", ClusterID: "cd", State: StateCanceled, FinishedAt: now})
	ev := newFakeEvents()
	// počiatočný zrušovací event (simulácia už-prebehnutého Cancel).
	ev.seedEvent("done", EventRecord{Seq: 1, EventType: EventTypeStateTransition,
		Payload: mustTransitionPayload(t, TransitionPayload{From: StateQueued, To: StateCanceled, Reason: "operator_cancel"})})
	m := NewManager(Options{Investigations: inv, Events: ev, Now: cancelTestNow()})

	before := ev.countFor("done")
	result, err := m.Cancel(ctx, "done")
	if err != nil {
		t.Fatalf("Cancel(canceled) = %v; očakáva sa idempotentný 200-ekvivalent bez chyby", err)
	}
	if result.State != StateCanceled {
		t.Fatalf("vrátený stav=%s, want canceled", result.State)
	}
	if got := ev.countFor("done"); got != before {
		t.Fatalf("idempotentný Cancel pridal event (%d→%d), want nezmenené", before, got)
	}
}

// (c) cancel reported → ErrTerminalState.
func TestCancelReported(t *testing.T) {
	ctx := context.Background()
	now := cancelTestNow()()
	inv := seeded(&Investigation{ID: "rep", ClusterID: "cr", State: StateReported, FinishedAt: now})
	m := NewManager(Options{Investigations: inv, Events: newFakeEvents(), Now: cancelTestNow()})

	_, err := m.Cancel(ctx, "rep")
	if err == nil {
		t.Fatalf("Cancel(reported) mal vrátiť ErrTerminalState")
	}
	var ts *ErrTerminalState
	if !errors.As(err, &ts) {
		t.Fatalf("chyba %T, want *ErrTerminalState", err)
	}
	if ts.State != StateReported {
		t.Fatalf("ErrTerminalState.State=%s, want reported", ts.State)
	}
	// guard-before-apply: stav nezmenený, žiadny event.
	if g, _ := inv.Get(ctx, "rep"); g.State != StateReported {
		t.Fatalf("stav=%s, want reported (terminal guard sa neaplikoval)", g.State)
	}
}

// (d) cancel failed → ErrTerminalState.
func TestCancelFailed(t *testing.T) {
	ctx := context.Background()
	now := cancelTestNow()()
	inv := seeded(&Investigation{ID: "fail", ClusterID: "cf", State: StateFailed, FinishedAt: now})
	m := NewManager(Options{Investigations: inv, Events: newFakeEvents(), Now: cancelTestNow()})

	_, err := m.Cancel(ctx, "fail")
	if err == nil {
		t.Fatalf("Cancel(failed) mal vrátiť ErrTerminalState")
	}
	var ts *ErrTerminalState
	if !errors.As(err, &ts) || ts.State != StateFailed {
		t.Fatalf("chyba %v, want *ErrTerminalState / failed", err)
	}
}

// (e) cancel missing id → not-found error.
func TestCancelMissing(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	m := NewManager(Options{Investigations: inv, Events: newFakeEvents(), Now: cancelTestNow()})

	_, err := m.Cancel(ctx, "does-not-exist")
	if err == nil {
		t.Fatalf("Cancel(missing) mal vrátiť ErrNotFound")
	}
	var nf *ErrNotFound
	if !errors.As(err, &nf) {
		t.Fatalf("chyba %T, want *ErrNotFound", err)
	}
	if nf.ID != "does-not-exist" {
		t.Fatalf("ErrNotFound.ID=%q, want does-not-exist", nf.ID)
	}
}

// (f) race sanity: guard (CheckTransition / early-return) beží PRED apply.
// Dôkaz: pre terminálny (reported) aj už-zrušený stav Cancel NEpridá event a
// NEzmení riadok — applyTransition sa nedosiahne. Pre ne-terminálny (queued)
// applyTransition prebehne práve raz (jeden nový event).
func TestCancelGuardsBeforeApply(t *testing.T) {
	ctx := context.Background()
	now := cancelTestNow()()

	t.Run("terminal reported: žiadna mutácia (guard pred apply)", func(t *testing.T) {
		inv := seeded(&Investigation{ID: "g-rep", ClusterID: "c1", State: StateReported, FinishedAt: now})
		ev := newFakeEvents()
		m := NewManager(Options{Investigations: inv, Events: ev, Now: cancelTestNow()})
		before := ev.countFor("g-rep")
		if _, err := m.Cancel(ctx, "g-rep"); err == nil {
			t.Fatalf("Cancel(reported) mal zlyhať na ErrTerminalState")
		}
		if got := ev.countFor("g-rep"); got != before {
			t.Fatalf("terminálny guard pridal event (%d→%d), want nezmenené (apply sa nedosiahlo)", before, got)
		}
		if g, _ := inv.Get(ctx, "g-rep"); g.State != StateReported {
			t.Fatalf("stav zmenený na %s, want reported (apply sa nedosiahlo)", g.State)
		}
	})

	t.Run("queued: apply prebehne práve raz", func(t *testing.T) {
		inv := newFakeInvestigations()
		ev := newFakeEvents()
		m := NewManager(Options{Investigations: inv, Events: ev, Executor: &fakeExecutor{}, Now: cancelTestNow()})
		created, err := m.Trigger(ctx, "c1")
		if err != nil {
			t.Fatalf("Trigger = %v", err)
		}
		before := ev.countFor(created.ID)
		if _, err := m.Cancel(ctx, created.ID); err != nil {
			t.Fatalf("Cancel = %v", err)
		}
		if got := ev.countFor(created.ID); got != before+1 {
			t.Fatalf("eventov %d, want %d (práve +1)", got, before+1)
		}
	})
}

func mustTransitionPayload(t *testing.T, p TransitionPayload) []byte {
	t.Helper()
	b, err := p.Marshal()
	if err != nil {
		t.Fatalf("Marshal(TransitionPayload) = %v", err)
	}
	return b
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
