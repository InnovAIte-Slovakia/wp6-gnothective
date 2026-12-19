// AK-5 (P-6) — anti-echo identical-hash streak. Echo je potvrdený
// v DB duplicitami result_hash (c2ea63ea 4×, 4c023a38 6×): opakovaný identický
// výsledok sa NESMIE prezentovať ako nezávislé potvrdenie. Testy:
//
//	AK-5a — pin: claimsSection odrážka VERBATIM + noProgressInstruction nesie
//	        identical-hash pravidlo (instruction voice) + prompt pod
//	        MaxSystemPromptBytes.
//	AK-5b — loop test (vzor TestAgentLoop_NoProgressNudge, loop_test.go): 4
//	        identické neprázdne výsledky (tvar c2ea63ea/4c023a38) → anti-echo
//	        nudge PRÁVE RAZ (one-shot); 4 rôzne hashe → žiadny nudge.
//	AK-5c/d/e — R-P6 (rezíduum): streak štát je PER NÁSTROJ —
//	        rovnaký hash z iného nástroja nezdieľa streak (AK-5c), cudzí
//	        výsledok neresetuje cudzí streak a reset je len vlastným odlišným
//	        obsahom (AK-5d), one-shot nudge je per nástroj (AK-5e).
package agentloop

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// p6LeadAntiEchoBullet — presné znenie novej claimsSection odrážky (pin; musí
// sa zhodovať s prompt.go).
const p6LeadAntiEchoBullet = "- Identical tool results (same result_hash) are NOT independent corroboration: never " +
	"present repeated identical queries as confirmations — change the query (selector, " +
	"window, or source) and cite it once."

// TestAK5a_PromptAntiEchoRule — AK-5a: odrážka verbatim v CLAIMS sekcii,
// identical-hash pravidlo v noProgressInstruction, prompt pod capom.
func TestAK5a_PromptAntiEchoRule(t *testing.T) {
	if !strings.Contains(claimsSection, p6LeadAntiEchoBullet) {
		t.Fatalf("claimsSection neobsahuje P-6 odrážku VERBATIM:\n%s", claimsSection)
	}
	p := BuildSystemPrompt()
	idx := strings.Index(p, "CLAIMS\n")
	if idx < 0 {
		t.Fatalf("prompt nemá CLAIMS sekciu:\n%s", p)
	}
	if !strings.Contains(p[idx:], p6LeadAntiEchoBullet) {
		t.Fatalf("CLAIMS sekcia promptu neobsahuje P-6 odrážku VERBATIM:\n%s", p[idx:])
	}
	for _, want := range []string{"result_hash", "NOT independent corroboration", "repeated identical queries"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt neobsahuje jadro P-6 pravidla %q", want)
		}
	}
	// noProgressInstruction (instruction voice) nesie to isté pravidlo.
	np := noProgressInstruction("loki", 3)
	for _, want := range []string{
		"consecutive empty results",
		"identical results are NOT independent corroboration",
		"repeated identical queries never confirm each other",
		"Change the query",
	} {
		if !strings.Contains(np, want) {
			t.Fatalf("noProgressInstruction neobsahuje P-6 semantiku %q:\n%s", want, np)
		}
	}
	if len(p) > MaxSystemPromptBytes {
		t.Fatalf("prompt %d bytov > %d (MaxSystemPromptBytes)", len(p), MaxSystemPromptBytes)
	}
}

// TestAK5b_IdenticalHashStreakNudge — AK-5b: 4× identický neprázdny výsledok
// (rovnaký result_hash, rôzne query) → anti-echo nudge práve raz; 4. identický
// výsledok ho NEzopakuje (one-shot).
func TestAK5b_IdenticalHashStreakNudge(t *testing.T) {
	const identical = `{"entries":["alpha | state=RUNNING | value=42"],"empty":false,"truncated":false}`
	tr := &scriptedToolRunner{resultFn: func(string, map[string]any) (string, error) { return identical, nil }}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespQuery("loki", "q1"),
		toolCallRespQuery("loki", "q2"),
		toolCallRespQuery("loki", "q3"),
		toolCallRespQuery("loki", "q4"),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("P-6: Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 4 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 4 (neprázdne výsledky sa neskipujú)", tr.calls)
	}
	conts := allContents(llm.reqs)
	if !hasContent(conts, identicalResultInstruction("loki", 3)) {
		t.Fatalf("chýba identicalResultInstruction(loki, 3) v transcripte")
	}
	// Nudge je one-shot: v poslednom requeste (= celá história) práve raz,
	// hoci identických výsledkov bolo 4 — 4× identický výsledok NIE je
	// nezávislé potvrdenie a nudge ho nezopakuje.
	last := llm.reqs[len(llm.reqs)-1]
	n := 0
	for _, m := range last.Messages {
		if strings.Contains(m.Content, "IDENTICAL RESULTS:") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("anti-echo nudge v poslednom requeste=%d, čakám presne 1 (one-shot po %d identických)", n, identicalHashStreakThreshold)
	}
}

// TestAK5b_DistinctHashesNoNudge — AK-5b negatív: rôzne výsledky (rôzny
// result_hash) → žiadny anti-echo nudge.
func TestAK5b_DistinctHashesNoNudge(t *testing.T) {
	tr := &scriptedToolRunner{}
	tr.resultFn = func(string, map[string]any) (string, error) {
		return fmt.Sprintf("row %d | state=RUNNING | value=%d", tr.calls, tr.calls), nil
	}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespQuery("loki", "q1"),
		toolCallRespQuery("loki", "q2"),
		toolCallRespQuery("loki", "q3"),
		toolCallRespQuery("loki", "q4"),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("P-6 negatív: Err=%v, čakám nil", out.Err)
	}
	if got := countContent(allContents(llm.reqs), "IDENTICAL RESULTS:"); got != 0 {
		t.Fatalf("anti-echo nudge=%d, čakám 0 (rôzne hashe)", got)
	}
}

// p6CountMsgs — počet správ, ktorých obsah nesie marker (unit-level obdoba
// countContent; request-level helpery v loop_test.go pracujú s []string).
func p6CountMsgs(msgs []message, marker string) int {
	n := 0
	for _, m := range msgs {
		if strings.Contains(m.content, marker) {
			n++
		}
	}
	return n
}

// TestAK5c_PerToolStreakIndependence — R-P6: rovnaký výsledok (teda rovnaký
// result_hash) z DVoch nástrojov nesmie zdieľať streak. A A B A B → A má pri
// treťom výskyte vlastný nudge (menovaný A), B má po dvoch výskytoch streak 2
// (žiadny cross-tool nudge z A); tretí B → vlastný nudge s dĺžkou 3.
func TestAK5c_PerToolStreakIndependence(t *testing.T) {
	loop := NewAgentLoop(Config{})
	const identical = `{"entries":["alpha | state=RUNNING | value=42"],"empty":false,"truncated":false}`
	args := map[string]any{"query": "q"}
	var msgs []message

	for _, tool := range []string{"prom_query", "prom_query", "loki_query", "prom_query", "loki_query"} {
		loop.recordToolResultContent(t.Context(), tool, args, identical, &msgs)
	}
	if got := p6CountMsgs(msgs, identicalResultInstruction("prom_query", 3)); got != 1 {
		t.Fatalf("nudge pre prom_query=%d, čakám 1 (vlastný streak napriek loki výsledkom medzi nimi)", got)
	}
	if got := p6CountMsgs(msgs, `from tool "loki_query"`); got != 0 {
		t.Fatalf("cross-tool nudge pre loki_query=%d, čakám 0 (B má po 2 identických výsledkoch streak 2)", got)
	}
	loop.recordToolResultContent(t.Context(), "loki_query", args, identical, &msgs)
	if got := p6CountMsgs(msgs, identicalResultInstruction("loki_query", 3)); got != 1 {
		t.Fatalf("nudge pre loki_query=%d, čakám 1 (rovnaký hash ako prom_query nesmie zdieľať streak)", got)
	}
}

// TestAK5d_PerToolResetOnlyOwnContent — R-P6: cross-tool reset neexistuje.
// A A B(iný obsah) A → A tretí identický výsledok nudge s dĺžkou 3 (B výsledok
// A neresetoval), B má vlastný streak 1. Potom A iný obsah → A streak reset na
// 1, B stav bajtovo netknutý.
func TestAK5d_PerToolResetOnlyOwnContent(t *testing.T) {
	loop := NewAgentLoop(Config{})
	const identical = `{"entries":["beta | state=RUNNING | value=7"],"empty":false,"truncated":false}`
	const other = `{"entries":["beta | state=STOPPED | value=7"],"empty":false,"truncated":false}`
	args := map[string]any{"query": "q"}
	var msgs []message

	loop.recordToolResultContent(t.Context(), "prom_query", args, identical, &msgs)
	loop.recordToolResultContent(t.Context(), "prom_query", args, identical, &msgs)
	loop.recordToolResultContent(t.Context(), "loki_query", args, other, &msgs)
	loop.recordToolResultContent(t.Context(), "prom_query", args, identical, &msgs)
	if got := p6CountMsgs(msgs, identicalResultInstruction("prom_query", 3)); got != 1 {
		t.Fatalf("A nudge po cudzom výsledku=%d, čakám 1 (cross-tool reset nesmie existovať)", got)
	}
	bState := loop.identicalHashByTool["loki_query"]
	if bState.streak != 1 {
		t.Fatalf("B streak=%d, čakám 1 (vlastný výsledok)", bState.streak)
	}

	loop.recordToolResultContent(t.Context(), "prom_query", args, other, &msgs)
	if got := loop.identicalHashByTool["prom_query"].streak; got != 1 {
		t.Fatalf("A streak po vlastnom odlišnom obsahu=%d, čakám 1 (reset)", got)
	}
	if got := loop.identicalHashByTool["loki_query"]; got != bState {
		t.Fatalf("B stav zmenený A resetom: %+v != %+v", got, bState)
	}
	if got := p6CountMsgs(msgs, "IDENTICAL RESULTS:"); got != 1 {
		t.Fatalf("nudge celkom=%d, čakám 1 (one-shot A)", got)
	}
}

// TestAK5e_PerToolOneShotNudge — R-P6: one-shot nudge je PER NÁSTROJ. A 5×
// identický → práve 1 nudge (streak však pokračuje na 5); Y (iný nástroj,
// rovnaký hash) 3× → vlastný nudge, one-shot A sa nespotreboval pre Y.
func TestAK5e_PerToolOneShotNudge(t *testing.T) {
	loop := NewAgentLoop(Config{})
	const identical = `{"entries":["gamma | state=RUNNING | value=9"],"empty":false,"truncated":false}`
	args := map[string]any{"query": "q"}
	var msgs []message

	for i := 0; i < 5; i++ {
		loop.recordToolResultContent(t.Context(), "prom_query", args, identical, &msgs)
	}
	if got := p6CountMsgs(msgs, `from tool "prom_query"`); got != 1 {
		t.Fatalf("A nudge=%d po 5 identických, čakám 1 (one-shot per nástroj)", got)
	}
	if got := loop.identicalHashByTool["prom_query"].streak; got != 5 {
		t.Fatalf("A streak=%d, čakám 5 (streak pokračuje aj po nudgi)", got)
	}

	for i := 0; i < 3; i++ {
		loop.recordToolResultContent(t.Context(), "orbit_executions", args, identical, &msgs)
	}
	if got := p6CountMsgs(msgs, identicalResultInstruction("orbit_executions", 3)); got != 1 {
		t.Fatalf("Y nudge=%d, čakám 1 (one-shot iného nástroja nie je spotrebovaný)", got)
	}
	if got := p6CountMsgs(msgs, "IDENTICAL RESULTS:"); got != 2 {
		t.Fatalf("nudge celkom=%d, čakám 2 (A raz + Y raz)", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
