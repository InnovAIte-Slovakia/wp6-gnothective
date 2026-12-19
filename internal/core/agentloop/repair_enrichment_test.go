// Testy obohateného repairu (S2/AK2). Čisto in-memory, deterministické
// testujú PURE renderovanie inštrukcie (renderRepairInstruction) + extrakciu
// štruktúrovaného detailu z parse chýb (repairFailureFrom) + END-TO-END repair
// type-error cesty cez loop (timeline objekt → []string). Žiadne log scraping,
// žiadny reálny model (pitfall note: raw assertions na wire tvar).
package agentloop

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// typeErrSample — reálny tvar type-erroru (timeline ako objekt namiesto poľa),
// presne ako ho vracia Go json.Unmarshal pre ModelResponse. Vracia parse chybu.
func typeErrSample(t *testing.T) error {
	t.Helper()
	raw := `{"action":"final_report","final_report":{"root_cause":{"statement":"s"},"history":{"timeline":{"a":"b"}}}}`
	_, _, _, err := parseModelResponseExt(raw)
	if err == nil {
		t.Fatalf("type-error sample: err=nil, čakám parse chybu")
	}
	return err
}

// TestRenderRepairInstruction_NoDetailFallback — bez štruktúrovaného detailu sa
// vráti PÔVODNÝ statický repairInstruction (fallback, žiadna regresia g2 cesty).
func TestRenderRepairInstruction_NoDetailFallback(t *testing.T) {
	if got := renderRepairInstruction(repairFailure{}); got != repairInstruction {
		t.Fatalf("fallback: got %q, čakám presne repairInstruction", got)
	}
}

// TestRepairFailureFrom_TypeError — typová chyba (timeline objekt) nesie Field,
// pôvodný JSON error text, očakávaný typ (array of strings) a actual-shape hint.
func TestRepairFailureFrom_TypeError(t *testing.T) {
	err := typeErrSample(t)
	f := repairFailureFrom(err, `{"action":"final_report"}`)

	if !strings.Contains(f.Field, "timeline") {
		t.Fatalf("Field=%q, čakám cestu obsahujúcu timeline", f.Field)
	}
	if !strings.Contains(strings.ToLower(f.ExpectedType), "array of strings") {
		t.Fatalf("ExpectedType=%q, čakám 'array of strings'", f.ExpectedType)
	}
	if !strings.Contains(strings.ToLower(f.ActualShape), "object") {
		t.Fatalf("ActualShape=%q, čakám 'object'", f.ActualShape)
	}
	if !strings.Contains(f.Detail, "cannot unmarshal") {
		t.Fatalf("Detail=%q, čakám pôvodný JSON error text", f.Detail)
	}

	// end-to-end render: inštrukcia obsahuje pole, typ aj error detail.
	inst := renderRepairInstruction(f)
	for _, want := range []string{"timeline", "array of strings", "object", "cannot unmarshal", "SAME schema"} {
		if !strings.Contains(inst, want) {
			t.Fatalf("inštrukcia neobsahuje %q:\n%s", want, inst)
		}
	}
	if !strings.Contains(inst, `"timeline"`) {
		t.Fatalf("inštrukcia neobsahuje konkrétny timeline príklad:\n%s", inst)
	}
}

// TestRepairFailureFrom_EnvelopeError — envelope chyba (ErrInvalidEnvelope) nesie
// Field/Detail priamo (reuse, nie duplicitné parsovanie); timeline field dostane
// type nápovedu.
func TestRepairFailureFrom_EnvelopeError(t *testing.T) {
	err := &ErrInvalidEnvelope{Field: "timeline", Detail: "invalid JSON: unexpected token"}
	f := repairFailureFrom(err, `{"action":"final_report"}`)
	if f.Field != "timeline" || f.Detail != "invalid JSON: unexpected token" {
		t.Fatalf("envelope: Field=%q Detail=%q", f.Field, f.Detail)
	}
	if !strings.Contains(f.ExpectedType, "array of strings") {
		t.Fatalf("envelope timeline: ExpectedType=%q", f.ExpectedType)
	}
}

// TestRepairFailureFrom_GenericJSONError — obecná JSON syntax chyba (bez poľa):
// Field je envelope sentinel ("action" z S1 parsera — žiadne konkrétne pole),
// Detail je zachovaný a inštrukcia explicitne povie, že detail poľa nie je k
// dispozícii (model neháda konkrétne pole).
func TestRepairFailureFrom_GenericJSONError(t *testing.T) {
	_, _, _, err := parseModelResponseExt(`{not json`)
	if err == nil {
		t.Fatalf("generic: err=nil, čakám chybu")
	}
	f := repairFailureFrom(err, `{not json`)
	if f.Detail == "" {
		t.Fatalf("generic: Detail prázdny, čakám JSON error text")
	}
	if !strings.Contains(f.Detail, "invalid JSON") {
		t.Fatalf("generic: Detail=%q, čakám 'invalid JSON' text", f.Detail)
	}
	inst := renderRepairInstruction(f)
	if inst == repairInstruction {
		t.Fatalf("generic s detailom: vrátil statický fallback namiesto enrichmentu")
	}
	// generic syntax chyba nesie len envelope sentinel pole ("action") — model
	// dostane pôvodný error text, NIE falošný timeline príklad.
	if !strings.Contains(inst, "invalid character") {
		t.Fatalf("generic: inštrukcia neobsahuje pôvodný JSON error text:\n%s", inst)
	}
	if strings.Contains(inst, timelineShapeHint) {
		t.Fatalf("generic: inštrukcia nesmie tvrdiť konkrétny timeline tvar:\n%s", inst)
	}
}

// TestRenderRepairInstruction_TruncationClassDetail — truncation-class detail sa
// threaduje do inštrukcie (Detail s 'invalid JSON: unexpected end').
func TestRenderRepairInstruction_TruncationClassDetail(t *testing.T) {
	f := repairFailureFrom(
		&ErrInvalidEnvelope{Field: "action", Detail: "invalid JSON: unexpected end of JSON input"},
		`{"action":"tool_call","tool":"lo`,
	)
	inst := renderRepairInstruction(f)
	if !strings.Contains(inst, "unexpected end of JSON input") {
		t.Fatalf("inštrukcia neobsahuje truncation detail:\n%s", inst)
	}
	if !strings.Contains(inst, `"action"`) {
		t.Fatalf("inštrukcia neobsahuje field:\n%s", inst)
	}
}

// TestAgentLoop_TypeErrorRepairEnriched — END-TO-END: prvý output má type-error,
// ktorý NIE je normalizovateľný tvar (F2/ladder-a #109 normalizuje len timeline
// objekt/reťazec → []string; číslo ostáva type-error). repair inštrukcia je
// obohatená, druhá (simulovaná LLM) odpoveď s timeline ako []string je AKCEPTOVANÁ
// → success.
func TestAgentLoop_TypeErrorRepairEnriched(t *testing.T) {
	bad := `{"action":"final_report","final_report":{"root_cause":{"statement":"s"},"history":{"timeline":123}}}`
	good := `{"action":"final_report","final_report":{"root_cause":{"statement":"fixed"},"history":{"timeline":["t1","t2"]}}}`
	llm := &fakeLLM{responses: []LLMResponse{
		resp(bad, 7, 3),
		resp(good, 11, 4),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("type-error repair: Err=%v, čakám nil (2. odpoveď validná)", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("Complete calls=%d, čakám 2 (1× obohatený repair)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	if got := sink.reports[0].RootCause.Statement; got != "fixed" {
		t.Fatalf("statement=%q, čakám fixed", got)
	}
	if got := sink.reports[0].History.Timeline; len(got) != 2 || got[0] != "t1" || got[1] != "t2" {
		t.Fatalf("timeline=%v, čakám [t1 t2]", got)
	}
	// repair inštrukcia poslaná modelu MUSÍ obsahovať štruktúrovaný detail.
	conts := allContents(llm.reqs)
	for _, want := range []string{"timeline", "array of strings", "cannot unmarshal"} {
		if !hasContent(conts, want) {
			t.Fatalf("repair inštrukcia neobsahuje %q", want)
		}
	}
	// a NESMIE to byť len pôvodný statický fallback.
	if !hasContent(conts, "SAME schema") {
		t.Fatalf("repair inštrukcia nie je obohatená (chýba 'SAME schema')")
	}
}

// TestAgentLoop_TypeErrorRepairTwiceStillProtocolError — max-2-invalid-attempts
// invariant ostáva: dva normalizovatelne-nespracovatelné type-errory (tu timeline
// číslo — F2/ladder-a #109 normalizuje len objekt/reťazec, nie číslo) → po dvoch
// repair turnoch ErrProtocolError, presne 2 Complete calls.
func TestAgentLoop_TypeErrorRepairTwiceStillProtocolError(t *testing.T) {
	bad := `{"action":"final_report","final_report":{"root_cause":{"statement":"s"},"history":{"timeline":123}}}`
	llm := &fakeLLM{responses: []LLMResponse{
		resp(bad, 5, 5),
		resp(bad, 5, 5),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, ErrProtocolError) {
		t.Fatalf("Err=%v, čakám ErrProtocolError", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("Complete calls=%d, čakám presne 2", llm.calls)
	}
	if sink.calls != 0 {
		t.Fatalf("Save calls=%d, čakám 0", sink.calls)
	}
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (F2 ladder-a: TestAgentLoop_TypeErrorRepairEnriched/TestAgentLoop_TypeErrorRepairTwiceStillProtocolError — repair trigger timeline objekt → number, lebo timeline objekt/reťazec teraz deterministicky normalizuje parseWithRepair (#109); repair-mechanizmus ostáva testovaný na normalizovatelne-nespracovatelnom type-errory)

// Modified by AI Kilo, used model litellm/ornith-1.5 (parseModelResponseExt signature adaptácia na 4-návratovú formu v typeErrSample + TestRepairFailureFrom_GenericJSONError.)
