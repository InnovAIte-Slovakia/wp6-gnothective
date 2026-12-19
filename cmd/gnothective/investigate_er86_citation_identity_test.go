package main

// review finding — adaptér-level testy: citačné zlyhania gate prežívajú
// prepis claims a zháňajú verdikt na neexistujúci dôkaz.
//
// Kontrakty (Zadanie 1–4):
//  1. failure je viazaný na identitu claimu (index + hash obsahu), evidence_id
//     je len diagnostika — pokryté unit testami citation.ClaimFailures.
//  2. prepis claimov: failure pre odstránený/prepísaný claim sa zahodí; claim
//     so zmeneným citovaným dôkazom sa prehodnotí (re-gate).
//  3. verdict_reason nesmie obsahovať claim_index/evidence_id, ktorý v
//     záverečných claims[] neexistuje — assertNoDanglingFailureRefs (offline
//     analóg SQL checku AK; žiadny DB prístup — FCT-2026-1108-001 Path B).
//  4. ak po prečistení nezostane platný failure, verdikt sa prepočíta (nikdy
//     blind flip: PROVEN unesie len claim s overeným quote).
//
// Fixtures používajú reálny reportSinkAdapter (fake repo) — žiadna DB.

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// er86EvidenceText — verbatim snippet, ktorý claim PASSne (aj pre statement
// grounding root_cause.statementu "disk full").
const er86EvidenceText = "ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z (trace=1A2B3C4D5E6F7A8B)"

// er86Fixture — dva reálne evidence riadky (A = kľúčový dôkaz, B = dôkaz
// okrajového claimu) + sink s deterministickým prahom.
func er86Fixture(t *testing.T) (*reportSinkAdapter, *fakeReportRepo, *fakeEvidenceRepo, string, string) {
	t.Helper()
	invID := store.NewID().String()
	evidA := store.NewID().String()
	evidB := store.NewID().String()
	evRepo := &fakeEvidenceRepo{byID: map[pgtype.UUID]store.Evidence{
		mustUUID(t, evidA): {ID: mustUUID(t, evidA), RawResult: []byte(er86EvidenceText)},
		mustUUID(t, evidB): {ID: mustUUID(t, evidB), RawResult: []byte(er86EvidenceText)},
	}}
	repo := &fakeReportRepo{}
	sink := newReportSink(repo, evRepo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: gate prah nezávislý od env test runnera
	return sink, repo, evRepo, invID, evidA
}

// er86Persist — Save + unserializovaný report.json (kontrakt AK: rozhoduje
// ULOŽENÝ report, nie in-memory hodnota).
func er86Persist(t *testing.T, sink *reportSinkAdapter, repo *fakeReportRepo, invID string, rep agentloop.FinalReport) agentloop.FinalReport {
	t.Helper()
	if err := sink.Save(context.Background(), invID, rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if repo.lastCreate == nil {
		t.Fatal("Create nevolaný")
	}
	var persisted agentloop.FinalReport
	if err := json.Unmarshal(repo.lastCreate.JSON, &persisted); err != nil {
		t.Fatalf("report.json nie je platný JSON: %v", err)
	}
	return persisted
}

// er86ClaimIndexRef — claim_index=N referencia vo verdict_reason.
var er86ClaimIndexRef = regexp.MustCompile(`claim_index=(\d+)`)

// er86EvidenceIDRef — evidence_id=X referencia vo verdict_reason (segment tvar
// `evidence_id=<id>,` alebo `evidence_id <id>`).
var er86EvidenceIDRef = regexp.MustCompile(`evidence_id[= ]"?([^",)\s]+)"?`)

// assertNoDanglingFailureRefs — AK #272 offline ekvivalent SQL checku: každý
// claim_index vo verdict_reason musí existovať v záverečných claims[] a každý
// evidence_id musí byť citovaný niektorým záverečným claimom. Porušenie =
// failure odkazuje na claim/evidence, ktorý v uloženom reporte nie je.
func assertNoDanglingFailureRefs(t *testing.T, rep agentloop.FinalReport) {
	t.Helper()
	for _, m := range er86ClaimIndexRef.FindAllStringSubmatch(rep.VerdictReason, -1) {
		idx, err := strconv.Atoi(m[1])
		if err != nil || idx < 0 || idx >= len(rep.Claims) {
			t.Fatalf("verdict_reason odkazuje na claim_index=%s, ale claims[] má %d záznamov; vr=%q",
				m[1], len(rep.Claims), rep.VerdictReason)
		}
	}
	for _, m := range er86EvidenceIDRef.FindAllStringSubmatch(rep.VerdictReason, -1) {
		id := m[1]
		found := false
		for i := range rep.Claims {
			for _, cited := range rep.Claims[i].EvidenceIDs {
				if cited == id {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("verdict_reason odkazuje na evidence_id=%s, ktorý nie je v záverečných claims[]; vr=%q",
				id, rep.VerdictReason)
		}
	}
}

// TestER86StaleClaimFailureDoesNotBlockProven — Zadanie 2+4: FAIL claim
// okrajovej vetvy (cituje iný dôkaz než root_cause) sa downgradom ZAHODÍ;
// failure sa nesmie použiť vo verdikte, takže PROVEN ostáva podložené
// (jediný SUPPORT držiteľ s overeným quote, žiadny rival).
func TestER86StaleClaimFailureDoesNotBlockProven(t *testing.T) {
	sink, repo, _, invID, evidA := er86Fixture(t)
	// Druhé evidence ID fixture (dôkaz okrajového claimu); fixture ho pozná
	// podľa byID — vyber to, ktoré nie je evidA.
	evidB := er86SecondEvidenceID(t, sink, evidA)

	draft := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full", EvidenceIDs: []string{evidA}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "h1", Text: "disk full on sda1", Status: agentloop.StatusActive, EvidenceIDs: []string{evidA}},
		},
		Claims: []agentloop.Claim{
			{Text: er86EvidenceText, EvidenceIDs: []string{evidA}, QuotedEvidence: []string{"ERROR: disk full on /dev/sda1"}},
			// Okrajový claim: bez quoted_evidence → FAIL; cituje evidB, ktorý
			// root_cause necituje → ApplyDowngrade ho zahodí (peripheral).
			{Text: "latency medzi mikroslužbami vzrástla", EvidenceIDs: []string{evidB}},
		},
	}

	gated, passed := sink.Gate(context.Background(), invID, draft)
	if passed {
		t.Fatal("Gate passed=true, čakám false (jeden FAIL claim)")
	}
	if len(gated.Claims) != 1 {
		t.Fatalf("gated claims=%d, čakám 1 (okrajový FAIL claim zahodený)", len(gated.Claims))
	}
	if gated.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("gated RootCause.Status=%q, čakám PROVEN (stale failure nesmie zraziť verdikt)", gated.RootCause.Status)
	}
	persisted := er86Persist(t, sink, repo, invID, gated)
	if persisted.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("persisted root_cause_status=%q, čakám PROVEN", persisted.RootCause.Status)
	}
	if strings.Contains(persisted.VerdictReason, "citation_failures_block_proven") {
		t.Fatalf("persisted verdict_reason=%q nesie citation_failures_block_proven (stale failure)", persisted.VerdictReason)
	}
	assertNoDanglingFailureRefs(t, persisted)
}

// er86SecondEvidenceID — druhé evidence ID fixture (to, ktoré nie je keyID).
func er86SecondEvidenceID(t *testing.T, sink *reportSinkAdapter, keep string) string {
	t.Helper()
	repo, ok := sink.evidence.(*fakeEvidenceRepo)
	if !ok {
		t.Fatal("sink.evidence nie je fakeEvidenceRepo")
	}
	for id := range repo.byID {
		if id.String() != keep {
			return id.String()
		}
	}
	t.Fatal("fixture nemá druhé evidence ID")
	return ""
}

// TestER86DecisionBranchFailureVerdictReasonHasNoDanglingRefs — Zadanie 3:
// FAIL claim rozhodovacej vetvy sa odmietne (rejected_claims[]), PROVEN padá
// na UNRESOLVED, ale verdict_reason NESMIE odkazovať na claim_index/evidence_id
// mimo záverečných claims[]; detail je dohľadateľný z rejected_claims[].
func TestER86DecisionBranchFailureVerdictReasonHasNoDanglingRefs(t *testing.T) {
	sink, repo, _, invID, evidA := er86Fixture(t)

	draft := agentloop.FinalReport{
		// Prázdne root_cause.evidence_ids → všetky claimy sú rozhodovacia vetva.
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
		Claims: []agentloop.Claim{
			// Quoted_evidence neobsahuje žiadny token z dôkazu → excerpt_mismatch
			// s priestupným evidence_id (forenzná stopa v rejected_claims[]).
			{Text: "disk plný na sda1", EvidenceIDs: []string{evidA}, QuotedEvidence: []string{"úplne iný text bez zhody"}},
		},
	}

	gated, passed := sink.Gate(context.Background(), invID, draft)
	if passed {
		t.Fatal("Gate passed=true, čakám false (FAIL claim)")
	}
	if gated.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("gated RootCause.Status=%q, čakám UNRESOLVED (FAIL rozhodovacej vetvy)", gated.RootCause.Status)
	}
	if len(gated.Claims) != 0 {
		t.Fatalf("gated claims=%d, čakám 0 (FAIL claim odstránený z claims[])", len(gated.Claims))
	}
	persisted := er86Persist(t, sink, repo, invID, gated)
	if len(persisted.RejectedClaims) != 1 {
		t.Fatalf("persisted rejected_claims=%d, čakám 1", len(persisted.RejectedClaims))
	}
	if !strings.Contains(persisted.RejectedClaims[0].EliminationReason, evidA) {
		t.Fatalf("rejected_claims[0].elimination_reason=%q nemá evidence_id %s (failure musí byť dohľadateľný)", persisted.RejectedClaims[0].EliminationReason, evidA)
	}
	if !strings.Contains(persisted.VerdictReason, "downgrade: citation gate FAIL claimov") {
		t.Fatalf("persisted verdict_reason=%q nemá segment demócie", persisted.VerdictReason)
	}
	assertNoDanglingFailureRefs(t, persisted)
}

// TestER86RewrittenEvidenceReevaluatesClaim — Zadanie 2: model prepíše
// citovaný dôkaz claimu (repair turn) → claim sa re-gateuje; starý failure sa
// nesmie preniesť a verdikt ostane PROVEN s podloženým quote.
func TestER86RewrittenEvidenceReevaluatesClaim(t *testing.T) {
	sink, repo, _, invID, evidA := er86Fixture(t)
	evidB := er86SecondEvidenceID(t, sink, evidA)

	// Draft 1: claim bez quoted_evidence → FAIL (claim sa odmietne).
	draft := agentloop.FinalReport{
		RootCause:  agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full", EvidenceIDs: []string{evidA}},
		Hypotheses: []agentloop.Hypothesis{{ID: "h1", Status: agentloop.StatusActive, EvidenceIDs: []string{evidA}}},
		Claims:     []agentloop.Claim{{Text: "disk full on sda1", EvidenceIDs: []string{evidB}}},
	}
	if _, passed := sink.Gate(context.Background(), invID, draft); passed {
		t.Fatal("Gate draftu passed=true, čakám false (chýba quote)")
	}

	// Draft 2 (model prepísal citovaný dôkaz + quote) — re-gate nad AKTUÁLNYM
	// draftom: claim PASS, žiadny prenesený failure.
	repaired := draft
	repaired.Claims = []agentloop.Claim{{
		Text:           "disk full on sda1",
		EvidenceIDs:    []string{evidA},
		QuotedEvidence: []string{"ERROR: disk full on /dev/sda1"},
	}}
	gated, passed := sink.Gate(context.Background(), invID, repaired)
	if !passed {
		t.Fatal("Gate repaired draftu passed=false, čakám true (claim sa prehodnotil)")
	}
	if gated.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("gated RootCause.Status=%q, čakám PROVEN (podložený quote)", gated.RootCause.Status)
	}
	persisted := er86Persist(t, sink, repo, invID, gated)
	if persisted.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("persisted root_cause_status=%q, čakám PROVEN", persisted.RootCause.Status)
	}
	if strings.Contains(persisted.VerdictReason, "citation gate claim failed") {
		t.Fatalf("persisted verdict_reason=%q nesie stale claim failure po prepise", persisted.VerdictReason)
	}
	assertNoDanglingFailureRefs(t, persisted)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
