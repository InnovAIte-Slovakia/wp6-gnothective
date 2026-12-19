// AK-3 (P-3) — label_mismatch repair-turn v slučke: claim používa
// v PRESNOM selektore `{label="value"}` hodnotu, ktorá nie je vo výsledku
// loki_label_values. Po gate FAIL dostane lead JEDEN repair turn s návodom na
// presnú substitúciu selektora (single-source hodnoty z hintu); terminálny
// FAIL sa nedeje, ak agent prepíše selektor na existujúcu hodnotu. Whitelist
// ostáva štrukturálny: iná zmena claim textu je reject.
package agentloop

import (
	"context"
	"strconv"
	"testing"
)

const (
	// lmTestWrongSelector — hodnota, ktorá v loki_label_values nie je.
	lmTestWrongSelector = `{app="demo-pp-input-schema"}`
	// lmTestGoodSelector — hodnota, ktorá v loki_label_values je.
	lmTestGoodSelector = `{app="sidekiq"}`
	// lmTestClaimText — claim so zlým selektorom (tvar ako fixture 70f5bcb8).
	lmTestClaimText = `0 entries for {app="demo-pp-input-schema"} in the window`
	// lmTestRewrittenText — povolená substitúcia selektora.
	lmTestRewrittenText = `0 entries for {app="sidekiq"} in the window`
	// lmTestQuote — verbatim citát (nemení sa v repair turne).
	lmTestQuote = "0 entries for"
)

// lmTestHint — label_mismatch hint: výrez loki_label_values + deterministický
// prepis selektora (náhrady iba existujúce hodnoty).
func lmTestHint() GateRepairHint {
	return GateRepairHint{
		ClaimIndex:      0,
		Ratio:           0.55,
		EvidenceID:      repairEvidenceA,
		Reason:          repairReasonLabelMismatch,
		EvidenceExcerpt: "event-exporter\ngitaly\nsidekiq\nwebservice",
		QuotedEvidence:  []string{lmTestQuote},
		LabelRewrite: &GateRepairLabelRewrite{
			Selector:     lmTestWrongSelector,
			Replacements: []string{`{app="gitaly"}`, lmTestGoodSelector},
		},
	}
}

// lmReportResp — final_report s jedným claimom (text sa mení per repair).
func lmReportResp(text string) LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"label probe","confidence":0.9,"evidence_ids":["`+repairEvidenceA+`"]},`+
		`"claims":[{"text":`+strconv.Quote(text)+`,"evidence_ids":["`+repairEvidenceA+`"],`+
		`"quoted_evidence":[`+strconv.Quote(lmTestQuote)+`]}]}}`, 50, 50)
}

// TestAK3b_LabelMismatchOneRepairTurn — AK-3: label_mismatch hint → JEDEN
// repair turn (agent prepíše selektor na existujúcu hodnotu) → re-gate PASS →
// verifier beží; report sa uloží ako PROVEN (nie terminálny FAIL).
func TestAK3b_LabelMismatchOneRepairTurn(t *testing.T) {
	loop, llm, sink, gate := repairLoopFixture(
		[]scriptedGateResult{
			{passed: false, hints: []GateRepairHint{lmTestHint()}, mutate: gateDowngradeMutate},
			{passed: true},
		},
		[]LLMResponse{lmReportResp(lmTestClaimText), lmReportResp(lmTestRewrittenText), verifierApproved()},
	)

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (repair turn nie je chyba behu)", out.Err)
	}
	if gate.calls != 2 {
		t.Fatalf("gate calls=%d, čakám 2 (gate + re-gate)", gate.calls)
	}
	if llm.calls != 3 {
		t.Fatalf("LLM calls=%d, čakám 3 (lead + JEDEN repair turn + verifier)", llm.calls)
	}
	repairReq := llm.reqs[1]
	conts := msgContents(repairReq)
	if !hasContent(conts, "CITATION GATE REPAIR") {
		t.Fatal("repair turn request neobsahuje repair inštrukciu")
	}
	if !hasContent(conts, "label_mismatch") {
		t.Fatal("repair inštrukcia nemá reason label_mismatch")
	}
	if !hasContent(conts, "loki_label_values") {
		t.Fatal("repair inštrukcia neodkazuje na loki_label_values")
	}
	if !hasContent(conts, "sidekiq") {
		t.Fatal("repair inštrukcia neobsahuje existujúcu hodnotu labelu (hint excerpt)")
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("Status=%q, čakám PROVEN (re-gate PASS po prepise)", rep.RootCause.Status)
	}
	if len(rep.Claims) != 1 || rep.Claims[0].Text != lmTestRewrittenText {
		t.Fatalf("claims=%+v, čakám jeden claim s prepísaným selektorom", rep.Claims)
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám approved (verifier beží po repair pass)", rep.VerifierVerdict)
	}
	if n := len(rep.History.Timeline); n != 1 {
		t.Fatalf("timeline=%d, čakám 1 (repair audit)", n)
	}
	if got := rep.History.Timeline[0]; !containsAll(got, "citation repair", "claim[0]", "claim text label selector rewrite", "re-gate PASS") {
		t.Fatalf("timeline audit=%q, čakám prepis selektora + re-gate PASS", got)
	}
	if loop.claimRepairCounts[0] != 1 {
		t.Fatalf("claimRepairCounts[0]=%d, čakám 1 (cap 1 repair/claim nezmenený)", loop.claimRepairCounts[0])
	}
}

// TestAK3b_LabelRewriteWhitelist — whitelist ostáva štrukturálny: povolená je
// IBA presná substitúcia selektora na hodnotu z hintu; iná hodnota alebo iná
// zmena textu = reject (AK-1 „bez zmeny obsahu").
func TestAK3b_LabelRewriteWhitelist(t *testing.T) {
	draft := FinalReport{Claims: []Claim{{
		Text: lmTestClaimText, EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{lmTestQuote},
	}}}
	hints := []GateRepairHint{lmTestHint()}
	fr := func(text string) *ModelResponse {
		return &ModelResponse{Action: ActionFinalReport, FinalReport: &FinalReport{
			RootCause: RootCause{Status: StatusProven, Statement: "rc"},
			Claims: []Claim{{
				Text: text, EvidenceIDs: []string{repairEvidenceA}, QuotedEvidence: []string{lmTestQuote},
			}},
		}}
	}

	t.Run("existujúca hodnota z hintu prejde", func(t *testing.T) {
		rep, changes, ok, reason := citationRepairApply(draft, fr(lmTestRewrittenText), hints, map[int]int{}, maxCitationRepairsPerClaim)
		if !ok || reason != "" {
			t.Fatalf("ok=%v reason=%q, čakám apply", ok, reason)
		}
		if rep.Claims[0].Text != lmTestRewrittenText {
			t.Fatalf("text=%q, čakám prepis selektora", rep.Claims[0].Text)
		}
		if len(changes) != 1 || !containsAll(changes[0], "claim text label selector rewrite") {
			t.Fatalf("changes=%v, čakám audit prepisu selektora", changes)
		}
	})

	t.Run("hodnota mimo hintu rejectne", func(t *testing.T) {
		bad := `0 entries for {app="harbor"} in the window`
		_, _, ok, reason := citationRepairApply(draft, fr(bad), hints, map[int]int{}, maxCitationRepairsPerClaim)
		if ok || !containsAll(reason, "content changed") {
			t.Fatalf("ok=%v reason=%q, čakám reject (hodnota nie je v loki_label_values hintu)", ok, reason)
		}
	})

	t.Run("iná zmena textu rejectne", func(t *testing.T) {
		bad := lmTestRewrittenText + " (and more)"
		_, _, ok, reason := citationRepairApply(draft, fr(bad), hints, map[int]int{}, maxCitationRepairsPerClaim)
		if ok || !containsAll(reason, "content changed") {
			t.Fatalf("ok=%v reason=%q, čakám reject (voľná zmena textu)", ok, reason)
		}
	})

	t.Run("hint bez LabelRewrite rejectne zmenu textu", func(t *testing.T) {
		noRewrite := []GateRepairHint{{ClaimIndex: 0, Reason: repairReasonLabelMismatch}}
		_, _, ok, reason := citationRepairApply(draft, fr(lmTestRewrittenText), noRewrite, map[int]int{}, maxCitationRepairsPerClaim)
		if ok || !containsAll(reason, "content changed") {
			t.Fatalf("ok=%v reason=%q, čakám reject (bez deterministického prepisu)", ok, reason)
		}
	})
}

// TestAK3b_LabelMismatchReasonAndRenderer — pin reason menovky (zhodná s cmd
// adaptérom) + renderer guidance: pôvodná hodnota NIE je vo výsledku, návod
// na presný prepis s explicitnou negáciou (absenceCueRe forma).
func TestAK3b_LabelMismatchReasonAndRenderer(t *testing.T) {
	if repairReasonLabelMismatch != "label_mismatch" {
		t.Fatalf("repairReasonLabelMismatch=%q, čakám label_mismatch (zhoda s cmd adaptérom)", repairReasonLabelMismatch)
	}
	instruction := renderCitationRepairInstruction([]GateRepairHint{lmTestHint()})
	for _, sub := range []string{
		"reason label_mismatch",
		"loki_label_values",
		"not present", // explicitná negácia (absenceCueRe forma)
		lmTestWrongSelector,
	} {
		if !containsAll(instruction, sub) {
			t.Fatalf("instruction neobsahuje %q:\n%s", sub, instruction)
		}
	}
	if !containsAll(instruction, "sidekiq") {
		t.Fatalf("instruction neobsahuje excerpt s existujúcimi hodnotami:\n%s", instruction)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
