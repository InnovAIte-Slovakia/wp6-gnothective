package main

// S-F (AK-3) — gate-first adaptér testy: reportSinkAdapter ako
// agentloop.ReportGate (gate nad draftom v loop fáze) + Save konzumujúci
// precomputed verdikty (žiadne dvojité vykonanie gate). Čisté (bez DB).

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// countingEvidenceRepo — fakeEvidenceRepo + počítač Get volaní: dôkaz, že Save
// po loop-ovej gate NEVYKONÁVA gate znova (double execution pin).
type countingEvidenceRepo struct {
	*fakeEvidenceRepo
	getCalls int
}

func (r *countingEvidenceRepo) Get(ctx context.Context, id pgtype.UUID) (store.Evidence, error) {
	r.getCalls++
	return r.fakeEvidenceRepo.Get(ctx, id)
}

// gateFirstFixture — evidence repo s jedným raw dôkazom + sink nad fake repomi.
func gateFirstFixture(t *testing.T) (*countingEvidenceRepo, *fakeReportRepo, *reportSinkAdapter, string, string) {
	t.Helper()
	invID := store.NewID().String()
	evidID := store.NewID().String()
	evRepo := &countingEvidenceRepo{fakeEvidenceRepo: &fakeEvidenceRepo{last: &store.Evidence{
		ID:        mustUUID(t, evidID),
		RawResult: []byte("ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z (trace=1A2B3C4D5E6F7A8B)"),
	}}}
	repRepo := &fakeReportRepo{}
	sink := newReportSink(repRepo, evRepo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: gate prah nezávislý od env test runnera
	return evRepo, repRepo, sink, invID, evidID
}

// TestReportSinkAdapterGateFirstFailThenSave — FAIL cesta: Gate v loop fáze
// zamietne draft claim (downgrade PROVEN → UNRESOLVED + verdict_reason), Save
// precomputed verdikty KONZUMUJE (gate sa NEOPAKUJE — žiadne ďalšie Get
// volania) a report sa aj tak perzistuje s FAIL verdiktom (audit trail).
func TestReportSinkAdapterGateFirstFailThenSave(t *testing.T) {
	evRepo, repRepo, sink, invID, evidID := gateFirstFixture(t)

	passExcerpt := "ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z"
	mismatchText := "network latency between microservices increased sharply overnight"
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
		Claims: []agentloop.Claim{
			{Text: passExcerpt, EvidenceIDs: []string{evidID}, QuotedEvidence: []string{passExcerpt}},
			{Text: mismatchText, EvidenceIDs: []string{evidID}}, // bez snippetu → FAIL
		},
	}

	gated, passed := sink.Gate(context.Background(), invID, rep)
	if passed {
		t.Fatal("Gate passed=true, čakám false (mismatch claim bez quoted_evidence)")
	}
	if !gated.CitationGateDone {
		t.Fatal("Gate: CitationGateDone=false, čakám true (gate prebehla)")
	}
	if gated.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("gated RootCause.Status=%q, čakám UNRESOLVED (FAIL downgrade)", gated.RootCause.Status)
	}
	// review finding: verdict_reason NESMIE odkazovať na claim/evidence
	// ktorý v záverečných claims[] nie je — FAIL claim bol downgradom
	// odstránený, preto segment nesie len bez-ID dôvod demócie. Per-claim detail
	// je forenzná stopa v rejected_claims[].elimination_reason.
	if !strings.Contains(gated.VerdictReason, "downgrade: citation gate FAIL claimov") {
		t.Fatalf("gated VerdictReason=%q, čakám segment demócie citation gate", gated.VerdictReason)
	}
	if strings.Contains(gated.VerdictReason, "citation gate claim failed") {
		t.Fatalf("gated VerdictReason=%q obsahuje stale claim failure segment (claim mimo claims[])", gated.VerdictReason)
	}
	if len(gated.Claims) != 1 {
		t.Fatalf("gated claims=%d, čakám 1 (FAIL claim preklasifikovaný)", len(gated.Claims))
	}
	callsAfterGate := evRepo.getCalls
	if callsAfterGate == 0 {
		t.Fatal("gate nečítala evidence store (getCalls=0)")
	}

	if err := sink.Save(context.Background(), invID, gated); err != nil {
		t.Fatalf("Save po gate: %v", err)
	}
	// AK-3/no-double-execution: Save NESMIE znova vykonať gate.
	if evRepo.getCalls != callsAfterGate {
		t.Fatalf("evidence Get calls=%d po Save, čakám %d (gate sa nesmie opakovať)",
			evRepo.getCalls, callsAfterGate)
	}
	got := repRepo.lastCreate
	if got == nil {
		t.Fatal("Create nevolaný — FAIL report sa musí perzistovať (audit trail)")
	}
	// FAIL verdikt perzistovaný (stĺpec + dokument).
	if got.RootCauseStatus != agentloop.StatusUnresolved {
		t.Fatalf("persisted root_cause_status=%q, čakám UNRESOLVED", got.RootCauseStatus)
	}
	var persisted agentloop.FinalReport
	if err := json.Unmarshal(got.JSON, &persisted); err != nil {
		t.Fatalf("report.json nie je platný JSON: %v", err)
	}
	if len(persisted.Claims) != 1 {
		t.Fatalf("persisted claims=%d, čakám 1 (PASS claim)", len(persisted.Claims))
	}
	if n := strings.Count(persisted.VerdictReason, "citation gate claim failed"); n != 0 {
		t.Fatalf("persisted verdict_reason má %d stale gate FAIL segmentov, čakám 0 (ER-86/#272: failure nesmie odkazovať na claim mimo claims[]); vr=%q", n, persisted.VerdictReason)
	}
	if !strings.Contains(persisted.VerdictReason, "downgrade: citation gate FAIL claimov") {
		t.Fatalf("persisted verdict_reason=%q, čakám bez-ID segment demócie", persisted.VerdictReason)
	}
	// Forenzná stopa odmietnutého claimu: rejected_claims[] nesie detail
	// (claim aj jeho evidence_ids sú uložené → failure je dohľadateľný).
	if len(persisted.RejectedClaims) != 1 {
		t.Fatalf("persisted rejected_claims=%d, čakám 1", len(persisted.RejectedClaims))
	}
	if !strings.Contains(persisted.RejectedClaims[0].EliminationReason, "citation gate") {
		t.Fatalf("rejected_claims[0].elimination_reason=%q nemá gate detail", persisted.RejectedClaims[0].EliminationReason)
	}
	// Failure je dohľadateľný: odmietnutý claim nesie svoje evidence_ids.
	if len(persisted.RejectedClaims[0].EvidenceIDs) != 1 || persisted.RejectedClaims[0].EvidenceIDs[0] != evidID {
		t.Fatalf("rejected_claims[0].evidence_ids=%v, čakám [%s]", persisted.RejectedClaims[0].EvidenceIDs, evidID)
	}
	// CitationGateDone je runtime-only marker — persisted shape sa NESMIE zmeniť.
	if persisted.CitationGateDone {
		t.Fatal("CitationGateDone sa nesmie serializovať do report.json (json:\"-\")")
	}
	if strings.Contains(string(got.JSON), "citation_gate_done") || strings.Contains(string(got.JSON), "CitationGateDone") {
		t.Fatalf("report.json obsahuje gate-done marker: %s", got.JSON)
	}
}

// TestReportSinkAdapterGateFirstPassThenSave — PASS cesta: Gate vráti
// passed=true bez downgrade, Save precomputed verdikty konzumuje a perzistuje
// report bez zmeny (claims ostávajú, verdict_reason prázdny).
func TestReportSinkAdapterGateFirstPassThenSave(t *testing.T) {
	evRepo, repRepo, sink, invID, evidID := gateFirstFixture(t)

	passExcerpt := "ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z"
	rep := agentloop.FinalReport{
		// review finding AK-4: PROVEN statement musí mať vlastnú bázu — claim dôkaz je
		// zároveň root_cause.evidence_ids (produkčný report shape).
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full", EvidenceIDs: []string{evidID}},
		Claims: []agentloop.Claim{
			{Text: passExcerpt, EvidenceIDs: []string{evidID}, QuotedEvidence: []string{passExcerpt}},
		},
	}

	gated, passed := sink.Gate(context.Background(), invID, rep)
	if !passed {
		t.Fatal("Gate passed=false, čakám true (PASS claim)")
	}
	if !gated.CitationGateDone {
		t.Fatal("Gate: CitationGateDone=false, čakám true")
	}
	if gated.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("gated RootCause.Status=%q, čakám PROVEN (bez downgrade)", gated.RootCause.Status)
	}
	if gated.VerdictReason != "" {
		t.Fatalf("gated VerdictReason=%q, čakám prázdny (žiadny FAIL)", gated.VerdictReason)
	}
	callsAfterGate := evRepo.getCalls
	if callsAfterGate == 0 {
		t.Fatal("gate nečítala evidence store (getCalls=0)")
	}

	if err := sink.Save(context.Background(), invID, gated); err != nil {
		t.Fatalf("Save po gate: %v", err)
	}
	if evRepo.getCalls != callsAfterGate {
		t.Fatalf("evidence Get calls=%d po Save, čakám %d (gate sa nesmie opakovať)",
			evRepo.getCalls, callsAfterGate)
	}
	got := repRepo.lastCreate
	if got == nil {
		t.Fatal("Create nevolaný")
	}
	if got.RootCauseStatus != agentloop.StatusProven {
		t.Fatalf("persisted root_cause_status=%q, čakám PROVEN", got.RootCauseStatus)
	}
	var persisted agentloop.FinalReport
	if err := json.Unmarshal(got.JSON, &persisted); err != nil {
		t.Fatalf("report.json nie je platný JSON: %v", err)
	}
	if len(persisted.Claims) != 1 {
		t.Fatalf("persisted claims=%d, čakám 1", len(persisted.Claims))
	}
	// review finding: PROVEN nesie strojový dôvod (pred #273 bol prázdny).
	if !strings.HasPrefix(persisted.VerdictReason, "proven: ") {
		t.Fatalf("persisted verdict_reason=%q, čakám strojový PROVEN dôvod", persisted.VerdictReason)
	}
}

// TestReportSinkAdapterGateStoreErrorFailClosed — review finding (P1)
// store nedostupný = gate nič neoveril → passed=false (predtým fail-open
// passed=true "gate nemohla rejectnúť"), report nesie UnverifiedClaims +
// "gate_unavailable: citation_gate"; Save gate NEOPAKUJE (CitationGateDone
// marker) a fail-closed signál perzistuje do report.json.
func TestReportSinkAdapterGateStoreErrorFailClosed(t *testing.T) {
	invID := store.NewID().String()
	evidID := store.NewID().String()
	evRepo := &countingEvidenceRepo{fakeEvidenceRepo: &fakeEvidenceRepo{getErr: errors.New("db down")}}
	repRepo := &fakeReportRepo{}
	log := &captureLogger{}
	sink := newReportSink(repRepo, evRepo, nil, nil, log)
	sink.threshold = 0.95

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
		Claims: []agentloop.Claim{
			{Text: "the disk filled up", EvidenceIDs: []string{evidID}},
		},
	}

	gated, passed := sink.Gate(context.Background(), invID, rep)
	if passed {
		t.Fatal("Gate passed=true pri store chybe, čakám false (gate nič neoveril — fail-closed)")
	}
	if gated.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("gated RootCause.Status=%q, čakám PROVEN (bez downgrade pri store chybe)", gated.RootCause.Status)
	}
	if !gated.UnverifiedClaims {
		t.Fatal("gated UnverifiedClaims=false, čakám true (fail-closed signál)")
	}
	wantReason := gateUnavailableVerdictPrefix + gateIDCitation
	if !strings.Contains(gated.VerdictReason, wantReason) {
		t.Fatalf("gated verdict_reason=%q neobsahuje %q", gated.VerdictReason, wantReason)
	}
	callsAfterGate := evRepo.getCalls

	if err := sink.Save(context.Background(), invID, gated); err != nil {
		t.Fatalf("Save po gate: %v", err)
	}
	if evRepo.getCalls != callsAfterGate {
		t.Fatalf("evidence Get calls=%d po Save, čakám %d (gate sa nesmie opakovať)",
			evRepo.getCalls, callsAfterGate)
	}
	unavailableWarns := 0
	for _, e := range log.warns {
		if e.msg == "citation_gate_store_unavailable" {
			unavailableWarns++
		}
	}
	if unavailableWarns != 1 {
		t.Fatalf("citation_gate_store_unavailable WARN count=%d, čakám 1 (žiadny duálny emit)", unavailableWarns)
	}
	got := repRepo.lastCreate
	if got == nil {
		t.Fatal("Create nevolaný")
	}
	var persisted agentloop.FinalReport
	if err := json.Unmarshal(got.JSON, &persisted); err != nil {
		t.Fatalf("report.json nie je platný JSON: %v", err)
	}
	if !persisted.UnverifiedClaims || !strings.Contains(persisted.VerdictReason, wantReason) {
		t.Fatalf("persisted flag/reason = %v/%q, čakám true + %q",
			persisted.UnverifiedClaims, persisted.VerdictReason, wantReason)
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: gate-first PASS fixture — root_cause.evidence_ids doplnené ako statement basis pre AK-4 decider; assertion nezmenené)
// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
