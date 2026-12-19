// S-6a — repair budget rezerva (AK-5): citation repair turn smie
// čerpať vyhradenú rezervu (min(50k, TokenTotal/10)), takže nikdy nezlyhá na
// budget_tokens, kým investigation ešte beží. Normálne účtovanie (lead/sub/
// generic recovery) stopne na TokenTotal−rezerva. Čisto in-memory: fakeLLM +
// fakeRepairGate + fakeSink + captureLogger (assert žiadny citation_repair_failed).
package agentloop

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// repairBudgetReportResp — final_report claimu 0 s injektovanou token
// spotrebou (lead: near-miss parafráza, repair: byte-verbatim re-quote).
// Rovnaký tvar ako nearMissFinalReportResp/repairRequoteResp, len s veľkými
// tokenmi (S-6a testy potrebujú naplniť pool po normálnu hranicu).
func repairBudgetReportResp(quote string, in, out int) LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+repairClaimText+`","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+quote+`"]}]}}`, in, out)
}

// repairBudgetDraft — draft presne zodpovedajúci lead odpovedi (claim 0
// near-miss parafráza, cited evidence A) — whitelist apply ho musí prijať.
func repairBudgetDraft() FinalReport {
	return FinalReport{
		RootCause: RootCause{
			Status: StatusProven, Statement: "Litellm 5xx je root cause",
			EvidenceIDs: []string{repairEvidenceA},
		},
		Claims: []Claim{{
			Text:           repairClaimText,
			EvidenceIDs:    []string{repairEvidenceA},
			QuotedEvidence: []string{repairParaQuote},
		}},
	}
}

// TestCitationRepairBudgetReserveAK5 — AK-5 (binding): syntetický small-TokenTotal
// guard (10 000 → rezerva 1 000, normálna hranica 9 000) sa naplní PRESNE po
// normálnu hranicu normálnym účtovaním; ďalší normálny token je odmietnutý
// (rezerva zostáva nedotknutá). Repair pass potom spotrebuje PRESNE rezervu
// (1 000 tokenov) → repair prejde, report nesie repaired quote a v logu NIE je
// citation_repair_failed / ErrBudgetTokens z repairu.
func TestCitationRepairBudgetReserveAK5(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{repairBudgetReportResp(repairVerbatimQuote, 500, 500)}} // 1 000 = rezerva
	sink := &fakeSink{}
	gate := &fakeRepairGate{results: []scriptedGateResult{{passed: true}}}
	logger := &captureLogger{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		ReportGate:      gate,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
		Logger:          logger,
	})
	// Direct pass (bez Run) si per-run cap mapu inicializuje sám (Run ju
	// inicializuje na začiatku behu — rovnaká poistka ako v produkcii).
	loop.claimRepairCounts = make(map[int]int)

	guard := investigate.NewBudgetGuard(investigate.BudgetLimits{TokenTotal: 10000}, loop.now)
	guard.Begin(time.Now())
	if got := guard.RepairReserve(); got != 1000 {
		t.Fatalf("RepairReserve=%d, chcem 1000 (min(50k, 10 %%) z 10000)", got)
	}
	// drain pool PRESNE po normálnu hranicu (total−rezerva = 9 000).
	if err := guard.AccountTokens(9000); err != nil {
		t.Fatalf("drain na normálnu hranicu (9000): %v", err)
	}
	// normálny turn za hranicou → ErrBudgetTokens; rezerva (1000) zostáva.
	if err := guard.AccountTokens(500); !errors.Is(err, investigate.ErrBudgetTokens) {
		t.Fatalf("normal 9500: chcem ErrBudgetTokens, dostal %v", err)
	}
	if got := guard.BudgetUsed().Tokens; got != 9000 {
		t.Fatalf("tokens=%d, chcem 9000 (rezerva nedotknutá)", got)
	}

	draft := repairBudgetDraft()
	res, passed := loop.runCitationRepairPass(context.Background(), citationRepairVars{
		in: baseInput(), guard: guard, msgs: &[]message{},
		draft: draft, gated: draft, hints: []GateRepairHint{nearMissHint()},
	}, false)
	if !passed {
		t.Fatalf("repair pass neprešiel (AK-5: repair nesmie zlyhať s vyčerpaným normálnym budgetom)")
	}
	if llm.calls != 1 {
		t.Fatalf("LLM calls=%d, čakám 1 (repair turn zbehol)", llm.calls)
	}
	if got := guard.BudgetUsed().Tokens; got != 10000 {
		t.Fatalf("tokens=%d, chcem 10000 (repair vyčerpal presne rezervu 9000+1000)", got)
	}
	// AK-5: žiadna repair budget_tokens vetva (failure WARN nesmie existovať).
	if w := logger.findWarn("citation_repair_failed"); w != nil {
		t.Fatalf("citation_repair_failed %v — repair nesmie zlyhať na budget_tokens", w.fields)
	}
	// Repair aplikovaný: byte-verbatim quote + audit v timeline.
	if len(res.Claims) != 1 || len(res.Claims[0].QuotedEvidence) != 1 ||
		res.Claims[0].QuotedEvidence[0] != repairVerbatimQuote {
		t.Fatalf("claims=%+v, čakám repaired claim s byte-verbatim quote", res.Claims)
	}
	if n := len(res.History.Timeline); n != 1 || !containsAll(res.History.Timeline[0], "citation repair", "re-gate PASS") {
		t.Fatalf("timeline=%v, čakám repair audit + re-gate PASS", res.History.Timeline)
	}
}

// TestCitationRepairBudgetReserveFullRun — end-to-end loop: lead turn naplní
// 8 500 tokenov (normálna hranica 9 000), gate FAIL s hintom, repair turn
// spotrebuje 1 000 (500 nad normálnu hranicu → čerpá rezervu) → repair prejde
// a report sa uloží. Verifier po repaire (80 tok) už normálnu hranicu prekročí
// (true exhaustion zvyšku rezervy) → degraded, ale beh NESPAHNE na
// budget_tokens a repair nie je v failed vetve.
func TestCitationRepairBudgetReserveFullRun(t *testing.T) {
	limits := investigate.DefaultBudgetLimits()
	limits.TokenTotal = 10000 // rezerva 1000, normálna hranica 9000
	llm := &fakeLLM{responses: []LLMResponse{
		repairBudgetReportResp(repairParaQuote, 4250, 4250),   // lead: 8500
		repairBudgetReportResp(repairVerbatimQuote, 500, 500), // repair: +1000 → 9500
		verifierApproved(), // verifier: 80 → normál reject
	}}
	sink := &fakeSink{}
	gate := &fakeRepairGate{results: []scriptedGateResult{
		{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate},
		{passed: true},
	}}
	logger := &captureLogger{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		ReportGate:      gate,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
		LimitsOverride:  limits,
		Logger:          logger,
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (repair nesmie zhodiť beh na budget_tokens)", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (report uložený)", sink.calls)
	}
	if gate.calls != 2 || llm.calls != 3 {
		t.Fatalf("gate calls=%d llm calls=%d, čakám 2/3 (gate+re-gate, lead+repair+verifier)", gate.calls, llm.calls)
	}
	rep := sink.reports[0]
	if len(rep.Claims) != 1 || len(rep.Claims[0].QuotedEvidence) != 1 ||
		rep.Claims[0].QuotedEvidence[0] != repairVerbatimQuote {
		t.Fatalf("claims=%+v, čakám repaired quote v uloženom reporte", rep.Claims)
	}
	// 8500 (lead) + 1000 (repair do rezervy); verifier reject pool nemení.
	if out.BudgetUsed.Tokens != 9500 {
		t.Fatalf("BudgetUsed.Tokens=%d, čakám 9500 (repair čerpal rezervu)", out.BudgetUsed.Tokens)
	}
	if w := logger.findWarn("citation_repair_failed"); w != nil {
		t.Fatalf("citation_repair_failed %v — repair nesmie zlyhať na budget_tokens", w.fields)
	}
}

// TestRecoveryTurnNormalClassRespectsReserve — generic recovery (protocol
// repair) NIE je repair-class: s poolom na normálnej hranici musí zlyhať
// ErrBudgetTokens a pool nechať nezmenený (rezerva patrí len citation repairu).
func TestRecoveryTurnNormalClassRespectsReserve(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{resp(`{"action":"plan"}`, 10, 10)}}
	loop := NewAgentLoop(Config{LLMClient: llm})
	guard := investigate.NewBudgetGuard(investigate.BudgetLimits{TokenTotal: 1000}, loop.now)
	guard.Begin(time.Now())
	if err := guard.AccountTokens(900); err != nil { // normálna hranica
		t.Fatalf("drain na normálnu hranicu: %v", err)
	}
	_, _, err := loop.runRepairTurn(context.Background(), baseInput(), guard, &[]message{}, "c", nil, repairFailure{Field: "action"})
	if !errors.Is(err, investigate.ErrBudgetTokens) {
		t.Fatalf("err=%v, čakám ErrBudgetTokens (generic recovery nesiaha na rezervu)", err)
	}
	if got := guard.BudgetUsed().Tokens; got != 900 {
		t.Fatalf("tokens=%d, čakám 900 (pool nezmenený)", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
