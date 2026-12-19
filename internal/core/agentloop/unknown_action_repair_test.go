// Testy didaktického repairu neznámej akcie (požiadavka 2 / AC2).
// Čisto in-memory a deterministické: pure render (renderRepairInstruction) nad
// reálnou parse chybou + end-to-end repair cesta cez loop s metrickým seamom.
// Kompatibilita: ostatné failure triedy (pole/typ/truncation) musia renderovať
// PÔVODNÝ generický text bez didaktického bloku.
package agentloop

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// unknownActionRepairSample — repairFailure presne z produkčnej cesty
// (parseModelResponseExt → repairFailureFrom), bez LLM.
func unknownActionRepairSample(t *testing.T, raw string) repairFailure {
	t.Helper()
	_, _, _, err := parseModelResponseExt(raw)
	if err == nil {
		t.Fatalf("%s: err=nil, čakám unknown-action envelope chybu", raw)
	}
	return repairFailureFrom(err, raw)
}

// TestRenderRepairInstruction_UnknownActionMemoryWriteDidactic — AC2 verbatim:
// hint pre memory_write musí obsahovať (a) pôvodné meno, (b) úplný zoznam
// platných akcií, (c) najbližší návrh "finding" a legálny tool_call tvar
// (memory_write je TOOL, nie action).
func TestRenderRepairInstruction_UnknownActionMemoryWriteDidactic(t *testing.T) {
	raw := `{"action":"memory_write","args":{"fact":"pod restarted","evidence_ids":"e1"}}`
	inst := renderRepairInstruction(unknownActionRepairSample(t, raw))

	for _, want := range []string{
		"memory_write",
		validActionListText,
		"Did you mean: finding?",
		`{"action":"tool_call","tool":"memory_write"`,
		`field "action"`,
		"memory_write is a TOOL, not an action",
	} {
		if !strings.Contains(inst, want) {
			t.Fatalf("didaktický hint neobsahuje %q:\n%s", want, inst)
		}
	}
	if inst == repairInstruction {
		t.Fatalf("unknown action: vrátil statický fallback namiesto didaktického bloku")
	}
}

// TestRenderRepairInstruction_UnknownActionIntentTable — remember aj note sú
// tá istá konflácia (zápis faktu): návrh finding + legálny finding tvar, meno
// pokusu ostáva v hinte.
func TestRenderRepairInstruction_UnknownActionIntentTable(t *testing.T) {
	for _, action := range []string{"remember", "note"} {
		t.Run(action, func(t *testing.T) {
			inst := renderRepairInstruction(
				unknownActionRepairSample(t, `{"action":"`+action+`"}`))
			for _, want := range []string{action, validActionListText,
				"Did you mean: finding?", `{"action":"finding","finding"`} {
				if !strings.Contains(inst, want) {
					t.Fatalf("%s: hint neobsahuje %q:\n%s", action, want, inst)
				}
			}
		})
	}
}

// TestRenderRepairInstruction_UnknownActionArbitrary — neznáme meno bez
// podobnosti (florb): hint pomenuje pokus + úplný zoznam akcií, ale NESMIE
// vymyslieť návrh ("Did you mean") ani tvrdiť podobnosť.
func TestRenderRepairInstruction_UnknownActionArbitrary(t *testing.T) {
	inst := renderRepairInstruction(unknownActionRepairSample(t, `{"action":"florb"}`))
	for _, want := range []string{"florb", validActionListText, "No valid action name is close"} {
		if !strings.Contains(inst, want) {
			t.Fatalf("florb: hint neobsahuje %q:\n%s", want, inst)
		}
	}
	if strings.Contains(inst, "Did you mean") {
		t.Fatalf("florb: hint nesmie vymyslieť návrh:\n%s", inst)
	}
}

// TestRenderRepairInstruction_UnknownActionNearMiss — prefixová podobnosť
// kanonického mena (plans → plan) sa pomenuje ako návrh.
func TestRenderRepairInstruction_UnknownActionNearMiss(t *testing.T) {
	inst := renderRepairInstruction(unknownActionRepairSample(t, `{"action":"plans"}`))
	if !strings.Contains(inst, "Did you mean: plan?") {
		t.Fatalf("plans: hint nemá nearest suggestion plan:\n%s", inst)
	}
	if !strings.Contains(inst, validActionListText) {
		t.Fatalf("plans: hint nemá úplný zoznam akcií:\n%s", inst)
	}
}

// TestRenderRepairInstruction_OtherClassesUnchanged — kompat regresia: type
// error (timeline) aj truncation-class detail idú PÔVODNOU generickou cestou
// (žiadny didaktický blok, žiadny "Did you mean", "SAME schema" ostáva).
func TestRenderRepairInstruction_OtherClassesUnchanged(t *testing.T) {
	typeFailure := repairFailureFrom(typeErrSample(t), `{"action":"final_report"}`)
	typeInst := renderRepairInstruction(typeFailure)
	for _, want := range []string{"timeline", "array of strings", "Return the SAME schema"} {
		if !strings.Contains(typeInst, want) {
			t.Fatalf("type-error: generický render stratil %q:\n%s", want, typeInst)
		}
	}
	truncFailure := repairFailureFrom(
		&ErrInvalidEnvelope{Field: "action", Detail: "invalid JSON: unexpected end of JSON input"},
		`{"action":"tool_call","tool":"lo`)
	truncInst := renderRepairInstruction(truncFailure)
	for _, inst := range []string{typeInst, truncInst} {
		for _, forbidden := range []string{"Did you mean", "Valid action values are exactly"} {
			if strings.Contains(inst, forbidden) {
				t.Fatalf("ne-unknown failure trieda dostala didaktický blok (%q):\n%s", forbidden, inst)
			}
		}
	}
	if !strings.Contains(truncInst, "unexpected end of JSON input") {
		t.Fatalf("truncation: generický render stratil detail:\n%s", truncInst)
	}
}

// TestAgentLoop_UnknownActionRepairDidactic — END-TO-END: prvý output je
// neznáma akcia memory_write → didaktický repair turn; druhá (simulovaná LLM)
// odpoveď je platná obálka → success. Seam dostane jednu unknown-action
// observáciu (bounded label memory_write) a jednu didactic-success.
func TestAgentLoop_UnknownActionRepairDidactic(t *testing.T) {
	bad := `{"action":"memory_write","args":{"fact":"pod restarted","evidence_ids":"e1"}}`
	good := `{"action":"final_report","final_report":{"root_cause":{"statement":"fixed"}}}`
	llm := &fakeLLM{responses: []LLMResponse{
		resp(bad, 7, 3),
		resp(good, 11, 4),
	}}
	sink := &fakeSink{}
	rec := &fakeProtocolRecorder{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, ProtocolParseRecorder: rec})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("unknown-action repair: Err=%v, čakám nil (2. odpoveď validná)", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("Complete calls=%d, čakám 2 (1× didaktický repair)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	if len(rec.unknown) != 1 || rec.unknown[0] != "memory_write" {
		t.Fatalf("unknown-action observácie = %v, čakám [memory_write]", rec.unknown)
	}
	if rec.didactic != 1 {
		t.Fatalf("didactic-success observácie = %d, čakám 1", rec.didactic)
	}
	conts := allContents(llm.reqs)
	for _, want := range []string{"memory_write", validActionListText,
		"Did you mean: finding?", `{"action":"tool_call","tool":"memory_write"`} {
		if !hasContent(conts, want) {
			t.Fatalf("repair inštrukcia poslaná modelu neobsahuje %q", want)
		}
	}
}

// TestAgentLoop_UnknownActionRepairFailsNoDidacticSuccess — druhý nevalidný
// output (opäť neznáma akcia) → ErrProtocolError; unknown-action observácia
// existuje, didactic-success NIE (repair turn nevrátil platnú obálku).
func TestAgentLoop_UnknownActionRepairFailsNoDidacticSuccess(t *testing.T) {
	bad := `{"action":"memory_write","args":{"fact":"f"}}`
	llm := &fakeLLM{responses: []LLMResponse{resp(bad, 5, 5), resp(bad, 5, 5)}}
	sink := &fakeSink{}
	rec := &fakeProtocolRecorder{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, ProtocolParseRecorder: rec})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, ErrProtocolError) {
		t.Fatalf("Err=%v, čakám ErrProtocolError", out.Err)
	}
	if len(rec.unknown) != 1 || rec.unknown[0] != "memory_write" {
		t.Fatalf("unknown-action observácie = %v, čakám [memory_write]", rec.unknown)
	}
	if rec.didactic != 0 {
		t.Fatalf("didactic-success = %d pri zlyhanom repaire, čakám 0", rec.didactic)
	}
}

// TestUnknownActionLabel_Bounded — bounded projekcia: intent kľúče + kanonické
// akcie prechádzajú (aj po normalizeAction), všetko ostatné → "other" (raw
// modelový reťazec sa nikdy nestane labelom).
func TestUnknownActionLabel_Bounded(t *testing.T) {
	cases := map[string]string{
		"memory_write":        "memory_write",
		"Memory-Write":        "memory_write",
		"remember":            "remember",
		"note":                "note",
		"plan":                "plan",
		"tool_call":           "tool_call",
		"finding":             "finding",
		"final_report":        "final_report",
		"florb":               "other",
		"":                    "other",
		"memory_write_fact_x": "other",
	}
	for in, want := range cases {
		if got := UnknownActionLabel(in); got != want {
			t.Fatalf("UnknownActionLabel(%q) = %q, čakám %q", in, got, want)
		}
	}
}

// TestRecordDidacticRepairOutcome_NilSeamNoOp — nil recorder = tichý no-op
// (nil-seam kultúra): žiadna panika pri unknown-action ani success vetve.
func TestRecordDidacticRepairOutcome_NilSeamNoOp(t *testing.T) {
	l := &AgentLoop{}
	f := repairFailure{Field: "action", Detail: `unknown action "memory_write"`}
	l.recordDidacticRepairOutcome(f, &ModelResponse{Action: ActionFinding}, nil)
	l.recordDidacticRepairOutcome(repairFailure{Field: "timeline"}, nil, errors.New("x"))
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
