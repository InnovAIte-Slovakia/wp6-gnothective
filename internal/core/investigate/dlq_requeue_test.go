// Testy admin requeue DLQ (requirement S3 AK-3 core časť)
// RequeueDeadLetter mapuje chyby (ErrNotRequeueable vs propagate), legacy
// dráha (fake bez failedRequeuer kapacity) prevádza failed→queued + attempt=1
// + finished_at čistý + state_transition event (admin_requeue) a volá
// UpdateAttempts(1, reason nezmenený) — DLQ riadok OSTÁVA; atomic dráha
// (fake s failedRequeuer kapacitou, vzor atomicClaimer #108) obchádza
// legacy Get/Update.
package investigate

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// fakeDLQStore — in-memory DeadLetterStore (requirement S3): rows + zachytené
// UpdateAttempts volania + injektovateľné chyby.
type fakeDLQStore struct {
	rows      map[string]DeadLetterRow
	getErr    error
	updateErr error
	updates   []dlqUpdate
}

type dlqUpdate struct {
	id       string
	attempts int32
	reason   string
}

func newFakeDLQStore() *fakeDLQStore {
	return &fakeDLQStore{rows: map[string]DeadLetterRow{}}
}

func (f *fakeDLQStore) seed(row DeadLetterRow) { f.rows[row.ID] = row }

func (f *fakeDLQStore) Get(_ context.Context, id string) (DeadLetterRow, error) {
	if f.getErr != nil {
		return DeadLetterRow{}, f.getErr
	}
	row, ok := f.rows[id]
	if !ok {
		return DeadLetterRow{}, &ErrNotFound{ID: id}
	}
	return row, nil
}

func (f *fakeDLQStore) UpdateAttempts(_ context.Context, id string, attempts int32, reason string) error {
	f.updates = append(f.updates, dlqUpdate{id: id, attempts: attempts, reason: reason})
	return f.updateErr
}

const (
	dlqTestRowID = "dlq-row-1"
	dlqTestInvID = "inv-1"
)

// dlqRequeueManager — Manager s DLQ store (policy/executor defaulty NewManager).
func dlqRequeueManager(inv Investigations, ev Events, dlq DeadLetterStore) *Manager {
	return NewManager(Options{Investigations: inv, Events: ev, DeadLetters: dlq})
}

// TestRequeueDeadLetter_LegacySuccess — legacy dráha (fake bez failedRequeuer):
// failed→queued + attempt=1 + finished_at čistý; stall_reason ostáva (zrkadlí
// requeue()); práve jeden state_transition event s admin_requeue; UpdateAttempts
// raz s (id, 1, pôvodný reason); DLQ riadok prežíva (žiadny auto-Delete).
func TestRequeueDeadLetter_LegacySuccess(t *testing.T) {
	invs := newFakeInvestigations()
	finished := time.Date(2026, 10, 13, 21, 5, 0, 0, time.UTC)
	invs.seed(&Investigation{
		ID: dlqTestInvID, State: StateFailed, Attempt: 3,
		StallReason: StallReasonProtocolError, FinishedAt: finished,
	})
	evs := newFakeEvents()
	dlq := newFakeDLQStore()
	dlq.seed(DeadLetterRow{ID: dlqTestRowID, EntityType: "investigation", EntityID: dlqTestInvID, Reason: "protocol_error", Attempts: 3})

	m := dlqRequeueManager(invs, evs, dlq)
	if err := m.RequeueDeadLetter(context.Background(), dlqTestRowID); err != nil {
		t.Fatalf("RequeueDeadLetter: %v", err)
	}

	got, err := invs.Get(context.Background(), dlqTestInvID)
	if err != nil {
		t.Fatalf("Get po requeue: %v", err)
	}
	if got.State != StateQueued || got.Attempt != 1 || !got.FinishedAt.IsZero() {
		t.Errorf("po requeue: state=%s attempt=%d finished=%v, chceme queued/1/zero", got.State, got.Attempt, got.FinishedAt)
	}
	if got.StallReason != StallReasonProtocolError {
		t.Errorf("stall_reason = %q, meniť sa nemá (zrkadlí requeue())", got.StallReason)
	}

	evRecs := evs.byInv[dlqTestInvID]
	if len(evRecs) != 1 {
		t.Fatalf("eventy = %d, chceme 1 (admin_requeue)", len(evRecs))
	}
	if evRecs[0].EventType != EventTypeStateTransition {
		t.Errorf("typ eventu = %q, chceme %q", evRecs[0].EventType, EventTypeStateTransition)
	}
	var tp TransitionPayload
	if err := json.Unmarshal(evRecs[0].Payload, &tp); err != nil {
		t.Fatalf("payload neparsovateľný: %v (%s)", err, evRecs[0].Payload)
	}
	if tp.From != StateFailed || tp.To != StateQueued || tp.Attempt != 1 || tp.Reason != "admin_requeue" {
		t.Errorf("payload = %+v, chceme failed→queued attempt=1 reason=admin_requeue", tp)
	}

	if len(dlq.updates) != 1 {
		t.Fatalf("UpdateAttempts volaní = %d, chceme 1", len(dlq.updates))
	}
	u := dlq.updates[0]
	if u.id != dlqTestRowID || u.attempts != 1 || u.reason != "protocol_error" {
		t.Errorf("UpdateAttempts = %+v, chceme (dlq-row-1, 1, protocol_error pôvodný)", u)
	}
	if _, ok := dlq.rows[dlqTestRowID]; !ok {
		t.Errorf("DLQ riadok zmizol — requeue nesmie mazať (issue #176 NON-goal auto-Delete)")
	}
}

// TestRequeueDeadLetter_NotRequeueable — neznáme DLQ id, cudzí entity_type,
// investigation nie failed, investigation chýba ⇒ ErrNotRequeueable (api
// mapping 409) a žiadny UpdateAttempts ani event (fail-fast pred mutáciou).
func TestRequeueDeadLetter_NotRequeueable(t *testing.T) {
	base := func() (*fakeInvestigations, *fakeEvents, *fakeDLQStore) {
		invs := newFakeInvestigations()
		invs.seed(&Investigation{ID: dlqTestInvID, State: StateFailed, Attempt: 3})
		evs := newFakeEvents()
		dlq := newFakeDLQStore()
		dlq.seed(DeadLetterRow{ID: dlqTestRowID, EntityType: "investigation", EntityID: dlqTestInvID, Reason: "protocol_error", Attempts: 3})
		return invs, evs, dlq
	}

	t.Run("unknown_dlq_id", func(t *testing.T) {
		invs, evs, dlq := base()
		m := dlqRequeueManager(invs, evs, dlq)
		if err := m.RequeueDeadLetter(context.Background(), "missing"); !errors.Is(err, ErrNotRequeueable) {
			t.Fatalf("err = %v, chceme ErrNotRequeueable", err)
		}
	})
	t.Run("foreign_entity_type", func(t *testing.T) {
		invs, evs, dlq := base()
		dlq.seed(DeadLetterRow{ID: "dlq-row-2", EntityType: "cluster", EntityID: dlqTestInvID, Reason: "x", Attempts: 1})
		m := dlqRequeueManager(invs, evs, dlq)
		if err := m.RequeueDeadLetter(context.Background(), "dlq-row-2"); !errors.Is(err, ErrNotRequeueable) {
			t.Fatalf("err = %v, chceme ErrNotRequeueable (entity_type != investigation)", err)
		}
	})
	t.Run("investigation_not_failed", func(t *testing.T) {
		invs, evs, dlq := base()
		invs.seed(&Investigation{ID: dlqTestInvID, State: StateQueued, Attempt: 1})
		m := dlqRequeueManager(invs, evs, dlq)
		if err := m.RequeueDeadLetter(context.Background(), dlqTestRowID); !errors.Is(err, ErrNotRequeueable) {
			t.Fatalf("err = %v, chceme ErrNotRequeueable (queued != failed)", err)
		}
		if len(dlq.updates) != 0 {
			t.Errorf("UpdateAttempts pri 409 NESMIE prebehnúť, updates=%+v", dlq.updates)
		}
		if len(evs.byInv[dlqTestInvID]) != 0 {
			t.Errorf("žiadny event pri 409 (fail-fast pred mutáciou)")
		}
	})
	t.Run("investigation_missing", func(t *testing.T) {
		invs, evs, dlq := base()
		dlq.seed(DeadLetterRow{ID: "dlq-row-3", EntityType: "investigation", EntityID: "nope", Reason: "x", Attempts: 1})
		m := dlqRequeueManager(invs, evs, dlq)
		if err := m.RequeueDeadLetter(context.Background(), "dlq-row-3"); !errors.Is(err, ErrNotRequeueable) {
			t.Fatalf("err = %v, chceme ErrNotRequeueable (investigation neexistuje)", err)
		}
	})
}

// TestRequeueDeadLetter_StoreErrorsPropagate — iná chyba seamu než not-found
// (Get aj UpdateAttempts) sa šíri (api mapping 500), NIE ErrNotRequeueable;
// nenasadnutý store ⇒ chyba tiež (nie 409).
func TestRequeueDeadLetter_StoreErrorsPropagate(t *testing.T) {
	boom := errors.New("db down")
	t.Run("get_error", func(t *testing.T) {
		invs := newFakeInvestigations()
		dlq := newFakeDLQStore()
		dlq.getErr = boom
		m := dlqRequeueManager(invs, newFakeEvents(), dlq)
		err := m.RequeueDeadLetter(context.Background(), dlqTestRowID)
		if !errors.Is(err, boom) || errors.Is(err, ErrNotRequeueable) {
			t.Fatalf("err = %v, chceme propagáciu db chyby (nie 409)", err)
		}
	})
	t.Run("update_attempts_error", func(t *testing.T) {
		invs := newFakeInvestigations()
		invs.seed(&Investigation{ID: dlqTestInvID, State: StateFailed, Attempt: 3})
		dlq := newFakeDLQStore()
		dlq.seed(DeadLetterRow{ID: dlqTestRowID, EntityType: "investigation", EntityID: dlqTestInvID, Reason: "r", Attempts: 3})
		dlq.updateErr = boom
		m := dlqRequeueManager(invs, newFakeEvents(), dlq)
		err := m.RequeueDeadLetter(context.Background(), dlqTestRowID)
		if !errors.Is(err, boom) || errors.Is(err, ErrNotRequeueable) {
			t.Fatalf("err = %v, chceme propagáciu chyby UpdateAttempts (nie 409)", err)
		}
	})
	t.Run("nil_store", func(t *testing.T) {
		m := dlqRequeueManager(newFakeInvestigations(), newFakeEvents(), nil)
		err := m.RequeueDeadLetter(context.Background(), dlqTestRowID)
		if err == nil || errors.Is(err, ErrNotRequeueable) {
			t.Fatalf("err = %v, chceme chybu nenasadzeneho store (nie nil/409)", err)
		}
	})
}

// fakeAtomicInvestigations — fakeInvestigations s failedRequeuer kapacitou
// (type-assert dráha v requeueFailed): changed/err riadia výsledok, calls
// dokumentujú použitie atomickej cesty.
type fakeAtomicInvestigations struct {
	*fakeInvestigations
	changed bool
	err     error
	calls   []string
}

func (f *fakeAtomicInvestigations) RequeueFailed(_ context.Context, id string, attempt int, reason string) (bool, error) {
	f.calls = append(f.calls, id)
	return f.changed, f.err
}

// TestRequeueDeadLetter_AtomicPath — port s failedRequeuer kapacitou:
// changed=true ⇒ úspech (legacy Update sa NEVOLÁ — riadok ostáva failed vo
// fake úložisku, mutáciu robí bridge v tx); changed=false ⇒ ErrNotRequeueable
// (guard: riadok nie je failed); chyba ⇒ propaguje sa.
func TestRequeueDeadLetter_AtomicPath(t *testing.T) {
	newAtomic := func(changed bool, err error) (*fakeAtomicInvestigations, *fakeDLQStore) {
		invs := &fakeAtomicInvestigations{fakeInvestigations: newFakeInvestigations(), changed: changed, err: err}
		invs.seed(&Investigation{ID: dlqTestInvID, State: StateFailed, Attempt: 3})
		dlq := newFakeDLQStore()
		dlq.seed(DeadLetterRow{ID: dlqTestRowID, EntityType: "investigation", EntityID: dlqTestInvID, Reason: "r", Attempts: 3})
		return invs, dlq
	}

	t.Run("changed", func(t *testing.T) {
		invs, dlq := newAtomic(true, nil)
		m := dlqRequeueManager(invs, newFakeEvents(), dlq)
		if err := m.RequeueDeadLetter(context.Background(), dlqTestRowID); err != nil {
			t.Fatalf("RequeueDeadLetter: %v", err)
		}
		if len(invs.calls) != 1 || invs.calls[0] != dlqTestInvID {
			t.Errorf("RequeueFailed calls = %v, chceme [%s]", invs.calls, dlqTestInvID)
		}
		// legacy Update sa nesmel použiť: riadok vo fake ostáva failed
		row, _ := invs.Get(context.Background(), dlqTestInvID)
		if row.State != StateFailed {
			t.Errorf("riadok = %s; atomická dráha nesmie ísť cez legacy Update", row.State)
		}
		if len(dlq.updates) != 1 {
			t.Errorf("UpdateAttempts po úspešnom requeue = %d, chceme 1", len(dlq.updates))
		}
	})
	t.Run("conflict", func(t *testing.T) {
		invs, dlq := newAtomic(false, nil)
		m := dlqRequeueManager(invs, newFakeEvents(), dlq)
		if err := m.RequeueDeadLetter(context.Background(), dlqTestRowID); !errors.Is(err, ErrNotRequeueable) {
			t.Fatalf("err = %v, chceme ErrNotRequeueable (guard 0 riadkov)", err)
		}
		if len(dlq.updates) != 0 {
			t.Errorf("UpdateAttempts pri konflikte NESMIE prebehnúť")
		}
	})
	t.Run("error", func(t *testing.T) {
		boom := errors.New("tx failed")
		invs, dlq := newAtomic(false, boom)
		m := dlqRequeueManager(invs, newFakeEvents(), dlq)
		if err := m.RequeueDeadLetter(context.Background(), dlqTestRowID); !errors.Is(err, boom) {
			t.Fatalf("err = %v, chceme propagáciu tx chyby", err)
		}
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
