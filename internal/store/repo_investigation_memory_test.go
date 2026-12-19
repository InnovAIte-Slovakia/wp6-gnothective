// InvestigationMemoryRepository testy (review finding, Fáza 4 S1).
// investigation_memory (migrácia 000044) = modelom riadená pamäť behu:
// append-only fakty s ≥1 evidence id, chronologické čítanie (turn ASC).
// NIE correction_memory (000029) — iný koncept, preto vlastný súbor testov.
//
// Test beží nad reálnym Postgresom (testcontainers) vo vlastnej transakcii
// (withTx rollback / withCommittedTx write→COMMIT→re-read), rovnaký pattern ako
// repo_memory_correction_test.go.
package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// newMemoryEvidence — FK-voľný dôkaz patriaci investigácii (memory má ≥1
// evidence id, ale žiadny FK na evidence — ID je forenzná stopa, nie join kľúč).
func newMemoryEvidence(ctx context.Context, t *testing.T, repos store.Repos, invID pgtype.UUID) store.Evidence {
	t.Helper()
	ev := store.Evidence{
		ID: store.NewID(), InvestigationID: invID, Tool: "loki_query", Query: "q",
		Ts: testTime(0), RawResult: []byte(`{"line":"memory"}`), ResultHash: "sha256:mem",
	}
	if err := repos.Evidence.Create(ctx, ev); err != nil {
		t.Fatalf("create evidence: %v", err)
	}
	return ev
}

// TestInvestigationMemoryCRUD — write→COMMIT→re-read (ListByInvestigation +
// CountByInvestigation): round-trip všetkých stĺpcov vrátane uuid[] a
// skutočnej perzistencie po commite (AK-1: pamäť prežíva investigáciu).
func TestInvestigationMemoryCRUD(t *testing.T) {
	var wantID, wantInvID, wantEvID pgtype.UUID
	fact := "fakt-" + store.NewID().String()
	now := testTime(0)

	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			cluster := newCluster(ctx, t, repos)
			inv := newInvestigation(ctx, t, repos, cluster.ID)
			ev := newMemoryEvidence(ctx, t, repos, inv.ID)

			m := store.InvestigationMemory{
				ID:              store.NewID(),
				InvestigationID: inv.ID,
				Turn:            3,
				Fact:            fact,
				EvidenceIDs:     []pgtype.UUID{ev.ID},
				CreatedAt:       now,
			}
			if err := repos.InvestigationMemory.Create(ctx, m); err != nil {
				return fmt.Errorf("create: %w", err)
			}
			wantID, wantInvID, wantEvID = m.ID, inv.ID, ev.ID
			return nil
		},
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			got, err := repos.InvestigationMemory.ListByInvestigation(ctx, wantInvID)
			if err != nil {
				return fmt.Errorf("list by investigation: %w", err)
			}
			eq(t, "memory.list count", len(got), 1)
			eq(t, "memory.id", got[0].ID, wantID)
			eq(t, "memory.investigation_id", got[0].InvestigationID, wantInvID)
			eq(t, "memory.turn", got[0].Turn, int32(3))
			eq(t, "memory.fact", got[0].Fact, fact)
			eq(t, "memory.evidence_ids count", len(got[0].EvidenceIDs), 1)
			eq(t, "memory.evidence_ids[0]", got[0].EvidenceIDs[0], wantEvID)
			timeEq(t, "memory.created_at", got[0].CreatedAt, now)

			n, err := repos.InvestigationMemory.CountByInvestigation(ctx, wantInvID)
			if err != nil {
				return fmt.Errorf("count: %w", err)
			}
			eq(t, "memory.count", n, int64(1))

			// cleanup: committed riadky v opačnom FK poradí (memory → evidence →
			// investigation); cluster ostáva — rovnaký pattern ako
			// TestCorrectionMemoryCRUD.
			if _, err := db.Exec(ctx, `DELETE FROM investigation_memory WHERE id = $1`, wantID); err != nil {
				return err
			}
			if _, err := db.Exec(ctx, `DELETE FROM evidence WHERE id = $1`, wantEvID); err != nil {
				return err
			}
			_, err = db.Exec(ctx, `DELETE FROM investigation WHERE id = $1`, wantInvID)
			return err
		},
	)
}

// TestInvestigationMemoryListOrdering — poradie behu: turn ASC, potom
// created_at, id (rovnaký turn = dva fakty v jednom kroku); cudzia investigácia
// sa nemieša a jej count je 0.
func TestInvestigationMemoryListOrdering(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		ev := newMemoryEvidence(ctx, t, repos, inv.ID)

		// turn 5 vytvorený najskôr, turn 2 neskôr — poradie musí ísť podľa turn.
		rows := []store.InvestigationMemory{
			{ID: store.NewID(), InvestigationID: inv.ID, Turn: 5, Fact: "piaty",
				EvidenceIDs: []pgtype.UUID{ev.ID}, CreatedAt: testTime(-3 * time.Hour)},
			{ID: store.NewID(), InvestigationID: inv.ID, Turn: 2, Fact: "druhy",
				EvidenceIDs: []pgtype.UUID{ev.ID}, CreatedAt: testTime(-2 * time.Hour)},
			{ID: store.NewID(), InvestigationID: inv.ID, Turn: 9, Fact: "deviaty",
				EvidenceIDs: []pgtype.UUID{ev.ID}, CreatedAt: testTime(-1 * time.Hour)},
		}
		for _, m := range rows {
			if err := repos.InvestigationMemory.Create(ctx, m); err != nil {
				return fmt.Errorf("create turn %d: %w", m.Turn, err)
			}
		}

		got, err := repos.InvestigationMemory.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "memory.list count", len(got), 3)
		eq(t, "memory.order[0].turn", got[0].Turn, int32(2))
		eq(t, "memory.order[1].turn", got[1].Turn, int32(5))
		eq(t, "memory.order[2].turn", got[2].Turn, int32(9))
		eq(t, "memory.order[0].fact", got[0].Fact, "druhy")

		// cudzia investigácia: prázdny zoznam + count 0 (nie chyba)
		otherCluster := newCluster(ctx, t, repos)
		otherInv := newInvestigation(ctx, t, repos, otherCluster.ID)
		other, err := repos.InvestigationMemory.ListByInvestigation(ctx, otherInv.ID)
		if err != nil {
			return fmt.Errorf("list cudzia: %w", err)
		}
		eq(t, "memory.list cudzia count", len(other), 0)
		otherCount, err := repos.InvestigationMemory.CountByInvestigation(ctx, otherInv.ID)
		if err != nil {
			return fmt.Errorf("count cudzia: %w", err)
		}
		eq(t, "memory.count cudzia", otherCount, int64(0))
		return nil
	})
}

// TestInvestigationMemoryFKViolation — neexistujúca investigácia → FK violation
// (investigation_memory_investigation_fkey, ON DELETE CASCADE ako 000029).
func TestInvestigationMemoryFKViolation(t *testing.T) {
	withTxWantErr(t, "investigation_memory_investigation_fkey", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		return repos.InvestigationMemory.Create(ctx, store.InvestigationMemory{
			ID:              store.NewID(),
			InvestigationID: store.NewID(), // neexistujúca investigácia
			Turn:            1,
			Fact:            "fakt",
			EvidenceIDs:     []pgtype.UUID{store.NewID()},
			CreatedAt:       testTime(0),
		})
	})
}

// TestInvestigationMemoryRequiresEvidence — P3 kontrakt ≥1 evidence id na dvoch
// vrstvách: (1) repo guard vracia doménovú chybu bez zásahu do DB, (2) DB CHECK
// investigation_memory_evidence_ids_nonempty je poistka aj mimo repository.
func TestInvestigationMemoryRequiresEvidence(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		err := repos.InvestigationMemory.Create(ctx, store.InvestigationMemory{
			ID:              store.NewID(),
			InvestigationID: store.NewID(),
			Turn:            1,
			Fact:            "bez dôkazu",
			EvidenceIDs:     nil,
			CreatedAt:       testTime(0),
		})
		if !errors.Is(err, store.ErrInvestigationMemoryNoEvidence) {
			t.Fatalf("create bez evidence: got %v, want ErrInvestigationMemoryNoEvidence", err)
		}
		return nil
	})

	withTxWantErr(t, "investigation_memory_evidence_ids_nonempty", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		// repo vrstva obídená — CHECK musí držať aj pri priamom INSERTe.
		_, err := db.Exec(ctx,
			`INSERT INTO investigation_memory (id, investigation_id, turn, fact, evidence_ids)
			 VALUES ($1, $2, 1, 'bez', '{}'::uuid[])`,
			store.NewID(), inv.ID)
		return err
	})
}

// Generated/modified by AI Kilo, used model ornith-1.5
