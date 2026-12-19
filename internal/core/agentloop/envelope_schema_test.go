// Testy AK-2 (requirement): JSON Schema obálky modelovej odpovede
// (envelope_schema.go). Validátor = už existujúca závislosť
// github.com/santhosh-tekuri/jsonschema/v6 (requirement #34, precedent
// reportgen.go) — žiadna nová závislosť. Pokrytie: kompilácia schémy, validné
// vzorky každej akcie (marshal z reálnych ModelResponse/FinalReport structov),
// nevalidné vzorky (triedy z 13-10 demo logov: ';', 'T', raw newline v JSON
// stringu; legacy "tool" per #87 exclusion; non-JSON próza; chýbajúce povinné
// polia) a synchronizácia akčnej množiny s ModelAction konštantami.
package agentloop

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// compileEnvelopeSchema — skompiluje EnvelopeSchemaJSON() do jsonschema.Schema
// (rovnaký idiom ako reportgen: UnmarshalJSON + AddResource + Compile).
func compileEnvelopeSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(EnvelopeSchemaJSON()))
	if err != nil {
		t.Fatalf("EnvelopeSchemaJSON nie je platný JSON: %v", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("envelope.json", doc); err != nil {
		t.Fatalf("AddResource: %v", err)
	}
	sch, err := c.Compile("envelope.json")
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return sch
}

// validateEnvelopeRaw — vráti nil, ak surové bajty prejdú JSON parsingom AJ
// schémou; inak vracia prvú chybu (malformed JSON alebo schema violation).
func validateEnvelopeRaw(t *testing.T, sch *jsonschema.Schema, raw string) error {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader([]byte(raw)))
	if err != nil {
		return err
	}
	return sch.Validate(doc)
}

// sampleFinalReport — minimálny final_report spĺňajúci parser Validate
// (root_cause.statement non-empty) s reprezentatívnymi podpoliami FinalReport;
// použitý ako validná vzorka final_report vetvy schémy.
func sampleFinalReport() *FinalReport {
	return &FinalReport{
		Problem:          Problem{ID: "p-1", Title: "pod crash loop"},
		RootCause:        RootCause{Status: "PROVEN", Statement: "OOM kill pri 19:17", Confidence: 0.9, EvidenceIDs: []string{"e1"}},
		Hypotheses:       []Hypothesis{{ID: "h1", Text: "memory leak", Status: "PROVEN", EvidenceIDs: []string{"e1"}}},
		History:          History{FirstSeen: "2026-10-13", RecurrencePattern: "hourly", Timeline: []string{"19:17"}},
		ProposedSolution: ProposedSolution{Steps: []string{"raise memory limit"}, Risk: "low", VerificationPlan: []string{"watch restart count"}},
		OpenQuestions:    []string{"why 19:17?"},
		BudgetUsed:       investigate.BudgetUsed{ToolCalls: 3, Tokens: 100, WallClockS: 1},
		DataCoverage:     DataCoverage{Ratio: 1, Sources: []DataCoverageSource{{Tool: "loki_query", Status: "ok"}}},
		Claims:           []Claim{{Text: "OOMKilled", EvidenceIDs: []string{"e1"}, QuotedEvidence: []string{"OOMKilled"}}},
	}
}

// TestEnvelopeSchemaDocument — schéma je validný kompaktný JSON (jedna linka;
// konzumenti dostávajú stabilné bajty) a skompiluje sa bez chyby.
func TestEnvelopeSchemaDocument(t *testing.T) {
	raw := EnvelopeSchemaJSON()
	if !json.Valid(raw) {
		t.Fatalf("EnvelopeSchemaJSON nie je validný JSON: %s", raw)
	}
	if bytes.Contains(raw, []byte("\n")) {
		t.Fatal("schéma nie je kompaktná (obsahuje newline)")
	}
	compileEnvelopeSchema(t)
}

// TestEnvelopeSchemaValidSamples — jedna validná vzorka na akciu, postavená
// marshalom reálneho ModelResponse; vzorka musí prejsť schémou AJ parserom
// Validate (schéma je ukotvená voči ModelResponse tvarom, nie prísnejšia).
func TestEnvelopeSchemaValidSamples(t *testing.T) {
	sch := compileEnvelopeSchema(t)
	samples := []struct {
		name string
		resp ModelResponse
	}{
		{"plan", ModelResponse{Action: ActionPlan}},
		{"tool_call", ModelResponse{Action: ActionToolCall, Tool: "loki_query", Args: map[string]any{"query": "{app=\"x\"}"}}},
		{"finding", ModelResponse{Action: ActionFinding, Finding: "pod OOMKilled at 19:17"}},
		{"final_report", ModelResponse{Action: ActionFinalReport, FinalReport: sampleFinalReport()}},
	}
	for _, tc := range samples {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.resp)
			if err != nil {
				t.Fatalf("marshal vzorky %s: %v", tc.name, err)
			}
			if err := validateEnvelopeRaw(t, sch, string(raw)); err != nil {
				t.Fatalf("schéma odmietla validnú vzorku %s: %v\nraw: %s", tc.name, err, raw)
			}
			if err := tc.resp.Validate(); err != nil {
				t.Fatalf("parser Validate odmietol vzorku %s (drift voči schéme): %v", tc.name, err)
			}
		})
	}
}

// TestEnvelopeSchemaInvalidSamples — každá vzorka MUSÍ byť odmietnutá (JSON
// parse error alebo schema violation). Zahŕňa triedy chýb z 13-10 demo logov
// (';', 'T', raw newline), legacy "tool" (#87 exclusion), non-JSON prózu
// a chýbajúce povinné polia podľa ModelResponse tvarov.
func TestEnvelopeSchemaInvalidSamples(t *testing.T) {
	sch := compileEnvelopeSchema(t)
	cases := []struct {
		name   string
		raw    string
		reason string
	}{
		{"bare_semicolon", ";", "13-10 demo: invalid character ';'"},
		{"bare_char_t", "T", "13-10 demo: invalid character 'T'"},
		// \n v Go reťazci = SKUTOČNÝ newline bajt vo vnútri JSON stringu.
		{"raw_newline_in_string", "{\"action\":\"finding\",\"finding\":\"line1\nline2\"}", "13-10 demo: raw newline v JSON stringu"},
		{"legacy_tool_action", `{"action":"tool","tool":"loki_query"}`, "#87: legacy alias 'tool' vylúčený zo SO schémy"},
		{"non_json_garbage", "This is prose, not an envelope.", "odpoveď bez JSON"},
		{"missing_action", `{"tool":"loki_query"}`, "chýba action"},
		{"unknown_action", `{"action":"explode"}`, "neznáma akcia"},
		{"tool_call_missing_tool", `{"action":"tool_call"}`, "tool_call bez tool"},
		{"tool_call_empty_tool", `{"action":"tool_call","tool":""}`, "tool_call s prázdnym tool"},
		{"tool_call_args_not_object", `{"action":"tool_call","tool":"loki_query","args":"x"}`, "args musí byť objekt"},
		{"finding_empty_text", `{"action":"finding","finding":""}`, "finding s prázdnym textom"},
		{"final_report_missing_object", `{"action":"final_report"}`, "final_report bez objektu"},
		{"final_report_null", `{"action":"final_report","final_report":null}`, "final_report null nespĺňa type object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateEnvelopeRaw(t, sch, tc.raw); err == nil {
				t.Fatalf("schéma AKCEPTOVALA nevalidnú vzorku %s (%s): %s", tc.name, tc.reason, tc.raw)
			}
		})
	}
}

// TestEnvelopeSchemaLegacyToolExcluded — legacy konštanta actionToolLegacy
// marshalovaná do obálky musí schémou PADNÚŤ (#87 decision: SO schéma je
// prísnejšia — parser alias naďalej akceptuje, defense in depth).
func TestEnvelopeSchemaLegacyToolExcluded(t *testing.T) {
	sch := compileEnvelopeSchema(t)
	raw, err := json.Marshal(ModelResponse{Action: actionToolLegacy, Tool: "loki_query"})
	if err != nil {
		t.Fatalf("marshal legacy obálky: %v", err)
	}
	if err := validateEnvelopeRaw(t, sch, string(raw)); err == nil {
		t.Fatalf("schéma akceptovala legacy akciu %q (raw: %s)", actionToolLegacy, raw)
	}
	var mr ModelResponse
	if err := json.Unmarshal(raw, &mr); err != nil {
		t.Fatalf("parser musí legacy %q stále akceptovať: %v", actionToolLegacy, err)
	}
	if mr.Action != ActionToolCall {
		t.Fatalf("legacy %q musí parser mapovať na %q, dostal %q", actionToolLegacy, ActionToolCall, mr.Action)
	}
}

// TestEnvelopeSchemaActionSetSync — oneOf vetvy schémy MUSIA obsahovať presne
// množinu ValidActions() z protocol.go (bez legacy "tool"); drift schémy voči
// ModelAction konštantám = fail.
func TestEnvelopeSchemaActionSetSync(t *testing.T) {
	var doc struct {
		OneOf []struct {
			Properties struct {
				Action struct {
					Const string `json:"const"`
				} `json:"action"`
			} `json:"properties"`
		} `json:"oneOf"`
	}
	if err := json.Unmarshal(EnvelopeSchemaJSON(), &doc); err != nil {
		t.Fatalf("EnvelopeSchemaJSON sa nedá parsovať: %v", err)
	}
	got := make(map[string]bool, len(doc.OneOf))
	for _, branch := range doc.OneOf {
		got[branch.Properties.Action.Const] = true
	}
	want := ValidActions()
	if len(got) != len(want) {
		t.Fatalf("schéma má %d akcií (%v), ValidActions() má %d (%v)", len(got), got, len(want), want)
	}
	for _, a := range want {
		if !got[string(a)] {
			t.Fatalf("schéma neobsahuje akciu %q (má %v)", a, got)
		}
	}
	if got[string(actionToolLegacy)] {
		t.Fatalf("schéma obsahuje legacy akciu %q — #87 ju vylučuje", actionToolLegacy)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
