// review_queue population hook — AK-1/2/3 (review finding S2).
//
// Overuje F3 hook v reportSinkAdapter.Save nad REÁLNYM Postgresom
// (testcontainers; bez Dockera skip s dôvodom — house kultúra golden testov).
// Hook zapisuje review bod v tej istej tx ako report + hypotézy, takže testy
// idú produkčnou cestou (pool → store.NewRepos(tx) → ReviewQueue.EnqueueReportReview):
//
//	AK-1 — UNPROVEN report (2 survivoři s citáciami) → riadok
//	       kind=unproven_finding so survivors snapshotom [{id, evidence_ids}],
//	       expires_at NULL (cenný nález nemá TTL).
//	AK-2 — PROVEN + UnverifiedClaims (degradovaná bunka 4: citation failures
//	       bez unknown_evidence) → riadok kind=disputed_proven s objectionom
//	       z VerdictReason, distinct contradicting_evidence_ids a
//	       expires_at = created_at + ReviewDisputeTTL.
//	AK-3 — ani jedna bunka (unknown_evidence hard reject aj čistý PROVEN) →
//	       ŽIADNY queue riadok (zero-diff starých ciest).
//	Idempotencia — druhý Save tej istej investigácie obnoví pending riadok
//	       (statement + expires_at), nikdy nezduplikuje.
//
// Tier/notifikácia UNPROVEN nie je predmetom tohto súboru (pokryté #204 C11
// testami) — tu sa overuje výhradne queue zápis.
package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// rqSink — produkčný sink (hpNewSink) s review_queue seamom a fixným časom;
// deterministický created_at/expires_at bez sleepu.
func rqSink(t *testing.T, s hpStack, now time.Time) *reportSinkAdapter {
	t.Helper()
	sink := hpNewSink(s)
	sink.reviewQueue = s.repos.ReviewQueue
	sink.now = func() time.Time { return now }
	return sink
}

// rqRows — všetky review riadky testovacej DB (stack je per-test, takže
// množina je izolovaná; žiadny filter na kind, aby test videl aj nežiaduci bod).
func rqRows(t *testing.T, s hpStack) []store.ReviewQueueRow {
	t.Helper()
	rows, err := s.repos.ReviewQueue.List(s.ctx, store.ReviewQueueFilter{Limit: 10})
	if err != nil {
		t.Fatalf("review_queue List: %v", err)
	}
	return rows
}

// rqUnprovenReport — Q8 tvar: 2 survivoři s citáciami + 1 eliminovaná
// hypotéza (nesmie sa dostať do snapshotu). CitationGateDone=true: gate už
// prebehla v loop fáze (produkčný marker), takže fixture sa nedowngraduje.
func rqUnprovenReport() agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnproven, Statement: "dva možné korene"},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Text: "root A", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-b", "ev-a", "ev-a"}},
			{ID: "H2", Text: "root B", Status: agentloop.HypothesisStatusSurvivedInput, EvidenceIDs: []string{"ev-c"}},
			{ID: "H3", Text: "root C", Status: agentloop.StatusEliminatedAll, EvidenceIDs: []string{"ev-d"}},
		},
		CitationGateDone: true,
	}
}

// TestReviewQueueSaveUnprovenFinding — AK-1: UNPROVEN → unproven_finding,
// survivors snapshot triedený/deduplikovaný, expires_at NULL.
func TestReviewQueueSaveUnprovenFinding(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	sink := rqSink(t, s, now)

	if err := sink.Save(s.ctx, invID.String(), rqUnprovenReport()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	rows := rqRows(t, s)
	if len(rows) != 1 {
		t.Fatalf("review_queue riadkov=%d, čakám 1", len(rows))
	}
	row := rows[0]
	if row.Kind != store.ReviewKindUnprovenFinding {
		t.Fatalf("kind=%q, čakám %q", row.Kind, store.ReviewKindUnprovenFinding)
	}
	if row.Statement != "dva možné korene" {
		t.Fatalf("statement=%q, čakám root cause statement", row.Statement)
	}
	if row.ExpiresAt.Valid {
		t.Fatalf("expires_at=%v, čakám NULL (unproven nález nemá TTL)", row.ExpiresAt)
	}
	wantSurvivors := []reviewSurvivorSnapshot{
		{ID: "H1", EvidenceIDs: []string{"ev-a", "ev-b"}},
		{ID: "H2", EvidenceIDs: []string{"ev-c"}},
	}
	var gotSurvivors []reviewSurvivorSnapshot
	if err := json.Unmarshal(row.Survivors, &gotSurvivors); err != nil {
		t.Fatalf("survivors nie je validný jsonb: %v (%s)", err, row.Survivors)
	}
	// jsonb mení medzery (kanonický tvar) — porovnávame dekódovanú štruktúru.
	if !reflect.DeepEqual(gotSurvivors, wantSurvivors) {
		t.Fatalf("survivors=%+v, čakám %+v", gotSurvivors, wantSurvivors)
	}
	if row.VerifierObjection.Valid || len(row.ContradictingEvidenceIDs) != 0 {
		t.Fatalf("disputed polia musia byť pre unproven NULL/prázdne: objection=%v ids=%v",
			row.VerifierObjection, row.ContradictingEvidenceIDs)
	}
	if row.Status != store.ReviewStatusPending {
		t.Fatalf("status=%q, čakám pending", row.Status)
	}
}

// rqDisputedReport — degradovaná bunka 4: PROVEN zostáva, UnverifiedClaims=true,
// citation failures bez unknown_evidence (duplicity + prázdne evidence_id).
// review finding: poznámka o kvórum degradácii žije v caveats[] (verdict_reason
// nesie adjudikovaný PROVEN dôvod) — review queue ju odtiaľ číta.
func rqDisputedReport(reason string) agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause:        agentloop.RootCause{Status: agentloop.StatusProven, Statement: "koreň je timeout"},
		UnverifiedClaims: true,
		VerdictReason:    "proven: 1 support holder(s), 0 rivals countered (evidence=ev-1), 0 unverified u drzitela",
		Caveats:          []string{reason},
		CitationFailures: []agentloop.VerifierCitationFailure{
			{ClaimIndex: 0, EvidenceID: "ev-2", Kind: "missing_quote"},
			{ClaimIndex: 1, EvidenceID: "ev-1", Kind: "wrong_quote"},
			{ClaimIndex: 2, EvidenceID: "ev-2", Kind: "quote_not_found"},
			{ClaimIndex: 3, EvidenceID: "", Kind: "missing_quote"},
		},
		CitationGateDone: true,
	}
}

// TestReviewQueueSaveDisputedProven — AK-2: disputed_proven s objectionom,
// distinct evidence ID a TTL created_at + ReviewDisputeTTL.
func TestReviewQueueSaveDisputedProven(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	sink := rqSink(t, s, now)
	// review finding: text žije v caveats[] (nie vo verdict_reason), review queue
	// ho musí nájsť ako objection.
	reason := "quorum disagreement (classification=degraded): 3 citation failure(s): " +
		"claim_index=0 kind=missing_quote evidence_id=ev-2; verifier reason: citácie nesedia"

	if err := sink.Save(s.ctx, invID.String(), rqDisputedReport(reason)); err != nil {
		t.Fatalf("Save: %v", err)
	}

	rows := rqRows(t, s)
	if len(rows) != 1 {
		t.Fatalf("review_queue riadkov=%d, čakám 1", len(rows))
	}
	row := rows[0]
	if row.Kind != store.ReviewKindDisputedProven {
		t.Fatalf("kind=%q, čakám %q", row.Kind, store.ReviewKindDisputedProven)
	}
	if !row.VerifierObjection.Valid || row.VerifierObjection.String != reason {
		t.Fatalf("objection=%v, čakám quorum caveat %q", row.VerifierObjection, reason)
	}
	if got := strings.Join(row.ContradictingEvidenceIDs, ","); got != "ev-1,ev-2" {
		t.Fatalf("contradicting_evidence_ids=%v, čakám [ev-1 ev-2] (distinct, triedené)", row.ContradictingEvidenceIDs)
	}
	wantExpiry := now.Add(store.ReviewDisputeTTL)
	if !row.ExpiresAt.Valid || !row.ExpiresAt.Time.Equal(wantExpiry) {
		t.Fatalf("expires_at=%v, čakám %v (created_at + 7d)", row.ExpiresAt, wantExpiry)
	}
	if len(row.Survivors) != 0 {
		t.Fatalf("survivors=%s, čakám NULL pre disputed_proven", row.Survivors)
	}
}

// TestReviewQueueSaveNoRowWithoutReviewCell — AK-3: hard reject (unknown
// evidence) aj čistý PROVEN bez flagu nezaložia ŽIADNY queue riadok.
func TestReviewQueueSaveNoRowWithoutReviewCell(t *testing.T) {
	cases := []struct {
		name   string
		report agentloop.FinalReport
	}{
		{
			name: "unknown_evidence hard reject",
			report: agentloop.FinalReport{
				RootCause:        agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "neznámy dôkaz"},
				VerdictReason:    "quorum disagreement (classification=rejected): unknown evidence ids [ev-x]",
				CitationGateDone: true,
				// #204 note 8341 item 4: hard reject teraz nesie citation
				// failures — samotné failures nesmú založiť queue bod.
				CitationFailures: []agentloop.VerifierCitationFailure{
					{ClaimIndex: 0, EvidenceID: "01900000-0000-7000-8000-0000000000ff", Kind: "unknown_evidence"},
				},
			},
		},
		{
			name: "čistý PROVEN bez flagu",
			report: agentloop.FinalReport{
				RootCause:        agentloop.RootCause{Status: agentloop.StatusProven, Statement: "koreň je timeout"},
				CitationGateDone: true,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := hpNewStack(t)
			invID := hpSeedInv(t, s.ctx, s.repos)
			sink := rqSink(t, s, time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC))

			if err := sink.Save(s.ctx, invID.String(), tc.report); err != nil {
				t.Fatalf("Save: %v", err)
			}
			if rows := rqRows(t, s); len(rows) != 0 {
				t.Fatalf("review_queue riadkov=%d, čakám 0 (žiadna review bunka)", len(rows))
			}
		})
	}
}

// TestReviewQueueSaveIdempotentRefresh — druhý Save tej istej investigácie
// obnoví pending riadok (nové znenie + expires_at), nikdy nezduplikuje.
func TestReviewQueueSaveIdempotentRefresh(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)
	firstNow := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	secondNow := firstNow.Add(48 * time.Hour)

	// review finding: objection sa číta z quorum caveatu (verdict_reason nesie
	// proven dôvod) — fixtúra preto nesie reálny tvar poznámky bunky (4).
	first := rqDisputedReport("quorum disagreement (classification=degraded): prvý objection")
	if err := rqSink(t, s, firstNow).Save(s.ctx, invID.String(), first); err != nil {
		t.Fatalf("prvý Save: %v", err)
	}
	second := rqDisputedReport("quorum disagreement (classification=degraded): druhý objection")
	if err := rqSink(t, s, secondNow).Save(s.ctx, invID.String(), second); err != nil {
		t.Fatalf("druhý Save: %v", err)
	}

	rows := rqRows(t, s)
	if len(rows) != 1 {
		t.Fatalf("review_queue riadkov=%d, čakám 1 (idempotencia)", len(rows))
	}
	row := rows[0]
	if !row.VerifierObjection.Valid || row.VerifierObjection.String != "quorum disagreement (classification=degraded): druhý objection" {
		t.Fatalf("objection=%v, čakám obnovený text druhého behu", row.VerifierObjection)
	}
	if want := secondNow.Add(store.ReviewDisputeTTL); !row.ExpiresAt.Valid || !row.ExpiresAt.Time.Equal(want) {
		t.Fatalf("expires_at=%v, čakám obnovené %v", row.ExpiresAt, want)
	}
	if !row.CreatedAt.Equal(firstNow) {
		t.Fatalf("created_at=%v, čakám pôvodné %v (pending refresh nemení vznik)", row.CreatedAt, firstNow)
	}
}

// TestReviewQueueHardRejectCitationFailures — note 8341 item 4
// hard reject (unknown_evidence) mirroruje citation failures do reportu; keď
// report nesie UnverifiedClaims zo skoršieho signálu (gate_unavailable), review
// bod disputed_proven nesie phantom ID v ŠTRUKTÚROVANÝCH contradicting_
// evidence_ids (predtým prázdne — dôvod žil len v texte objectionu). Hard
// reject sám queue bod nezakladá (žiadny flag sa nemení).
func TestReviewQueueHardRejectCitationFailures(t *testing.T) {
	phantom := "01900000-0000-7000-8000-0000000000ff"
	now := time.Date(2026, 10, 31, 6, 0, 0, 0, time.UTC)
	sink := &reportSinkAdapter{reviewQueue: sgReviewQueueStub{}, now: func() time.Time { return now }}

	hardReject := agentloop.FinalReport{
		RootCause:     agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "neznámy dôkaz"},
		VerdictReason: "quorum disagreement (classification=rejected): unknown evidence ids [" + phantom + "]; 2 citation failure(s)",
		CitationFailures: []agentloop.VerifierCitationFailure{
			{ClaimIndex: 0, EvidenceID: phantom, Kind: "unknown_evidence"},
			{ClaimIndex: 1, EvidenceID: phantom, Kind: "unknown_evidence"},
		},
		CitationGateDone: true,
	}
	if row := sink.reviewQueueRow(mustUUID(t, store.NewID().String()), hardReject); row != nil {
		t.Fatalf("hard reject bez skoršieho flagu nesmie založiť queue bod: %+v", row)
	}

	withPriorSignal := hardReject
	withPriorSignal.UnverifiedClaims = true
	row := sink.reviewQueueRow(mustUUID(t, store.NewID().String()), withPriorSignal)
	if row == nil {
		t.Fatal("reviewQueueRow=nil, čakám disputed_proven riadok (skorší UnverifiedClaims)")
	}
	if row.Kind != store.ReviewKindDisputedProven {
		t.Fatalf("kind=%q, čakám %q", row.Kind, store.ReviewKindDisputedProven)
	}
	if got := strings.Join(row.ContradictingEvidenceIDs, ","); got != phantom {
		t.Fatalf("contradicting_evidence_ids=%v, čakám [%s] (distinct, triedené)", row.ContradictingEvidenceIDs, phantom)
	}
	if want := now.Add(store.ReviewDisputeTTL); !row.ExpiresAt.Valid || !row.ExpiresAt.Time.Equal(want) {
		t.Fatalf("expires_at=%v, čakám %v (created_at + 7d)", row.ExpiresAt, want)
	}
}

// TestReviewQueuePotentialCandidateFinding — review finding: POTENTIAL_CANDIDATE
// zakladá review bod tou istou cestou ako UNPROVEN (kind unproven_finding,
// survivors snapshot, žiadny TTL) — bez nového kind (000036 CHECK bez zmeny).
func TestReviewQueuePotentialCandidateFinding(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC)
	sink := &reportSinkAdapter{reviewQueue: sgReviewQueueStub{}, now: func() time.Time { return now }}
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusPotentialCandidate, Statement: "kandidát"},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-1"}},
			{ID: "H2", Status: agentloop.StatusActive},
		},
		PotentialRivals: []agentloop.PotentialRival{{HypothesisID: "H2", MissingRole: agentloop.PotentialRivalMissingCounter}},
	}
	row := sink.reviewQueueRow(mustUUID(t, store.NewID().String()), rep)
	if row == nil {
		t.Fatal("reviewQueueRow=nil, čakám unproven_finding riadok pre POTENTIAL_CANDIDATE")
	}
	if row.Kind != store.ReviewKindUnprovenFinding {
		t.Fatalf("kind=%q, čakám %q (žiadny nový kind)", row.Kind, store.ReviewKindUnprovenFinding)
	}
	if row.ExpiresAt.Valid {
		t.Fatalf("expires_at=%v, čakám NULL (kandidát nemá TTL)", row.ExpiresAt)
	}
	var snap []reviewSurvivorSnapshot
	if err := json.Unmarshal(row.Survivors, &snap); err != nil || len(snap) != 2 || snap[0].ID != "H1" {
		t.Fatalf("survivors=%s (err=%v), čakám snapshot H1+H2", row.Survivors, err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
