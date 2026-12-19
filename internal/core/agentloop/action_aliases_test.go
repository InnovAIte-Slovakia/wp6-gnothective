// Testy alias tabuľky akcií (AC3): per-alias resolve PRED
// validáciou, payload sa nepretáča (rovnaké tool/args bit-for-bit), kanonické
// mená bez zásahu, neznáme mená (S4 vstup didaktického repairu) prechádzajú
// nerozresolvované a metrický diskriminátor aliasActionHit drží bounded label.
// Čisto in-memory, deterministické — žiadny log scraping ani sieť.
package agentloop

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// TestResolveActionAlias_Table — uzavretá tabuľka aliasov: presne štyri mená
// (invoke/call/call_tool/legacy tool) resolvujú na tool_call vrátane AK1
// normalizovaného tvaru; kanonické akcie a neznáme mená vracajú hit=false.
func TestResolveActionAlias_Table(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    ModelAction
		wantHit bool
	}{
		{"invoke", "invoke", ActionToolCall, true},
		{"call", "call", ActionToolCall, true},
		{"call_tool", "call_tool", ActionToolCall, true},
		{"legacy tool", "tool", ActionToolCall, true},
		{"case fold", "Invoke", ActionToolCall, true},
		{"hyphen fold", "CALL-TOOL", ActionToolCall, true},
		{"whitespace fold", " call_tool ", ActionToolCall, true},
		{"canonical plan", "plan", "", false},
		{"canonical tool_call", "tool_call", "", false},
		{"canonical finding", "finding", "", false},
		{"canonical final_report", "final_report", "", false},
		{"unknown memory_write", "memory_write", "", false},
		{"unknown remember", "remember", "", false},
		{"unknown note", "note", "", false},
		{"unknown toolxyz", "toolxyz", "", false},
		{"empty", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, hit := resolveActionAlias(tc.in)
			if hit != tc.wantHit || got != tc.want {
				t.Fatalf("resolveActionAlias(%q) = (%q,%v), čakám (%q,%v)",
					tc.in, got, hit, tc.want, tc.wantHit)
			}
		})
	}
}

// TestAliasActionLabel_Bounded — metrický label je len kľúč tabuľky; kanonické
// a neznáme mená nemajú label (žiadna nová séria).
func TestAliasActionLabel_Bounded(t *testing.T) {
	cases := map[string]string{
		"invoke":       "invoke",
		"INVOKE":       "invoke",
		"call":         "call",
		"call_tool":    "call_tool",
		"tool":         "tool",
		"tool_call":    "",
		"plan":         "",
		"memory_write": "",
		"":             "",
	}
	for in, want := range cases {
		if got := aliasActionLabel(in); got != want {
			t.Fatalf("aliasActionLabel(%q) = %q, čakám %q", in, got, want)
		}
	}
}

// TestActionAlias_EnvelopeResolvesBeforeValidation — každý alias sa pred
// validáciou resolvuje na tool_call a payload (tool/args) prejde bit-for-bit
// rovnako ako pri kanonickej akcii; raw JSON cesta ostáva raw (extracted=false).
func TestActionAlias_EnvelopeResolvesBeforeValidation(t *testing.T) {
	const payload = `"tool":"loki_query","args":{"query":"up","limit":5}`
	var want ModelResponse
	if err := json.Unmarshal([]byte(`{"action":"tool_call",`+payload+`}`), &want); err != nil {
		t.Fatalf("kanonická obálka sa nenaparsovala: %v", err)
	}
	for _, alias := range []string{"invoke", "call", "call_tool", "tool"} {
		t.Run(alias, func(t *testing.T) {
			raw := `{"action":"` + alias + `",` + payload + `}`
			resp, extracted, discarded, err := parseModelResponseExt(raw)
			if err != nil {
				t.Fatalf("alias %q: parse zlyhal: %v", alias, err)
			}
			if extracted || discarded != 0 {
				t.Fatalf("alias %q: extracted=%v discarded=%d, čakám raw cestu (false,0)",
					alias, extracted, discarded)
			}
			if resp.Action != ActionToolCall {
				t.Fatalf("alias %q: action=%q, čakám %q", alias, resp.Action, ActionToolCall)
			}
			if resp.Tool != want.Tool {
				t.Fatalf("alias %q: tool=%q, čakám %q", alias, resp.Tool, want.Tool)
			}
			if !reflect.DeepEqual(resp.Args, want.Args) {
				t.Fatalf("alias %q: args=%v, čakám %v (payload sa nesmie meniť)",
					alias, resp.Args, want.Args)
			}
			// Kanonická obálka sa zo serializovaného response nikdy nevráti ako alias.
			out, merr := json.Marshal(resp)
			if merr != nil || !strings.Contains(string(out), `"action":"tool_call"`) {
				t.Fatalf("alias %q: marshal=%s (err=%v), čakám action=tool_call", alias, out, merr)
			}
		})
	}
}

// TestActionAlias_PayloadNotRemapped — substitúcia je LEN meno akcie: chýbajúce
// tool pole zlyhá normálnou validáciou (repair cesta), payload kľúče sa
// nepremenúvajú (args s kľúčmi "tool"/"action" ostávajú doslova).
func TestActionAlias_PayloadNotRemapped(t *testing.T) {
	_, _, _, err := parseModelResponseExt(`{"action":"invoke"}`)
	var env *ErrInvalidEnvelope
	if !errors.As(err, &env) {
		t.Fatalf("invoke bez tool: err=%v, čakám *ErrInvalidEnvelope", err)
	}
	if env.Field != "tool" {
		t.Fatalf("invoke bez tool: Field=%q, čakám \"tool\" (validácia beží na tool_call)", env.Field)
	}

	resp, _, _, err := parseModelResponseExt(`{"action":"call","tool":"loki_query","args":{"tool":"inner","action":"finding"}}`)
	if err != nil {
		t.Fatalf("call s payloadom: %v", err)
	}
	wantArgs := map[string]any{"tool": "inner", "action": "finding"}
	if !reflect.DeepEqual(resp.Args, wantArgs) {
		t.Fatalf("args=%v, čakám %v (kľúče payloadu sa nesmú remapovať)", resp.Args, wantArgs)
	}
}

// TestActionAlias_UnknownPassesThroughUnresolved — neznáme mená (S4 vstup:
// memory_write/remember/note) sa NERESOLVUJÚ: žiadny alias hit a chyba nesie
// PÔVODNÝ názov pre didaktický repair.
func TestActionAlias_UnknownPassesThroughUnresolved(t *testing.T) {
	for _, unknown := range []string{"memory_write", "remember", "note"} {
		t.Run(unknown, func(t *testing.T) {
			if canonical, hit := resolveActionAlias(unknown); hit || canonical != "" {
				t.Fatalf("%q sa nesmie resolvovať: (%q,%v)", unknown, canonical, hit)
			}
			_, _, _, err := parseModelResponseExt(`{"action":"` + unknown + `","tool":"loki_query"}`)
			if err == nil || !strings.Contains(err.Error(), unknown) {
				t.Fatalf("%q: err=%v, čakám unknown-action chybu s pôvodným názvom", unknown, err)
			}
		})
	}
}

// TestAliasActionHit_Discriminator — post-hoc metrický diskriminátor: alias sa
// počíta LEN keď je v action poli (nie v payloade), funguje aj pre extrahovaný
// fenced JSON, a nikdy pre kanonické/neznáme akcie, XML ani prózu.
func TestAliasActionHit_Discriminator(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
		hit  bool
	}{
		{"invoke", `{"action":"invoke","tool":"loki_query"}`, "invoke", true},
		{"normalized call_tool", `{"action":"CALL-TOOL","tool":"x"}`, "call_tool", true},
		{"legacy tool", `{"action":"tool","tool":"x"}`, "tool", true},
		{"canonical tool_call", `{"action":"tool_call","tool":"x"}`, "", false},
		{"alias only in payload", `{"action":"tool_call","tool":"invoke","args":{"call":"x"}}`, "", false},
		{"unknown action", `{"action":"memory_write","tool":"x"}`, "", false},
		{"fenced alias", "```json\n{\"action\":\"call\",\"tool\":\"x\"}\n```", "call", true},
		{"xml envelope", `<tool_call><invoke name="tool_call"><parameter name="args">{"x":1}</parameter></invoke></tool_call>`, "", false},
		{"prose", "No envelope here.", "", false},
		{"empty", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, hit := aliasActionHit(tc.raw)
			if got != tc.want || hit != tc.hit {
				t.Fatalf("aliasActionHit(%q) = (%q,%v), čakám (%q,%v)", tc.raw, got, hit, tc.want, tc.hit)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
