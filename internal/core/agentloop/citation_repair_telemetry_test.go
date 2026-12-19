// review finding (S5) — metrický seam repair cesty: repair turn outcome
// (applied / rejected / failed / skipped) a claim drop idú do recorderu PRÁVE
// RAZ per turn/decision, s bounded failure class (nikdy model free-text
// Claim.DropReason). Čisto in-memory: fakeRepairGate/fakeStatementGate +
// fakeLLM + fakeSink (rovnaké fixtúry ako S2-S4 testy — recorder je jediná
// nová závislosť v Config).
package agentloop

import (
	"context"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// repairOutcomeRecord — jedna observácia repair turnu.
type repairOutcomeRecord struct{ outcome, reason string }

// fakeCitationRepairRecorder — capture oboch counterov (outcome + drop).
type fakeCitationRepairRecorder struct {
	outcomes []repairOutcomeRecord
	drops    []string
}

func (f *fakeCitationRepairRecorder) RecordRepairOutcome(_ context.Context, outcome, reason string) {
	f.outcomes = append(f.outcomes, repairOutcomeRecord{outcome: outcome, reason: reason})
}

func (f *fakeCitationRepairRecorder) RecordClaimDrop(_ context.Context, reason string) {
	f.drops = append(f.drops, reason)
}

// wantSingleOutcome — asercia: presne jeden turn outcome s danými labelmi.
func wantSingleOutcome(t *testing.T, rec *fakeCitationRepairRecorder, outcome, reason string) {
	t.Helper()
	if len(rec.outcomes) != 1 {
		t.Fatalf("outcome observácií=%v, čakám práve 1 (jeden turn = jeden outcome)", rec.outcomes)
	}
	got := rec.outcomes[0]
	if got.outcome != outcome || got.reason != reason {
		t.Fatalf("outcome=%+v, čakám {outcome:%q reason:%q}", got, outcome, reason)
	}
}

// repairTelemetryFixture — loop s fakeRepairGate + recorder v Configu (inak
// identické s repairLoopFixture — recorder je jediný rozdiel).
func repairTelemetryFixture(gateResults []scriptedGateResult, llmResponses []LLMResponse, rec *fakeCitationRepairRecorder) (*AgentLoop, *fakeSink) {
	llm := &fakeLLM{responses: llmResponses}
	sink := &fakeSink{}
	gate := &fakeRepairGate{results: gateResults}
	cfg := Config{
		LLMClient:       llm,
		ReportSink:      sink,
		ReportGate:      gate,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	}
	// Typed-nil pointer v interface by nebol nil seam — nil recorder sa do
	// Configu NEDÁVA vôbec (rovnaká poistka ako produkčný wiring).
	if rec != nil {
		cfg.CitationRepairRecorder = rec
	}
	return NewAgentLoop(cfg), sink
}

// statementRepairTelemetryFixture — statement-aware port + recorder.
func statementRepairTelemetryFixture(results []statementGateResult, responses []LLMResponse, rec *fakeCitationRepairRecorder) (*AgentLoop, *fakeSink) {
	llm := &fakeLLM{responses: responses}
	sink := &fakeSink{}
	gate := &fakeStatementGate{results: results}
	loop := NewAgentLoop(Config{
		LLMClient:              llm,
		ReportSink:             sink,
		ReportGate:             gate,
		EvidenceFetcher:        &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:            quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
		CitationRepairRecorder: rec,
	})
	return loop, sink
}

// TestCitationRepairMetricAppliedOutcome — prijatý repair turn = práve jeden
// outcome applied s failure class hintu (legacy hint bez Reason →
// excerpt_mismatch, rovnaký fallback ako renderer).
func TestCitationRepairMetricAppliedOutcome(t *testing.T) {
	rec := &fakeCitationRepairRecorder{}
	loop, _ := repairTelemetryFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate},
			{passed: true},
		},
		[]LLMResponse{nearMissFinalReportResp(), repairRequoteResp(), verifierApproved()},
		rec,
	)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	wantSingleOutcome(t, rec, citationRepairOutcomeApplied, repairReasonExcerptMismatch)
	if len(rec.drops) != 0 {
		t.Fatalf("dropy=%v, čakám žiadny (repair bez drop entry)", rec.drops)
	}
}

// TestCitationRepairMetricRejectedCountChange — repair odpoveď zmenila počet
// claimov → apply-guard reject = outcome rejected (turn sa skúsil, zmena sa
// neaplikovala).
func TestCitationRepairMetricRejectedCountChange(t *testing.T) {
	rec := &fakeCitationRepairRecorder{}
	loop, _ := repairTelemetryFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate},
		},
		[]LLMResponse{
			nearMissFinalReportResp(),
			// 0 claimov v odpovedi (draft má 1) → "claim count changed".
			resp(`{"action":"final_report","final_report":{`+
				`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
				`"claims":[]}}`, 30, 30),
		},
		rec,
	)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (reject je best-effort)", out.Err)
	}
	wantSingleOutcome(t, rec, citationRepairOutcomeRejected, repairReasonExcerptMismatch)
}

// TestCitationRepairMetricFailedOutcome — parse failure repair turnu (trieda
// citation_repair_failed logu) = outcome failed.
func TestCitationRepairMetricFailedOutcome(t *testing.T) {
	rec := &fakeCitationRepairRecorder{}
	loop, _ := repairTelemetryFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate},
		},
		[]LLMResponse{nearMissFinalReportResp(), resp(`this is not json at all`, 30, 30)},
		rec,
	)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (failed turn je best-effort)", out.Err)
	}
	wantSingleOutcome(t, rec, citationRepairOutcomeFailed, repairReasonExcerptMismatch)
}

// TestCitationRepairMetricSkippedClaimCap — cap vyčerpaný (pass už
// spotrebovaný) a hint existuje → turn sa NEskúsil = outcome skipped s failure
// class hintu.
func TestCitationRepairMetricSkippedClaimCap(t *testing.T) {
	rec := &fakeCitationRepairRecorder{}
	loop, _ := repairTelemetryFixture(nil, nil, rec)
	loop.citationRepairUsed = true // pass už bol v minulosti spotrebovaný
	guard := investigate.NewBudgetGuard(loop.limits, loop.now)
	guard.Begin(time.Now())
	msgs := &[]message{}
	draft := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "rc"}}
	gated := gateDowngradeMutate(draft)

	loop.runCitationRepairPass(context.Background(), citationRepairVars{
		in: baseInput(), guard: guard, msgs: msgs, draft: draft, gated: gated,
		hints: []GateRepairHint{{ClaimIndex: 0, Reason: repairReasonNumberMismatch}},
	}, false)

	wantSingleOutcome(t, rec, citationRepairOutcomeSkipped, repairReasonNumberMismatch)
}

// TestCitationRepairMetricSkippedStatementCap — statement budget vyčerpaný
// → skipped so statement_not_grounded (statement turn nesie vlastnú menovku).
func TestCitationRepairMetricSkippedStatementCap(t *testing.T) {
	rec := &fakeCitationRepairRecorder{}
	loop, _ := repairTelemetryFixture(nil, nil, rec)
	loop.statementRepairUsed = true
	guard := investigate.NewBudgetGuard(loop.limits, loop.now)
	guard.Begin(time.Now())
	msgs := &[]message{}
	draft := FinalReport{RootCause: RootCause{Status: StatusUnresolved, Statement: stmtRepairUngrounded}}

	loop.runCitationRepairPass(context.Background(), citationRepairVars{
		in: baseInput(), guard: guard, msgs: msgs, draft: draft, gated: draft,
		statementHint: statementRepairHintFixture(),
	}, true)

	wantSingleOutcome(t, rec, citationRepairOutcomeSkipped, repairReasonStatementNotGrounded)
}

// TestCitationRepairMetricNoHintNoSkip — gate FAIL bez hintov NIE je skipped
// (loop nemá bounded failure class; tie prípady meria citation_gate_claim_failed
// log + report.verdict_reason, nie tento counter).
func TestCitationRepairMetricNoHintNoSkip(t *testing.T) {
	rec := &fakeCitationRepairRecorder{}
	loop, _ := repairTelemetryFixture(
		[]scriptedGateResult{{passed: false, mutate: gateDowngradeMutate}},
		[]LLMResponse{nearMissFinalReportResp(), verifierApproved()},
		rec,
	)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(rec.outcomes) != 0 {
		t.Fatalf("outcome observácií=%v, čakám 0 (bez hintu nie je repair turn ani skip)", rec.outcomes)
	}
}

// TestCitationRepairMetricStatementApplied — statement turn prijatý = outcome
// applied s reason statement_not_grounded (statement-only turn).
func TestCitationRepairMetricStatementApplied(t *testing.T) {
	rec := &fakeCitationRepairRecorder{}
	loop, _ := statementRepairTelemetryFixture(
		[]statementGateResult{
			{passed: true, stmt: statementRepairHintFixture(), mutate: statementDemoteMutate},
			{passed: true},
		},
		[]LLMResponse{statementRepairLeadResp(), statementRepairResp(), verifierApproved()},
		rec,
	)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	wantSingleOutcome(t, rec, citationRepairOutcomeApplied, repairReasonStatementNotGrounded)
}

// TestCitationRepairMetricStatementRejected — statement turn nepriniesol
// zmenu statementu → reject (outcome rejected, reason statement_not_grounded).
func TestCitationRepairMetricStatementRejected(t *testing.T) {
	rec := &fakeCitationRepairRecorder{}
	loop, _ := statementRepairTelemetryFixture(
		[]statementGateResult{
			{passed: true, stmt: statementRepairHintFixture(), mutate: statementDemoteMutate},
		},
		[]LLMResponse{
			statementRepairLeadResp(),
			// statement nezmenený → "statement repair did not change …".
			resp(statementRepairRespJSON(stmtRepairUngrounded), 30, 30),
		},
		rec,
	)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (reject je best-effort)", out.Err)
	}
	wantSingleOutcome(t, rec, citationRepairOutcomeRejected, repairReasonStatementNotGrounded)
}

// repairDropLeadResp — lead report s DVOMA claimmi (drop jedného musí nechať
// aspoň jeden claim — prázdny claims[] je reject).
func repairDropLeadResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[`+
		`{"text":"`+repairClaimText+`","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+repairParaQuote+`"]},`+
		`{"text":"notifikácie meškali","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["q1"]}]}}`, 50, 50)
}

// repairDropResp — repair odpoveď: claim 0 explicitne zahodený s model
// free-text DropReason (ktorý sa NESMIE stať labelom), claim 1 byte-identický.
func repairDropResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"drop":true,"drop_reason":"number not in cited evidence"},`+
		`{"text":"notifikácie meškali","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["q1"]}]}}`, 30, 30)
}

// TestCitationRepairMetricClaimDropBoundedReason — aplikovaný drop = +1 drop
// counter s failure class HINTU (number_mismatch), NIE s model free-textom
// DropReason ("number not in cited evidence" patrí len do auditu). Turn ako
// celok = jeden applied outcome.
func TestCitationRepairMetricClaimDropBoundedReason(t *testing.T) {
	rec := &fakeCitationRepairRecorder{}
	loop, sink := repairTelemetryFixture(
		[]scriptedGateResult{
			{
				passed: false,
				hints:  []GateRepairHint{{ClaimIndex: 0, Reason: repairReasonNumberMismatch}},
				mutate: gateDowngradeMutate,
			},
			{passed: true},
		},
		[]LLMResponse{repairDropLeadResp(), repairDropResp(), verifierApproved()},
		rec,
	)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(rec.drops) != 1 {
		t.Fatalf("dropy=%v, čakám práve 1 (jeden zahodený claim)", rec.drops)
	}
	if rec.drops[0] != repairReasonNumberMismatch {
		t.Fatalf("drop reason=%q, čakám %q (bounded failure class hintu, NIE DropReason free-text)",
			rec.drops[0], repairReasonNumberMismatch)
	}
	// Turn ako celok: jeden applied outcome (drop nie je samostatný turn).
	wantSingleOutcome(t, rec, citationRepairOutcomeApplied, repairReasonNumberMismatch)
	// Audit si free-text DropReason ZACHOVÁVA (model text sa nestráca).
	if n := len(sink.reports); n != 1 {
		t.Fatalf("Save calls=%d, čakám 1", n)
	}
	if got := sink.reports[0].History.Timeline; len(got) == 0 || !containsAll(got[0], "claim_dropped", "number not in cited evidence") {
		t.Fatalf("timeline=%v, čakám claim_dropped s model DropReason (audit nesmie stratiť text)", got)
	}
}

// TestCitationRepairMetricNilSeam — nil recorder = no-op (nil-seam kultúra):
// repair prebehne, nič sa nemeria, beh nesmie panikovať.
func TestCitationRepairMetricNilSeam(t *testing.T) {
	loop, sink := repairTelemetryFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate},
			{passed: true},
		},
		[]LLMResponse{nearMissFinalReportResp(), repairRequoteResp(), verifierApproved()},
		nil,
	)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (nil seam nesmie meniť beh)", out.Err)
	}
	if len(sink.reports) != 1 {
		t.Fatalf("Save calls=%d, čakám 1", len(sink.reports))
	}
}

// TestCitationRepairBoundedVocab — bounded slovník je jediný zdroj labelov:
// všetkých šesť failure class prejde bez zmeny, prázdny/neznámy reason padá na
// excerpt_mismatch (legacy hint), outcome menovky sú zhodné s telemetry
// kontraktom (pin proti literálom — telemetry nesmie importovať agentloop).
func TestCitationRepairBoundedVocab(t *testing.T) {
	for _, want := range []string{
		repairReasonExcerptMismatch, repairReasonNumberMismatch,
		repairReasonEntityMismatch, repairReasonEvidenceNotFound,
		repairReasonLabelMismatch, repairReasonStatementNotGrounded,
	} {
		if got := boundedRepairReason(want); got != want {
			t.Fatalf("boundedRepairReason(%q)=%q, čakám nezmenené (bounded slovník)", want, got)
		}
	}
	for _, in := range []string{"", "number not in cited evidence", "excerpt-mismatch"} {
		if got := boundedRepairReason(in); got != repairReasonExcerptMismatch {
			t.Fatalf("boundedRepairReason(%q)=%q, čakám fallback %q (žiadny voľný text do labelu)",
				in, got, repairReasonExcerptMismatch)
		}
	}
	for _, tc := range []struct{ got, want string }{
		{citationRepairOutcomeApplied, "applied"},
		{citationRepairOutcomeRejected, "rejected"},
		{citationRepairOutcomeFailed, "failed"},
		{citationRepairOutcomeSkipped, "skipped"},
	} {
		if tc.got != tc.want {
			t.Fatalf("outcome menovka=%q, čakám %q (pin proti telemetry kontraktu)", tc.got, tc.want)
		}
	}
	// Turn reason: claim hint má prednosť pred statement časťou.
	if got := citationRepairTurnReason(
		[]GateRepairHint{{ClaimIndex: 0, Reason: repairReasonEntityMismatch}},
		statementRepairHintFixture(),
	); got != repairReasonEntityMismatch {
		t.Fatalf("turn reason=%q, čakám claim failure class %q", got, repairReasonEntityMismatch)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
