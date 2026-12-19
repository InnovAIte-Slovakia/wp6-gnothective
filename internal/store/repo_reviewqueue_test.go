// review_queue — testy repozitára (review finding S-R2/S-R3, F-404).
//
// Pokrývajú: round-trip enqueue/list/get, idempotenciu (pending sa obnoví,
// resolved sa NIKDY nevzkriesi — AK-critical), Resolve + ErrReviewAlreadyResolved,
// ExpireDue s injektovaným časom (AK-4: bez spánia, čas sa posúva vstupom)
// a S-R4 kalibráciu.
package store_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// reviewBaseTime — pevná kotva; expires_at = created_at + 7 dní musí vyjsť
// presne, preto žiadne time.Now() v očakávaniach.
var reviewBaseTime = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

// newReviewInvestigation — FK rodič review_queue (cluster + investigation).
func newReviewInvestigation(ctx context.Context, t *testing.T, repos store.Repos) pgtype.UUID {
	t.Helper()
	cluster := newCluster(ctx, t, repos)
	return newInvestigation(ctx, t, repos, cluster.ID).ID
}

// enqueueDisputed — sporné PROVEN (S-R3): objection + ID evidence.
func enqueueDisputed(ctx context.Context, t *testing.T, repos store.Repos,
	invID pgtype.UUID, statement string, createdAt time.Time,
) error {
	t.Helper()
	return repos.ReviewQueue.EnqueueReportReview(ctx, store.ReviewQueueRow{
		InvestigationID:          invID,
		Kind:                     store.ReviewKindDisputedProven,
		Statement:                statement,
		VerifierObjection:        store.Text("claim nemá podloženú citáciu v eventoch"),
		ContradictingEvidenceIDs: []string{"ev-backing-1", "ev-backing-2"},
		CreatedAt:                createdAt,
	})
}

// resolvedReview — enqueue + Resolve, vráti ID riadku. Pending sa hľadá podľa
// investigation_id, nie podľa poradia fronty (testy bežia v jednej tx, fronta
// môže obsahovať iné pending body).
func resolvedReview(ctx context.Context, t *testing.T, repos store.Repos,
	invID pgtype.UUID, action string,
) pgtype.UUID {
	t.Helper()
	if err := enqueueDisputed(ctx, t, repos, invID, "tvrdí PROVEN", reviewBaseTime); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	pending, err := repos.ReviewQueue.List(ctx, store.ReviewQueueFilter{
		Status: store.ReviewStatusPending,
		Kind:   store.ReviewKindDisputedProven,
	})
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	for _, row := range pending {
		if row.InvestigationID != invID {
			continue
		}
		if err := repos.ReviewQueue.Resolve(ctx, row.ID, action, "reviewer@example", "rozhodnuté"); err != nil {
			t.Fatalf("resolve: %v", err)
		}
		return row.ID
	}
	t.Fatalf("pending review pre investigation %v sa nenašiel", invID)
	return pgtype.UUID{}
}

// TestReviewQueueEnqueueRoundTrip — disputed: round-trip enqueue → ListPending
// → Get vrátane expires_at = created_at + 7 dní (S-R3 TTL) a objection stopa.
func TestReviewQueueEnqueueRoundTrip(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)

		if err := enqueueDisputed(ctx, t, repos, invID, "root cause je X", reviewBaseTime); err != nil {
			return err
		}
		pending, err := repos.ReviewQueue.ListPending(ctx, 10)
		if err != nil {
			return err
		}
		if len(pending) != 1 {
			t.Fatalf("pending n = %d, čakané 1", len(pending))
		}
		got, err := repos.ReviewQueue.Get(ctx, pending[0].ID)
		if err != nil {
			return err
		}
		if got.Kind != store.ReviewKindDisputedProven || got.Status != store.ReviewStatusPending {
			t.Fatalf("kind/status = %q/%q", got.Kind, got.Status)
		}
		if got.Statement != "root cause je X" || !got.VerifierObjection.Valid {
			t.Fatalf("statement/objection = %q/%v", got.Statement, got.VerifierObjection.Valid)
		}
		if len(got.ContradictingEvidenceIDs) != 2 {
			t.Fatalf("contradicting evidence n = %d, čakané 2", len(got.ContradictingEvidenceIDs))
		}
		if got.Survivors != nil {
			t.Fatalf("disputed nesie survivors jsonb: %s", got.Survivors)
		}
		if got.Action.Valid || got.Reason.Valid || got.ResolvedAt.Valid {
			t.Fatalf("pending riadok má terminálne polia: action=%v reason=%v resolved_at=%v",
				got.Action.Valid, got.Reason.Valid, got.ResolvedAt.Valid)
		}
		wantExpiry := reviewBaseTime.Add(store.ReviewDisputeTTL)
		if !got.ExpiresAt.Valid || !got.ExpiresAt.Time.Equal(wantExpiry) {
			t.Fatalf("expires_at = %v, čakané %s", got.ExpiresAt, wantExpiry.Format(time.RFC3339))
		}
		return nil
	})
}

// TestReviewQueueUnprovenFindingNoTTL — cenný nález (S-R2): survivors snapshot
// prejde round-tripom, expires_at ostáva NULL (S-R3 TTL sa naň nevzťahuje).
func TestReviewQueueUnprovenFindingNoTTL(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)

		survivors := []byte(`[{"id":"hyp-1","evidence_ids":["ev-1","ev-2"]},{"id":"hyp-2","evidence_ids":["ev-3"]}]`)
		if err := repos.ReviewQueue.EnqueueReportReview(ctx, store.ReviewQueueRow{
			InvestigationID: invID,
			Kind:            store.ReviewKindUnprovenFinding,
			Statement:       "dve podložené hypotézy",
			Survivors:       survivors,
			CreatedAt:       reviewBaseTime,
		}); err != nil {
			return err
		}
		pending, err := repos.ReviewQueue.ListPending(ctx, 10)
		if err != nil || len(pending) != 1 {
			t.Fatalf("list pending: %v (n=%d)", err, len(pending))
		}
		got := pending[0]
		if got.ExpiresAt.Valid {
			t.Fatalf("unproven nesie expires_at = %v (TTL nemá mať)", got.ExpiresAt.Time)
		}
		if got.VerifierObjection.Valid || got.ContradictingEvidenceIDs != nil {
			t.Fatalf("unproven nesie disputed polia: objection=%v evidence=%v",
				got.VerifierObjection.Valid, got.ContradictingEvidenceIDs)
		}
		if len(got.Survivors) == 0 {
			t.Fatal("unproven snapshot survivors chýba")
		}
		if !containsAll(string(got.Survivors), `"hyp-1"`, `"ev-3"`) {
			t.Fatalf("survivors snapshot = %s", got.Survivors)
		}
		return nil
	})
}

// containsAll — jsonb normalizuje medzery, preto sa snapshot overuje obsahovo.
func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

// TestReviewQueueEnqueueIdempotentRefreshesPending — druhý enqueue toho istého
// (investigation, kind) pending riadok OBNOVÍ (statement/survivors/expires_at),
// ID ostáva pôvodné a riadok ostáva jediný (UNIQUE).
func TestReviewQueueEnqueueIdempotentRefreshesPending(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)

		if err := enqueueDisputed(ctx, t, repos, invID, "prvé znenie", reviewBaseTime); err != nil {
			return err
		}
		first, err := repos.ReviewQueue.ListPending(ctx, 10)
		if err != nil || len(first) != 1 {
			t.Fatalf("prvý list: %v (n=%d)", err, len(first))
		}

		later := reviewBaseTime.Add(time.Hour)
		if err := enqueueDisputed(ctx, t, repos, invID, "druhé znenie", later); err != nil {
			return err
		}
		second, err := repos.ReviewQueue.ListPending(ctx, 10)
		if err != nil || len(second) != 1 {
			t.Fatalf("druhý list: %v (n=%d)", err, len(second))
		}
		if second[0].ID != first[0].ID {
			t.Fatalf("re-enqueue zmenil ID: %v → %v", first[0].ID, second[0].ID)
		}
		if second[0].Statement != "druhé znenie" {
			t.Fatalf("statement sa neobnovil: %q", second[0].Statement)
		}
		wantExpiry := later.Add(store.ReviewDisputeTTL)
		if !second[0].ExpiresAt.Valid || !second[0].ExpiresAt.Time.Equal(wantExpiry) {
			t.Fatalf("expires_at sa neobnovil: %v, čakané %s", second[0].ExpiresAt, wantExpiry.Format(time.RFC3339))
		}
		return nil
	})
}

// TestReviewQueueResolvedRowNeverResurrected — AK-critical: po rozhodnutí
// re-enqueue NESMIE vzkriesiť riadok. Status/action/actor/note/statement
// ostávajú z rozhodnutia, pending fronta ostáva prázdna.
func TestReviewQueueResolvedRowNeverResurrected(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)
		id := resolvedReview(ctx, t, repos, invID, store.ReviewActionConfirmProven)

		if err := enqueueDisputed(ctx, t, repos, invID, "re-run chce prepísať", reviewBaseTime.Add(2*time.Hour)); err != nil {
			return err
		}

		got, err := repos.ReviewQueue.Get(ctx, id)
		if err != nil {
			return err
		}
		if got.Status != store.ReviewStatusResolved {
			t.Fatalf("status po re-enqueue = %q, čakané %q", got.Status, store.ReviewStatusResolved)
		}
		if !got.Action.Valid || got.Action.String != store.ReviewActionConfirmProven {
			t.Fatalf("action po re-enqueue = %v", got.Action)
		}
		if got.Statement != "tvrdí PROVEN" {
			t.Fatalf("re-enqueue prepísal statement rozhodnutého riadku: %q", got.Statement)
		}
		if got.Actor != "reviewer@example" || got.Note != "rozhodnuté" {
			t.Fatalf("audit stopa prepísaná: actor=%q note=%q", got.Actor, got.Note)
		}
		pending, err := repos.ReviewQueue.ListPending(ctx, 10)
		if err != nil {
			return err
		}
		if len(pending) != 0 {
			t.Fatalf("rozhodnutý riadok sa vrátil do pending fronty (n=%d)", len(pending))
		}
		return nil
	})
}

// TestReviewQueueResolveAndConflict — happy Resolve vyplní action/actor/note/
// resolved_at; druhý Resolve = ErrReviewAlreadyResolved; cudzie ID = ErrNotFound.
func TestReviewQueueResolveAndConflict(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)
		id := resolvedReview(ctx, t, repos, invID, store.ReviewActionDowngradeUnresolved)

		got, err := repos.ReviewQueue.Get(ctx, id)
		if err != nil {
			return err
		}
		if got.Status != store.ReviewStatusResolved || !got.ResolvedAt.Valid {
			t.Fatalf("resolved stav = %q resolved_at=%v", got.Status, got.ResolvedAt.Valid)
		}
		if got.Action.String != store.ReviewActionDowngradeUnresolved {
			t.Fatalf("action = %q", got.Action.String)
		}

		err = repos.ReviewQueue.Resolve(ctx, id, store.ReviewActionConfirmProven, "iný", "prepis")
		if !errors.Is(err, store.ErrReviewAlreadyResolved) {
			t.Fatalf("druhý Resolve = %v, čakané ErrReviewAlreadyResolved", err)
		}
		err = repos.ReviewQueue.Resolve(ctx, store.NewID(), store.ReviewActionConfirmProven, "x", "y")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("neexistujúce ID = %v, čakané ErrNotFound", err)
		}
		return nil
	})
}

// TestReviewQueueExpireDue — AK-4: čas sa posúva parametrom (žiadny sleep).
// Vyprší len disputed_proven s expires_at <= now; unproven (bez TTL) a budúci
// disputed ostávajú pending; druhý beh už nič nevyprší.
func TestReviewQueueExpireDue(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		dueInv := newReviewInvestigation(ctx, t, repos)
		futureInv := newReviewInvestigation(ctx, t, repos)
		findingInv := newReviewInvestigation(ctx, t, repos)

		if err := enqueueDisputed(ctx, t, repos, dueInv, "vyprší", reviewBaseTime); err != nil {
			return err
		}
		if err := enqueueDisputed(ctx, t, repos, futureInv, "ostane", reviewBaseTime.Add(8*24*time.Hour)); err != nil {
			return err
		}
		if err := repos.ReviewQueue.EnqueueReportReview(ctx, store.ReviewQueueRow{
			InvestigationID: findingInv,
			Kind:            store.ReviewKindUnprovenFinding,
			Statement:       "cenný nález",
			Survivors:       []byte(`[{"id":"hyp-1","evidence_ids":["ev-1"]}]`),
			CreatedAt:       reviewBaseTime,
		}); err != nil {
			return err
		}

		now := reviewBaseTime.Add(store.ReviewDisputeTTL + time.Hour)
		expired, err := repos.ReviewQueue.ExpireDue(ctx, now)
		if err != nil {
			return err
		}
		if len(expired) != 1 || expired[0].InvestigationID != dueInv {
			t.Fatalf("expired n = %d (chcený práve jeden due beh)", len(expired))
		}
		if expired[0].Status != store.ReviewStatusExpired ||
			!expired[0].Reason.Valid || expired[0].Reason.String != store.ReviewReasonDisputeExpired {
			t.Fatalf("expired stav = %q reason=%v", expired[0].Status, expired[0].Reason)
		}
		if !expired[0].ResolvedAt.Valid || !expired[0].ResolvedAt.Time.Equal(now) {
			t.Fatalf("resolved_at = %v, čakané %s", expired[0].ResolvedAt, now.Format(time.RFC3339))
		}

		pending, err := repos.ReviewQueue.ListPending(ctx, 10)
		if err != nil {
			return err
		}
		if len(pending) != 2 {
			t.Fatalf("pending po expirácii n = %d, čakané 2 (budúci + nález)", len(pending))
		}

		again, err := repos.ReviewQueue.ExpireDue(ctx, now)
		if err != nil {
			return err
		}
		if len(again) != 0 {
			t.Fatalf("druhá expirácia vrátila %d riadkov, čakané 0 (idempotencia)", len(again))
		}
		return nil
	})
}

// TestReviewQueueCalibration — S-R4: confirm vs downgrade podiel nad resolved
// disputed_proven; reinvestigate sa počíta zvlášť, unproven sa nepočíta vôbec.
func TestReviewQueueCalibration(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)

		cluster := newCluster(ctx, t, repos)
		newInv := func() pgtype.UUID {
			return newInvestigation(ctx, t, repos, cluster.ID).ID
		}
		resolvedReview(ctx, t, repos, newInv(), store.ReviewActionConfirmProven)
		resolvedReview(ctx, t, repos, newInv(), store.ReviewActionConfirmProven)
		resolvedReview(ctx, t, repos, newInv(), store.ReviewActionDowngradeUnresolved)
		resolvedReview(ctx, t, repos, newInv(), store.ReviewActionReinvestigate)
		if err := enqueueDisputed(ctx, t, repos, newInv(), "ešte nerozhodnuté", reviewBaseTime); err != nil {
			return err
		}

		cal, err := repos.ReviewQueue.Calibration(ctx)
		if err != nil {
			return err
		}
		if cal.Confirmed != 2 || cal.Downgraded != 1 || cal.Reinvestigated != 1 {
			t.Fatalf("kalibrácia = %+v, čakané 2/1/1", cal)
		}
		if math.Abs(cal.ConfirmShare-2.0/3.0) > 1e-9 {
			t.Fatalf("confirm share = %v, čakané %v", cal.ConfirmShare, 2.0/3.0)
		}
		return nil
	})
}

// TestReviewQueueCalibrationEmpty — prázdna množina: podiel 0 (žiadne delenie nulou).
func TestReviewQueueCalibrationEmpty(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		cal, err := store.NewRepos(db).ReviewQueue.Calibration(ctx)
		if err != nil {
			return err
		}
		if cal.Confirmed != 0 || cal.Downgraded != 0 || cal.ConfirmShare != 0 {
			t.Fatalf("prázdna kalibrácia = %+v", cal)
		}
		return nil
	})
}

// TestReviewQueueReopenWithinWindow — undo (UI-10 krok 4): rozhodnutie
// sa vráti do pending LEN tomu istému actorovi a LEN v okne; cudzí actor ani
// neexistujúci bod nesmú prejsť. Okno vyhodnocuje SQL (resolved_at vs DB now),
// preto test posúva resolved_at priamo (žiadne spánie).
func TestReviewQueueReopenWithinWindow(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)
		id := resolvedReview(ctx, t, repos, invID, store.ReviewActionConfirmProven)

		// Cudzí actor: rozhodnutie ostáva resolved (undo nie je moderovanie).
		if _, err := repos.ReviewQueue.ReopenWithinWindow(ctx, id, "intruder@example", time.Minute); !errors.Is(err, store.ErrReviewUndoWindow) {
			t.Fatalf("cudzí actor: err = %v, čakané ErrReviewUndoWindow", err)
		}
		got, err := repos.ReviewQueue.Get(ctx, id)
		if err != nil {
			return err
		}
		if got.Status != store.ReviewStatusResolved {
			t.Fatalf("cudzí actor zmenil stav: %q", got.Status)
		}

		// Ten istý actor v okne: pending + vyčistené rozhodnutie aj dôsledky.
		row, err := repos.ReviewQueue.ReopenWithinWindow(ctx, id, "reviewer@example", time.Minute)
		if err != nil {
			return err
		}
		if row.Status != store.ReviewStatusPending || row.Action.Valid || row.ResolvedAt.Valid ||
			row.Reason.Valid || row.Actor != "" || row.Note != "" {
			t.Fatalf("po undo: status=%q action=%v resolved=%v reason=%v actor=%q note=%q",
				row.Status, row.Action.Valid, row.ResolvedAt.Valid, row.Reason.Valid, row.Actor, row.Note)
		}

		// Uplynuté okno: resolved_at je hlboko v minulosti → 5 s okno je zavreté.
		if _, err := db.Exec(ctx,
			"UPDATE review_queue SET status='resolved', action='confirm_proven', actor='reviewer@example', resolved_at = now() - interval '10 seconds' WHERE id = $1",
			id); err != nil {
			return err
		}
		if _, err := repos.ReviewQueue.ReopenWithinWindow(ctx, id, "reviewer@example", 5*time.Second); !errors.Is(err, store.ErrReviewUndoWindow) {
			t.Fatalf("uplynuté okno: err = %v, čakané ErrReviewUndoWindow", err)
		}
		// Neexistujúci bod = ErrNotFound (nie okno: operátor musí vidieť rozdiel).
		if _, err := repos.ReviewQueue.ReopenWithinWindow(ctx, store.NewID(), "reviewer@example", time.Minute); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("neexistujúci bod: err = %v, čakané ErrNotFound", err)
		}
		return nil
	})
}

// TestReviewQueueDeleteDecideFeedback — undo maže IBA feedback naviazaný na ten
// istý review bod (evidence->0->>'review_queue_id'); cudzí feedback ostáva.
func TestReviewQueueDeleteDecideFeedback(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)
		id := resolvedReview(ctx, t, repos, invID, store.ReviewActionConfirmProven)

		mk := func(reviewID string) store.InvestigationFeedback {
			return store.InvestigationFeedback{
				ID: store.NewID(), InvestigationID: invID, Rating: "confirmed",
				CorrectedRootCause: store.NullText(), Note: store.NullText(),
				Evidence:  []byte(`[{"review_queue_id":"` + reviewID + `","action":"confirm_proven"}]`),
				CreatedBy: "reviewer@example", CreatedAt: time.Now().UTC(),
			}
		}
		if err := repos.Feedback.Create(ctx, mk(id.String())); err != nil {
			return err
		}
		foreign := mk(store.NewID().String())
		if err := repos.Feedback.Create(ctx, foreign); err != nil {
			return err
		}
		n, err := repos.ReviewQueue.DeleteDecideFeedback(ctx, id)
		if err != nil {
			return err
		}
		if n != 1 {
			t.Fatalf("zmazaných feedback riadkov = %d, čakané 1", n)
		}
		if _, err := repos.Feedback.Get(ctx, foreign.ID); err != nil {
			t.Fatalf("cudzí feedback zmazaný: %v", err)
		}
		// Druhé volanie = 0 riadkov (idempotentné, nie chyba).
		if n, err := repos.ReviewQueue.DeleteDecideFeedback(ctx, id); err != nil || n != 0 {
			t.Fatalf("druhé zmazanie = (%d, %v), čakané (0, nil)", n, err)
		}
		return nil
	})
}

// TestReviewQueueClaim — prevzatie bodu (krok 6): prvý editor zapíše
// actor, ten istý editor je idempotentný, cudzí dostane konflikt s menom
// držiteľa a terminálny bod už prevziať nemožno.
func TestReviewQueueClaim(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)
		if err := enqueueDisputed(ctx, t, repos, invID, "tvrdí PROVEN", reviewBaseTime); err != nil {
			return err
		}
		pending, err := repos.ReviewQueue.ListPending(ctx, 10)
		if err != nil {
			return err
		}
		if len(pending) != 1 {
			t.Fatalf("pending n = %d, čakané 1", len(pending))
		}
		id := pending[0].ID

		row, err := repos.ReviewQueue.Claim(ctx, id, "first@example")
		if err != nil {
			return err
		}
		if row.Actor != "first@example" || row.Status != store.ReviewStatusPending {
			t.Fatalf("claim: actor=%q status=%q", row.Actor, row.Status)
		}
		// Ten istý editor: idempotentné OK (prevzatie nie je rozhodnutie).
		if _, err := repos.ReviewQueue.Claim(ctx, id, "first@example"); err != nil {
			t.Fatalf("opakovaný claim toho istého actora: %v", err)
		}
		// Cudzí editor: typovaný konflikt s menom držiteľa (adaptér robí 409).
		_, err = repos.ReviewQueue.Claim(ctx, id, "second@example")
		var taken *store.ReviewClaimTakenError
		if !errors.As(err, &taken) {
			t.Fatalf("cudzí claim: err = %v, čakané *ReviewClaimTakenError", err)
		}
		if taken.State != store.ReviewStatusPending || taken.Actor != "first@example" {
			t.Fatalf("cudzí claim: state=%q actor=%q", taken.State, taken.Actor)
		}
		// Terminálny bod: claim nesie aktuálny stav, nie držiteľa.
		if err := repos.ReviewQueue.Resolve(ctx, id, store.ReviewActionConfirmProven, "first@example", "ok"); err != nil {
			return err
		}
		_, err = repos.ReviewQueue.Claim(ctx, id, "third@example")
		if !errors.As(err, &taken) || taken.State != store.ReviewStatusResolved {
			t.Fatalf("claim na resolved: err = %v", err)
		}
		// Neexistujúci bod = ErrNotFound.
		if _, err := repos.ReviewQueue.Claim(ctx, store.NewID(), "first@example"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("neexistujúci claim: err = %v, čakané ErrNotFound", err)
		}
		return nil
	})
}

// TestReviewQueueNextPendingOrder — D4 poradie (krok 7): priorita
// vyšetrovania ASC → expires_at ASC NULLS LAST → created_at ASC; vylúčené id sa
// nikdy nevrátia a prázdna fronta = ErrNotFound.
func TestReviewQueueNextPendingOrder(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		enqueue := func(createdOffset time.Duration, expiresAt pgtype.Timestamptz) pgtype.UUID {
			invID := newReviewInvestigation(ctx, t, repos)
			if err := repos.ReviewQueue.EnqueueReportReview(ctx, store.ReviewQueueRow{
				InvestigationID:          invID,
				Kind:                     store.ReviewKindDisputedProven,
				Statement:                "tvrdí PROVEN",
				VerifierObjection:        store.Text("objection"),
				ContradictingEvidenceIDs: []string{"ev-1"},
				CreatedAt:                reviewBaseTime.Add(createdOffset),
				ExpiresAt:                expiresAt,
			}); err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			return invID
		}
		soon := reviewBaseTime.Add(48 * time.Hour)
		lowPriority := enqueue(1*time.Hour, pgtype.Timestamptz{})               // bez TTL (NULLS LAST)
		highPriority := enqueue(2*time.Hour, store.TstzOr(soon))                // priorita 1 nižšie
		midPriority := enqueue(3*time.Hour, store.TstzOr(soon.Add(-time.Hour))) // skorší expires
		if _, err := db.Exec(ctx, "UPDATE investigation SET priority = 1 WHERE id = $1", highPriority); err != nil {
			return err
		}

		next, err := repos.ReviewQueue.NextPending(ctx, nil)
		if err != nil {
			return err
		}
		if next.InvestigationID != highPriority {
			t.Fatalf("prvý podľa priority = %v, čakané %v", next.InvestigationID, highPriority)
		}
		next, err = repos.ReviewQueue.NextPending(ctx, []pgtype.UUID{next.ID})
		if err != nil {
			return err
		}
		if next.InvestigationID != midPriority {
			t.Fatalf("druhý (expires ASC) = %v, čakané %v", next.InvestigationID, midPriority)
		}
		highID := reviewRowIDForInvestigation(ctx, t, repos, highPriority)
		next, err = repos.ReviewQueue.NextPending(ctx, []pgtype.UUID{next.ID, highID})
		if err != nil {
			return err
		}
		if next.InvestigationID != lowPriority {
			t.Fatalf("tretí (NULL expires posledný) = %v, čakané %v", next.InvestigationID, lowPriority)
		}
		all := []pgtype.UUID{highID, reviewRowIDForInvestigation(ctx, t, repos, midPriority), next.ID}
		if _, err := repos.ReviewQueue.NextPending(ctx, all); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("vylúčená celá fronta: err = %v, čakané ErrNotFound", err)
		}
		return nil
	})
}

// reviewRowIDForInvestigation — jediný review riadok danej investigácie.
func reviewRowIDForInvestigation(ctx context.Context, t *testing.T, repos store.Repos, invID pgtype.UUID) pgtype.UUID {
	t.Helper()
	rows, err := repos.ReviewQueue.List(ctx, store.ReviewQueueFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, row := range rows {
		if row.InvestigationID == invID {
			return row.ID
		}
	}
	t.Fatalf("review riadok pre investigation %v sa nenašiel", invID)
	return pgtype.UUID{}
}

// TestReviewQueueReinvestigateDispatchMarkers — oneskorený reinvestigate
// dispatch (LD2): due = iba resolved reinvestigate s reason IS NULL
// marker (dispatched/blocked) riadok z due vyradí a je validovaný proti doméne.
func TestReviewQueueReinvestigateDispatchMarkers(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)
		id := resolvedReview(ctx, t, repos, invID, store.ReviewActionReinvestigate)

		due, err := repos.ReviewQueue.ListReinvestigateDue(ctx, time.Now().UTC().Add(time.Minute))
		if err != nil {
			return err
		}
		if len(due) != 1 || due[0].ID != id {
			t.Fatalf("due = %+v, čakaný práve riadok %v", due, id)
		}
		// Bod mimo okna (dueBefore pred rozhodnutím) nie je due.
		if early, err := repos.ReviewQueue.ListReinvestigateDue(ctx, reviewBaseTime.Add(-time.Hour)); err != nil || len(early) != 0 {
			t.Fatalf("dueBefore v minulosti = (%d, %v), čakané (0, nil)", len(early), err)
		}
		// Marker dispatched: riadok zmizne z due a reason nesie marker.
		if err := repos.ReviewQueue.MarkReinvestigateDispatched(ctx, id, store.ReviewReasonReinvestigateDispatched); err != nil {
			return err
		}
		if again, err := repos.ReviewQueue.ListReinvestigateDue(ctx, time.Now().UTC().Add(time.Minute)); err != nil || len(again) != 0 {
			t.Fatalf("po markery = (%d, %v), čakané (0, nil)", len(again), err)
		}
		row, err := repos.ReviewQueue.Get(ctx, id)
		if err != nil {
			return err
		}
		if !row.Reason.Valid || row.Reason.String != store.ReviewReasonReinvestigateDispatched {
			t.Fatalf("reason = %v, čakaný marker dispatched", row.Reason)
		}
		// Neznámy marker = chyba domény, nie zápis do stĺpca.
		if err := repos.ReviewQueue.MarkReinvestigateDispatched(ctx, id, "bogus_marker"); err == nil {
			t.Fatalf("neznámy marker prešel do DB")
		}
		// Marker na riadok, ktorý nie je reinvestigate (UPDATE nemá čo zasiahnuť),
		// = ErrNotFound — marker nesmie ticho "uspieť" bez zápisu.
		otherInv := newReviewInvestigation(ctx, t, repos)
		otherID := resolvedReview(ctx, t, repos, otherInv, store.ReviewActionConfirmProven)
		if err := repos.ReviewQueue.MarkReinvestigateDispatched(ctx, otherID,
			store.ReviewReasonReinvestigateDispatched); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("marker na confirm_proven riadok: err = %v, čakané ErrNotFound", err)
		}
		return nil
	})
}

// TestReviewQueueReopenRejectsNonPositiveWindow — okno <= 0 je chyba volajúceho,
// nie doménový stav: inak by sa zundefinovaného okna stalo tiché
// „mimo okna" (409) a operátor by hľadal dôvod v dátech. Repozitár sa stavia nad
// NIL DB, aby test dokázal, že vetva sa rozhodne PRED dotazom — žiadne tiché
// prečítanie stavu riadku.
func TestReviewQueueReopenRejectsNonPositiveWindow(t *testing.T) {
	repo := store.NewPgxReviewQueueRepository(nil)
	for _, window := range []time.Duration{0, -time.Second, -time.Hour} {
		_, err := repo.ReopenWithinWindow(context.Background(), store.NewID(), "reviewer@example", window)
		if err == nil {
			t.Fatalf("okno %s: undo prešlo bez chyby", window)
		}
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrReviewUndoWindow) {
			t.Fatalf("okno %s: err = %v, chceme chybu volajúceho (nie doménový sentinel)", window, err)
		}
		if !strings.Contains(err.Error(), "musí byť kladné") {
			t.Errorf("okno %s: hláška = %q, chceme zmienku o kladnom okne", window, err)
		}
	}
}

// TestReviewClaimTakenErrorText — text pre log nesie stav aj držiteľa (rozhodnutie
// o 409 nesie adaptér, ale log bez oboch polí by nebol dohľadateľný).
func TestReviewClaimTakenErrorText(t *testing.T) {
	err := &store.ReviewClaimTakenError{State: store.ReviewStatusPending, Actor: "first@example"}
	for _, want := range []string{"claim taken", store.ReviewStatusPending, "first@example"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Error() = %q, chýba %q", err.Error(), want)
		}
	}
}

// TestReviewQueueNextPendingNilExclude — nil zoznam vylúčených id NIE je „nič
// nevyhovuje": pgx by nil enkódoval ako NULL a `NOT (id = ANY(NULL))` je NULL,
// takže by fronta vrátila ErrNotFound aj s pending bodmi. Repo preto nil
// normalizuje na prázdny zoznam; prázdny zoznam sa správa rovnako.
func TestReviewQueueNextPendingNilExclude(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)
		if err := enqueueDisputed(ctx, t, repos, invID, "tvrdí PROVEN", reviewBaseTime); err != nil {
			return err
		}
		row, err := repos.ReviewQueue.NextPending(ctx, nil)
		if err != nil {
			t.Fatalf("NextPending(nil) = %v, očakávame prvý pending bod", err)
		}
		if row.InvestigationID != invID {
			t.Fatalf("NextPending(nil) vrátil cudzí bod (investigation %v)", row.InvestigationID)
		}
		if _, err := repos.ReviewQueue.NextPending(ctx, []pgtype.UUID{}); err != nil {
			t.Fatalf("NextPending(prázdny zoznam) = %v, očakávame prvý pending bod", err)
		}
		return nil
	})
}

// inboxFixture — spoločný setup inbox testov (UI-12): tri investigácie
// s rôznou prioritou (default 4) a tri pending body (2 sporné + 1 nález), takže
// D4 poradie je deterministické: high(1) → mid(2) → low(4).
type inboxFixture struct {
	repos                   store.Repos
	highInv, midInv, lowInv pgtype.UUID
}

func seedInboxFixture(ctx context.Context, t *testing.T, db store.DB) inboxFixture {
	t.Helper()
	repos := store.NewRepos(db)
	fx := inboxFixture{repos: repos, lowInv: newReviewInvestigation(ctx, t, repos)}
	fx.highInv = newReviewInvestigation(ctx, t, repos)
	fx.midInv = newReviewInvestigation(ctx, t, repos)
	if _, err := db.Exec(ctx, "UPDATE investigation SET priority = 1 WHERE id = $1", fx.highInv); err != nil {
		t.Fatalf("priorita 1: %v", err)
	}
	if _, err := db.Exec(ctx, "UPDATE investigation SET priority = 2 WHERE id = $1", fx.midInv); err != nil {
		t.Fatalf("priorita 2: %v", err)
	}
	if err := enqueueDisputed(ctx, t, repos, fx.highInv, "prioritný sporný", reviewBaseTime); err != nil {
		t.Fatalf("enqueue prioritný: %v", err)
	}
	if err := enqueueDisputed(ctx, t, repos, fx.midInv, "stredný sporný", reviewBaseTime.Add(time.Hour)); err != nil {
		t.Fatalf("enqueue stredný: %v", err)
	}
	if err := repos.ReviewQueue.EnqueueReportReview(ctx, store.ReviewQueueRow{
		InvestigationID: fx.lowInv,
		Kind:            store.ReviewKindUnprovenFinding,
		Statement:       "cenný nález",
		Survivors:       []byte(`[{"id":"hyp-1","evidence_ids":["ev-1"]}]`),
		CreatedAt:       reviewBaseTime.Add(2 * time.Hour),
	}); err != nil {
		t.Fatalf("enqueue nález: %v", err)
	}
	return fx
}

// mustInboxCounts / mustInboxPage — čítanie seamu s jasným zlyhaním (testy
// nesmú pokračovať s nulovou hodnotou po chybe čítania).
func mustInboxCounts(ctx context.Context, t *testing.T, repos store.Repos) store.ReviewQueueInboxCounts {
	t.Helper()
	counts, err := repos.ReviewQueue.InboxCounts(ctx)
	if err != nil {
		t.Fatalf("InboxCounts: %v", err)
	}
	return counts
}

func mustInboxPage(ctx context.Context, t *testing.T, repos store.Repos, offset, limit int32) []store.ReviewQueueInboxRow {
	t.Helper()
	page, err := repos.ReviewQueue.ListPendingPage(ctx, offset, limit)
	if err != nil {
		t.Fatalf("ListPendingPage(%d,%d): %v", offset, limit, err)
	}
	return page
}

// wantInboxCounts / wantInboxOrder — porovnanie D3 počtov a D4 poradia jediným
// miestom (testy tak neskladajú tie isté podmienky viackrát).
func wantInboxCounts(t *testing.T, got, want store.ReviewQueueInboxCounts) {
	t.Helper()
	if got != want {
		t.Fatalf("InboxCounts = %+v, čakané %+v", got, want)
	}
}

func wantInboxOrder(t *testing.T, page []store.ReviewQueueInboxRow, want []pgtype.UUID) {
	t.Helper()
	if len(page) != len(want) {
		t.Fatalf("stránka = %d riadkov, čakané %d", len(page), len(want))
	}
	for i := range want {
		if page[i].InvestigationID != want[i] {
			t.Fatalf("riadok %d = %v, čakané %v (D4 priority ASC)", i, page[i].InvestigationID, want[i])
		}
	}
}

// TestReviewQueueInboxPageOrder — D4 poradie stránky + kontext investigácie;
// obrana vstupov: offset < 0 = 0, limit ≤ 0 = default strop (100) — obe musia
// vrátiť celú trojicu, nie prázdno.
func TestReviewQueueInboxPageOrder(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		fx := seedInboxFixture(ctx, t, db)

		wantInboxCounts(t, mustInboxCounts(ctx, t, fx.repos),
			store.ReviewQueueInboxCounts{PendingDisputed: 2, PendingUnproven: 1, PendingTotal: 3})

		page := mustInboxPage(ctx, t, fx.repos, -5, 0)
		wantInboxOrder(t, page, []pgtype.UUID{fx.highInv, fx.midInv, fx.lowInv})
		if page[0].Priority != 1 || page[0].InvState != "new" || page[0].Kind != store.ReviewKindDisputedProven {
			t.Fatalf("inbox kontext prvého riadku = priority %d state %q kind %q",
				page[0].Priority, page[0].InvState, page[0].Kind)
		}
		return nil
	})
}

// TestReviewQueueInboxPagePaging — offset = počet už zobrazených riadkov
// (load-more), limit = veľkosť stránky; offset za koncom fronty = prázdna stránka.
func TestReviewQueueInboxPagePaging(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		fx := seedInboxFixture(ctx, t, db)

		next := mustInboxPage(ctx, t, fx.repos, 1, 1)
		if len(next) != 1 || next[0].InvestigationID != fx.midInv {
			t.Fatalf("offset 1/limit 1 = %d riadkov, čakané 1 (%v)", len(next), fx.midInv)
		}
		tail := mustInboxPage(ctx, t, fx.repos, 2, 5)
		if len(tail) != 1 || tail[0].InvestigationID != fx.lowInv {
			t.Fatalf("offset 2/limit 5 = %d riadkov, čakané 1 (%v)", len(tail), fx.lowInv)
		}
		if done := mustInboxPage(ctx, t, fx.repos, 3, 5); len(done) != 0 {
			t.Fatalf("offset za koncom fronty = %d riadkov, čakané 0", len(done))
		}
		return nil
	})
}

// TestReviewQueueInboxFocusRow — focus karta: GetInboxRow nesie riadok fronty aj
// kontext investigácie; neexistujúce id = ErrNotFound (karta padne na prvú
// položku fronty, stránka sa nerozbije).
func TestReviewQueueInboxFocusRow(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		fx := seedInboxFixture(ctx, t, db)
		page := mustInboxPage(ctx, t, fx.repos, 0, 0)

		row, err := fx.repos.ReviewQueue.GetInboxRow(ctx, page[0].ID)
		if err != nil {
			return err
		}
		if row.ID != page[0].ID || row.Priority != 1 || row.Status != store.ReviewStatusPending {
			t.Fatalf("GetInboxRow = id %v priority %d status %q", row.ID, row.Priority, row.Status)
		}
		if _, err := fx.repos.ReviewQueue.GetInboxRow(ctx, store.NewID()); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetInboxRow(neexistujúce) = %v, čakané ErrNotFound", err)
		}
		return nil
	})
}

// TestReviewQueueInboxCountsAfterResolve — rozhodnutie mení počty (D3: pending
// klesá, decided rastie) a rozhodnutý riadok ostáva čitateľný pre deep-link
// (karta nesmie tvrdiť „neexistuje" o bode, ktorý práve zmizol z fronty).
func TestReviewQueueInboxCountsAfterResolve(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		fx := seedInboxFixture(ctx, t, db)
		page := mustInboxPage(ctx, t, fx.repos, 0, 0)

		if err := fx.repos.ReviewQueue.Resolve(ctx, page[0].ID,
			store.ReviewActionDowngradeUnresolved, "reviewer@example", "zhodené"); err != nil {
			return err
		}
		resolved, err := fx.repos.ReviewQueue.GetInboxRow(ctx, page[0].ID)
		if err != nil {
			return err
		}
		if resolved.Status != store.ReviewStatusResolved {
			t.Fatalf("rozhodnutý riadok status = %q, čakané resolved", resolved.Status)
		}
		counts := mustInboxCounts(ctx, t, fx.repos)
		wantInboxCounts(t, counts, store.ReviewQueueInboxCounts{
			PendingDisputed: 1, PendingUnproven: 1, PendingTotal: 2, Decided: 1,
		})
		return nil
	})
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-10 sonar remediation: undo okno <= 0 = chyba volajúceho PRED dotazom (nil DB dôkaz), ReviewClaimTakenError text pre log, NextPending nil exclude = prázdny zoznam (NULL ANY by inak vrátil ErrNotFound), MarkReinvestigateDispatched na cudzí kind = ErrNotFound)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (UI-12 delivery remediation: TestReviewQueueInboxPage — ListPendingPage D4 poradie + obrana vstupov (limit<=0, offset<0) + stránkovanie, GetInboxRow kontext/ErrNotFound/rozhodnutý riadok, InboxCounts D3 pred aj po rozhodnutí; test odhalil NULL agent_model/verifier_model a vynútil COALESCE v reviewQueueInboxCols)

// TestReviewQueueFeedbackActionCounts — DB parita kalibračných COUNTov
// (UI-18 R3 PRIMARY; api/strana TestSpravaKalibraciaCountsParity
// overuje render, TENTO test overuje SQL). Kontrakt: počty = COUNT(*) FILTER
// nad investigation_feedback podľa evidence->0->>'action' (migrácia 000009,
// jsonb NOT NULL DEFAULT '{}'), teda PRESNE štyri doménové akcie zapisované
// review Decide. Riadky bez akcie (formulár detailu investigácie), prázdne
// pole, objekt namiesto poľa a neznáma akcia sa NESMÚ počítať — inak by
// kalibrácia tvrdila rozhodnutia, ktoré sa nestali (D3: žiadne falošné čísla).
func TestReviewQueueFeedbackActionCounts(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)

		// Baseline: tabuľka je v tx-rollback izolácii čistá, ale test nesmie
		// predpokladať globálnu nulu (zdieľaný pool) — assertujú sa delty.
		before, err := repos.ReviewQueue.FeedbackActionCounts(ctx)
		if err != nil {
			return fmt.Errorf("baseline counts: %w", err)
		}

		seed := []string{
			// 3× confirm_proven — kalibrácia musí rozlíšiť akcie, preto rôzne
			// počty (rovnaké jednotky by prešli aj pre omylom zlúčený dotaz).
			`[{"action":"confirm_proven","review_queue_id":"rq-1"}]`,
			`[{"action":"confirm_proven"}]`,
			`[{"action":"confirm_proven","note":"druhý reviewer"}]`,
			// 2× downgrade_unresolved
			`[{"action":"downgrade_unresolved","review_queue_id":"rq-2"}]`,
			`[{"action":"downgrade_unresolved"}]`,
			// 5× reinvestigate
			`[{"action":"reinvestigate"}]`,
			`[{"action":"reinvestigate","review_queue_id":"rq-3"}]`,
			`[{"action":"reinvestigate"}]`,
			`[{"action":"reinvestigate"}]`,
			`[{"action":"reinvestigate"}]`,
			// 4× close_as_finding
			`[{"action":"close_as_finding"}]`,
			`[{"action":"close_as_finding","review_queue_id":"rq-4"}]`,
			`[{"action":"close_as_finding"}]`,
			`[{"action":"close_as_finding"}]`,
			// --- nepočítané riadky: bez akcie / cudzí tvar / neznáma akcia ---
			`[{"review_queue_id":"rq-5","note":"formulár detailu"}]`,
			`[]`,
			`{}`, // DEFAULT '{}' = objekt ⇒ evidence->0 je NULL ⇒ mimo WHERE
			`[{"action":"confirm_proven_typo"}]`,
			`[{"action":"CONFIRM_PROVEN"}]`, // akcia je case-sensitive enum
		}
		for i, ev := range seed {
			fb := store.InvestigationFeedback{
				ID: store.NewID(), InvestigationID: invID, Rating: "confirmed",
				Evidence: []byte(ev), CreatedBy: "reviewer@example",
				CreatedAt: reviewBaseTime.Add(time.Duration(i) * time.Minute),
			}
			if err := repos.Feedback.Create(ctx, fb); err != nil {
				return fmt.Errorf("seed evidence %q: %w", ev, err)
			}
		}

		after, err := repos.ReviewQueue.FeedbackActionCounts(ctx)
		if err != nil {
			return fmt.Errorf("counts: %w", err)
		}
		eq(t, "kalibrácia.confirmed", after.Confirmed-before.Confirmed, int64(3))
		eq(t, "kalibrácia.downgraded", after.Downgraded-before.Downgraded, int64(2))
		eq(t, "kalibrácia.reinvestigated", after.Reinvestigated-before.Reinvestigated, int64(5))
		eq(t, "kalibrácia.closed", after.Closed-before.Closed, int64(4))
		return nil
	})
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
