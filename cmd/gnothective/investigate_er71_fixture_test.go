package main

// review finding — false-PROVEN: seed/meta dôkazy nesmú podložiť verdikt a
// statement musí mať claim-level podloženie (AK-4). Report 01a1abfd NIE je v
// repo → fixture je ručne zostavená z issue body (statement o chýbajúcich
// snapshot.storage.k8s.io CRD, jediné dôkazy = cluster_context_seed riadky).
//
// Testy pokrývajú:
//   - AK-4 decider priamo (unit): kept claim s non-seed verified dôkazom v
//     root_cause báze = PROVEN ostáva; seed-only / mimo-báza claims =
//     DowngradeRootCause → UNPROVEN + verdict_reason + statement_grounding[];
//     fail-closed vetvy (nedostupná seed klasifikácia, prázdne claims).
//   - AK-4 end-to-end cez gateDraftVerdicts (decider je zapojený v gate ceste).
//   - AK-3 fixture 01a1abfd shape: seed-only survivor → nikdy PROVEN.

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// er71Set — testovací helper: množina evidence ID (seed množina v unit
// testoch decidera).
func er71Set(ids ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// er71StatementRaw — seed1 raw: cluster row tvar (buildClusterContextSeedRows
// :1519) s finding_text, ktorý JE statement (mechanizmus false-PROVEN: statement
// stojí na pred-seednutom kontexte).
const er71StatementRaw = `{"source":"problem_cluster","category":"storage",` +
	`"shared_anchors":{"anchor_host":"volumesnapshotcontents.snapshot.storage.k8s.io"},` +
	`"finding_text":"csi-snapshotter pod fails because snapshot.storage.k8s.io CRDs are not installed"}`

// er71MemberRaw — seed2 raw: member row tvar (source=problem_instance).
const er71MemberRaw = `{"source":"problem_instance","finding_text":"instance is active, last_seen 2026-11-05T13:49:15Z",` +
	`"evidence_hint":"anchor host is volumesnapshotcontents.snapshot.storage.k8s.io"}`

// er71EliminationSeedRaw — seed3 raw: member row eliminovanej hypotézy.
const er71EliminationSeedRaw = `{"source":"problem_instance","finding_text":"other instance healthy, no CRD dependency observed"}`

// er71DNSRaw — dns_resolve tool_error envelope (klasifikácia AbsenceNone —
// reálne zlyhanie, nie absencia stavu sveta).
const er71DNSRaw = `{"error":"tool_error: dns_resolve lookup volumesnapshotcontents.snapshot.storage.k8s.io: i/o timeout"}`

// er71LokiRaw — loki_query citable-empty tvar (empty.go IsCitableEmpty vzor).
const er71LokiRaw = `{"text":"0 entries for {app=~\".+\"} |= \"volumesnapshotcontents\"","empty":true}`

// TestStatementClaimGroundingKeepsProvenWithNonSeedBasis — AK-4 (i): kept claim
// cituje non-seed gate-verified ID, ktoré je v root_cause.evidence_ids → PROVEN
// ostáva, bez diagnostiky aj bez verdict_reason segmentu.
func TestStatementClaimGroundingKeepsProvenWithNonSeedBasis(t *testing.T) {
	sink := &reportSinkAdapter{log: nilLogger()}
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9, Statement: "s", EvidenceIDs: []string{"ev-real"}},
		Claims:    []agentloop.Claim{{Text: "c", EvidenceIDs: []string{"ev-real"}}},
	}
	sink.applyStatementClaimGrounding("inv", &report, map[string]bool{"ev-real": true}, eliminationAbsence{seeds: er71Set("ev-seed"), ok: true})

	if report.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (non-seed claim v báze statementu)", report.RootCause.Status)
	}
	if len(report.StatementGrounding) != 0 {
		t.Fatalf("statement_grounding=%v, čakám prázdne (žiadna degradácia)", report.StatementGrounding)
	}
	if report.VerdictReason != "" {
		t.Fatalf("verdict_reason=%q, čakám prázdny", report.VerdictReason)
	}
}

// TestStatementClaimGroundingDegradesSeedOnlyClaims — AK-4 (ii): claims citujú
// LEN seed ID (overené, ale meta) → PROVEN→UNPROVEN + reason segment +
// statement_grounding[] so záznamom per claim; confidence penalizovaná.
func TestStatementClaimGroundingDegradesSeedOnlyClaims(t *testing.T) {
	sink := &reportSinkAdapter{log: nilLogger()}
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9, Statement: "s", EvidenceIDs: []string{"ev-seed-1", "ev-seed-2"}},
		Claims: []agentloop.Claim{
			{Text: "c1", EvidenceIDs: []string{"ev-seed-1"}},
			{Text: "c2", EvidenceIDs: []string{"ev-seed-2"}},
		},
	}
	verified := map[string]bool{"ev-seed-1": true, "ev-seed-2": true}
	sink.applyStatementClaimGrounding("inv", &report, verified, eliminationAbsence{seeds: er71Set("ev-seed-1", "ev-seed-2"), ok: true})

	if report.RootCause.Status != agentloop.StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (statement stojí len na seedoch)", report.RootCause.Status)
	}
	if !strings.Contains(report.VerdictReason, agentloop.ReasonNoNonSeedGroundingClaim) {
		t.Fatalf("verdict_reason=%q, čakám reason=%s", report.VerdictReason, agentloop.ReasonNoNonSeedGroundingClaim)
	}
	if len(report.StatementGrounding) != 2 {
		t.Fatalf("statement_grounding=%v, čakám 2 záznamy (oba kept claims)", report.StatementGrounding)
	}
	if report.StatementGrounding[0].ClaimIndex != 0 || report.StatementGrounding[0].EvidenceID != "ev-seed-1" {
		t.Fatalf("diagnostic[0]=%+v, čakám claim_index=0 evidence_id=ev-seed-1", report.StatementGrounding[0])
	}
	if report.RootCause.Confidence >= 0.9 {
		t.Fatalf("confidence=%v, čakám penalizáciu (<0.9) — downgrade musí ísť cez DowngradeRootCause", report.RootCause.Confidence)
	}
}

// TestStatementClaimGroundingDegradesOutOfBasisClaim — AK-4 (iii): claim cituje
// non-seed gate-verified ID, ktoré NIE je v root_cause.evidence_ids (statement
// báza nie je podporená) → degradácia.
func TestStatementClaimGroundingDegradesOutOfBasisClaim(t *testing.T) {
	sink := &reportSinkAdapter{log: nilLogger()}
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9, Statement: "s", EvidenceIDs: []string{"ev-seed"}},
		Claims:    []agentloop.Claim{{Text: "c", EvidenceIDs: []string{"ev-elsewhere"}}},
	}
	verified := map[string]bool{"ev-seed": true, "ev-elsewhere": true}
	sink.applyStatementClaimGrounding("inv", &report, verified, eliminationAbsence{seeds: er71Set("ev-seed"), ok: true})

	if report.RootCause.Status != agentloop.StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (claim mimo root_cause bázy)", report.RootCause.Status)
	}
	if len(report.StatementGrounding) != 1 || report.StatementGrounding[0].EvidenceID != "ev-elsewhere" {
		t.Fatalf("statement_grounding=%v, čakám 1 záznam s ev-elsewhere", report.StatementGrounding)
	}
}

// TestStatementClaimGroundingFailClosedSeedClassification — AK-4 (iv):
// nedostupná seed klasifikácia (absence.ok=false) → gate_unavailable +
// degradácia, nikdy tichý PROVEN.
func TestStatementClaimGroundingFailClosedSeedClassification(t *testing.T) {
	sink := &reportSinkAdapter{log: nilLogger()}
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9, Statement: "s", EvidenceIDs: []string{"ev-1"}},
		Claims:    []agentloop.Claim{{Text: "c", EvidenceIDs: []string{"ev-1"}}},
	}
	sink.applyStatementClaimGrounding("inv", &report, map[string]bool{"ev-1": true}, eliminationAbsence{ok: false})

	if report.RootCause.Status != agentloop.StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (fail-closed: seed klasifikácia nedostupná)", report.RootCause.Status)
	}
	if !report.UnverifiedClaims {
		t.Fatal("UnverifiedClaims=false, čakám true (gate_unavailable signál)")
	}
	if !strings.Contains(report.VerdictReason, gateUnavailableVerdictPrefix+gateIDStatementGrounding) {
		t.Fatalf("verdict_reason=%q, čakám segment %q", report.VerdictReason, gateUnavailableVerdictPrefix+gateIDStatementGrounding)
	}
	if len(report.StatementGrounding) != 1 || report.StatementGrounding[0].Reason != statementGroundingInputUnavailable {
		t.Fatalf("statement_grounding=%v, čakám fail-closed záznam reason=%s", report.StatementGrounding, statementGroundingInputUnavailable)
	}
}

// TestStatementClaimGroundingFailClosedNoClaims — AK-4 (iv): PROVEN bez claims
// (claims sa očakávajú — report má root_cause bázu) → degradácia, nie tichý
// PROVEN; diagnostika pomenuje chýbajúcu claim-level oporu.
func TestStatementClaimGroundingFailClosedNoClaims(t *testing.T) {
	sink := &reportSinkAdapter{log: nilLogger()}
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9, Statement: "s", EvidenceIDs: []string{"ev-real"}},
	}
	sink.applyStatementClaimGrounding("inv", &report, map[string]bool{"ev-real": true}, eliminationAbsence{seeds: er71Set(), ok: true})

	if report.RootCause.Status != agentloop.StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (žiadny claim nepodloží statement)", report.RootCause.Status)
	}
	if len(report.StatementGrounding) != 1 || report.StatementGrounding[0].ClaimIndex != -1 {
		t.Fatalf("statement_grounding=%v, čakám jediný záznam claim_index=-1", report.StatementGrounding)
	}
}

// TestGateDraftStatementGroundingWiring — AK-4 end-to-end: decider je zapojený
// v gate ceste PO survivor recompute. Survivor má reálny pozitívny dôkaz
// (PROVEN prejde aritmetikou), ale statement bázu tvorí seed a jediný claim ho
// cituje seedom → AK-4 degraduje na UNPROVEN (bez tohto decidera by report
// ostal PROVEN = presne review finding diera na claim-level vrstve).
func TestGateDraftStatementGroundingWiring(t *testing.T) {
	realID := store.NewID().String()
	seedID := store.NewID().String()
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, realID), RawResult: []byte(survivorRepairRaw)},
		{ID: mustUUID(t, seedID), Tool: clusterContextSeedTool, Query: clusterContextQueryPrefix + "storage", RawResult: []byte(er71StatementRaw)},
	}}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusProven,
			Confidence:  0.9,
			Statement:   "csi-snapshotter pod fails because snapshot.storage.k8s.io CRDs are not installed",
			EvidenceIDs: []string{seedID, realID},
		},
		Hypotheses: []agentloop.Hypothesis{{ID: "H1", Status: "survived", EvidenceIDs: []string{realID}}},
		Claims: []agentloop.Claim{{
			Text:           "anchor host is volumesnapshotcontents.snapshot.storage.k8s.io",
			EvidenceIDs:    []string{seedID},
			QuotedEvidence: []string{"volumesnapshotcontents.snapshot.storage.k8s.io"},
		}},
	}

	gated, _, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)
	if gated.RootCause.Status != agentloop.StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (AK-4: statement podložený len seed claimom); verdict_reason=%q",
			gated.RootCause.Status, gated.VerdictReason)
	}
	if !strings.Contains(gated.VerdictReason, agentloop.ReasonNoNonSeedGroundingClaim) {
		t.Fatalf("verdict_reason=%q, čakám reason=%s", gated.VerdictReason, agentloop.ReasonNoNonSeedGroundingClaim)
	}
	if len(gated.StatementGrounding) == 0 {
		t.Fatal("statement_grounding je prázdne, čakám diagnostiku seed-cited claimu")
	}
}

// TestER71Fixture01a1abfdNotProven — AK-3: ručne zostavená fixtúra reportu
// 01a1abfd (body). Statement tvrdí príčinu (chýbajúce
// snapshot.storage.k8s.io CRD), ale jediné dôkazy survivor hypotézy sú seed
// riadky; dns_resolve tool_error a loki_query 0-entries neobsahujú dôkaz o
// chýbajúcich CRD. Očakávanie: NIKDY PROVEN — survivor aritmetika vidí seed
// backing ako nepodložený (seed-only survivor → UNRESOLVED, precedencia
// unbacked vetvy pred AK-4 degradáciou; statement grounding diagnostika sa
// preto v tomto tvare neuplatní — verdict_reason segment nesie survivor
// aritmetika).
func TestER71Fixture01a1abfdNotProven(t *testing.T) {
	seed1 := store.NewID().String()
	seed2 := store.NewID().String()
	seed3 := store.NewID().String()
	dnsID := store.NewID().String()
	lokiID := store.NewID().String()
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, seed1), Tool: clusterContextSeedTool, Query: clusterContextQueryPrefix + "storage", RawResult: []byte(er71StatementRaw)},
		{ID: mustUUID(t, seed2), Tool: clusterContextSeedTool, Query: clusterContextQueryPrefix + "storage", RawResult: []byte(er71MemberRaw)},
		{ID: mustUUID(t, seed3), Tool: clusterContextSeedTool, Query: clusterContextQueryPrefix + "storage", RawResult: []byte(er71EliminationSeedRaw)},
		{ID: mustUUID(t, dnsID), Tool: "dns_resolve", RawResult: []byte(er71DNSRaw)},
		{ID: mustUUID(t, lokiID), Tool: "loki_query", RawResult: []byte(er71LokiRaw)},
	}}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusProven,
			Confidence:  0.9,
			Statement:   "csi-snapshotter pod fails because snapshot.storage.k8s.io CRDs are not installed",
			EvidenceIDs: []string{seed1, seed2},
		},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: "proven", EvidenceIDs: []string{seed1, seed2}},
			{ID: "H2", Status: "eliminated", EliminatedBy: []string{seed3}, EliminationReason: "CRDs are installed (cluster reports snapshot controller active)"},
		},
		Claims: []agentloop.Claim{
			{
				Text:           "anchor host is volumesnapshotcontents.snapshot.storage.k8s.io",
				EvidenceIDs:    []string{seed1},
				QuotedEvidence: []string{"volumesnapshotcontents.snapshot.storage.k8s.io"},
			},
			{
				Text:           "instance is active, last_seen 2026-11-05T13:49:15Z",
				EvidenceIDs:    []string{seed2},
				QuotedEvidence: []string{"instance is active, last_seen 2026-11-05T13:49:15Z"},
			},
		},
	}

	gated, _, verdicts := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)

	// Hard AC (AK-3): fixtúra 01a1abfd nesmie skončiť PROVEN.
	t.Logf("ER-71 fixture 01a1abfd landed on status=%s (seed-only survivor → unbacked-survivor precedence)", gated.RootCause.Status)
	if gated.RootCause.Status == agentloop.StatusProven {
		t.Fatalf("status=PROVEN — AK-3 porušené: seed-only dôkazy vydali PROVEN (verdict_reason=%q)", gated.VerdictReason)
	}
	// Mechanizmus false-PROVEN je reálny: claimy nad seed obsahom PREJDÚ gate
	// (citovateľný text) — ochrana je v seed-aware backing aritmetike, nie v gate.
	if len(verdicts) != 2 || citationGateFailedCount(verdicts) != 0 {
		t.Fatalf("verdicts=%v, čakám 2 PASS claimy nad seed obsahom (inak test nemeria ER-71 dieru)", verdicts)
	}
	if !strings.Contains(gated.VerdictReason, "survivor arithmetic:") {
		t.Fatalf("verdict_reason=%q, čakám segment survivor aritmetiky (seed backing zamietnutý)", gated.VerdictReason)
	}
	if len(gated.DecisiveEvidenceIDs) != 0 {
		t.Fatalf("decisive_evidence_ids=%v, čakám prázdne (nikdy PROVEN)", gated.DecisiveEvidenceIDs)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
