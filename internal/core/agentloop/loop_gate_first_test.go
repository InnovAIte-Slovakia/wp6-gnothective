// S-F (AK-3) — fail-fast gate-first poradie: citation gate nad DRAFT
// reportom beží PRED quorum verifierom. Gate-FAIL → verifier sa PRESKOČÍ (token
// saving; report sa aj tak uloží s FAIL verdiktmi), gate-PASS → verifier beží
// ako predtým. Čisto in-memory: fakeDraftGate (ReportGate port) + fakeLLM
// (skriptované lead/verifier odpovede) + fakeSink. Deterministické.
package agentloop

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// fakeDraftGate — scriptovaný ReportGate: zaznamená volanie + draft, ktorý
// dostal (dôkaz, že gate beží NAD DRAFT reportom, t. j. pred verifierom),
// vráti passed podľa scenára a prípadne report zmutuje (simulácia FAIL
// downgrade, ktorý robí reálny citation adaptér).
type fakeDraftGate struct {
	calls   int
	passed  bool
	draft   FinalReport
	mutate  func(FinalReport) FinalReport
	lastInv string
}

func (g *fakeDraftGate) Gate(_ context.Context, investigationID string, report FinalReport) (FinalReport, bool) {
	g.calls++
	g.lastInv = investigationID
	g.draft = report
	if g.mutate != nil {
		report = g.mutate(report)
	}
	report.CitationGateDone = true
	return report, g.passed
}

// TestGateFirst_FailSkipsVerifierEvenWhenProven — AK-3 jadro: gate vráti
// passed=false a report ZOSTANE PROVEN (fake gate nič nedowngraduje). Keby loop
// flag ignoroval, verifier trigger-gate (PROVEN + verify reťaz) by ho zavolal.
// Asert: verifier sa NEVOLÁ (llm.calls == 1 = iba lead turn), gate bežal raz nad
// draftom s claimami, report sa uložil raz. Redukcia verifier behov na
// gate-failing reportoch = 100 % (≥ požadovaných 50 %).
func TestGateFirst_FailSkipsVerifierEvenWhenProven(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(), // lead turn
		verifierApproved(),      // návnada: keby verifier bežal, spotrebuje sa
	}}
	sink := &fakeSink{}
	gate := &fakeDraftGate{passed: false}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		ReportGate:      gate,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if gate.calls != 1 {
		t.Fatalf("gate calls=%d, čakám 1 (gate raz nad draftom)", gate.calls)
	}
	if gate.lastInv != "inv-1" {
		t.Fatalf("gate investigationID=%q, čakám inv-1", gate.lastInv)
	}
	// Gate videl DRAFT: PROVEN + pôvodný claim ešte pred akoukoľvek zmenou.
	if gate.draft.RootCause.Status != StatusProven {
		t.Fatalf("draft status pri gate=%q, čakám PROVEN (gate beží nad draftom)", gate.draft.RootCause.Status)
	}
	if len(gate.draft.Claims) != 1 {
		t.Fatalf("draft claims=%d, čakám 1 (gate beží nad draft claimami)", len(gate.draft.Claims))
	}
	// AK-3: verifier NEBEŽAL — jediné LLM volanie je lead turn.
	if llm.calls != 1 {
		t.Fatalf("LLM calls=%d, čakám 1 (gate-fail → verifier skip; token saving)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (report sa ukladá aj pri gate-fail)", sink.calls)
	}
}

// TestGateFirst_PassRunsVerifier — gate-pass cesta: verifier beží presne ako
// predtým (lead + verifier = 2 LLM volania), verdikt sa zapíše a report nesie
// marker CitationGateDone (Save gate nesmie opakovať).
func TestGateFirst_PassRunsVerifier(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(),
		verifierApproved(),
	}}
	sink := &fakeSink{}
	gate := &fakeDraftGate{passed: true}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		ReportGate:      gate,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if gate.calls != 1 {
		t.Fatalf("gate calls=%d, čakám 1", gate.calls)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + verifier pri gate-pass)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	rep := sink.reports[0]
	if !rep.CitationGateDone {
		t.Fatal("report.CitationGateDone=false, čakám true (gate prebehla v loop fáze)")
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám %q", rep.VerifierVerdict, verifierVerdictApproved)
	}
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN", rep.RootCause.Status)
	}
}

// TestGateFirst_FailPersistsGatedReport — gate-FAIL audit trail: report sa
// uloží s už aplikovanými FAIL verdiktmi (downgrade PROVEN → UNRESOLVED +
// verdict_reason), VerifierVerdict ostáva prázdny (verifier nebežal).
func TestGateFirst_FailPersistsGatedReport(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{provenFinalReportResp()}}
	sink := &fakeSink{}
	const gateReason = `citation gate claim failed (claim_index=0, evidence_id=ev-1, reason=excerpt_mismatch, claim_text="5xx rástlo")`
	gate := &fakeDraftGate{passed: false, mutate: func(rep FinalReport) FinalReport {
		// zrkadlí reálny adaptér: downgrade + verdict_reason segment
		rep.RootCause.Status = StatusUnresolved
		rep.VerdictReason = gateReason
		return rep
	}}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		ReportGate:      gate,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (gate-fail nie je chyba behu)", out.Err)
	}
	if llm.calls != 1 {
		t.Fatalf("LLM calls=%d, čakám 1 (verifier skip pri gate-fail)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (FAIL report sa perzistuje — audit trail)", sink.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("persisted RootCause.Status=%q, čakám UNRESOLVED (FAIL verdikt)", rep.RootCause.Status)
	}
	if rep.VerdictReason != gateReason {
		t.Fatalf("persisted VerdictReason=%q, čakám gate FAIL segment %q", rep.VerdictReason, gateReason)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("persisted VerifierVerdict=%q, čakám \"\" (verifier nebežal)", rep.VerifierVerdict)
	}
	if !rep.CitationGateDone {
		t.Fatal("persisted report.CitationGateDone=false, čakám true")
	}
}

// TestGateFirst_NilGateKeepsLegacyOrdering — kontrakt nil portu: bez
// ReportGate sa poradie nemení (verifier beží; gate sa vykoná až v Save),
// marker CitationGateDone zostáva false. Behavior-preserving pin pre všetky
// existujúce wiringy bez gate portu.
func TestGateFirst_NilGateKeepsLegacyOrdering(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(),
		verifierApproved(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (nil gate → verifier beží ako doteraz)", llm.calls)
	}
	if sink.reports[0].CitationGateDone {
		t.Fatal("CitationGateDone=true bez gate portu — marker smie nastaviť len adaptér")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
