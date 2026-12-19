// Idempotentný hypothesis upsert + reconcile (S1 — AK-2/AK-4).
//
// UpsertAll je zápis "tabuľka = posledný zoznam": opakovaný beh musí nechať
// tabuľku presne v tvare vstupného slice — druhé volanie prepíše hodnoty na
// mieste (žiadne duplicity) a skrátený/prázdny zoznam zmaže zvyšné riadky.
// Testy bežia v withTx (db = pgx.Tx, rollback), takže zároveň dokazujú
// kontrakt DS-05: metóda funguje nad transakciou a sama ju nezačína.
package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// hypFixture — Hn pre UpsertAll: ord sa odvodzuje z poradia v slice, preto ho
// fixture zámerne nevyplňuje; ID je nové (nový riadok potrebuje PK).
func hypFixture(text, status string) store.Hypothesis {
	return store.Hypothesis{
		ID:     store.NewID(),
		Text:   text,
		Status: status,
	}
}

// TestHypothesisUpsertAllIdempotent — AK-2: dva behy nad tou istou množinou
// nesmú vytvoriť duplicity; hodnoty po druhom behu vyhrávajú, id riadkov
// (identita) ostávajú stabilné.
func TestHypothesisUpsertAllIdempotent(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)

		first := []store.Hypothesis{
			hypFixture("H1 prvý beh", "UNRESOLVED"),
			hypFixture("H2 prvý beh", "UNRESOLVED"),
		}
		if err := repos.Hypotheses.UpsertAll(ctx, inv.ID, first); err != nil {
			return fmt.Errorf("prvý upsert: %w", err)
		}

		second := []store.Hypothesis{
			{ID: first[0].ID, Text: "H1 druhý beh", Status: "PROVEN",
				EvidenceIDs: []pgtype.UUID{store.NewID()}, Reason: store.Text("zhoda s dôkazom")},
			{ID: first[1].ID, Text: "H2 druhý beh", Status: "ELIMINATED"},
		}
		if err := repos.Hypotheses.UpsertAll(ctx, inv.ID, second); err != nil {
			return fmt.Errorf("druhý upsert: %w", err)
		}

		list, err := repos.Hypotheses.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "po dvoch behoch počet riadkov", len(list), 2)
		eq(t, "H1 ord z poradia slice", list[0].Ord, int32(1))
		eq(t, "H1 id je stabilné", list[0].ID, first[0].ID)
		eq(t, "H1 text = druhý beh", list[0].Text, "H1 druhý beh")
		eq(t, "H1 status = druhý beh", list[0].Status, "PROVEN")
		eq(t, "H1 evidence_ids = druhý beh", len(list[0].EvidenceIDs), 1)
		eq(t, "H1 reason = druhý beh", list[0].Reason, store.Text("zhoda s dôkazom"))
		eq(t, "H2 ord z poradia slice", list[1].Ord, int32(2))
		eq(t, "H2 text = druhý beh", list[1].Text, "H2 druhý beh")
		eq(t, "H2 status = druhý beh", list[1].Status, "ELIMINATED")
		return nil
	})
}

// TestHypothesisUpsertAllReconcilesShrunkSet — AK-4: upsert 3 → upsert 2 —
// ord=3 nesmie zostať (tabuľka presne zrkadlí posledný slice).
func TestHypothesisUpsertAllReconcilesShrunkSet(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)

		three := []store.Hypothesis{
			hypFixture("H1", "UNRESOLVED"),
			hypFixture("H2", "UNRESOLVED"),
			hypFixture("H3", "UNRESOLVED"),
		}
		if err := repos.Hypotheses.UpsertAll(ctx, inv.ID, three); err != nil {
			return fmt.Errorf("upsert 3: %w", err)
		}

		two := []store.Hypothesis{
			{ID: three[0].ID, Text: "H1 po skrátení", Status: "PROVEN"},
			{ID: three[1].ID, Text: "H2 po skrátení", Status: "UNRESOLVED"},
		}
		if err := repos.Hypotheses.UpsertAll(ctx, inv.ID, two); err != nil {
			return fmt.Errorf("upsert 2: %w", err)
		}

		list, err := repos.Hypotheses.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "po skrátení počet riadkov", len(list), 2)
		eq(t, "H1 text po skrátení", list[0].Text, "H1 po skrátení")
		eq(t, "H2 text po skrátení", list[1].Text, "H2 po skrátení")

		var leftover int
		if err := db.QueryRow(ctx,
			`SELECT count(*) FROM hypothesis WHERE investigation_id = $1 AND ord > 2`, inv.ID).
			Scan(&leftover); err != nil {
			return fmt.Errorf("count ord>2: %w", err)
		}
		eq(t, "žiadny zvyšný riadok ord>2", leftover, 0)
		return nil
	})
}

// TestHypothesisUpsertAllEmptyClears — prázdny slice: žiadna chyba a reconcile
// zmaže všetky riadky investigácie (investigation so zero hypotézami = zero rows).
func TestHypothesisUpsertAllEmptyClears(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)

		two := []store.Hypothesis{hypFixture("H1", "UNRESOLVED"), hypFixture("H2", "UNRESOLVED")}
		if err := repos.Hypotheses.UpsertAll(ctx, inv.ID, two); err != nil {
			return fmt.Errorf("upsert 2: %w", err)
		}
		if err := repos.Hypotheses.UpsertAll(ctx, inv.ID, nil); err != nil {
			return fmt.Errorf("prázdny upsert: %w", err)
		}

		list, err := repos.Hypotheses.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "po prázdnom upserte počet riadkov", len(list), 0)
		return nil
	})
}

// TestHypothesisUpsertAllAbandonedPreservesOrdAndIdentity — review finding #218 nález 7
// ABANDONED (CHECK rozšírený migráciou 000040) prejde UpsertAll a close-hook
// rewrite ACTIVE → ABANDONED mení len status + reason. Ord, ID, text,
// evidence_ids aj quoted_evidence ostávajú tie isté — inak by rewrite
// (ListByInvestigation → UpsertAll) stratil alebo prehodil riadky (ord law).
func TestHypothesisUpsertAllAbandonedPreservesOrdAndIdentity(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)

		evID := store.NewID()
		before := []store.Hypothesis{
			{
				ID: store.NewID(), Text: "H1 survivor", Status: "ACTIVE",
				EvidenceIDs:    []pgtype.UUID{evID},
				QuotedEvidence: []byte(`[{"text":"snippet"}]`),
			},
			{ID: store.NewID(), Text: "H2 proven", Status: "PROVEN", Reason: store.Text("dôvod")},
		}
		if err := repos.Hypotheses.UpsertAll(ctx, inv.ID, before); err != nil {
			return fmt.Errorf("počiatočný upsert: %w", err)
		}

		// Rewrite presne tak, ako ho robí close hook: rovnaké poradie aj ID,
		// len ACTIVE riadok dostane ABANDONED + reason.
		after := []store.Hypothesis{
			{
				ID: before[0].ID, Text: before[0].Text, Status: "ABANDONED",
				EvidenceIDs:    before[0].EvidenceIDs,
				QuotedEvidence: before[0].QuotedEvidence,
				Reason:         store.Text("abandoned_on_close: test"),
			},
			before[1],
		}
		if err := repos.Hypotheses.UpsertAll(ctx, inv.ID, after); err != nil {
			return fmt.Errorf("rewrite na ABANDONED: %w", err)
		}

		list, err := repos.Hypotheses.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "po rewrite počet riadkov", len(list), 2)
		eq(t, "ABANDONED prešlo CHECK", list[0].Status, "ABANDONED")
		eq(t, "ord zostáva z poradia slice", list[0].Ord, int32(1))
		eq(t, "ID riadku je stabilné", list[0].ID, before[0].ID)
		eq(t, "text sa nemení", list[0].Text, "H1 survivor")
		eq(t, "evidence_ids sa nemení", len(list[0].EvidenceIDs), 1)
		eq(t, "evidence id hodnota", list[0].EvidenceIDs[0], evID)
		eq(t, "reason = abandonment text", list[0].Reason, store.Text("abandoned_on_close: test"))

		var quotes []struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(list[0].QuotedEvidence, &quotes); err != nil {
			return fmt.Errorf("quoted_evidence nie je JSON pole: %w", err)
		}
		eq(t, "quoted_evidence sa nemení", len(quotes), 1)
		eq(t, "quoted_evidence text", quotes[0].Text, "snippet")

		eq(t, "PROVEN riadok ostáva", list[1].Status, "PROVEN")
		eq(t, "PROVEN ord ostáva", list[1].Ord, int32(2))
		eq(t, "PROVEN ID ostáva", list[1].ID, before[1].ID)
		eq(t, "PROVEN reason ostáva", list[1].Reason, store.Text("dôvod"))
		return nil
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
