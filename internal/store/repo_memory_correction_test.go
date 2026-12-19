// CorrectionMemoryRepository CRUD + matching query testy (requirement
// Fáza 4 S2). correction_memory (migrácia 000029) = korekčná pamäť vznikajúca
// pri "incorrect" feedbacku; injectuje sa do LLM kontextu nových vyšetrovaní
// rovnakého typu (exaktná pattern_signature = fingerprint zhoda, category ako
// fallback), žiadny unique constraint (viac korekcií za signature = história).
//
// Test beží nad reálnym Postgresom (testcontainers) vo vlastnej transakcii
// (withTx rollback / withCommittedTx write→COMMIT→re-read), rovnaký pattern
// ako ostatné CRUD testy v balíku (repo_crud_test.go).
package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// newCorrectionInvestigation — FK rodič correction_memory riadku. correction_memory
// nemá vlastný cluster-reťazec, preto stačí jeden cluster + investigácia.
func newCorrectionInvestigation(ctx context.Context, t *testing.T, repos store.Repos) store.Investigation {
	t.Helper()
	c := store.ProblemCluster{
		ID:        store.NewID(),
		Category:  "dns",
		CreatedAt: testTime(0),
		UpdatedAt: testTime(0),
	}
	if err := repos.Clusters.Create(ctx, c); err != nil {
		t.Fatalf("create cluster: %v", err)
	}
	inv := store.Investigation{
		ID:               store.NewID(),
		ProblemClusterID: c.ID,
		State:            "reported",
		Attempt:          1,
	}
	if err := repos.Investigations.Create(ctx, inv); err != nil {
		t.Fatalf("create investigation: %v", err)
	}
	return inv
}

// TestCorrectionMemoryCRUD — happy path: write→COMMIT→re-read (Get), round-trip
// všetkých stĺpcov vrátane evidence default a ListByInvestigation.
func TestCorrectionMemoryCRUD(t *testing.T) {
	var wantID pgtype.UUID
	var wantInvID pgtype.UUID
	now := testTime(0)
	sig := "sig-" + store.NewID().String()

	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			inv := newCorrectionInvestigation(ctx, t, repos)
			cm := store.CorrectionMemory{
				ID:               store.NewID(),
				InvestigationID:  inv.ID,
				PatternSignature: store.Text(sig),
				Category:         store.Text("dns"),
				OriginalVerdict:  store.Text("auth"),
				CorrectedVerdict: store.Text("certs"),
				CorrectionText:   store.NullText(),
				Evidence:         nil, // NOT NULL DEFAULT '{}' → read back '{}'
				CreatedBy:        "editor-1",
				CreatedAt:        now,
			}
			if err := repos.CorrectionMemory.Create(ctx, cm); err != nil {
				return fmt.Errorf("create: %w", err)
			}
			wantID = cm.ID
			wantInvID = inv.ID
			return nil
		},
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			got, err := repos.CorrectionMemory.Get(ctx, wantID)
			if err != nil {
				return fmt.Errorf("get: %w", err)
			}
			eq(t, "correction.investigation_id", got.InvestigationID, wantInvID)
			eq(t, "correction.pattern_signature", got.PatternSignature.String, sig)
			eq(t, "correction.pattern_signature valid", got.PatternSignature.Valid, true)
			eq(t, "correction.category", got.Category.String, "dns")
			eq(t, "correction.original_verdict", got.OriginalVerdict.String, "auth")
			eq(t, "correction.corrected_verdict", got.CorrectedVerdict.String, "certs")
			eq(t, "correction.correction_text NULL", got.CorrectionText.Valid, false)
			eq(t, "correction.created_by", got.CreatedBy, "editor-1")
			timeEq(t, "correction.created_at", got.CreatedAt, now)
			jsonEq(t, "correction.evidence default '{}'", got.Evidence, "{}")

			byInv, err := repos.CorrectionMemory.ListByInvestigation(ctx, wantInvID)
			if err != nil {
				return fmt.Errorf("list by investigation: %w", err)
			}
			eq(t, "correction.list_by_investigation count", len(byInv), 1)

			// cleanup: committed riadky po overení odstrániť v opačnom FK poradí
			// (correction_memory → investigation; cluster ostáva — rovnaký
			// pattern ako TestTxCommitInvestigationAndEventPersists). withCommittedTx
			// inak commituje do zdieľanej gnothective_test DB a riadky unikajú
			// do testov počítajúcich investigácie (repo_readapi_test.go).
			if _, err := db.Exec(ctx, `DELETE FROM correction_memory WHERE id = $1`, wantID); err != nil {
				return err
			}
			_, err = db.Exec(ctx, `DELETE FROM investigation WHERE id = $1`, wantInvID)
			return err
		},
	)
}

// TestCorrectionMemoryListForSignatures — exaktná membership WHERE pattern_signature
// = ANY($1): zhoda viacerých síg, ignorovanie iných, prázdny slice → nil (bez DB),
// poradie DESC (recent-first).
func TestCorrectionMemoryListForSignatures(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		inv := newCorrectionInvestigation(ctx, t, repos)

		sigA := "sig-alpha"
		sigB := "sig-beta"
		// tri riadky: dva so sig-alpha (rôzny čas → ORDER BY created_at DESC overenie),
		// jeden so sig-beta. created_at explicitne a JEDENKRÁT capture-nuté (time.Now()
		// by inak medzi insertom a aserciou pokročil → falošný rozdiel, testTime).
		tMinus3h := testTime(-3 * time.Hour)
		tMinus2h := testTime(-2 * time.Hour)
		tMinus1h := testTime(-1 * time.Hour)
		rows := []store.CorrectionMemory{
			{ID: store.NewID(), InvestigationID: inv.ID, PatternSignature: store.Text(sigA), Category: store.Text("dns"), CreatedBy: "e", CreatedAt: tMinus3h},
			{ID: store.NewID(), InvestigationID: inv.ID, PatternSignature: store.Text(sigA), Category: store.Text("dns"), CreatedBy: "e", CreatedAt: tMinus1h},
			{ID: store.NewID(), InvestigationID: inv.ID, PatternSignature: store.Text(sigB), Category: store.Text("conn"), CreatedBy: "e", CreatedAt: tMinus2h},
		}
		for _, r := range rows {
			if err := repos.CorrectionMemory.Create(ctx, r); err != nil {
				return fmt.Errorf("create: %w", err)
			}
		}

		// žiadané sig-alpha + neznáme sig-omega → vráti IBA sig-alpha, DESC podľa created_at
		got, err := repos.CorrectionMemory.ListForSignatures(ctx, []string{sigA, "sig-omega"})
		if err != nil {
			return fmt.Errorf("list for signatures: %w", err)
		}
		eq(t, "list_for_signatures count (iba sig-alpha)", len(got), 2)
		eq(t, "list_for_signatures [0] sig", got[0].PatternSignature.String, sigA)
		timeEq(t, "list_for_signatures [0] created_at (-1h, recent-first)", got[0].CreatedAt, tMinus1h)
		timeEq(t, "list_for_signatures [1] created_at (-3h)", got[1].CreatedAt, tMinus3h)

		// žiadna zhoda → prázdne (nie chyba)
		none, err := repos.CorrectionMemory.ListForSignatures(ctx, []string{"sig-nope"})
		if err != nil {
			return fmt.Errorf("list for signatures none: %w", err)
		}
		eq(t, "list_for_signatures no-match count", len(none), 0)

		// prázdny slice → nil, nil BEZ zásahu do DB (documentovaný guard)
		empty, err := repos.CorrectionMemory.ListForSignatures(ctx, []string{})
		if err != nil {
			return fmt.Errorf("list for signatures empty: %w", err)
		}
		if empty != nil {
			t.Fatalf("list_for_signatures empty slice: got %#v, want nil", empty)
		}
		return nil
	})
}

// TestCorrectionMemoryListForCategory — category match (fallback matching) +
// no-match → prázdne.
func TestCorrectionMemoryListForCategory(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		inv := newCorrectionInvestigation(ctx, t, repos)

		rows := []store.CorrectionMemory{
			{ID: store.NewID(), InvestigationID: inv.ID, Category: store.Text("dns"), CreatedBy: "e", CreatedAt: testTime(0)},
			{ID: store.NewID(), InvestigationID: inv.ID, Category: store.Text("conn"), CreatedBy: "e", CreatedAt: testTime(0)},
			{ID: store.NewID(), InvestigationID: inv.ID, Category: store.NullText(), CreatedBy: "e", CreatedAt: testTime(0)}, // category NULL
		}
		for _, r := range rows {
			if err := repos.CorrectionMemory.Create(ctx, r); err != nil {
				return fmt.Errorf("create: %w", err)
			}
		}

		dns, err := repos.CorrectionMemory.ListForCategory(ctx, "dns")
		if err != nil {
			return fmt.Errorf("list for category dns: %w", err)
		}
		eq(t, "list_for_category dns count", len(dns), 1)
		eq(t, "list_for_category dns value", dns[0].Category.String, "dns")

		none, err := repos.CorrectionMemory.ListForCategory(ctx, "nonexistent")
		if err != nil {
			return fmt.Errorf("list for category none: %w", err)
		}
		eq(t, "list_for_category no-match count", len(none), 0)
		return nil
	})
}

// TestCorrectionMemoryFKViolation — insert s neexistujúcim investigation_id →
// FK violation (investigation_id REFERENCES investigation ON DELETE CASCADE).
func TestCorrectionMemoryFKViolation(t *testing.T) {
	withTxWantErr(t, "correction_memory_investigation_fkey", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		return repos.CorrectionMemory.Create(ctx, store.CorrectionMemory{
			ID:               store.NewID(),
			InvestigationID:  store.NewID(), // neexistujúca investigácia
			PatternSignature: store.Text("sig-x"),
			Category:         store.Text("dns"),
			CreatedBy:        "e",
			CreatedAt:        testTime(0),
		})
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
