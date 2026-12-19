// review finding (S4) — report-level statement grounding repair v slučke
// D13 demotion (PROVEN→UNRESOLVED, statement_not_grounded) je mutácia reportu,
// nie claim FAIL — bez repair šance by sa PROVEN záver stratil aj vtedy, keď
// dôkaz existuje a nesedí iba formulácia statementu. Gate port preto nesie
// statement hint (GateRepairStatementHint), loop dá modelu JEDEN statement
// repair turn (budget ODDELENÝ od claim repairu) a re-gate je jediný arbiter:
// podložený statement → žiadna demotion; stále nepodložený → demotion ako dnes.
// Statement-only turn nesmie meniť claimy (whitelist). Čisto in-memory:
// fakeStatementGate (ReportStatementRepairGate) + fakeLLM + fakeSink.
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

// statement repair fixtures — statement s nepodloženým tokenom (93.7% v dôkaze
// nie je) a jeho podložená verzia (tokeny sú len entity z dôkazu).
const (
	stmtRepairUngrounded = "MinIO aborted 93.7% of reads"
	stmtRepairGrounded   = "MinIO aborted reads with connection reset by peer"
	stmtRepairClaimText  = "connection reset by peer observed"
	stmtRepairQuote      = "connection reset by peer"
	stmtRepairNewQuote   = "write: connection reset by peer"
)

// statementRepairHintFixture — hint z D13 demotionu (token material presne ako
// Grounding.Ungrounded + text draftu).
func statementRepairHintFixture() *GateRepairStatementHint {
	return &GateRepairStatementHint{Statement: stmtRepairUngrounded, Tokens: []string{"93.7%"}}
}

// statementRepairLeadResp — lead final_report PROVEN s jedným claimom a
// statementom, ktorý D13 demuje.
func statementRepairLeadResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"`+stmtRepairUngrounded+`","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+stmtRepairClaimText+`","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+stmtRepairQuote+`"]}]}}`, 50, 50)
}

// statementRepairRespJSON — repair odpoveď: claim BYTE-IDENTICKÝ, zmenený iba
// root_cause.statement.
func statementRepairRespJSON(statement string) string {
	return `{"action":"final_report","final_report":{` +
		`"root_cause":{"status":"PROVEN","statement":"` + statement + `","confidence":0.9,"evidence_ids":["` + repairEvidenceA + `"]},` +
		`"claims":[{"text":"` + stmtRepairClaimText + `","evidence_ids":["` + repairEvidenceA + `"],"quoted_evidence":["` + stmtRepairQuote + `"]}]}}`
}

// statementRepairResp — validný statement repair (prepis na podloženú verziu).
func statementRepairResp() LLMResponse {
	return resp(statementRepairRespJSON(stmtRepairGrounded), 30, 30)
}

// statementAndClaimRepairResp — kombinovaný turn: claim re-quote + statement
// prepis v JEDNEJ odpovedi.
func statementAndClaimRepairResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"`+stmtRepairGrounded+`","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+stmtRepairClaimText+`","evidence_ids":["`+repairEvidenceA+`"],"quoted_evidence":["`+stmtRepairNewQuote+`"]}]}}`, 30, 30)
}

// statementClaimMutationResp — statement prepísaný, ale claim zmenil
// evidence_ids (statement-only turn musí celý repair rejectnúť).
func statementClaimMutationResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"`+stmtRepairGrounded+`","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":"`+stmtRepairClaimText+`","evidence_ids":["`+repairEvidenceB+`"],"quoted_evidence":["`+stmtRepairQuote+`"]}]}}`, 30, 30)
}

// statementDemoteMutate — zrkadlí reálny adaptér pri D13 demotion: PROVEN →
// UNRESOLVED + elimination_reason + verdict_reason segment; claims ostávajú
// (grounding ich nemení) a gate passed ostáva true (demotion nie je claim FAIL).
func statementDemoteMutate(rep FinalReport) FinalReport {
	rep.RootCause.Status = StatusUnresolved
	rep.RootCause.EliminationReason = repairReasonStatementNotGrounded
	rep.VerdictReason = "PROVEN conclusion downgraded to UNRESOLVED: statement not grounded (reason=statement_not_grounded, tokens=[93.7%])"
	return rep
}

// statementDemoteAndClaimFailMutate — gate FAIL claimu AJ D13 demotion
// (oba repair hinty v jednom turne).
func statementDemoteAndClaimFailMutate(rep FinalReport) FinalReport {
	rep = gateDowngradeMutate(rep)
	rep.RootCause.EliminationReason = repairReasonStatementNotGrounded
	return rep
}

// statementGateResult — skriptovaný výstup jedného gate volania.
type statementGateResult struct {
	passed bool
	hints  []GateRepairHint
	stmt   *GateRepairStatementHint
	mutate func(FinalReport) FinalReport
}

// fakeStatementGate — implementuje ReportStatementRepairGate AJ ReportRepairGate
// (rovnaké skripty): bázový Gate (re-gate cesta) a GateWithRepair statement
// hint zahadzujú, GateWithStatementRepair ho vracia.
type fakeStatementGate struct {
	results []statementGateResult
	calls   int
	drafts  []FinalReport
}

func (g *fakeStatementGate) Gate(ctx context.Context, investigationID string, report FinalReport) (FinalReport, bool) {
	gated, passed, _, _ := g.gate(report)
	return gated, passed
}

func (g *fakeStatementGate) GateWithRepair(ctx context.Context, investigationID string, report FinalReport) (FinalReport, bool, []GateRepairHint) {
	gated, passed, hints, _ := g.gate(report)
	return gated, passed, hints
}

func (g *fakeStatementGate) GateWithStatementRepair(_ context.Context, _ string, report FinalReport) (FinalReport, bool, []GateRepairHint, *GateRepairStatementHint) {
	return g.gate(report)
}

// gate — spoločná skriptovaná cesta: mutate sa aplikuje VŽDY (statement
// demotion je report-level mutácia aj pri passed=true).
func (g *fakeStatementGate) gate(report FinalReport) (FinalReport, bool, []GateRepairHint, *GateRepairStatementHint) {
	res := g.results[min(g.calls, len(g.results)-1)]
	g.calls++
	g.drafts = append(g.drafts, report)
	if res.mutate != nil {
		report = res.mutate(report)
	}
	report.CitationGateDone = true
	return report, res.passed, res.hints, res.stmt
}

// statementRepairLoopFixture — loop s fakeStatementGate (statement-aware port).
func statementRepairLoopFixture(results []statementGateResult, responses []LLMResponse) (*AgentLoop, *fakeLLM, *fakeSink, *fakeStatementGate) {
	llm := &fakeLLM{responses: responses}
	sink := &fakeSink{}
	gate := &fakeStatementGate{results: results}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		ReportGate:      gate,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})
	return loop, llm, sink, gate
}

// TestStatementRepairRewordedRegatePasses — happy path: D13 demotion (gate
// passed=true) → statement hint → JEDEN repair turn → re-gate dostane nový
// statement → PASS → report ostáva PROVEN, claimy nedotknuté, audit
// statement_repaired (old/new/tokens) v History.Timeline.
func TestStatementRepairRewordedRegatePasses(t *testing.T) {
	loop, llm, sink, gate := statementRepairLoopFixture(
		[]statementGateResult{
			{passed: true, stmt: statementRepairHintFixture(), mutate: statementDemoteMutate},
			{passed: true}, // re-gate: nový statement je podložený → žiadna demotion
		},
		[]LLMResponse{statementRepairLeadResp(), statementRepairResp(), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (statement repair nie je chyba behu)", out.Err)
	}
	if gate.calls != 2 {
		t.Fatalf("gate calls=%d, čakám 2 (gate + re-gate nového statementu)", gate.calls)
	}
	if llm.calls != 3 {
		t.Fatalf("LLM calls=%d, čakám 3 (lead + statement repair + verifier)", llm.calls)
	}
	if got := gate.drafts[1].RootCause.Statement; got != stmtRepairGrounded {
		t.Fatalf("re-gate draft statement=%q, čakám %q (re-gate je arbiter nového statementu)", got, stmtRepairGrounded)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (re-gate pass → žiadna demotion)", rep.RootCause.Status)
	}
	if rep.RootCause.Statement != stmtRepairGrounded {
		t.Fatalf("statement=%q, čakám %q", rep.RootCause.Statement, stmtRepairGrounded)
	}
	if rep.RootCause.EliminationReason != "" {
		t.Fatalf("elimination_reason=%q, čakám prázdny (žiadna demotion)", rep.RootCause.EliminationReason)
	}
	assertStatementRepairClaimsUntouched(t, rep)
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1 (JEDEN statement repair audit)", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "statement_repaired", "93.7%", "re-gate PASS") {
		t.Fatalf("timeline audit=%q, čakám statement_repaired + tokens + re-gate PASS", got)
	}
	assertStatementRepairInstruction(t, llm.reqs[1], stmtRepairUngrounded)
	if !loop.statementRepairUsed {
		t.Fatal("statementRepairUsed=false, čakám spotrebovaný statement budget")
	}
	if loop.citationRepairUsed {
		t.Fatal("citationRepairUsed=true, čakám claim budget NEDOTKNUTÝ statement turnom")
	}
}

// assertStatementRepairClaimsUntouched — claimy musia ostať byte-identické
// (statement repair mení iba root_cause.statement).
func assertStatementRepairClaimsUntouched(t *testing.T, rep FinalReport) {
	t.Helper()
	if len(rep.Claims) != 1 {
		t.Fatalf("claims=%d, čakám 1 (statement repair claimy nemení)", len(rep.Claims))
	}
	cl := rep.Claims[0]
	if cl.Text != stmtRepairClaimText || cl.EvidenceIDs[0] != repairEvidenceA || cl.QuotedEvidence[0] != stmtRepairQuote {
		t.Fatalf("claim=%+v, čakám pôvodný (statement-only turn)", cl)
	}
}

// assertStatementRepairInstruction — repair request nesie statement blok
// s tokenmi aj aktuálnym statementom (model má konkrétny materiál).
func assertStatementRepairInstruction(t *testing.T, req LLMRequest, statement string) {
	t.Helper()
	content := strings.Join(msgContents(req), "\n")
	if !strings.Contains(content, "STATEMENT GROUNDING REPAIR") {
		t.Fatal("repair request neobsahuje statement grounding inštrukciu")
	}
	if !strings.Contains(content, "93.7%") {
		t.Fatal("statement inštrukcia neobsahuje nepodložený token")
	}
	if !strings.Contains(content, statement) {
		t.Fatalf("statement inštrukcia neobsahuje aktuálny statement %q", statement)
	}
}

// TestStatementRepairCoexistsWithClaimHint — claim FAIL + D13 demotion v
// jednom gate volaní: oba hinty idú do JEDNOHO repair turnu (claim re-quote aj
// statement prepis) a re-gate rozhodne.
func TestStatementRepairCoexistsWithClaimHint(t *testing.T) {
	loop, llm, sink, _ := statementRepairLoopFixture(
		[]statementGateResult{
			{
				passed: false,
				hints:  []GateRepairHint{nearMissHint()},
				stmt:   statementRepairHintFixture(),
				mutate: statementDemoteAndClaimFailMutate,
			},
			{passed: true},
		},
		[]LLMResponse{statementRepairLeadResp(), statementAndClaimRepairResp(), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 3 {
		t.Fatalf("LLM calls=%d, čakám 3 (lead + JEDEN kombinovaný repair + verifier)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven || rep.RootCause.Statement != stmtRepairGrounded {
		t.Fatalf("report=%+v, čakám PROVEN s prepísaným statementom", rep.RootCause)
	}
	if rep.Claims[0].QuotedEvidence[0] != stmtRepairNewQuote {
		t.Fatalf("quoted_evidence=%v, čakám re-quote z claim hintu", rep.Claims[0].QuotedEvidence)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "claim[0]", "statement_repaired") {
		t.Fatalf("timeline audit=%q, čakám claim aj statement zmenu v JEDNOM riadku", got)
	}
	if loop.claimRepairCounts[0] != 1 || !loop.statementRepairUsed {
		t.Fatalf("claimRepairCounts[0]=%d statementRepairUsed=%v, čakám 1/true", loop.claimRepairCounts[0], loop.statementRepairUsed)
	}
}

// TestStatementRepairStillUngroundedDemotes — re-gate nového statementu znova
// demuje: demotion ostáva presne ako dnes (status + elimination_reason +
// verdict_reason), audit pomenuje, že statement ostal nepodložený, a žiadny
// tretí pokus nebeží (cap 1/report).
func TestStatementRepairStillUngroundedDemotes(t *testing.T) {
	loop, llm, sink, gate := statementRepairLoopFixture(
		[]statementGateResult{
			{passed: true, stmt: statementRepairHintFixture(), mutate: statementDemoteMutate},
			{passed: true, mutate: statementDemoteMutate}, // stále nepodložené
		},
		[]LLMResponse{statementRepairLeadResp(), statementRepairResp(), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if gate.calls != 2 {
		t.Fatalf("gate calls=%d, čakám 2 (gate + re-gate, žiadny tretí)", gate.calls)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + JEDEN statement repair; verifier skip — report je UNRESOLVED)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("RootCause.Status=%q, čakám UNRESOLVED (druhý grounding fail = terminál)", rep.RootCause.Status)
	}
	if rep.RootCause.EliminationReason != repairReasonStatementNotGrounded {
		t.Fatalf("elimination_reason=%q, čakám %q", rep.RootCause.EliminationReason, repairReasonStatementNotGrounded)
	}
	if !strings.Contains(rep.VerdictReason, "statement not grounded") {
		t.Fatalf("verdict_reason=%q, čakám demotion segment", rep.VerdictReason)
	}
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "statement_repaired", "statement still not grounded; demotion kept") {
		t.Fatalf("timeline audit=%q, čakám statement_repaired + demotion kept", got)
	}
}

// TestStatementRepairRejectsClaimMutation — statement-only turn: claim mutácia
// v odpovedi rejectuje CELÝ repair (žiadny re-gate, žiadna tichá aplikácia),
// report sa uloží s pôvodnou demotion + auditom rejectu; statement budget je
// spotrebovaný (anti-loop).
func TestStatementRepairRejectsClaimMutation(t *testing.T) {
	loop, llm, sink, gate := statementRepairLoopFixture(
		[]statementGateResult{
			{passed: true, stmt: statementRepairHintFixture(), mutate: statementDemoteMutate},
		},
		[]LLMResponse{statementRepairLeadResp(), statementClaimMutationResp(), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if gate.calls != 1 {
		t.Fatalf("gate calls=%d, čakám 1 (reject → žiadny re-gate)", gate.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusUnresolved || rep.RootCause.Statement != stmtRepairUngrounded {
		t.Fatalf("report=%+v, čakám pôvodný demovaný draft", rep.RootCause)
	}
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d záznamov, čakám 1 (reject audit)", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "citation repair rejected", "a statement repair may change ONLY root_cause.statement") {
		t.Fatalf("timeline audit=%q, čakám reject dôvod claim mutácie", got)
	}
	if !loop.statementRepairUsed {
		t.Fatal("statementRepairUsed=false, čakám spotrebovaný budget aj pri rejecte")
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + rejectnutý repair; verifier skip — report je UNRESOLVED)", llm.calls)
	}
}

// TestStatementRepairSeparateBudgets — budgety sú oddelené: claim budget
// neblokuje statement turn a naopak; každý turn míňa len svoj budget
// (unit úroveň — riadenie budgetu žije v runCitationRepairPass).
func TestStatementRepairSeparateBudgets(t *testing.T) {
	stmtHint := statementRepairHintFixture()
	cases := []struct {
		name       string
		gatePassed bool
		hints      []GateRepairHint
		stmt       *GateRepairStatementHint
		claimUsed  bool
		stmtUsed   bool
		wantTurn   bool
		wantClaims bool
	}{
		{
			name: "claim budget spent does not block statement repair", gatePassed: true,
			stmt: stmtHint, claimUsed: true, wantTurn: true,
		},
		{
			name: "statement budget spent does not block claim repair", gatePassed: false,
			hints: []GateRepairHint{nearMissHint()}, stmt: stmtHint, stmtUsed: true, wantTurn: true, wantClaims: true,
		},
		{
			name: "both budgets spent blocks the turn", gatePassed: false,
			hints: []GateRepairHint{nearMissHint()}, stmt: stmtHint, claimUsed: true, stmtUsed: true, wantTurn: false,
		},
		{
			name: "claim pass does not consume statement budget", gatePassed: false,
			hints: []GateRepairHint{nearMissHint()}, wantTurn: true, wantClaims: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loop, llm, _, _ := statementRepairLoopFixture(
				[]statementGateResult{{passed: false, hints: tc.hints, stmt: tc.stmt, mutate: gateDowngradeMutate}},
				[]LLMResponse{statementRepairResp()},
			)
			loop.citationRepairUsed = tc.claimUsed
			loop.statementRepairUsed = tc.stmtUsed
			guard := investigate.NewBudgetGuard(loop.limits, loop.now)
			guard.Begin(time.Now())
			msgs := &[]message{}
			draft := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: stmtRepairUngrounded}, Claims: []Claim{
				{Text: stmtRepairClaimText, EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{stmtRepairQuote}},
			}}
			gated := gateDowngradeMutate(draft)

			_, _ = loop.runCitationRepairPass(context.Background(), citationRepairVars{
				in: baseInput(), guard: guard, msgs: msgs, draft: draft, gated: gated,
				hints: tc.hints, statementHint: tc.stmt,
			}, tc.gatePassed)
			turnRan := len(llm.reqs) > 0
			if turnRan != tc.wantTurn {
				t.Fatalf("repair turn ran=%v, čakám %v (budgety oddelené)", turnRan, tc.wantTurn)
			}
			if tc.wantTurn && tc.stmt != nil && !tc.stmtUsed && !loop.statementRepairUsed {
				t.Fatal("statementRepairUsed=false, čakám spotrebovaný statement budget")
			}
			if tc.stmt == nil && loop.statementRepairUsed {
				t.Fatal("statementRepairUsed=true, čakám claim turn NESpotrebúva statement budget")
			}
			if tc.wantClaims && !loop.citationRepairUsed {
				t.Fatal("citationRepairUsed=false, čakám spotrebovaný claim budget")
			}
		})
	}
}

// TestStatementRepairSecondDemotionTerminal — cap 1 statement turn/report:
// po statement repaire a druhom grounding faile sa tretí turn NEkoná, hoci by
// gate hint znovu ponúkol (budget je spotrebovaný).
func TestStatementRepairSecondDemotionTerminal(t *testing.T) {
	loop, llm, _, _ := statementRepairLoopFixture(
		[]statementGateResult{
			{passed: true, stmt: statementRepairHintFixture(), mutate: statementDemoteMutate},
			{passed: true, stmt: statementRepairHintFixture(), mutate: statementDemoteMutate},
			{passed: true, stmt: statementRepairHintFixture()},
		},
		[]LLMResponse{statementRepairLeadResp(), statementRepairResp(), verifierApproved()},
	)
	loop.statementRepairUsed = true // budget už bol v minulosti spotrebovaný
	guard := investigate.NewBudgetGuard(loop.limits, loop.now)
	guard.Begin(time.Now())
	msgs := &[]message{}
	draft := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: stmtRepairUngrounded}, Claims: []Claim{
		{Text: stmtRepairClaimText, EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{stmtRepairQuote}},
	}}
	gated := statementDemoteMutate(draft)

	res, passed := loop.runCitationRepairPass(context.Background(), citationRepairVars{
		in: baseInput(), guard: guard, msgs: msgs, draft: draft, gated: gated, statementHint: statementRepairHintFixture(),
	}, true)
	if len(llm.reqs) != 0 {
		t.Fatalf("repair turn requests=%d, čakám 0 (cap spotrebovaný → terminál)", len(llm.reqs))
	}
	if !passed {
		t.Fatal("passed=false, čakám true (gatePassed sa pri statement-only ceste nemení)")
	}
	if !reflect.DeepEqual(res, gated) {
		t.Fatalf("report zmenený pri spotrebovanom budgete: %+v vs %+v", res, gated)
	}
}

// TestStatementRepairReasonConstPin — D5 pin: agentloop neimportuje citation,
// preto sa menovka report-level reasonu pinuje na literál (zhoda s
// citation.ReasonStatementNotGrounded).
func TestStatementRepairReasonConstPin(t *testing.T) {
	if repairReasonStatementNotGrounded != "statement_not_grounded" {
		t.Fatalf("repairReasonStatementNotGrounded=%q, čakám statement_not_grounded (zhoda s citation.ReasonStatementNotGrounded)", repairReasonStatementNotGrounded)
	}
	if got := (GateRepairStatementHint{Tokens: []string{"24%", "77%"}}).Detail(); got != "24%, 77%" {
		t.Fatalf("Detail()=%q, čakám formát demotion message (join \", \")", got)
	}
}

// TestStatementRepairApplyWhitelist — pure whitelist statement-only turnu:
// mení sa IBA root_cause.statement; claimy musia byť byte-identické, prázdny
// alebo nezmenený statement = reject, bez zmeny = reject.
func TestStatementRepairApplyWhitelist(t *testing.T) {
	draft := FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: stmtRepairUngrounded, EvidenceIDs: []string{repairEvidenceA}},
		Claims:    []Claim{{Text: stmtRepairClaimText, EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{stmtRepairQuote}}},
	}
	hint := statementRepairHintFixture()
	response := func(statement string, claims ...Claim) *ModelResponse {
		if len(claims) == 0 {
			claims = draft.Claims
		}
		return &ModelResponse{Action: ActionFinalReport, FinalReport: &FinalReport{
			RootCause: RootCause{Status: StatusProven, Statement: statement},
			Claims:    claims,
		}}
	}

	cases := []struct {
		name       string
		parsed     *ModelResponse
		wantOK     bool
		wantSubstr []string
	}{
		{
			name:       "statement change applies with identical claims",
			parsed:     response(stmtRepairGrounded),
			wantOK:     true,
			wantSubstr: []string{"statement_repaired", "old=", "new=", "93.7%"},
		},
		{
			name:       "claim evidence mutation rejects",
			parsed:     response(stmtRepairGrounded, Claim{Text: stmtRepairClaimText, EvidenceIDs: []string{repairEvidenceB}, QuotedEvidence: []string{stmtRepairQuote}}),
			wantOK:     false,
			wantSubstr: []string{"a statement repair may change ONLY root_cause.statement"},
		},
		{
			name:       "claim quote mutation rejects",
			parsed:     response(stmtRepairGrounded, Claim{Text: stmtRepairClaimText, EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{"invented"}}),
			wantOK:     false,
			wantSubstr: []string{"a statement repair may change ONLY root_cause.statement"},
		},
		{
			name:       "empty statement rejects",
			parsed:     response(""),
			wantOK:     false,
			wantSubstr: []string{"empty root_cause.statement"},
		},
		{
			name:       "unchanged statement rejects",
			parsed:     response(stmtRepairUngrounded),
			wantOK:     false,
			wantSubstr: []string{"did not change root_cause.statement"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep, changes, ok, reason := citationRepairApplyTurn(draft, tc.parsed, nil, hint, map[int]int{}, maxCitationRepairsPerClaim)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v reason=%q, čakám ok=%v", ok, reason, tc.wantOK)
			}
			surface := reason
			if ok {
				surface = strings.Join(changes, "; ")
			}
			assertContainsAll(t, surface, tc.wantSubstr)
			if !ok && !reflect.DeepEqual(rep, draft) {
				t.Fatalf("reject zmenil draft: %+v", rep.RootCause)
			}
			if ok {
				if rep.RootCause.Statement != stmtRepairGrounded {
					t.Fatalf("statement=%q, čakám prepis", rep.RootCause.Statement)
				}
				if !reflect.DeepEqual(rep.Claims, draft.Claims) {
					t.Fatalf("claims=%+v, čakám byte-identické", rep.Claims)
				}
			}
		})
	}
}

// TestStatementRepairAuditJSON — statement-only audit je jeden riadok s old/
// new skrátenými na ~120 znakov + tokenmi („nikdy ticho", S3 konvencia).
func TestStatementRepairAuditJSON(t *testing.T) {
	long := strings.Repeat("x", 200)
	got := describeStatementRepair(long, stmtRepairGrounded, []string{"24%", "77%"})
	if !strings.Contains(got, "statement_repaired") || !strings.Contains(got, "tokens=[24%, 77%]") {
		t.Fatalf("audit=%q, čakám statement_repaired + tokens", got)
	}
	if !strings.Contains(got, "[excerpt truncated]") {
		t.Fatalf("audit=%q, čakám skrátenie starého textu (~120)", got)
	}
}

// TestStatementRepairClaimsUnchangedJSONRoundTrip — Claim polia, ktoré
// statement-only whitelist porovnáva, prežijú JSON round-trip (model ich
// vracia v odpovedi; bez nich by sa zhoda nedala overiť).
func TestStatementRepairClaimsUnchangedJSONRoundTrip(t *testing.T) {
	cl := Claim{Text: "t", EvidenceIDs: []string{"e"}, QuotedEvidence: []string{"q"}, DerivedFrom: []string{"d"}}
	out, err := json.Marshal(cl)
	if err != nil {
		t.Fatalf("Marshal err=%v", err)
	}
	var back Claim
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("Unmarshal err=%v", err)
	}
	if !claimUnchanged(cl, back) {
		t.Fatalf("round-trip claim=%+v, čakám zhodu s pôvodným %+v", back, cl)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
