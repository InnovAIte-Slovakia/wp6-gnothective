package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// survivorRepairRaw — použiteľná verbatim báza (13 tokenov; krátky raw →
// key-line view == raw, quote nižšie je byte-verbatim → claim PASS).
const survivorRepairRaw = "timeout exceeded for service checkout-api after 30000ms retry budget exhausted upstream"

// survivorRepairFixture — sink nad jedným existujúcim dôkazom; druhé vrátené
// ID je garantovane neexistujúce (phantom).
func survivorRepairFixture(t *testing.T) (*reportSinkAdapter, string, string) {
	t.Helper()
	evidA := store.NewID().String()
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, evidA), RawResult: []byte(survivorRepairRaw)},
	}}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: prah nezávislý od env test runnera
	return sink, evidA, store.NewID().String()
}

// passingClaim — claim, ktorý prejde claim gate-om (excerpt + entita + čísla).
func passingClaim(evidA string) agentloop.Claim {
	return agentloop.Claim{
		Text:           "checkout-api timeout after retry budget exhausted",
		EvidenceIDs:    []string{evidA},
		QuotedEvidence: []string{"retry budget exhausted upstream"},
	}
}

// TestGateDraftSurvivorRepairBackedStaysEliminated — eliminácia s eliminated_by,
// ktoré prešlo D12 gate-om, ostáva eliminovaná; jediný survivor drží PROVEN a
// B9 decisive_evidence_ids nesie survivora aj overený protidôkaz.
func TestGateDraftSurvivorRepairBackedStaysEliminated(t *testing.T) {
	sink, evidA, _ := survivorRepairFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evidA}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: "survived", EvidenceIDs: []string{evidA}},
			// review finding: eliminácia musí mať elimination_reason grounded
			// v eliminated_by dôkaze — prázdny reason je fail-closed NOT grounded.
			{ID: "H2", Status: "eliminated", EvidenceIDs: []string{evidA}, EliminatedBy: []string{evidA},
				EliminationReason: "timeout exceeded for checkout-api after retry budget was exhausted upstream"},
		},
		Claims: []agentloop.Claim{passingClaim(evidA)},
	}

	gated, passed, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)
	if !passed {
		t.Fatalf("passed=false, čakám true (claim PASS); verdict_reason=%q", gated.VerdictReason)
	}
	if gated.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (podložená eliminácia + 1 survivor)", gated.RootCause.Status)
	}
	if gated.Hypotheses[1].Status != "eliminated" {
		t.Fatalf("H2 status=%q, čakám eliminated (backed eliminácia sa nedemuje)", gated.Hypotheses[1].Status)
	}
	if !slices.Contains(gated.DecisiveEvidenceIDs, evidA) {
		t.Fatalf("decisive_evidence_ids=%v, čakám evidA %s (B9 pri PROVEN)", gated.DecisiveEvidenceIDs, evidA)
	}
	if strings.Contains(gated.VerdictReason, reasonEliminationNotBacked) {
		t.Fatalf("verdict_reason=%q, čakám BEZ repair reasonu", gated.VerdictReason)
	}
}

// TestGateDraftSurvivorRepairUnbackedRepaired — eliminated_by mierené na
// neexistujúce ID → nepodložená eliminácia: repair na survived +
// reason=elimination_not_backed; dvaja effective survivori → PROVEN padá na
// UNPROVEN (cenný nález, nie success ani fail).
func TestGateDraftSurvivorRepairUnbackedRepaired(t *testing.T) {
	sink, evidA, phantom := survivorRepairFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evidA}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: "survived", EvidenceIDs: []string{evidA}},
			{ID: "H2", Status: "eliminated", EvidenceIDs: []string{evidA}, EliminatedBy: []string{phantom}},
		},
		Claims:              []agentloop.Claim{passingClaim(evidA)},
		DecisiveEvidenceIDs: []string{"stale-decisive"},
	}

	gated, _, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)
	if gated.Hypotheses[1].Status != agentloop.HypothesisStatusSurvivedInput {
		t.Fatalf("H2 status=%q, čakám %q (nepodložená eliminácia = repair)", gated.Hypotheses[1].Status, agentloop.HypothesisStatusSurvivedInput)
	}
	if !strings.Contains(gated.VerdictReason, reasonEliminationNotBacked) {
		t.Fatalf("verdict_reason=%q, čakám marker %q", gated.VerdictReason, reasonEliminationNotBacked)
	}
	if gated.RootCause.Status != agentloop.StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (2 effective survivori)", gated.RootCause.Status)
	}
	if len(gated.DecisiveEvidenceIDs) != 0 {
		t.Fatalf("decisive_evidence_ids=%v, čakám prázdne (final status nie je PROVEN)", gated.DecisiveEvidenceIDs)
	}
}

// TestGateDraftSurvivorRepairRootCauseCitationFailure — fantómové ID na
// root_cause povrchu = reálna citation_failure; jediný survivor + failure →
// PROVEN padá na UNRESOLVED (D12 + B8 recompute).
func TestGateDraftSurvivorRepairRootCauseCitationFailure(t *testing.T) {
	sink, evidA, phantom := survivorRepairFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{phantom}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: "survived", EvidenceIDs: []string{evidA}},
			// review finding: grounded elimination_reason (rovnaký dôkaz ako
			// eliminated_by) — inak by fail-closed grounding zhodil COUNTER rolu.
			{ID: "H2", Status: "eliminated", EvidenceIDs: []string{evidA}, EliminatedBy: []string{evidA},
				EliminationReason: "timeout exceeded for checkout-api after retry budget was exhausted upstream"},
		},
		Claims: []agentloop.Claim{passingClaim(evidA)},
	}

	gated, _, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)
	if gated.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (root_cause citation failure blokuje PROVEN)", gated.RootCause.Status)
	}
	if !strings.Contains(gated.VerdictReason, "PROVEN downgraded to UNRESOLVED") {
		t.Fatalf("verdict_reason=%q, čakám recompute segment", gated.VerdictReason)
	}
}

// TestGateDraftSurvivorRepairToolErrorNotBacking — AK-2 explicitný test pre E15
// (item 15): eliminácia podložená LEN tool_error obálkou (E14 záznam
// zlyhaného tool callu) je NEPODLOŽENÁ → repair na survived +
// reason=elimination_not_backed. Záznam EXISTUJE (nie fantóm) a nesie verbatim
// text chyby — claim o zlyhaní by ním prešiel (AK-1), ale ako PROTIDÔKAZ
// neplatí („error = absence").
func TestGateDraftSurvivorRepairToolErrorNotBacking(t *testing.T) {
	evidA := store.NewID().String()
	evidErr := store.NewID().String()
	errRaw, err := agentloop.BuildToolErrorEnvelope(
		"dns_resolve", "nxdomain probe checkout-api",
		errors.New("dns resolve failed: NXDOMAIN for checkout-api.internal"),
		time.Date(2026, 10, 25, 6, 30, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("BuildToolErrorEnvelope: %v", err)
	}
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, evidA), RawResult: []byte(survivorRepairRaw)},
		{ID: mustUUID(t, evidErr), RawResult: errRaw},
	}}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evidA}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: "survived", EvidenceIDs: []string{evidA}},
			{ID: "H2", Status: "eliminated", EvidenceIDs: []string{evidA}, EliminatedBy: []string{evidErr}},
		},
		Claims: []agentloop.Claim{passingClaim(evidA)},
	}

	gated, _, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)
	if gated.Hypotheses[1].Status != agentloop.HypothesisStatusSurvivedInput {
		t.Fatalf("H2 status=%q, čakám %q (tool_error záznam nesmie podložiť elimináciu)", gated.Hypotheses[1].Status, agentloop.HypothesisStatusSurvivedInput)
	}
	if !strings.Contains(gated.VerdictReason, reasonEliminationNotBacked) {
		t.Fatalf("verdict_reason=%q, čakám marker %q", gated.VerdictReason, reasonEliminationNotBacked)
	}
	if gated.RootCause.Status != agentloop.StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (2 effective survivori po repair)", gated.RootCause.Status)
	}
}

// TestUnbackedEliminationIndexesRCF — RC-F probe (5f37ee6e H2 shape): eliminácia
// bez eliminated_by s cudzím overeným evidence_id je unbacked; explicitné
// overené eliminated_by podloží. Survivor strana (IsSurvivorBacked) nezmenená.
func TestUnbackedEliminationIndexesRCF(t *testing.T) {
	foreign := "ev-foreign"
	hypotheses := []agentloop.Hypothesis{
		{ID: "H1", Status: "survived", EvidenceIDs: []string{foreign}},
		{ID: "H2", Status: "eliminated", EvidenceIDs: []string{foreign}},
		{ID: "H3", Status: "eliminated", EvidenceIDs: []string{foreign}, EliminatedBy: []string{foreign}},
	}
	verified := map[string]bool{foreign: true}
	got := unbackedEliminationIndexes(hypotheses, verified, nil, nil, nil)
	if !slices.Equal(got, []int{1}) {
		t.Fatalf("unbacked=%v, čakám [1] (H2 bez eliminated_by = RC-F unbacked; H3 podložená)", got)
	}
	if !agentloop.IsSurvivorBacked(hypotheses[0], verified, nil) {
		t.Fatal("IsSurvivorBacked(H1)=false — survivor strana sa RC-F nesmie meniť")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
