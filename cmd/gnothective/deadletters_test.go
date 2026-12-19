// Testy DLQ kompozičného koreňa (requirement S3): mapovanie
// store riadkov na api DTO (reader), core port adaptér (ErrNotFound →
// *investigate.ErrNotFound, UpdateAttempts pass-through), preklad
// ErrNotRequeueable → api sentinel (409) a gating montáže (reader vždy,
// requeuer len s bežiacim Managerom). Bez DB — faky (mirror
// investigate_adapters_test.go).
package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// fakeDLQRepo — store.DeadLetterRepository fake pre DLQ adaptéry (list/get/
// update výsledky + zachytené UpdateAttempts volania). Meno s fakeDLQ
// prefixom, aby nekolidovalo s fakeDeadLetterRepo (investigate_adapters_test).
type fakeDLQRepo struct {
	list      []store.DeadLetter
	listErr   error
	get       store.DeadLetter
	getErr    error
	updateErr error
	updates   []dlqUpdateCall
}

type dlqUpdateCall struct {
	id       pgtype.UUID
	attempts int32
	reason   string
}

func (r *fakeDLQRepo) Create(context.Context, store.DeadLetter) error { return nil }

func (r *fakeDLQRepo) Get(context.Context, pgtype.UUID) (store.DeadLetter, error) {
	return r.get, r.getErr
}

func (r *fakeDLQRepo) UpdateAttempts(_ context.Context, id pgtype.UUID, attempts int32, reason string) error {
	r.updates = append(r.updates, dlqUpdateCall{id: id, attempts: attempts, reason: reason})
	return r.updateErr
}

func (r *fakeDLQRepo) ListRecent(context.Context, int32) ([]store.DeadLetter, error) {
	return r.list, r.listErr
}

func (r *fakeDLQRepo) Delete(context.Context, pgtype.UUID) error { return nil }

// TestDeadLetterReaderAdapter_MapsRowsAndPropagatesError — store.DeadLetter →
// api.DeadLetterEntry: všetky polia (vrátane raw JSON payloadu) sa prenesú;
// chyba repo sa propaguje (handler mapuje na 500).
func TestDeadLetterReaderAdapter_MapsRowsAndPropagatesError(t *testing.T) {
	rowID := store.NewID()
	invID := store.NewID().String()
	failedAt := time.Date(2026, 10, 13, 21, 5, 0, 0, time.UTC)
	repo := &fakeDLQRepo{list: []store.DeadLetter{{
		ID: rowID, EntityType: "investigation", EntityID: invID,
		Reason: "protocol_error", Attempts: 3, FailedAt: failedAt,
		Payload: []byte(`{"investigation_id":"x"}`),
	}}}
	a := &deadLetterReaderAdapter{repo: repo}

	got, err := a.ListRecent(context.Background(), 21)
	if err != nil {
		t.Fatalf("ListRecent: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("riadkov = %d, chceme 1", len(got))
	}
	e := got[0]
	if e.ID != rowID.String() || e.EntityType != "investigation" || e.EntityID != invID ||
		e.Reason != "protocol_error" || e.Attempts != 3 || !e.FailedAt.Equal(failedAt) ||
		string(e.Payload) != `{"investigation_id":"x"}` {
		t.Errorf("mapovanie riadku: %+v", e)
	}

	boom := errors.New("db down")
	if _, err := (&deadLetterReaderAdapter{repo: &fakeDLQRepo{listErr: boom}}).ListRecent(context.Background(), 5); !errors.Is(err, boom) {
		t.Errorf("chyba repo sa musí propagovať, got %v", err)
	}
}

// TestDeadLetterStoreAdapter_GetAndUpdateAttempts — core port: Get mapuje
// riadok (reason verbatim), chýbajúci ⇒ *investigate.ErrNotFound, iná chyba
// sa propaguje; UpdateAttempts pass-through + validácia UUID.
func TestDeadLetterStoreAdapter_GetAndUpdateAttempts(t *testing.T) {
	rowID := store.NewID()
	repo := &fakeDLQRepo{get: store.DeadLetter{ID: rowID, EntityType: "investigation", EntityID: "e-1", Reason: "budget_tokens", Attempts: 1}}
	a := &deadLetterStoreAdapter{repo: repo}

	row, err := a.Get(context.Background(), rowID.String())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if row.ID != rowID.String() || row.EntityID != "e-1" || row.Reason != "budget_tokens" || row.Attempts != 1 {
		t.Errorf("Get mapping: %+v", row)
	}

	repo.getErr = store.ErrNotFound
	var nf *investigate.ErrNotFound
	if _, err := a.Get(context.Background(), rowID.String()); !errors.As(err, &nf) {
		t.Fatalf("chybajuci riadok: err = %v, chceme *investigate.ErrNotFound", err)
	}

	boom := errors.New("db down")
	repo.getErr = boom
	if _, err := a.Get(context.Background(), rowID.String()); !errors.Is(err, boom) {
		t.Fatalf("iná chyba sa musí propagovať, got %v", err)
	}

	repo.getErr = nil
	if err := a.UpdateAttempts(context.Background(), rowID.String(), 1, "budget_tokens"); err != nil {
		t.Fatalf("UpdateAttempts: %v", err)
	}
	if len(repo.updates) != 1 || repo.updates[0].id != rowID || repo.updates[0].attempts != 1 || repo.updates[0].reason != "budget_tokens" {
		t.Errorf("updates = %+v, chceme (rowID, 1, budget_tokens)", repo.updates)
	}
	if err := a.UpdateAttempts(context.Background(), "not-a-uuid", 1, "r"); err == nil {
		t.Errorf("neplatné UUID musí vrátiť chybu (bez repo volania)")
	}
}

// --- minimálne port faky pre investigate.Manager (mapping testy) -------------

// fakeInvestPort — investigate.Investigations (legacy dráha; row = jediný riadok).
type fakeInvestPort struct{ row *investigate.Investigation }

func (f *fakeInvestPort) Create(context.Context, *investigate.Investigation) error { return nil }

func (f *fakeInvestPort) Get(_ context.Context, id string) (*investigate.Investigation, error) {
	if f.row == nil || f.row.ID != id {
		return nil, &investigate.ErrNotFound{ID: id}
	}
	c := *f.row
	return &c, nil
}

func (f *fakeInvestPort) Update(_ context.Context, inv *investigate.Investigation) error {
	c := *inv
	f.row = &c
	return nil
}

func (f *fakeInvestPort) ListByStates(context.Context, ...investigate.State) ([]*investigate.Investigation, error) {
	return nil, nil
}

func (f *fakeInvestPort) ListByCluster(context.Context, string) ([]*investigate.Investigation, error) {
	return nil, nil
}

// fakeEventsPort — investigate.Events fake (eventy len počítame).
type fakeEventsPort struct{ appended int }

func (f *fakeEventsPort) Append(context.Context, string, int64, string, []byte) error {
	f.appended++
	return nil
}
func (f *fakeEventsPort) LastSeq(context.Context, string) (int64, error) { return 0, nil }
func (f *fakeEventsPort) ListAfter(context.Context, string, int64) ([]investigate.EventRecord, error) {
	return nil, nil
}

// fakeDLQPort — investigate.DeadLetterStore fake (manager requeue dráha).
type fakeDLQPort struct {
	row     investigate.DeadLetterRow
	getErr  error
	updates []int32
}

func (f *fakeDLQPort) Get(context.Context, string) (investigate.DeadLetterRow, error) {
	if f.getErr != nil {
		return investigate.DeadLetterRow{}, f.getErr
	}
	return f.row, nil
}

func (f *fakeDLQPort) UpdateAttempts(_ context.Context, _ string, attempts int32, _ string) error {
	f.updates = append(f.updates, attempts)
	return nil
}

func dlqTestManager(invs investigate.Investigations, dlq investigate.DeadLetterStore) *investigate.Manager {
	return investigate.NewManager(investigate.Options{Investigations: invs, Events: &fakeEventsPort{}, DeadLetters: dlq})
}

// TestDeadLetterRequeuerAdapter_TranslatesNotRequeueable — úspech prejde,
// core ErrNotRequeueable → api.ErrDeadLetterNotRequeueable (409), iné chyby
// sa NEprekladajú (500).
func TestDeadLetterRequeuerAdapter_TranslatesNotRequeueable(t *testing.T) {
	invID := store.NewID().String()
	inv := &fakeInvestPort{row: &investigate.Investigation{ID: invID, State: investigate.StateFailed, Attempt: 3}}
	dlq := &fakeDLQPort{row: investigate.DeadLetterRow{ID: "d-1", EntityType: "investigation", EntityID: invID, Reason: "protocol_error", Attempts: 3}}
	a := &deadLetterRequeuerAdapter{mgr: dlqTestManager(inv, dlq)}

	if err := a.RequeueDeadLetter(context.Background(), "d-1"); err != nil {
		t.Fatalf("success: %v", err)
	}
	if inv.row.State != investigate.StateQueued {
		t.Errorf("investigation = %s, chceme queued", inv.row.State)
	}

	dlqMissing := &fakeDLQPort{getErr: &investigate.ErrNotFound{ID: "missing"}}
	aBad := &deadLetterRequeuerAdapter{mgr: dlqTestManager(&fakeInvestPort{}, dlqMissing)}
	if err := aBad.RequeueDeadLetter(context.Background(), "missing"); !errors.Is(err, api.ErrDeadLetterNotRequeueable) {
		t.Fatalf("err = %v, chceme api.ErrDeadLetterNotRequeueable (409)", err)
	}

	boom := errors.New("db down")
	dlqBoom := &fakeDLQPort{getErr: boom}
	aBoom := &deadLetterRequeuerAdapter{mgr: dlqTestManager(&fakeInvestPort{}, dlqBoom)}
	if err := aBoom.RequeueDeadLetter(context.Background(), "x"); !errors.Is(err, boom) || errors.Is(err, api.ErrDeadLetterNotRequeueable) {
		t.Fatalf("err = %v, chceme propagáciu db chyby (nie 409)", err)
	}
}

// TestDeadLetterOptions_Gating — reader sa montuje vždy (aj bez holdera),
// requeuer len keď holder nesie bežiaceho Managera (worker off ⇒ route 404).
func TestDeadLetterOptions_Gating(t *testing.T) {
	repos := store.Repos{DeadLetters: &fakeDLQRepo{}}
	if got := deadLetterOptions(repos, nil); len(got) != 1 {
		t.Errorf("nil holder: optionov = %d, chceme 1 (len reader)", len(got))
	}
	h := newInvestigateHolder()
	h.set(dlqTestManager(&fakeInvestPort{}, &fakeDLQPort{}), &fakeInvestPort{})
	if got := deadLetterOptions(repos, h); len(got) != 2 {
		t.Errorf("holder s Managerom: optionov = %d, chceme 2 (reader + requeuer)", len(got))
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
