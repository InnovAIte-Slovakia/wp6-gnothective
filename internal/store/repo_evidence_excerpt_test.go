// Store testy item-bound excerptu dôkazu (UI-11, vlna F3).
//
// PREČO tu a nie v api: väzba `evidence.investigation_id` a normalizácia
// medzier (K-11) sú VÝHRADNE vec SQL — api vrstva (a jej fake seam) ich
// overiť nevie, api navyše nesmie importovať store (§4.5). Preto
// handler matrix (404 cudzí / 200 vlastný / 200 prázdny) žije v
// internal/api/gui_reviewqueue_test.go a SEM patrí SQL sémantika:
//   - cudzí dôkaz (riadok existuje, iná investigácia) ⇒ EvidenceExcerptForeign;
//   - neexistujúci dôkaz (retention) ⇒ EvidenceExcerptMissing;
//   - vlastný dôkaz ⇒ EvidenceExcerptBound + normalizovaný bounded text;
//   - K-11: "a\t\nsb" ⇒ "a sb" (písmeno s ZOSTÁVA; regresná AK #11 —
//     `E'\s+'` by ho zjedlo, preto `[[:space:]]+`);
//   - trim 2000 znakov (DS-08: do UI nikdy netečie plný 256 KB payload);
//   - COALESCE(raw_result->>'text', raw_result::text): kľúč "text" má prednosť,
//     bez neho sa berie celý jsonb text (seed má práve tento tvar).
//
// Harness: main_test.go (requirePool + withTx = izolácia v transakcii, rollback
// na konci; bez Dockera/DSN sa test skipne — pitfall note hlasný skip v CI).
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// newBoundEvidence — dôkaz s daným raw_result v danej investigácii.
func newBoundEvidence(ctx context.Context, t *testing.T, repos store.Repos,
	invID pgtype.UUID, raw string,
) store.Evidence {
	t.Helper()
	ev := store.Evidence{
		ID:              store.NewID(),
		InvestigationID: invID,
		Tool:            "orbit_query",
		Query:           "flow=availability",
		Ts:              testTime(-time.Hour),
		RawResult:       []byte(raw),
		ResultHash:      "hash-" + store.NewID().String(),
	}
	// Create posiela raw_result cez jsonbParam (DB validuje JSON).
	if err := repos.Evidence.Create(ctx, ev); err != nil {
		t.Fatalf("create evidence: %v", err)
	}
	return ev
}

// TestEvidenceExcerptBound — SQL väzba + K-11 normalizácia + trim.
func TestEvidenceExcerptBound(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		own := newInvestigation(ctx, t, repos, cluster.ID)
		other := newInvestigation(ctx, t, repos, cluster.ID)

		// K-11 regresná vzorka: tabulátor + nový riadok medzi "a" a "sb".
		// Očakávaný výstup "a sb" — písmeno s MUSÍ zostať (E'\s+' by ho zjedol).
		white := newBoundEvidence(ctx, t, repos, own.ID, `{"text":"a\t\nsb"}`)
		// Trim 2000: 3000 znakov "x" (bez medzier) sa musí orezať na 2000.
		long := newBoundEvidence(ctx, t, repos, own.ID, `{"text":"`+strings.Repeat("x", 3000)+`"}`)
		// Fallback bez kľúča "text": celý jsonb text (tvar seedu).
		seedLike := newBoundEvidence(ctx, t, repos, own.ID,
			`{"rows":1,"note":"gui-m7-seed synthetic evidence"}`)
		// Cudzí dôkaz: patrí INEJ investigácii.
		foreign := newBoundEvidence(ctx, t, repos, other.ID, `{"text":"cudzia investigácia"}`)

		// 1. vlastný dôkaz → Bound + normalizované medzery ("a sb", s zachované).
		ex, binding, err := repos.EvidenceExcerpt.EvidenceExcerptBound(ctx, own.ID, white.ID)
		if err != nil {
			return err
		}
		if binding != store.EvidenceExcerptBound {
			t.Fatalf("vlastný dôkaz: binding = %v, žiadané Bound", binding)
		}
		if ex.Text != "a sb" {
			t.Fatalf("K-11 normalizácia = %q, žiadané %q (E'\\s+' by zjedol písmeno s)", ex.Text, "a sb")
		}
		if ex.Tool != "orbit_query" {
			t.Errorf("tool = %q, žiadané orbit_query", ex.Tool)
		}
		if !ex.ID.Valid || ex.ID != white.ID {
			t.Errorf("fragment nesie id dôkazu: got %v, want %v", ex.ID, white.ID)
		}

		// 2. trim 2000 (DS-08).
		exLong, _, err := repos.EvidenceExcerpt.EvidenceExcerptBound(ctx, own.ID, long.ID)
		if err != nil {
			return err
		}
		if len([]rune(exLong.Text)) != 2000 {
			t.Fatalf("trim excerptu = %d znakov, žiadané 2000", len([]rune(exLong.Text)))
		}

		// 3. fallback na raw_result::text (seed tvar bez "text").
		exSeed, _, err := repos.EvidenceExcerpt.EvidenceExcerptBound(ctx, own.ID, seedLike.ID)
		if err != nil {
			return err
		}
		if !strings.Contains(exSeed.Text, "gui-m7-seed synthetic evidence") {
			t.Errorf("fallback COALESCE(raw_result::text) = %q, chýba seed text", exSeed.Text)
		}

		// 4. cudzí dôkaz → Foreign (volajúci → 404, nikdy iný excerpt).
		_, binding, err = repos.EvidenceExcerpt.EvidenceExcerptBound(ctx, own.ID, foreign.ID)
		if err != nil {
			return err
		}
		if binding != store.EvidenceExcerptForeign {
			t.Fatalf("cudzí dôkaz: binding = %v, žiadané Foreign", binding)
		}

		// 5. neexistujúci dôkaz → Missing (volajúci → 200 „dôkaz nedostupný").
		_, binding, err = repos.EvidenceExcerpt.EvidenceExcerptBound(ctx, own.ID, store.NewID())
		if err != nil {
			return err
		}
		if binding != store.EvidenceExcerptMissing {
			t.Fatalf("neexistujúci dôkaz: binding = %v, žiadané Missing", binding)
		}

		// 6. neexistujúca investigácia s existujúcim dôkazom → Foreign
		// (dôkaz existuje, ale nie pod touto investigáciou; SQL väzba rozhoduje).
		_, binding, err = repos.EvidenceExcerpt.EvidenceExcerptBound(ctx, store.NewID(), white.ID)
		if err != nil {
			return err
		}
		if binding != store.EvidenceExcerptForeign {
			t.Fatalf("cudzia investigácia: binding = %v, žiadané Foreign", binding)
		}

		// 7. ErrNotFound NIE JE návratová hodnota — stav nesie binding
		// (volajúci nesmie rozlišovať 404/200 cez chybový reťazec).
		if errors.Is(err, store.ErrNotFound) {
			t.Fatalf("EvidenceExcerptBound nesmie vracať ErrNotFound pre väzbový miss")
		}
		return nil
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
