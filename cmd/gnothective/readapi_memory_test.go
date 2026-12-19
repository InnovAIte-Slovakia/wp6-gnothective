// investigationReadAdapter.ListInvestigationMemory — AK-7 read vrstva
// (review finding S7). Overujeme P3 odvodeninu FullBacked: fakt je plne
// podložený len keď sú plné VŠETKY jeho dôkazy (complete=true ALEBO
// full_loaded_at NOT NULL); chýbajúci dôkaz v mape (napr. už zmazaný
// retentionom) = false — úprimne, nikdy tichý true. Plus propagácia chýb
// (memory repo, evidence repo) a nekanonický UUID.
package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// errListEvidenceRepo — fakeEvidenceRepo, ktorého ListByInvestigation zlyhá
// (FullBacked sa nedá odvodiť ⇒ seam chyba, nie tiché false).
type errListEvidenceRepo struct {
	*fakeEvidenceRepo
	err error
}

func (r *errListEvidenceRepo) ListByInvestigation(context.Context, pgtype.UUID) ([]store.Evidence, error) {
	return nil, r.err
}

// memFullEvidence — dôkaz s plnou uloženou formou (complete=true).
func memFullEvidence(id pgtype.UUID) store.Evidence {
	return store.Evidence{ID: id, Complete: true}
}

// memFullLoadedEvidence — complete=false, ale full_loaded_at NOT NULL (model
// videl plnú uloženú formu — P3 predikát ho počíta ako plný).
func memFullLoadedEvidence(id pgtype.UUID) store.Evidence {
	return store.Evidence{ID: id, FullLoadedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}}
}

// memBoundedEvidence — uložená forma je bounded render a model ju nikdy nevidel
// plnú ⇒ nie je plný.
func memBoundedEvidence(id pgtype.UUID) store.Evidence {
	return store.Evidence{ID: id}
}

func TestInvestigationReadAdapterListInvestigationMemory_FullBacked(t *testing.T) {
	invID := store.NewID()
	completeID, fullLoadedID, boundedID, deletedID := store.NewID(), store.NewID(), store.NewID(), store.NewID()
	memRepo := &fakeInvestigationMemoryRepo{rows: []store.InvestigationMemory{
		{Turn: 1, Fact: "complete", EvidenceIDs: []pgtype.UUID{completeID}},
		{Turn: 2, Fact: "full_loaded_at", EvidenceIDs: []pgtype.UUID{fullLoadedID}},
		{Turn: 3, Fact: "mixed", EvidenceIDs: []pgtype.UUID{completeID, boundedID}},
		{Turn: 4, Fact: "deleted evidence", EvidenceIDs: []pgtype.UUID{deletedID}},
		{Turn: 5, Fact: "all complete", EvidenceIDs: []pgtype.UUID{completeID, fullLoadedID}},
	}}
	evRepo := &fakeEvidenceRepo{rows: []store.Evidence{
		memFullEvidence(completeID),
		memFullLoadedEvidence(fullLoadedID),
		memBoundedEvidence(boundedID),
	}}
	a := investigationReadAdapter{mem: memRepo, ev: evRepo}

	rows, err := a.ListInvestigationMemory(context.Background(), invID.String())
	if err != nil {
		t.Fatalf("ListInvestigationMemory: %v", err)
	}
	if memRepo.listInvID != invID {
		t.Fatalf("repo dostal investigation_id %v, očakávam %v", memRepo.listInvID, invID)
	}
	if len(rows) != 5 {
		t.Fatalf("riadkov = %d, očakávame 5", len(rows))
	}
	wantBacked := map[int]bool{1: true, 2: true, 3: false, 4: false, 5: true}
	for _, r := range rows {
		if got, ok := wantBacked[r.Turn]; ok && r.FullBacked != got {
			t.Errorf("turn %d: FullBacked = %v, očakávame %v", r.Turn, r.FullBacked, got)
		}
	}
	if len(rows[2].EvidenceIDs) != 2 || rows[2].EvidenceIDs[0] != completeID.String() ||
		rows[2].EvidenceIDs[1] != boundedID.String() {
		t.Errorf("turn 3 evidence ids = %v, očakávame [%s %s] v poradí",
			rows[2].EvidenceIDs, completeID.String(), boundedID.String())
	}
	if rows[0].Fact != "complete" || rows[0].Turn != 1 {
		t.Errorf("turn 1 row = %+v, očakávame Fact=complete Turn=1", rows[0])
	}
}

func TestInvestigationReadAdapterListInvestigationMemory_CreatedAtUTC(t *testing.T) {
	invID := store.NewID()
	created := time.Date(2026, 11, 4, 12, 30, 0, 0, time.FixedZone("CET", 3600))
	memRepo := &fakeInvestigationMemoryRepo{rows: []store.InvestigationMemory{{
		Turn: 1, Fact: "f", EvidenceIDs: []pgtype.UUID{store.NewID()}, CreatedAt: created,
	}}}
	a := investigationReadAdapter{mem: memRepo, ev: &fakeEvidenceRepo{}}

	rows, err := a.ListInvestigationMemory(context.Background(), invID.String())
	if err != nil {
		t.Fatalf("ListInvestigationMemory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("riadkov = %d, očakávame 1", len(rows))
	}
	if !rows[0].CreatedAt.Equal(created.UTC()) || rows[0].CreatedAt.Location() != time.UTC {
		t.Errorf("CreatedAt = %v (%v), očakávame UTC %v", rows[0].CreatedAt, rows[0].CreatedAt.Location(), created.UTC())
	}
}

func TestInvestigationReadAdapterListInvestigationMemory_Errors(t *testing.T) {
	errMem := errors.New("memory down")
	errEv := errors.New("evidence down")
	invID := store.NewID().String()
	eid := store.NewID()

	t.Run("memory_repo_error", func(t *testing.T) {
		a := investigationReadAdapter{mem: &fakeInvestigationMemoryRepo{listErr: errMem}, ev: &fakeEvidenceRepo{}}
		if _, err := a.ListInvestigationMemory(context.Background(), invID); !errors.Is(err, errMem) {
			t.Fatalf("err = %v, očakávame memory repo chybu", err)
		}
	})

	t.Run("evidence_repo_error", func(t *testing.T) {
		memRepo := &fakeInvestigationMemoryRepo{rows: []store.InvestigationMemory{{
			Turn: 1, Fact: "f", EvidenceIDs: []pgtype.UUID{eid},
		}}}
		a := investigationReadAdapter{mem: memRepo, ev: &errListEvidenceRepo{err: errEv}}
		if _, err := a.ListInvestigationMemory(context.Background(), invID); !errors.Is(err, errEv) {
			t.Fatalf("err = %v, očakávame evidence repo chybu (FullBacked sa nedá odvodiť)", err)
		}
	})

	t.Run("non_canonical_uuid", func(t *testing.T) {
		a := investigationReadAdapter{mem: &fakeInvestigationMemoryRepo{}, ev: &fakeEvidenceRepo{}}
		if _, err := a.ListInvestigationMemory(context.Background(), "not-a-uuid"); err == nil {
			t.Fatal("nekanonický UUID má vrátiť chybu")
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
