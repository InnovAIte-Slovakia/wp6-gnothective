// S-D (AK-1/AK-2) — near-miss re-quote repair pass v slučke
// po gate FAIL s hintmi dostane lead agent JEDEN repair turn (re-quote
// byte-verbatim alebo re-map evidence_id), whitelist aplikuje IBA
// quoted_evidence/evidence_ids, re-gate cez ten istý port, potom
// verifier/skip. Capy: 1 repair pass/report, 1 repair/claim (anti-loop).
// Čisto in-memory: fakeRepairGate (ReportRepairGate port) + fakeLLM
// (skriptované lead/repair/verifier odpovede) + fakeSink. Deterministické.
package agentloop

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// repair fixture konstanty — dva validné UUID evidence id (cross-wiring A→B).
const (
	repairEvidenceA = "01900000-0000-7000-8000-00000000000a"
	repairEvidenceB = "01900000-0000-7000-8000-00000000000b"
	repairClaimText = "5xx rástlo po nasadení"
	// repairParaQuote — near-miss parafráza (čo agent povodne quotol).
	repairParaQuote = "5xx rose sharply right after the rollout happened"
	// repairVerbatimQuote — byte-verbatim výrez z cited evidence (hint excerpt).
	repairVerbatimQuote = "5xx rose sharply right after the rollout completed"
)

// nearMissFinalReportResp — lead final_report PROVEN s JEDNIM claimom
// (near-miss parafráza quote, cited evidence A).
func nearMissFinalReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+repairClaimText+`","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+repairParaQuote+`"]}]}}`, 50, 50)
}

// repairRequoteResp — repair odpoveď: TEN ISTÝ claim text, quote zmenený na
// byte-verbatim výrez (jediná povolená zmena whitelistu).
func repairRequoteResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+repairClaimText+`","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+repairVerbatimQuote+`"]}]}}`, 30, 30)
}

// repairRemapResp — repair odpoveď: TEN ISTÝ claim text aj quote, zmenené
// IBA evidence_ids (cross-wired re-map A → B).
func repairRemapResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+repairClaimText+`","evidence_ids":["`+repairEvidenceB+`"],"quoted_evidence":["`+repairParaQuote+`"]}]}}`, 30, 30)
}

// repairContentChangeResp — NEVALIDná repair odpoveď: zmenený TEXT claimu
// (whitelist musí celý repair rejectnúť).
func repairContentChangeResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"5xx EXPLODED completely after the deployment","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+repairVerbatimQuote+`"]}]}}`, 30, 30)
}

// gateDowngradeMutate — zrkadlí reálny adaptér pri gate FAIL: downgrade
// PROVEN → UNRESOLVED + verdict_reason segment + FAIL claim preklasifikovaný
// mimo claims[] (ApplyDowngrade semantika).
func gateDowngradeMutate(rep FinalReport) FinalReport {
	rep.RootCause.Status = StatusUnresolved
	rep.VerdictReason = `citation gate claim failed (claim_index=0, evidence_id=` + repairEvidenceA + `, reason=excerpt_mismatch)`
	kept := make([]Claim, 0, len(rep.Claims))
	for i, cl := range rep.Claims {
		if i != 0 {
			kept = append(kept, cl)
		}
	}
	rep.Claims = kept
	return rep
}

// nearMissHint — štandardný hint pre claim 0 (ratio v near-miss bande).
func nearMissHint() GateRepairHint {
	return GateRepairHint{
		ClaimIndex:      0,
		Ratio:           0.87,
		EvidenceID:      repairEvidenceA,
		EvidenceExcerpt: "log line: " + repairVerbatimQuote + " (service=litellm)",
		QuotedEvidence:  []string{repairParaQuote},
	}
}

// scriptedGateResult — jeden skriptovaný výstup gate volania.
type scriptedGateResult struct {
	passed bool
	hints  []GateRepairHint
	mutate func(FinalReport) FinalReport
}

// fakeRepairGate — scriptovaný ReportRepairGate (implementuje AJ bázový
// ReportGate — rovnaké skripty, bez hintov): zaznamená volania + drafty.
type fakeRepairGate struct {
	results []scriptedGateResult
	calls   int
	drafts  []FinalReport
}

func (g *fakeRepairGate) Gate(ctx context.Context, investigationID string, report FinalReport) (FinalReport, bool) {
	gated, passed, _ := g.GateWithRepair(ctx, investigationID, report)
	return gated, passed
}

func (g *fakeRepairGate) GateWithRepair(_ context.Context, _ string, report FinalReport) (FinalReport, bool, []GateRepairHint) {
	res := g.results[min(g.calls, len(g.results)-1)]
	g.calls++
	g.drafts = append(g.drafts, report)
	if !res.passed && res.mutate != nil {
		report = res.mutate(report)
	}
	report.CitationGateDone = true
	return report, res.passed, res.hints
}

// repairLoopFixture — loop s fakeRepairGate (fail + hint prvýkrát, pass
// druhýkrát), verifierkou návnadou. Vracia komponenty na asercie.
func repairLoopFixture(gateResults []scriptedGateResult, llmResponses []LLMResponse) (*AgentLoop, *fakeLLM, *fakeSink, *fakeRepairGate) {
	llm := &fakeLLM{responses: llmResponses}
	sink := &fakeSink{}
	gate := &fakeRepairGate{results: gateResults}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		ReportGate:      gate,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})
	return loop, llm, sink, gate
}

// TestCitationRepairNearMissRequotePassesGate — AK-1 happy path: near-miss
// hint → repair turn (agent re-quotuje byte-verbatim) → whitelist aplikuje
// IBA quote → re-gate PASS → verifier beží. Claim text NEDOTKNUTÝ.
func TestCitationRepairNearMissRequotePassesGate(t *testing.T) {
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate},
			{passed: true},
		},
		[]LLMResponse{nearMissFinalReportResp(), repairRequoteResp(), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (repair pass nie je chyba behu)", out.Err)
	}
	if gate.calls != 2 {
		t.Fatalf("gate calls=%d, čakám 2 (gate + re-gate)", gate.calls)
	}
	if llm.calls != 3 {
		t.Fatalf("LLM calls=%d, čakám 3 (lead + repair turn + verifier)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	rep := sink.reports[0]
	// Re-gate pass → report je PROVEN s reparovaným claimom (bez downgrade).
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (re-gate pass)", rep.RootCause.Status)
	}
	if len(rep.Claims) != 1 {
		t.Fatalf("claims=%d, čakám 1 (repaired claim zostáva claims[])", len(rep.Claims))
	}
	// AK-1: claim content unchanged; quote byte-verbatim.
	if rep.Claims[0].Text != repairClaimText {
		t.Fatalf("claim text=%q, čakám pôvodný %q (obsah claimu je mimo whitelistu)", rep.Claims[0].Text, repairClaimText)
	}
	if len(rep.Claims[0].QuotedEvidence) != 1 || rep.Claims[0].QuotedEvidence[0] != repairVerbatimQuote {
		t.Fatalf("quoted_evidence=%v, čakám [%s] (re-quote byte-verbatim)", rep.Claims[0].QuotedEvidence, repairVerbatimQuote)
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám %q (verifier beží po repair pass)", rep.VerifierVerdict, verifierVerdictApproved)
	}
	// Audit: timeline nesie repair záznam (fields changed + re-gate outcome).
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1 (repair audit)", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "citation repair", "claim[0]", "re-gate PASS") {
		t.Fatalf("timeline audit=%q, čakám repair popis + re-gate PASS", got)
	}
	// Hint doručený agentovi: repair turn request nesie inštrukciu s excerptom.
	repairReq := llm.reqs[1]
	if !hasContent(msgContents(repairReq), "CITATION GATE REPAIR") {
		t.Fatal("repair turn request neobsahuje repair inštrukciu")
	}
	if !hasContent(msgContents(repairReq), repairVerbatimQuote) {
		t.Fatal("repair inštrukcia neobsahuje cited evidence excerpt (hint content)")
	}
	// Per-claim cap: repair claimu 0 bol spotrebovaný.
	if loop.claimRepairCounts[0] != 1 {
		t.Fatalf("claimRepairCounts[0]=%d, čakám 1 (cap 1 repair/claim)", loop.claimRepairCounts[0])
	}
}

// TestCitationRepairHallucinationNoRepair — AK-1 „cap na podozrenie":
// gate FAIL bez hintov (halucinačné pásmo <0.3, ratio rozhoduje adaptér v
// citation.RepairEligible) → žiadny repair turn, verifier NEbeží, report sa
// uloží s FAIL verdiktmi (downgrade + verdict_reason).
func TestCitationRepairHallucinationNoRepair(t *testing.T) {
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{{passed: false, mutate: gateDowngradeMutate}}, // hints=nil
		[]LLMResponse{nearMissFinalReportResp(), verifierApproved()},       // návnada
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if gate.calls != 1 {
		t.Fatalf("gate calls=%d, čakám 1 (bez repairu nie je re-gate)", gate.calls)
	}
	if llm.calls != 1 {
		t.Fatalf("LLM calls=%d, čakám 1 (žiadny repair turn, verifier skip pri gate-fail)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("RootCause.Status=%q, čakám UNRESOLVED (FAIL verdikt bez repairu)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("VerifierVerdict=%q, čakám \"\" (verifier nebežal)", rep.VerifierVerdict)
	}
	if n := len(rep.History.Timeline); n != 0 {
		t.Fatalf("timeline=%d záznamov, čakám 0 (žiadna repair akcia)", n)
	}
}

// TestCitationRepairCrossWiredRemap — AK-2: hint navrhuje cross-wired
// evidence_id (quote existuje v inom zázname); agent re-mapne → gate PASS →
// verifier; re-map je v timeline auditu.
func TestCitationRepairCrossWiredRemap(t *testing.T) {
	hint := nearMissHint()
	hint.Ratio = 0.82
	hint.Candidates = []GateRepairCandidate{{
		EvidenceID: repairEvidenceB,
		Excerpt:    "other log: " + repairParaQuote + " (service=edge)",
	}}
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{hint}, mutate: gateDowngradeMutate},
			{passed: true},
		},
		[]LLMResponse{nearMissFinalReportResp(), repairRemapResp(), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if gate.calls != 2 || llm.calls != 3 {
		t.Fatalf("gate calls=%d llm calls=%d, čakám 2/3 (gate+re-gate, lead+repair+verifier)", gate.calls, llm.calls)
	}
	rep := sink.reports[0]
	if len(rep.Claims) != 1 {
		t.Fatalf("claims=%d, čakám 1", len(rep.Claims))
	}
	if rep.Claims[0].Text != repairClaimText {
		t.Fatalf("claim text=%q, čakám %q (obsah nedotknutý)", rep.Claims[0].Text, repairClaimText)
	}
	// AK-2: re-map aplikovaný na evidence_ids.
	if len(rep.Claims[0].EvidenceIDs) != 1 || rep.Claims[0].EvidenceIDs[0] != repairEvidenceB {
		t.Fatalf("evidence_ids=%v, čakám [%s] (cross-wired re-map)", rep.Claims[0].EvidenceIDs, repairEvidenceB)
	}
	// AK-2: re-map v history auditu.
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "evidence_ids ["+repairEvidenceA+"] -> ["+repairEvidenceB+"]") {
		t.Fatalf("timeline audit=%q, čakám re-map A→B", got)
	}
	// Hint doručil kandidáta agentovi.
	repairReq := llm.reqs[1]
	if !hasContent(msgContents(repairReq), repairEvidenceB) {
		t.Fatal("repair inštrukcia neobsahuje navrhnutý cross-wired evidence_id")
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám approved (re-gate pass → verifier)", rep.VerifierVerdict)
	}
}

// TestCitationRepairSecondFailNoFurtherRepair — cap 1 repair pass/report
// (anti-loop): repair sa aplikuje, ale re-gate znova FAILne → žiadny druhý
// repair turn, verifier skip, report sa uloží s FAIL verdiktmi + audit
// „re-gate FAIL".
func TestCitationRepairSecondFailNoFurtherRepair(t *testing.T) {
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate},
			{passed: false, mutate: gateDowngradeMutate},
		},
		[]LLMResponse{nearMissFinalReportResp(), repairRequoteResp()}, // repair platí, re-gate fail
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (druhý gate-fail nie je chyba behu)", out.Err)
	}
	if gate.calls != 2 {
		t.Fatalf("gate calls=%d, čakám 2 (presne — žiadny tretí pokus)", gate.calls)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + JEDEN repair; žiadny druhý repair turn, verifier skip)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("RootCause.Status=%q, čakám UNRESOLVED (re-gate FAIL downgrade)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("VerifierVerdict=%q, čakám \"\" (verifier skip po druhom gate-fail)", rep.VerifierVerdict)
	}
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "re-gate FAIL") {
		t.Fatalf("timeline audit=%q, čakám re-gate FAIL", got)
	}
}

// TestCitationRepairWhitelistRejectsContentChange — whitelist: repair
// odpoveď mení TEXT claimu → celý repair REJECTnutý (nič sa neaplikuje,
// re-gate NEbeží), report sa uloží s pôvodnými FAIL verdiktmi.
func TestCitationRepairWhitelistRejectsContentChange(t *testing.T) {
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate},
		},
		[]LLMResponse{nearMissFinalReportResp(), repairContentChangeResp()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (reject repairu nie je chyba behu)", out.Err)
	}
	if gate.calls != 1 {
		t.Fatalf("gate calls=%d, čakám 1 (reject → re-gate NEbeží)", gate.calls)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + repair attempt)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("RootCause.Status=%q, čakám UNRESOLVED (pôvodný FAIL verdikt)", rep.RootCause.Status)
	}
	if len(rep.Claims) != 0 {
		t.Fatalf("claims=%d, čakám 0 (FAIL claim preklasifikovaný gate downgradeom)", len(rep.Claims))
	}
	if got := rep.VerdictReason; got == "" || !containsAll(got, "excerpt_mismatch") {
		t.Fatalf("VerdictReason=%q, čakám pôvodný gate FAIL segment", got)
	}
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1 (reject audit)", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "citation repair rejected", "content changed") {
		t.Fatalf("timeline audit=%q, čakám reject + dôvod content changed", got)
	}
}

// TestCitationRepairParseFailureBestEffort — repair turn vráti NEvalidný JSON
// → best-effort semantika (recoveryTurnVars.bestEffort): beh NEterminuje
// ErrProtocolError (bez generického lead_run_failed), report sa uloží s
// pôvodnými FAIL verdiktmi + audit „citation repair failed".
func TestCitationRepairParseFailureBestEffort(t *testing.T) {
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate},
		},
		[]LLMResponse{nearMissFinalReportResp(), resp(`this is not json at all`, 30, 30)},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (repair parse failure je best-effort, nie terminálna chyba)", out.Err)
	}
	if gate.calls != 1 {
		t.Fatalf("gate calls=%d, čakám 1 (re-gate po parse failure NEbeží)", gate.calls)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + repair attempt)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("RootCause.Status=%q, čakám UNRESOLVED (pôvodný FAIL verdikt)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("VerifierVerdict=%q, čakám \"\" (verifier skip)", rep.VerifierVerdict)
	}
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1 (failed audit)", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "citation repair failed", "re-gate not run") {
		t.Fatalf("timeline audit=%q, čakám failed + re-gate not run", got)
	}
}

// TestCitationRepairPassCapUnit — per-report cap unit: citationRepairUsed
// už spotrebovaný → runCitationRepairPass je no-op (žiadny LLM call, žiadna
// zmena reportu) aj keď hinty prídu.
func TestCitationRepairPassCapUnit(t *testing.T) {
	llm := &fakeLLM{}
	loop, _, _, _ := repairLoopFixture(
		[]scriptedGateResult{{passed: false, hints: []GateRepairHint{nearMissHint()}, mutate: gateDowngradeMutate}},
		nil,
	)
	loop.citationRepairUsed = true // pass už bol v minulosti spotrebovaný
	guard := investigate.NewBudgetGuard(loop.limits, loop.now)
	guard.Begin(time.Now())
	msgs := &[]message{}
	draft := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "rc"}}
	gated := gateDowngradeMutate(draft)

	res, passed := loop.runCitationRepairPass(context.Background(), citationRepairVars{
		in: baseInput(), guard: guard, msgs: msgs, draft: draft, gated: gated, hints: []GateRepairHint{nearMissHint()},
	}, false)
	if passed {
		t.Fatal("passed=true, čakám false (cap — nič sa nedeje)")
	}
	if llm.calls != 0 {
		t.Fatalf("LLM calls=%d, čakám 0 (cap spotrebovaný → žiadny turn)", llm.calls)
	}
	if !reflect.DeepEqual(res, gated) {
		t.Fatalf("report zmenený pri vypnutom repair pass: %+v vs %+v", res, gated)
	}
}

// TestCitationRepairApplyWhitelist — unit whitelist aplikácie (pure): IBA
// quoted_evidence/evidence_ids sú mutabilné; text/count zmena reject; cap
// per-claim; no-change reject.
func TestCitationRepairApplyWhitelist(t *testing.T) {
	draft := FinalReport{Claims: []Claim{
		{Text: "claim zero", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0"}},
		{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
	}}
	hints := []GateRepairHint{{ClaimIndex: 0}, {ClaimIndex: 1}}
	fr := func(claims ...Claim) *ModelResponse {
		return &ModelResponse{Action: ActionFinalReport, FinalReport: &FinalReport{
			RootCause: RootCause{Status: StatusProven, Statement: "rc"}, Claims: claims,
		}}
	}

	t.Run("quote change applies", func(t *testing.T) {
		resp := fr(
			Claim{Text: "claim zero", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0-fixed"}},
			Claim{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
		)
		rep, changes, ok, reason := citationRepairApply(draft, resp, hints[:1], map[int]int{}, maxCitationRepairsPerClaim)
		if !ok || reason != "" {
			t.Fatalf("ok=%v reason=%q, čakám apply", ok, reason)
		}
		if rep.Claims[0].QuotedEvidence[0] != "q0-fixed" || rep.Claims[0].EvidenceIDs[0] != repairEvidenceA {
			t.Fatalf("claim0=%+v, čakám iba quote zmenený", rep.Claims[0])
		}
		if rep.Claims[1].QuotedEvidence[0] != "q1" {
			t.Fatalf("claim1 quote=%q, čakám pôvodnú (mimo hintu)", rep.Claims[1].QuotedEvidence[0])
		}
		if len(changes) != 1 || !containsAll(changes[0], "claim[0]") {
			t.Fatalf("changes=%v, čakám jeden záznam claim[0]", changes)
		}
	})

	t.Run("evidence_ids change applies", func(t *testing.T) {
		resp := fr(
			Claim{Text: "claim zero", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q0"}},
			Claim{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
		)
		_, changes, ok, reason := citationRepairApply(draft, resp, hints[:1], map[int]int{}, maxCitationRepairsPerClaim)
		if !ok || reason != "" {
			t.Fatalf("ok=%v reason=%q, čakám apply (re-map je povolený)", ok, reason)
		}
		if !containsAll(changes[0], "evidence_ids") {
			t.Fatalf("changes=%v, čakám evidence_ids zmenu v audite", changes)
		}
	})

	t.Run("claim text change rejects", func(t *testing.T) {
		resp := fr(
			Claim{Text: "CHANGED", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0"}},
			Claim{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
		)
		_, _, ok, reason := citationRepairApply(draft, resp, hints[:1], map[int]int{}, maxCitationRepairsPerClaim)
		if ok || !containsAll(reason, "content changed") {
			t.Fatalf("ok=%v reason=%q, čakám reject content changed", ok, reason)
		}
	})

	t.Run("claim count change rejects", func(t *testing.T) {
		resp := fr(
			Claim{Text: "claim zero", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0"}},
			Claim{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
			Claim{Text: "extra", EvidenceIDs: []string{repairEvidenceA}},
		)
		_, _, ok, reason := citationRepairApply(draft, resp, hints, map[int]int{}, maxCitationRepairsPerClaim)
		if ok || !containsAll(reason, "claim count changed") {
			t.Fatalf("ok=%v reason=%q, čakám reject claim count", ok, reason)
		}
	})

	t.Run("no change rejects", func(t *testing.T) {
		resp := fr(
			Claim{Text: "claim zero", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0"}},
			Claim{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
		)
		_, _, ok, reason := citationRepairApply(draft, resp, hints, map[int]int{}, maxCitationRepairsPerClaim)
		if ok || !containsAll(reason, "no quoted_evidence/evidence_ids change") {
			t.Fatalf("ok=%v reason=%q, čakám reject no change", ok, reason)
		}
	})

	t.Run("per-claim cap skips exhausted claim", func(t *testing.T) {
		// claim 0 už má repair (cap), claim 1 sa smie opraviť práve raz.
		resp := fr(
			Claim{Text: "claim zero", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0-fixed"}},
			Claim{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1-fixed"}},
		)
		rep, changes, ok, reason := citationRepairApply(draft, resp, hints, map[int]int{0: 1}, maxCitationRepairsPerClaim)
		if !ok || reason != "" {
			t.Fatalf("ok=%v reason=%q, čakám apply (claim 1 sa opraví)", ok, reason)
		}
		if rep.Claims[0].QuotedEvidence[0] != "q0" {
			t.Fatalf("claim0 quote=%q, čakám pôvodnú (cap vyčerpaný)", rep.Claims[0].QuotedEvidence[0])
		}
		if rep.Claims[1].QuotedEvidence[0] != "q1-fixed" {
			t.Fatalf("claim1 quote=%q, čakám opravenú", rep.Claims[1].QuotedEvidence[0])
		}
		if len(changes) != 1 || !containsAll(changes[0], "claim[1]") {
			t.Fatalf("changes=%v, čakám iba claim[1]", changes)
		}
	})

	t.Run("non final_report action rejects", func(t *testing.T) {
		resp := &ModelResponse{Action: ActionFinding, Finding: "x"}
		_, _, ok, reason := citationRepairApply(draft, resp, hints, map[int]int{}, maxCitationRepairsPerClaim)
		if ok || !containsAll(reason, "not a final_report") {
			t.Fatalf("ok=%v reason=%q, čakám reject non-final_report", ok, reason)
		}
	})
}

// TestRenderCitationRepairInstruction — pure render: inštrukcia nesie
// kontrakt whitelistu, claim index + ratio, cited excerpt aj cross-wired
// kandidátov.
func TestRenderCitationRepairInstruction(t *testing.T) {
	hint := nearMissHint()
	hint.Candidates = []GateRepairCandidate{{EvidenceID: repairEvidenceB, Excerpt: "candidate excerpt line"}}
	got := renderCitationRepairInstruction([]GateRepairHint{hint, {ClaimIndex: 1, Ratio: 0.81, EvidenceID: repairEvidenceB}})
	for _, want := range []string{
		"CITATION GATE REPAIR", "byte-verbatim", "quoted_evidence", "evidence_ids",
		"Claim 0", "0.870", repairEvidenceA, repairVerbatimQuote,
		"candidate evidence_id \"" + repairEvidenceB + "\"", "candidate excerpt line",
		"Claim 1",
	} {
		if !containsAll(got, want) {
			t.Errorf("inštrukcia neobsahuje %q:\n%s", want, got)
		}
	}
}

// msgContents — obsahy správ jedného requestu (helper pre hint asercie).
func msgContents(r LLMRequest) []string {
	out := make([]string, 0, len(r.Messages))
	for _, m := range r.Messages {
		out = append(out, m.Content)
	}
	return out
}

// containsAll — všetky substrings prítomné v s.
func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

// TestRenderCitationRepairInstructionReasons — S-6 (requirement): renderer
// nesie reason-specific inštrukciu pre existence re-map a entity_mismatch;
// pôvodný hint bez reason ostáva excerpt_mismatch (spätná kompatibilita).
func TestRenderCitationRepairInstructionReasons(t *testing.T) {
	notFound := renderCitationRepairInstruction([]GateRepairHint{{
		ClaimIndex: 0, Reason: repairReasonEvidenceNotFound, EvidenceID: "missing-id",
		QuotedEvidence: []string{"quoted text"},
		Candidates:     []GateRepairCandidate{{EvidenceID: repairEvidenceB, Excerpt: "candidate line"}},
	}})
	if !containsAll(notFound, "reason evidence_not_found", "does not exist", "re-map evidence_ids", repairEvidenceB) {
		t.Fatalf("existence hint nemá re-map inštrukciu:\n%s", notFound)
	}
	entity := renderCitationRepairInstruction([]GateRepairHint{{
		ClaimIndex: 1, Reason: repairReasonEntityMismatch, EvidenceID: repairEvidenceA,
		EvidenceExcerpt: "cited excerpt", QuotedEvidence: []string{repairVerbatimQuote},
	}})
	if !containsAll(entity, "reason entity_mismatch", "entities are not present", "cited excerpt") {
		t.Fatalf("entity hint nemá entity inštrukciu:\n%s", entity)
	}
	legacy := renderCitationRepairInstruction([]GateRepairHint{{ClaimIndex: 2, Ratio: 0.85, EvidenceID: repairEvidenceA}})
	if !containsAll(legacy, "reason excerpt_mismatch") {
		t.Fatalf("legacy hint bez Reason nemá excerpt_mismatch label:\n%s", legacy)
	}
	// review finding S2c: repairReasonNumberMismatch je pinovaná na hodnotu
	// gate reasonu citation.ReasonNumberMismatch (D5: agentloop neimportuje
	// citation — pin je literál, rovnaký pattern ako label_mismatch).
	if repairReasonNumberMismatch != "number_mismatch" {
		t.Fatalf("repairReasonNumberMismatch=%q, čakám number_mismatch (zhoda s citation.ReasonNumberMismatch)", repairReasonNumberMismatch)
	}
	number := renderCitationRepairInstruction([]GateRepairHint{{
		ClaimIndex: 3, Reason: repairReasonNumberMismatch, EvidenceID: repairEvidenceA,
		Number: "4", EvidenceExcerpt: "ANOMALIES_FOUND findings=3", QuotedEvidence: []string{repairVerbatimQuote},
		Candidates: []GateRepairCandidate{{EvidenceID: repairEvidenceB, Excerpt: "findings=4 in window"}},
	}})
	if !containsAll(number, "reason number_mismatch", `"4"`, "NOT present in the cited evidence",
		"re-quote byte-verbatim", "re-map evidence_ids", "drop this claim",
		"ANOMALIES_FOUND findings=3", "findings=4 in window") {
		t.Fatalf("number_mismatch hint nemá číselnú inštrukciu:\n%s", number)
	}
}

// --- C (review finding): cross-evidence remap pod near-miss pásmom ---------

// repairCrossEvidenceQuote — C: quote, ktorý v citovanom dôkaze A NIE JE
// (ratio ~0), ale v dôkaze B je byte-verbatim — trieda 13c99bc7 (claims
// REJECTED na quote-selection, obsah reálny a citovateľný).
const repairCrossEvidenceQuote = "zabbix proxy replication lag grew overnight"

// crossEvidenceFinalReportResp — lead final_report s C quote (cited evidence A).
func crossEvidenceFinalReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+repairClaimText+`","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+repairCrossEvidenceQuote+`"]}]}}`, 50, 50)
}

// crossEvidenceRemapResp — repair odpoveď: TEN ISTÝ claim text AJ quote,
// zmenené IBA evidence_ids (cross-evidence re-map A → B).
func crossEvidenceRemapResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+repairClaimText+`","evidence_ids":["`+repairEvidenceB+`"],"quoted_evidence":["`+repairCrossEvidenceQuote+`"]}]}}`, 30, 30)
}

// TestCitationRepairCrossEvidenceRemapBelowBand — C (review finding #215, AK-4)
// excerpt_mismatch s ratiom POD near-miss pásmom (tu 0.18 — aj pod
// halucinačnou podlahou 0.3) a cross-hit kandidátom v INEJ evidencii dostane
// JEDEN repair turn; agent re-mapne evidence_ids A → B, re-gate PASSne a
// report sa uloží bez downgrade. Loop sám ratio nefiltruje — eligibility je
// vec cmd adaptéra (D5); tento test pinuje, že hint s kandidátom prejde
// whitelistom, auditom aj one-turn budgetom presne ako near-miss.
func TestCitationRepairCrossEvidenceRemapBelowBand(t *testing.T) {
	hint := GateRepairHint{
		ClaimIndex:      0,
		Ratio:           0.18, // < RepairHallucinationFloor(0.3) — C floor bypass
		EvidenceID:      repairEvidenceA,
		Reason:          "excerpt_mismatch",
		EvidenceExcerpt: "log line: " + repairVerbatimQuote,
		QuotedEvidence:  []string{repairCrossEvidenceQuote},
		Candidates: []GateRepairCandidate{{
			EvidenceID: repairEvidenceB,
			Excerpt:    "other log: " + repairCrossEvidenceQuote + " (service=zabbix)",
		}},
	}
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{hint}, mutate: gateDowngradeMutate},
			{passed: true},
		},
		[]LLMResponse{crossEvidenceFinalReportResp(), crossEvidenceRemapResp(), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (repair pass nie je chyba behu)", out.Err)
	}
	// (3) práve JEDEN repair turn: lead + repair + verifier; gate + re-gate.
	if gate.calls != 2 || llm.calls != 3 {
		t.Fatalf("gate calls=%d llm calls=%d, čakám 2/3 (jeden repair turn)", gate.calls, llm.calls)
	}
	if loop.claimRepairCounts[0] != 1 {
		t.Fatalf("claimRepairCounts[0]=%d, čakám 1 (maxCitationRepairsPerClaim)", loop.claimRepairCounts[0])
	}
	// (1) hint doručil kandidáta B aj reason excerpt_mismatch agentovi.
	repairReq := llm.reqs[1]
	if !hasContent(msgContents(repairReq), repairEvidenceB) {
		t.Fatal("repair inštrukcia neobsahuje cross-evidence kandidáta B")
	}
	if !hasContent(msgContents(repairReq), "reason excerpt_mismatch") {
		t.Fatal("repair inštrukcia nemá reason excerpt_mismatch (C nesmie zaviesť nový reason)")
	}
	// (2)+(5) re-gate PASS → report uložený s PASS claimom (bez downgrade).
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (re-gate PASS)", rep.RootCause.Status)
	}
	if len(rep.Claims) != 1 {
		t.Fatalf("claims=%d, čakám 1 (repaired claim zostáva claims[])", len(rep.Claims))
	}
	if rep.Claims[0].Text != repairClaimText {
		t.Fatalf("claim text=%q, čakám %q (obsah claimu mimo whitelistu)", rep.Claims[0].Text, repairClaimText)
	}
	if len(rep.Claims[0].EvidenceIDs) != 1 || rep.Claims[0].EvidenceIDs[0] != repairEvidenceB {
		t.Fatalf("evidence_ids=%v, čakám [%s] (cross-evidence re-map)", rep.Claims[0].EvidenceIDs, repairEvidenceB)
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám approved (verifier beží po re-gate PASS)", rep.VerifierVerdict)
	}
	// (4) audit: timeline nesie re-map A → B aj výsledok re-gate.
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1 (repair audit)", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "evidence_ids ["+repairEvidenceA+"] -> ["+repairEvidenceB+"]", "re-gate PASS") {
		t.Fatalf("timeline audit=%q, čakám re-map A→B + re-gate PASS", got)
	}
}

// --- review finding  S3: explicitný drop hinted claimu --------------------

// dropClaimOneText — zdravý claim 1 (nedostane hint, musí ostať nedotknutý).
const dropClaimOneText = "zabbix replication lag klesol na nulu"

// dropDraftTwoClaims — draft s hinted claimom 0 (near-miss repairable) a
// nedotknutým claimom 1.
func dropDraftTwoClaims() FinalReport {
	return FinalReport{Claims: []Claim{
		{Text: "claim zero", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0"}},
		{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
	}}
}

// applyClaimResponse — ModelResponse final_report s danými claimami (unit
// helper pre citationRepairApply; poradie = pozície draftu).
func applyClaimResponse(claims ...Claim) *ModelResponse {
	return &ModelResponse{Action: ActionFinalReport, FinalReport: &FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "rc"}, Claims: claims,
	}}
}

// claimTexts — texty claimov v poradí (asercie zvyšku po drope).
func claimTexts(claims []Claim) []string {
	out := make([]string, 0, len(claims))
	for _, c := range claims {
		out = append(out, c.Text)
	}
	return out
}

// claimFirstQuotes — prvý quoted_evidence každého claimu (asercie repairu).
func claimFirstQuotes(claims []Claim) []string {
	out := make([]string, 0, len(claims))
	for _, c := range claims {
		if len(c.QuotedEvidence) == 0 {
			out = append(out, "")
			continue
		}
		out = append(out, c.QuotedEvidence[0])
	}
	return out
}

// dropApplyCase — jeden riadok tabuľky TestCitationRepairApplyDrop.
type dropApplyCase struct {
	name       string
	draft      FinalReport
	response   []Claim
	hints      []GateRepairHint
	counts     map[int]int
	wantOK     bool
	wantSubstr []string // changes (ok) alebo reject reason (!ok)
	wantClaims []string
	wantQuotes []string
}

// TestCitationRepairApplyDrop — review finding (S3b/S3c): explicitný drop
// hinted claimu je poctivá oprava (nie „zmena počtu claimov"), ale nikdy ticho
// (audit claim_dropped: index + pôvodný text skrátene + reason) a nikdy
// prázdny claims[] (aspoň jeden claim ostáva). Drop mimo hintu = mimo rozsahu
// repairu; chýbajúci entry = pozičná integrita (missing ≠ drop).
func TestCitationRepairApplyDrop(t *testing.T) {
	numberHint := []GateRepairHint{{ClaimIndex: 0, Reason: repairReasonNumberMismatch}}
	mixDraft := FinalReport{Claims: []Claim{
		{Text: "claim zero", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0"}},
		{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
		{Text: "claim two", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q2"}},
	}}
	longDraft := FinalReport{Claims: []Claim{
		{Text: strings.Repeat("x", 200), EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0"}},
		{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
	}}

	tests := []dropApplyCase{
		{
			name:  "hinted claim dropped, remainder kept",
			draft: dropDraftTwoClaims(),
			response: []Claim{
				// drop entry: text/quote/evidence sa IGNORUJÚ (claim sa odstraňuje).
				{Drop: true, DropReason: "number not in cited evidence"},
				{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
			},
			hints:      numberHint,
			wantOK:     true,
			wantSubstr: []string{"claim_dropped: index=0", `text="claim zero"`, "reason=number not in cited evidence"},
			wantClaims: []string{"claim one"},
			wantQuotes: []string{"q1"},
		},
		{
			name:  "drop without reason audits hint failure reason",
			draft: dropDraftTwoClaims(),
			response: []Claim{
				{Drop: true},
				{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
			},
			hints:      numberHint,
			wantOK:     true,
			wantSubstr: []string{"reason=number_mismatch"},
			wantClaims: []string{"claim one"},
		},
		{
			name:  "drop without reason on legacy hint audits excerpt_mismatch",
			draft: dropDraftTwoClaims(),
			response: []Claim{
				{Drop: true},
				{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
			},
			hints:      []GateRepairHint{{ClaimIndex: 0}},
			wantOK:     true,
			wantSubstr: []string{"reason=excerpt_mismatch"},
			wantClaims: []string{"claim one"},
		},
		{
			name:  "audit keeps original text truncated",
			draft: longDraft,
			response: []Claim{
				{Drop: true, DropReason: "ungrounded"},
				{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
			},
			hints:      numberHint,
			wantOK:     true,
			wantSubstr: []string{"claim_dropped: index=0", "[excerpt truncated]"},
			wantClaims: []string{"claim one"},
		},
		{
			name:  "drop on non-hinted claim rejects",
			draft: dropDraftTwoClaims(),
			response: []Claim{
				{Text: "claim zero", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0"}},
				{Drop: true, DropReason: "out of scope"},
			},
			hints:      numberHint,
			wantSubstr: []string{"drop rejected", "repair scope"},
		},
		{
			name:  "all claims dropped rejects",
			draft: dropDraftTwoClaims(),
			response: []Claim{
				{Drop: true, DropReason: "a"},
				{Drop: true, DropReason: "b"},
			},
			hints:      []GateRepairHint{{ClaimIndex: 0}, {ClaimIndex: 1}},
			wantSubstr: []string{"dropped all claims", "cannot be PROVEN"},
		},
		{
			name:  "missing entry still rejects (positional integrity)",
			draft: dropDraftTwoClaims(),
			response: []Claim{
				{Text: "claim zero", EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"q0-fixed"}},
			},
			hints:      numberHint,
			wantSubstr: []string{"claim count changed (2 -> 1)"},
		},
		{
			name:  "drop plus repair mix applies both",
			draft: mixDraft,
			response: []Claim{
				{Drop: true, DropReason: "number not in cited evidence"},
				{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1-fixed"}},
				{Text: "claim two", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q2"}},
			},
			hints:      []GateRepairHint{{ClaimIndex: 0, Reason: repairReasonNumberMismatch}, {ClaimIndex: 1}},
			wantOK:     true,
			wantSubstr: []string{"claim_dropped: index=0", "claim[1]"},
			wantClaims: []string{"claim one", "claim two"},
			wantQuotes: []string{"q1-fixed", "q2"},
		},
		{
			name:  "cap spent skips drop",
			draft: dropDraftTwoClaims(),
			response: []Claim{
				{Drop: true, DropReason: "number not in cited evidence"},
				{Text: "claim one", EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{"q1"}},
			},
			hints:      numberHint,
			counts:     map[int]int{0: maxCitationRepairsPerClaim},
			wantSubstr: []string{"no quoted_evidence/evidence_ids change"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertDropApplyResult(t, tc)
		})
	}
}

// assertDropApplyResult — asercie jedného riadku TestCitationRepairApplyDrop:
// ok/cestu changes, reject nemení draft, zvyšné claimy + ich quote, substrings
// auditu/reject reasonu.
func assertDropApplyResult(t *testing.T, tc dropApplyCase) {
	t.Helper()
	rep, changes, ok, reason := citationRepairApply(tc.draft, applyClaimResponse(tc.response...), tc.hints, tc.counts, maxCitationRepairsPerClaim)
	if ok != tc.wantOK {
		t.Fatalf("ok=%v reason=%q, čakám ok=%v", ok, reason, tc.wantOK)
	}
	if !ok {
		if !reflect.DeepEqual(rep.Claims, tc.draft.Claims) {
			t.Fatalf("reject zmenil draft claims: %+v", rep.Claims)
		}
		assertContainsAll(t, reason, tc.wantSubstr)
		return
	}
	if got := claimTexts(rep.Claims); !reflect.DeepEqual(got, tc.wantClaims) {
		t.Fatalf("claims=%v, čakám %v (zvyšok draftu bez dropnutých)", got, tc.wantClaims)
	}
	if tc.wantQuotes != nil {
		if got := claimFirstQuotes(rep.Claims); !reflect.DeepEqual(got, tc.wantQuotes) {
			t.Fatalf("quoted_evidence=%v, čakám %v", got, tc.wantQuotes)
		}
	}
	assertContainsAll(t, strings.Join(changes, "; "), tc.wantSubstr)
}

// assertContainsAll — každý substring musí byť v surface (asercie auditu).
func assertContainsAll(t *testing.T, surface string, wants []string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(surface, want) {
			t.Errorf("povrch %q neobsahuje %q", surface, want)
		}
	}
}

// TestClaimDropJSONRoundTrip — review finding (S3e): {drop:true
// drop_reason:"x"} z repair odpovede sa naozaj naunmarshal-uje do nových polí
// Claim (bez nich by ho encoding/json ticho zahodil) a bez dropu sa pole
// neserializuje (omitempty — JSON tvar starších reportov bez zmeny).
func TestClaimDropJSONRoundTrip(t *testing.T) {
	var cl Claim
	if err := json.Unmarshal([]byte(`{"text":"t","evidence_ids":["e"],"drop":true,"drop_reason":"x"}`), &cl); err != nil {
		t.Fatalf("Unmarshal err=%v", err)
	}
	if !cl.Drop || cl.DropReason != "x" || cl.Text != "t" {
		t.Fatalf("claim=%+v, čakám Drop=true DropReason=x Text=t", cl)
	}
	out, err := json.Marshal(Claim{Text: "t", EvidenceIDs: []string{"e"}})
	if err != nil {
		t.Fatalf("Marshal err=%v", err)
	}
	if strings.Contains(string(out), "drop") {
		t.Fatalf("JSON=%s, čakám bez drop polí (omitempty)", out)
	}
}

// dropLeadResp — lead final_report s DVOMA claimami (claim 0 = near-miss para
// quote na evidencii A, claim 1 = zdravý claim na evidencii B).
func dropLeadResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`","`+repairEvidenceB+`"]},`+
		`"claims":[`+
		`{"text":"`+repairClaimText+`","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+repairParaQuote+`"]},`+
		`{"text":"`+dropClaimOneText+`","evidence_ids":["`+repairEvidenceB+`"],"quoted_evidence":["zabbix lag dropped to zero"]}`+
		`]}}`, 50, 50)
}

// dropRepairResp — repair odpoveď: claim 0 explicitne zahodený (drop entry s
// prázdnym textom — polia drop entry sa ignorujú), claim 1 nezmenený.
func dropRepairResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`","`+repairEvidenceB+`"]},`+
		`"claims":[`+
		`{"drop":true,"drop_reason":"span 5xx nie je v citovanom dokaze","text":"","evidence_ids":[],"quoted_evidence":[]},`+
		`{"text":"`+dropClaimOneText+`","evidence_ids":["`+repairEvidenceB+`"],"quoted_evidence":["zabbix lag dropped to zero"]}`+
		`]}}`, 30, 30)
}

// gateFailKeepAll — gate FAIL downgrade, ktorý claims[] NEodstraňuje (na rozdiel
// od gateDowngradeMutate): viacclaimový draft ostáva celistvý, takže re-gate
// musí dostať ZVYŠOK po drope.
func gateFailKeepAll(rep FinalReport) FinalReport {
	rep.RootCause.Status = StatusUnresolved
	rep.VerdictReason = `citation gate claim failed (claim_index=0, evidence_id=` + repairEvidenceA + `, reason=number_mismatch)`
	return rep
}

// TestCitationRepairDropRegateOnRemainder — review finding (S3b/S3e): drop
// hinted claimu v repair turn sa aplikuje, claim zmizne z draftu, re-gate beží
// na ZVYŠKU (gate dostane 1 claim), audit timeline nesie claim_dropped
// (index + pôvodný text + reason) aj výsledok re-gate, per-claim cap je
// spotrebovaný.
func TestCitationRepairDropRegateOnRemainder(t *testing.T) {
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{{ClaimIndex: 0, Reason: repairReasonNumberMismatch}}, mutate: gateFailKeepAll},
			{passed: true},
		},
		[]LLMResponse{dropLeadResp(), dropRepairResp(), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (drop v repair turnu nie je chyba behu)", out.Err)
	}
	if gate.calls != 2 || llm.calls != 3 {
		t.Fatalf("gate calls=%d llm calls=%d, čakám 2/3 (gate+re-gate, lead+repair+verifier)", gate.calls, llm.calls)
	}
	if len(gate.drafts) != 2 {
		t.Fatalf("gate drafts=%d, čakám 2", len(gate.drafts))
	}
	// Re-gate musí dostať zvyšok draftu (dropnutý claim odstránený).
	if got := claimTexts(gate.drafts[1].Claims); !reflect.DeepEqual(got, []string{dropClaimOneText}) {
		t.Fatalf("re-gate draft claims=%v, čakám [%q] (zvyšok po drope)", got, dropClaimOneText)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (re-gate PASS na zvyšku)", rep.RootCause.Status)
	}
	if got := claimTexts(rep.Claims); !reflect.DeepEqual(got, []string{dropClaimOneText}) {
		t.Fatalf("claims=%v, čakám [%q] (dropnutý claim odstránený)", got, dropClaimOneText)
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám approved (verifier beží po re-gate PASS)", rep.VerifierVerdict)
	}
	// „Nikdy ticho": audit nesie pôvodný text aj dôvod dropu.
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1 (repair audit)", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "claim_dropped: index=0",
		`text="`+repairClaimText+`"`, "reason=span 5xx nie je v citovanom dokaze", "re-gate PASS") {
		t.Fatalf("timeline audit=%q, čakám claim_dropped (index/text/reason) + re-gate PASS", got)
	}
	// Cap 1 repair/claim spotrebovaný aj dropom (žiadne drop → re-hint → drop).
	if loop.claimRepairCounts[0] != 1 {
		t.Fatalf("claimRepairCounts[0]=%d, čakám 1 (drop spotrebuje cap)", loop.claimRepairCounts[0])
	}
}

// TestCitationRepairDropSecondFailTerminal — review finding (S3e): drop +
// re-gate FAIL spotrebuje JEDINÝ repair pass (cap): druhý repair turn nebeží,
// verifier sa preskočí a report sa uloží s FAIL verdiktmi; drop ostáva
// v audite spolu s výsledkom re-gate.
func TestCitationRepairDropSecondFailTerminal(t *testing.T) {
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{{ClaimIndex: 0, Reason: repairReasonNumberMismatch}}, mutate: gateFailKeepAll},
			{passed: false, mutate: gateFailKeepAll},
		},
		[]LLMResponse{dropLeadResp(), dropRepairResp()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (druhý gate-fail nie je chyba behu)", out.Err)
	}
	if gate.calls != 2 {
		t.Fatalf("gate calls=%d, čakám 2 (gate + re-gate, žiadny tretí pokus)", gate.calls)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + JEDEN repair; druhý repair turn nebeží, verifier skip)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("RootCause.Status=%q, čakám UNRESOLVED (re-gate FAIL)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("VerifierVerdict=%q, čakám \"\" (verifier skip po re-gate FAIL)", rep.VerifierVerdict)
	}
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "claim_dropped: index=0", "re-gate FAIL") {
		t.Fatalf("timeline audit=%q, čakám claim_dropped + re-gate FAIL", got)
	}
	if loop.claimRepairCounts[0] != 1 {
		t.Fatalf("claimRepairCounts[0]=%d, čakám 1 (cap spotrebovaný, žiadny cyklus)", loop.claimRepairCounts[0])
	}
}

// --- AK-1 (review finding): number_mismatch repair turn v slučke ----------

// numberMismatchClaimText — claim text s číslom, ktoré citovaná evidencia A
// NEOBSAHUJE (gate krok 4 numerického groundingu číta claim text, H4).
const numberMismatchClaimText = "FAILURE count bol 4 v okne incidentu"

// numberMismatchParaQuote — quote, ktorý quoted krok gate na evidencii A prejde
// (číslo claimu s ním nesúvisí — numeric grounding je samostatný krok 4).
const numberMismatchParaQuote = "FAILURE rate rose sharply right after the rollout"

// numberMismatchVerbatimQuote — byte-verbatim výrez z evidencie B; obsahuje
// číslo 4, ktoré claim tvrdí (kandidát z hintu).
const numberMismatchVerbatimQuote = "FAILURE count 4 in window (service=litellm)"

// numberMismatchHint — hint pre claim 0 s reason number_mismatch: číslo "4"
// chýba v citovanej evidencii A, kandidát B ho obsahuje. Ratio je nad prahom —
// krok 4 beží až po quoted kroku, takže near-miss band sa tu neuplatňuje.
func numberMismatchHint() GateRepairHint {
	return GateRepairHint{
		ClaimIndex:      0,
		Reason:          repairReasonNumberMismatch,
		Ratio:           0.91,
		EvidenceID:      repairEvidenceA,
		Number:          "4",
		EvidenceExcerpt: "log line: FAILURE rate rose steeply right after the rollout completed (service=litellm)",
		QuotedEvidence:  []string{numberMismatchParaQuote},
		Candidates: []GateRepairCandidate{{
			EvidenceID: repairEvidenceB,
			Excerpt:    numberMismatchVerbatimQuote + " (window 18:20-18:40)",
		}},
	}
}

// numberMismatchLeadResp — lead final_report so SINGLE claimom, ktorého text
// tvrdí číslo 4 (prítomné iba v evidencii B, nie v citovanej A).
func numberMismatchLeadResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+numberMismatchClaimText+`","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+numberMismatchParaQuote+`"]}]}}`, 50, 50)
}

// numberMismatchRequoteRemapResp — repair odpoveď: TEN ISTÝ claim text, quote
// byte-verbatim z výrezu B a evidence_ids re-mapované A → B (jediná cesta, ako
// claim text s číslom prejde krok 4; samotné re-quote číslo nepodloží).
func numberMismatchRequoteRemapResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+numberMismatchClaimText+`","evidence_ids":["`+repairEvidenceB+`"],"quoted_evidence":["`+numberMismatchVerbatimQuote+`"]}]}}`, 30, 30)
}

// TestCitationRepairNumberMismatchRequotePassesGate — AK-1 (review finding)
// number_mismatch verdict (gate krok 4: číslo claim textu nie je v citovanej
// evidencii) nesie hint → slučka ponúkne JEDEN repair turn, model re-quotuje
// byte-verbatim z kandidáta, ktorý číslo obsahuje, a re-mapne evidence_ids →
// whitelist (quote + evidence_ids) aplikuje, re-gate PASSNE, verifier beží;
// claim text ostáva nedotknutý a capy (1 pass/report, 1 repair/claim) sedia.
// Loop sám eligibility nehodnotí (D5 — rozhoduje cmd adaptér); aritmetika
// reálneho gate kroku 4 je pinovaná v package citation, tu sa pinuje plumbing.
func TestCitationRepairNumberMismatchRequotePassesGate(t *testing.T) {
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{numberMismatchHint()}, mutate: gateFailKeepAll},
			{passed: true},
		},
		[]LLMResponse{numberMismatchLeadResp(), numberMismatchRequoteRemapResp(), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (number_mismatch repair nie je chyba behu)", out.Err)
	}
	if gate.calls != 2 {
		t.Fatalf("gate calls=%d, čakám 2 (gate + re-gate)", gate.calls)
	}
	if llm.calls != 3 {
		t.Fatalf("LLM calls=%d, čakám 3 (lead + repair turn + verifier)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	rep := sink.reports[0]
	// Re-gate pass → report je PROVEN s reparovaným claimom (bez downgrade).
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (re-gate PASS)", rep.RootCause.Status)
	}
	if len(rep.Claims) != 1 {
		t.Fatalf("claims=%d, čakám 1 (repaired claim zostáva claims[])", len(rep.Claims))
	}
	// Claim text je mimo whitelistu — číslo v ňom sa neprepisuje.
	if rep.Claims[0].Text != numberMismatchClaimText {
		t.Fatalf("claim text=%q, čakám pôvodný %q", rep.Claims[0].Text, numberMismatchClaimText)
	}
	// Re-quote byte-verbatim + re-map na kandidáta, ktorý číslo obsahuje.
	if len(rep.Claims[0].QuotedEvidence) != 1 || rep.Claims[0].QuotedEvidence[0] != numberMismatchVerbatimQuote {
		t.Fatalf("quoted_evidence=%v, čakám [%s]", rep.Claims[0].QuotedEvidence, numberMismatchVerbatimQuote)
	}
	if len(rep.Claims[0].EvidenceIDs) != 1 || rep.Claims[0].EvidenceIDs[0] != repairEvidenceB {
		t.Fatalf("evidence_ids=%v, čakám [%s] (kandidát s číslom)", rep.Claims[0].EvidenceIDs, repairEvidenceB)
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám %q (verifier beží po re-gate PASS)", rep.VerifierVerdict, verifierVerdictApproved)
	}
	// Audit: repair záznam s claim indexom + výsledkom re-gate.
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1 (repair audit)", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "citation repair", "claim[0]", "re-gate PASS") {
		t.Fatalf("timeline audit=%q, čakám repair popis + claim[0] + re-gate PASS", got)
	}
	// Hint doručený agentovi: reason number_mismatch, chýbajúce číslo aj kandidát.
	repairReq := llm.reqs[1]
	if !hasContent(msgContents(repairReq), "CITATION GATE REPAIR") {
		t.Fatal("repair turn request neobsahuje repair inštrukciu")
	}
	if !hasContent(msgContents(repairReq), "reason number_mismatch") {
		t.Fatal("repair inštrukcia nemá reason number_mismatch")
	}
	if !hasContent(msgContents(repairReq), `("4")`) {
		t.Fatal("repair inštrukcia nepomenúva chýbajúce číslo claimu")
	}
	if !hasContent(msgContents(repairReq), repairEvidenceB) {
		t.Fatal("repair inštrukcia neobsahuje kandidáta s číslom")
	}
	// Capy: per-claim repair spotrebovaný a pass/report je vyčerpaný.
	if loop.claimRepairCounts[0] != 1 {
		t.Fatalf("claimRepairCounts[0]=%d, čakám 1 (cap 1 repair/claim)", loop.claimRepairCounts[0])
	}
	if !loop.citationRepairUsed {
		t.Fatal("citationRepairUsed=false, čakám true (cap 1 repair pass/report)")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
