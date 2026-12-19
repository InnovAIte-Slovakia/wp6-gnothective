// S-D (AK-1/AK-2) — reportSinkAdapter.GateWithRepair testy
// gate nad draftom + štruktúrované repair hinty. Eligibility (near-miss band
// [0.8, threshold) pre excerpt_mismatch) rozhoduje ADAPTÉR cez
// citation.RepairEligible; halucinačné pásmo a PASS claims hinty nedostanú.
// Cross-wired kandidát: quote byte-verbatim v inom evidence zázname (AK-2).
// Čisté (bez DB) — mapEvidenceRepo. Deterministické (krátke raw → view ==
// raw, ratio počítateľné ručne: 1 substitúcia / 13 tokenov ≈ 0.923).
package main

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// mapEvidenceRepo — fake store.EvidenceRepository s mapou id → row (Get aj
// ListByInvestigation z tej istej množiny; fakeEvidenceRepo Get hľadá len
// last, tu potrebujeme viac záznamov pre cross-wiring).
type mapEvidenceRepo struct {
	rows    []store.Evidence
	listErr error
}

func (r *mapEvidenceRepo) Create(context.Context, store.Evidence) error { return nil }
func (r *mapEvidenceRepo) Get(_ context.Context, id pgtype.UUID) (store.Evidence, error) {
	for _, ev := range r.rows {
		if ev.ID == id {
			return ev, nil
		}
	}
	return store.Evidence{}, store.ErrNotFound
}
func (r *mapEvidenceRepo) ListByInvestigation(context.Context, pgtype.UUID) ([]store.Evidence, error) {
	return r.rows, r.listErr
}
func (r *mapEvidenceRepo) Delete(context.Context, pgtype.UUID) error { return nil }
func (r *mapEvidenceRepo) DeleteOlderThan(context.Context, time.Time, int32) (int64, error) {
	return 0, nil
}
func (r *mapEvidenceRepo) MaterializeExcerpts(context.Context, pgtype.UUID) (bool, error) {
	return true, nil
}

// repair hint fixture — near-miss geometria (1 token substitúcia / 13 tokenov):
//
//	evidenceA raw:  "…retry budget exhausted upstream"   (13 tokenov)
//	quote (claim):  "…retry budget consumed upstream"    (ratio vs A ≈ 0.923)
//	evidenceB raw:  obsahuje quote BYTE-VERBATIM         (cross-wired kandidát)
const (
	repairRawA = "timeout exceeded for service checkout-api after 30000ms retry budget exhausted upstream"
	// repairNearMissQuote — agentova parafráza (1 zmenený token voči A).
	repairNearMissQuote = "timeout exceeded for service checkout-api after 30000ms retry budget consumed upstream"
	// repairRawB — INÝ evidence záznam, ktorý quote obsahuje doslova.
	repairRawB = "2026-09-11 alert: timeout exceeded for service checkout-api after 30000ms retry budget consumed upstream (host api-7)"
	// repairUnrelatedQuote — halucinačné pásmo (žiadny token spoločný s A).
	repairUnrelatedQuote = "queue depth zabbix proxy replication lag grew overnight"
)

// gateRepairFixture — sink nad mapEvidenceRepo s dvoma dôkazmi (A cited, B
// cross-wired). Vráti sink + idčky.
func gateRepairFixture(t *testing.T) (*reportSinkAdapter, *mapEvidenceRepo, string, string, string) {
	t.Helper()
	invID := store.NewID().String()
	evidA := store.NewID().String()
	evidB := store.NewID().String()
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, evidA), RawResult: []byte(repairRawA)},
		{ID: mustUUID(t, evidB), RawResult: []byte(repairRawB)},
	}}
	repRepo := &fakeReportRepo{}
	sink := newReportSink(repRepo, repo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: prah nezávislý od env test runnera
	return sink, repo, invID, evidA, evidB
}

// TestGateWithRepairNearMissHint — AK-1: excerpt_mismatch v near-miss bande
// [0.8, 0.95) → JEDEN hint: cited evidence_id + jeho výrez (re-quote základ)
// + aktuálny quote. Ratio sa nesie v hintu (audit/diagnostika).
func TestGateWithRepairNearMissHint(t *testing.T) {
	sink, _, invID, evidA, _ := gateRepairFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "checkout api timeouts"},
		Claims: []agentloop.Claim{{
			Text:           "checkout-api timeout after retry budget exhausted",
			EvidenceIDs:    []string{evidA},
			QuotedEvidence: []string{repairNearMissQuote},
		}},
	}

	gated, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false (near-miss quote FAILne gate)")
	}
	if !gated.CitationGateDone {
		t.Fatal("CitationGateDone=false, čakám true (gate bežala)")
	}
	if len(hints) != 1 {
		t.Fatalf("hints=%d, čakám 1 (jeden eligible near-miss claim)", len(hints))
	}
	h := hints[0]
	if h.ClaimIndex != 0 || h.EvidenceID != evidA {
		t.Fatalf("hint claimIndex=%d evidenceID=%q, čakám 0/%s", h.ClaimIndex, h.EvidenceID, evidA)
	}
	if h.Ratio < 0.8 || h.Ratio >= 0.95 {
		t.Fatalf("hint ratio=%.3f, čakám near-miss band [0.8, 0.95)", h.Ratio)
	}
	if !strings.Contains(h.EvidenceExcerpt, "retry budget exhausted") {
		t.Fatalf("hint excerpt=%q, čakám výrez citovaného dôkazu A", h.EvidenceExcerpt)
	}
	if len(h.QuotedEvidence) != 1 || h.QuotedEvidence[0] != repairNearMissQuote {
		t.Fatalf("hint quoted=%v, čakám aktuálny quote claimu", h.QuotedEvidence)
	}
}

// TestGateWithRepairHallucinationNoHint — AK-1 „cap na podozrenie": quote
// bez súvislosti s citovaným dôkazom (ratio ~0 < 0.3, pattern 09ec8ee2#3) →
// gate FAIL bez hintov (anti-halucinačné pody GS-112/GS-147 nerepairovateľné).
func TestGateWithRepairHallucinationNoHint(t *testing.T) {
	sink, _, invID, evidA, _ := gateRepairFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "zabbix queue"},
		Claims: []agentloop.Claim{{
			Text:           "zabbix proxy queue overflowed overnight",
			EvidenceIDs:    []string{evidA},
			QuotedEvidence: []string{repairUnrelatedQuote},
		}},
	}

	gated, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false (halucinácia FAILne gate)")
	}
	if gated.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("RootCause.Status=%q, čakám UNRESOLVED (FAIL downgrade)", gated.RootCause.Status)
	}
	if len(hints) != 0 {
		t.Fatalf("hints=%d, čakám 0 (halucinačné pásmo NIE je repairovateľné)", len(hints))
	}
}

// TestGateWithRepairCrossWiredCandidate — AK-2: quote existuje byte-verbatim
// v INOM evidence zázname (B) → hint navrhuje B ako kandidáta re-mapu (agent
// rozhoduje; reverse lookup je len konštrukcia hintu).
func TestGateWithRepairCrossWiredCandidate(t *testing.T) {
	sink, _, invID, evidA, evidB := gateRepairFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "checkout api timeouts"},
		Claims: []agentloop.Claim{{
			Text:           "checkout-api timeout after retry budget consumed",
			EvidenceIDs:    []string{evidA},
			QuotedEvidence: []string{repairNearMissQuote},
		}},
	}

	_, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false")
	}
	if len(hints) != 1 {
		t.Fatalf("hints=%d, čakám 1", len(hints))
	}
	h := hints[0]
	if len(h.Candidates) != 1 {
		t.Fatalf("candidates=%d, čakám 1 (quote verbatim v B)", len(h.Candidates))
	}
	c := h.Candidates[0]
	if c.EvidenceID != evidB {
		t.Fatalf("candidate evidenceID=%q, čakám %s (cross-wired záznam)", c.EvidenceID, evidB)
	}
	if !strings.Contains(c.Excerpt, repairNearMissQuote) {
		t.Fatalf("candidate excerpt=%q, čakám výrez okolo quote v B", c.Excerpt)
	}
}

// TestGateWithRepairPassNoHints — gate-PASS (verbatim quote v citovanom
// dôkaze) → bez hintov, bez downgrade.
func TestGateWithRepairPassNoHints(t *testing.T) {
	sink, _, invID, evidA, _ := gateRepairFixture(t)
	rep := agentloop.FinalReport{
		// review finding AK-4: PROVEN statement musí mať vlastnú bázu (root_cause.
		// evidence_ids) — claim dôkaz je zároveň basis (produkčný report shape).
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "checkout api timeouts", EvidenceIDs: []string{evidA}},
		Claims: []agentloop.Claim{{
			Text:           "checkout-api timeout after retry budget exhausted",
			EvidenceIDs:    []string{evidA},
			QuotedEvidence: []string{repairRawA}, // byte-verbatim
		}},
	}

	gated, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if !passed {
		t.Fatal("passed=false, čakám true (verbatim quote)")
	}
	if len(hints) != 0 {
		t.Fatalf("hints=%d, čakám 0 (PASS bez hintov)", len(hints))
	}
	if gated.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN", gated.RootCause.Status)
	}
}

// TestGateWithRepairOnlyNearMissEligible — mixed claims: near-miss claim
// dostane hint, halucinovaný claim NIE (per-claim eligibility); hint nesie
// ClaimIndex len eligible claimu.
func TestGateWithRepairOnlyNearMissEligible(t *testing.T) {
	sink, _, invID, evidA, _ := gateRepairFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "mixed"},
		Claims: []agentloop.Claim{
			{Text: "zabbix proxy queue overflowed overnight", EvidenceIDs: []string{evidA}, QuotedEvidence: []string{repairUnrelatedQuote}},
			{Text: "checkout-api timeout after retry budget consumed", EvidenceIDs: []string{evidA}, QuotedEvidence: []string{repairNearMissQuote}},
		},
	}

	_, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false (obe claims FAIL)")
	}
	if len(hints) != 1 {
		t.Fatalf("hints=%d, čakám 1 (iba near-miss claim je eligible)", len(hints))
	}
	if hints[0].ClaimIndex != 1 {
		t.Fatalf("hint claimIndex=%d, čakám 1 (near-miss claim), halucinácia (0) NIE eligible", hints[0].ClaimIndex)
	}
}

// TestGateWithRepairLookupFailureStillHints — ListByInvestigation zlyhá →
// cross-wired lookup je best-effort: hint existuje (bez kandidátov), gate
// FAIL je nezmenený; repair turn môže bežať aspoň na re-quote.
func TestGateWithRepairLookupFailureStillHints(t *testing.T) {
	sink, repo, invID, evidA, _ := gateRepairFixture(t)
	repo.listErr = errTestLookup
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "checkout api timeouts"},
		Claims: []agentloop.Claim{{
			Text:           "checkout-api timeout after retry budget consumed",
			EvidenceIDs:    []string{evidA},
			QuotedEvidence: []string{repairNearMissQuote},
		}},
	}

	_, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false")
	}
	if len(hints) != 1 {
		t.Fatalf("hints=%d, čakám 1 (lookup failure nesmie zablokovať hint)", len(hints))
	}
	if len(hints[0].Candidates) != 0 {
		t.Fatalf("candidates=%d, čakám 0 (lookup zlyhal — best-effort bez kandidátov)", len(hints[0].Candidates))
	}
}

// errTestLookup — deterministická chyba pre ListByInvestigation.
var errTestLookup = errors.New("evidence list lookup failed (test)")

// --- S-6 (requirement): repair extension ---------------------------------

// entityMismatchFixture — evidence s 60 logickými riadkami (produkčný head
// strop 50 → Material.Truncated=true). Absence override preto claim správne
// odmietne (orezaná báza nič nedokazuje), ale S-6a mu dá repair hint.
func entityMismatchFixture(t *testing.T) (*reportSinkAdapter, string, string) {
	t.Helper()
	invID := store.NewID().String()
	evID := store.NewID().String()
	lines := make([]string, 0, 60)
	lines = append(lines, "litellm is running with healthy replicas")
	for i := 1; i < 60; i++ {
		lines = append(lines, "filler line "+strconv.Itoa(i))
	}
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, evID), RawResult: []byte(strings.Join(lines, "\n"))},
	}}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95
	return sink, invID, evID
}

// TestGateWithRepairEntityMismatchHint — S-6a: entity_mismatch s absence cue,
// práve jednou chýbajúcou kotvou (IP) a scope kotvou (svc litellm) pokrytou
// bázou dostane repair hint (rovnaký kanál ako excerpt near-miss). Báza je
// orezaná, takže absence override claim nevyrieši — hint je práve preto.
func TestGateWithRepairEntityMismatchHint(t *testing.T) {
	sink, invID, evID := entityMismatchFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "pod ip absent"},
		Claims: []agentloop.Claim{{
			Text:           "No pod holds 203.0.113.64 in service litellm",
			EvidenceIDs:    []string{evID},
			QuotedEvidence: []string{"litellm is running"},
		}},
	}
	gated, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false (orezaná báza → entity_mismatch)")
	}
	if !gated.CitationGateDone {
		t.Fatal("CitationGateDone=false, čakám true")
	}
	if len(hints) != 1 {
		t.Fatalf("hints=%d, čakám 1 (S-6a entity_mismatch hint)", len(hints))
	}
	h := hints[0]
	if h.Reason != "entity_mismatch" {
		t.Fatalf("hint reason = %q, čakám entity_mismatch", h.Reason)
	}
	if h.ClaimIndex != 0 || h.EvidenceID != evID {
		t.Fatalf("hint claimIndex=%d evidenceID=%q, čakám 0/%s", h.ClaimIndex, h.EvidenceID, evID)
	}
	if !strings.Contains(h.EvidenceExcerpt, "litellm is running") {
		t.Fatalf("hint excerpt=%q, čakám výrez citovaného dôkazu", h.EvidenceExcerpt)
	}
}

// TestGateWithRepairExistenceRemapHint — S-6b: claim cituje neexistujúce
// evidence_id, ale quoted_evidence sa byte-verbatim nachádza v INEJ evidence
// investigácie → reverse lookup vráti kandidáta a hint navrhne re-map.
func TestGateWithRepairExistenceRemapHint(t *testing.T) {
	sink, _, invID, _, evidB := gateRepairFixture(t)
	missingID := store.NewID().String()
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "checkout timeouts"},
		Claims: []agentloop.Claim{{
			Text:           "checkout-api timeout after retry budget consumed upstream",
			EvidenceIDs:    []string{missingID},
			QuotedEvidence: []string{"retry budget consumed upstream"},
		}},
	}
	_, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false (existence FAIL)")
	}
	if len(hints) != 1 {
		t.Fatalf("hints=%d, čakám 1 (S-6b re-map hint)", len(hints))
	}
	h := hints[0]
	if h.Reason != "evidence_not_found" {
		t.Fatalf("hint reason = %q, čakám evidence_not_found", h.Reason)
	}
	if h.EvidenceID != missingID {
		t.Fatalf("hint evidenceID = %q, čakám chýbajúce %s", h.EvidenceID, missingID)
	}
	if len(h.Candidates) != 1 || h.Candidates[0].EvidenceID != evidB {
		t.Fatalf("candidates = %+v, čakám jedného kandidáta %s", h.Candidates, evidB)
	}
	if !strings.Contains(h.Candidates[0].Excerpt, "retry budget consumed upstream") {
		t.Fatalf("candidate excerpt=%q, čaká quote", h.Candidates[0].Excerpt)
	}
}

// TestGateWithRepairExistenceNoCandidateNoHint — S-6b miss: keď sa
// quoted_evidence nenájde v žiadnej inej evidence, hint NEvzniká (agent
// nedostane prázdny „skús hádať" repair turn).
func TestGateWithRepairExistenceNoCandidateNoHint(t *testing.T) {
	sink, _, invID, _, _ := gateRepairFixture(t)
	missingID := store.NewID().String()
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "x"},
		Claims: []agentloop.Claim{{
			Text:           "phantom evidence claim",
			EvidenceIDs:    []string{missingID},
			QuotedEvidence: []string{"quote that exists nowhere in this investigation"},
		}},
	}
	_, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false (existence FAIL)")
	}
	if len(hints) != 0 {
		t.Fatalf("hints=%d, čakám 0 (reverse lookup miss → žiadny hint)", len(hints))
	}
}

// --- C (review finding): cross-evidence re-map mimo near-miss pásma --------

// Fixture C: citovaný dôkaz A je ZLÝ (quote sa v ňom nenachádza), ale quote je
// byte-verbatim v INOM dôkaze B toho istého behu — presne trieda 13c99bc7
// (claim REJECTED na quote-selection, obsah reálny a citovateľný). Ratio voči
// A je pre oba C quotes mimo near-miss pásma; floor quote je pod 0.3.
const (
	// cRepairRawA — citovaný (zlý) dôkaz claimu.
	cRepairRawA = "timeout exceeded for service checkout-api after 30000ms retry budget exhausted upstream"
	// cRepairRawB — iný dôkaz toho istého behu; nesie oba C quotes verbatim.
	cRepairRawB = "2026-09-11 alert: timeout exceeded for payment gateway (payments-3); zabbix proxy replication lag grew overnight"
	// cRepairBandQuote — verbatim v B, voči A ratio ≈ 0,6 (pod pásmom, nad floor).
	cRepairBandQuote = "timeout exceeded for payment gateway"
	// cRepairFloorQuote — verbatim v B, voči A ratio ≈ 0 (< halucinačná podlaha 0,3).
	cRepairFloorQuote = "zabbix proxy replication lag"
	// cRepairAbsentQuote — pod pásmom a NIE JE v žiadnej evidencii (band bez cross-hitu).
	cRepairAbsentQuote = "timeout exceeded for billing gateway"
	// cRepairHallucinatedQuote — nikde v evidenciách, ratio ≈ 0 (floor pin).
	cRepairHallucinatedQuote = "sourdough starter fermentation temperature"
)

// cCrossEvidenceFixture — sink s dvoma dôkazmi investigácie (A citovaný, B
// cross-wired); rovnaká geometria ako gateRepairFixture, iný obsah.
func cCrossEvidenceFixture(t *testing.T) (*reportSinkAdapter, string, string, string) {
	t.Helper()
	invID := store.NewID().String()
	evidA := store.NewID().String()
	evidB := store.NewID().String()
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, evidA), RawResult: []byte(cRepairRawA)},
		{ID: mustUUID(t, evidB), RawResult: []byte(cRepairRawB)},
	}}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: prah nezávislý od env test runnera
	return sink, invID, evidA, evidB
}

// TestGateWithRepairCrossEvidenceRemapOutsideBand — C (review finding #215, AK-4)
// excerpt_mismatch, ktorého quote sa nájde byte-verbatim v INEJ evidencii,
// dostane re-map hint AJ mimo near-miss pásma (a AJ pod halucinačnou
// podlahou) — verbatim cross-hit je deterministický dôkaz mis-attribúcie.
// Bez cross-hitu sa pásmo/floor správajú presne ako doteraz (regresné piny).
func TestGateWithRepairCrossEvidenceRemapOutsideBand(t *testing.T) {
	cases := []struct {
		name          string
		quote         string
		wantHint      bool
		wantCandidate bool
		// wantReason — C hint nesie reason excerpt_mismatch; pôvodný near-miss
		// hint reason NEnastavuje (renderer defaultuje na excerpt_mismatch) —
		// obe formy sú zmluvne "rovnaký reason", pin drží obe.
		wantReason string
		minRatio   float64
		maxRatio   float64
	}{
		{name: "cross-hit mimo pásma (ratio <0,8, nad floor)", quote: cRepairBandQuote, wantHint: true, wantCandidate: true, wantReason: "excerpt_mismatch", minRatio: 0.3, maxRatio: 0.8},
		{name: "cross-hit pod halucinačnou podlahou (<0,3) — floor bypass", quote: cRepairFloorQuote, wantHint: true, wantCandidate: true, wantReason: "excerpt_mismatch", minRatio: 0, maxRatio: 0.3},
		{name: "mimo pásma bez cross-hitu → žiadny hint", quote: cRepairAbsentQuote, wantHint: false, minRatio: 0.3, maxRatio: 0.8},
		{name: "near-miss pásmo bez cross-hitu → hint (regresný pin)", quote: repairNearMissQuote, wantHint: true, wantCandidate: false, minRatio: 0.8, maxRatio: 0.95},
		{name: "halucinačné pásmo bez cross-hitu → žiadny hint (floor pin)", quote: cRepairHallucinatedQuote, wantHint: false, minRatio: 0, maxRatio: 0.3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink, invID, evidA, evidB := cCrossEvidenceFixture(t)
			rep := agentloop.FinalReport{
				RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "checkout timings"},
				Claims: []agentloop.Claim{{
					Text:           "checkout-api timeout after retry budget exhausted upstream",
					EvidenceIDs:    []string{evidA},
					QuotedEvidence: []string{tc.quote},
				}},
			}
			_, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
			if passed {
				t.Fatalf("passed=true, čakám false (quote nie je v citovanom dôkaze A)")
			}
			if !tc.wantHint {
				if len(hints) != 0 {
					t.Fatalf("hints=%d, čakám 0 (bez cross-hitu sa pásmo/floor nesmú rozšíriť): %+v", len(hints), hints)
				}
				return
			}
			if len(hints) != 1 {
				t.Fatalf("hints=%d, čakám 1 (C re-map hint)", len(hints))
			}
			h := hints[0]
			if h.ClaimIndex != 0 || h.EvidenceID != evidA {
				t.Fatalf("hint claimIndex=%d evidenceID=%q, čakám 0/%s", h.ClaimIndex, h.EvidenceID, evidA)
			}
			if h.Reason != tc.wantReason {
				t.Fatalf("hint reason=%q, čakám %q (C = excerpt_mismatch, near-miss = prázdny reason s renderer defaultom)", h.Reason, tc.wantReason)
			}
			if h.Ratio < tc.minRatio || h.Ratio >= tc.maxRatio {
				t.Fatalf("hint ratio=%.3f, čakám [%.2f, %.2f)", h.Ratio, tc.minRatio, tc.maxRatio)
			}
			if !tc.wantCandidate {
				if len(h.Candidates) != 0 {
					t.Fatalf("candidates=%d, čakám 0 (near-miss bez cross-hitu)", len(h.Candidates))
				}
				return
			}
			if len(h.Candidates) != 1 {
				t.Fatalf("candidates=%d, čakám 1 (quote verbatim v B)", len(h.Candidates))
			}
			if c := h.Candidates[0]; c.EvidenceID != evidB || !strings.Contains(c.Excerpt, tc.quote) {
				t.Fatalf("candidate=%+v, čakám evidence B (%s) s výrezom okolo quote", c, evidB)
			}
		})
	}
}

// TestGateWithRepairCrossEvidenceRemapReGatePass — C (review finding #215, AK-4) e2e na
// REÁLNEJ citation gate: claim cituje dôkaz A, quote je však byte-verbatim
// v dôkaze B (ratio voči A ~0 → aj pod halucinačnou podlahou). Prvý beh:
// FAIL excerpt_mismatch + hint s kandidátom B. Agent TVRDÍ re-map (AK-2:
// rozhoduje agent, žiadny auto-remap) — druhý beh s evidence_ids=[B] PASSne
// (quote je v B verbatim; B3 fast-path v gate → Ratio 1.0, pin
// TestGateVerbatimQuoteFastPath v citation balíku).
func TestGateWithRepairCrossEvidenceRemapReGatePass(t *testing.T) {
	sink, invID, evidA, evidB := cCrossEvidenceFixture(t)
	const claimText = "checkout-api timeout after retry budget exhausted upstream"
	rep := agentloop.FinalReport{
		// review finding AK-4: prvý beh — claim A je decision-branch claim (basis A)
		// takže FAIL demuje PROVEN→UNRESOLVED (pôvodná semantika).
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "checkout timings", EvidenceIDs: []string{evidA}},
		Claims: []agentloop.Claim{{
			Text:           claimText,
			EvidenceIDs:    []string{evidA},
			QuotedEvidence: []string{cRepairFloorQuote},
		}},
	}

	gated, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false (quote nie je v citovanom dôkaze A)")
	}
	if gated.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("RootCause.Status=%q, čakám UNRESOLVED (FAIL downgrade)", gated.RootCause.Status)
	}
	// review finding: FAIL claim je odstránený z claims[] — jeho detail
	// (excerpt_mismatch) je forenzne v rejected_claims[]; verdict_reason nesie
	// len bez-ID segment demócie (nesmie odkazovať na claim mimo claims[]).
	if !strings.Contains(gated.VerdictReason, "downgrade: citation gate FAIL claimov") {
		t.Fatalf("VerdictReason=%q, čakám segment demócie citation gate", gated.VerdictReason)
	}
	rejectedReason := ""
	for _, h := range gated.RejectedClaims {
		rejectedReason = h.EliminationReason
	}
	if !strings.Contains(rejectedReason, "below threshold") {
		t.Fatalf("rejected_claims elimination_reason=%q, čakám excerpt_mismatch detail (reason sa nemení)", rejectedReason)
	}
	if len(hints) != 1 {
		t.Fatalf("hints=%d, čakám 1 (C re-map hint pod pásmom aj pod floor)", len(hints))
	}
	h := hints[0]
	if h.Ratio >= 0.3 {
		t.Fatalf("hint ratio=%.3f, čakám < 0.3 (floor bypass sa testuje)", h.Ratio)
	}
	if len(h.Candidates) != 1 || h.Candidates[0].EvidenceID != evidB {
		t.Fatalf("candidates=%+v, čakám jedného kandidáta %s", h.Candidates, evidB)
	}

	// Agentov jediný repair turn: TEN ISTÝ claim text aj quote, IBA evidence_ids A → B.
	// review finding AK-4: statement basis sa re-mapuje spolu s claimom (B), aby re-gate
	// PASS udržal PROVEN (statement má claim-level podloženie v báze).
	repaired := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: rep.RootCause.Statement, EvidenceIDs: []string{evidB}},
		Claims: []agentloop.Claim{{
			Text:           claimText,
			EvidenceIDs:    []string{evidB},
			QuotedEvidence: []string{cRepairFloorQuote},
		}},
	}
	gated2, passed2, hints2 := sink.GateWithRepair(context.Background(), invID, repaired)
	if !passed2 {
		t.Fatalf("re-gate po re-mape FAILol (claim=%+v verdictReason=%q)", gated2.Claims, gated2.VerdictReason)
	}
	if len(hints2) != 0 {
		t.Fatalf("hints=%d, čakám 0 (PASS bez hintov)", len(hints2))
	}
	if gated2.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (re-gate PASS)", gated2.RootCause.Status)
	}
	if len(gated2.Claims) != 1 || len(gated2.Claims[0].EvidenceIDs) != 1 || gated2.Claims[0].EvidenceIDs[0] != evidB {
		t.Fatalf("claims=%+v, čakám reparovaný claim s evidence_ids [%s]", gated2.Claims, evidB)
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: pass/remap fixtures — root_cause.evidence_ids doplnené ako statement basis pre AK-4 decider; assertion nezmenené)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
