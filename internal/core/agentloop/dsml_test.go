// Testy DSML obálky tolerance (#332): pure predikát, tolerantný scanner
// a konverzia na ModelResponse + integrácia v parseModelResponseExt. Čisto
// in-memory, deterministické — žiadny log scraping ani sieť.
package agentloop

import (
	"encoding/json"
	"strings"
	"testing"
)

// dsmlLiveDrift — VERBATIM otvorená časť live vzorky z: skrátené
// meno bloku "calls", medzera za tokenom na každej značke a parameter s
// atribútom string="true".
const dsmlLiveDrift = `<｜DSML｜ calls>
<｜DSML｜ invoke name="call_agent">
<｜DSML｜ parameter name="type" string="true">skip</｜DSML｜ parameter>`

// dsmlLiveBlock — tá istá live vzorka doplnená na well-formed blok (happy path
// aj integračný test).
const dsmlLiveBlock = dsmlLiveDrift + `
</｜DSML｜ invoke>
</｜DSML｜ calls>`

// dsmlCanonicalBlock — kanonický tvar bez medzier a s plným menom bloku.
const dsmlCanonicalBlock = `<｜DSML｜tool_calls><｜DSML｜invoke name="loki_query"><｜DSML｜parameter name="args" string="false">{"query":"up","limit":5}</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`

// dsmlToolExpectation — očakávanie konverzie na tool_call obálku.
type dsmlToolExpectation struct {
	name         string
	raw          string
	wantTool     string
	wantArgsJSON string
}

// checkDSMLArgs — args sa musia zhodovať s očakávaným JSON textom.
func checkDSMLArgs(t *testing.T, got map[string]any, wantJSON string) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil || string(raw) != wantJSON {
		t.Fatalf("args=%s (err=%v), čakám %s", raw, err, wantJSON)
	}
}

// runDSMLToolCases — spoločný runner tabuliek tool_call konverzie: každý
// prípad musí skonvertovať na platnú obálku s očakávaným tool a args.
func runDSMLToolCases(t *testing.T, cases []dsmlToolExpectation) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, ok := convertDSMLEnvelope(tc.raw)
			if !ok {
				t.Fatalf("%s: convertDSMLEnvelope=false, čakám konverziu", tc.name)
			}
			if resp.Action != ActionToolCall || resp.Tool != tc.wantTool {
				t.Fatalf("%s: action=%q tool=%q, čakám tool_call/%q", tc.name, resp.Action, resp.Tool, tc.wantTool)
			}
			checkDSMLArgs(t, resp.Args, tc.wantArgsJSON)
		})
	}
}

// dsmlActionExpectation — očakávanie akčného mapovania invoke@name.
type dsmlActionExpectation struct {
	name        string
	raw         string
	wantAction  ModelAction
	wantTool    string
	wantFinding string
	wantStmt    string
}

// checkDSMLActionPayload — polia akcie (finding/final_report) podľa očakávania.
func checkDSMLActionPayload(t *testing.T, want dsmlActionExpectation, resp *ModelResponse) {
	t.Helper()
	if want.wantFinding != "" && resp.Finding != want.wantFinding {
		t.Fatalf("finding=%q, čakám %q", resp.Finding, want.wantFinding)
	}
	if want.wantStmt == "" {
		return
	}
	if resp.FinalReport == nil || resp.FinalReport.RootCause.Statement != want.wantStmt {
		t.Fatalf("final_report=%+v, čakám statement %q", resp.FinalReport, want.wantStmt)
	}
}

// runDSMLActionCases — spoločný runner akčného mapovania: každý prípad musí
// skonvertovať na platnú obálku s očakávanou akciou a jej poľom.
func runDSMLActionCases(t *testing.T, cases []dsmlActionExpectation) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, ok := convertDSMLEnvelope(tc.raw)
			if !ok {
				t.Fatalf("%s: convertDSMLEnvelope=false, čakám konverziu", tc.name)
			}
			if resp.Action != tc.wantAction || resp.Tool != tc.wantTool {
				t.Fatalf("%s: action=%q tool=%q, čakám %q/%q", tc.name, resp.Action, resp.Tool, tc.wantAction, tc.wantTool)
			}
			checkDSMLActionPayload(t, tc, resp)
		})
	}
}

// dsmlParseExpectation — očakávanie úspešného parseModelResponseExt.
type dsmlParseExpectation struct {
	name         string
	raw          string
	wantAction   ModelAction
	wantTool     string
	wantArgsJSON string
}

// runDSMLParseSuccess — každý prípad musí prejsť parseModelResponseExt bez
// chyby, bez JSON extrakcie (extracted=false, discarded=0) a s očakávanou
// akciou/tool/args.
func runDSMLParseSuccess(t *testing.T, cases []dsmlParseExpectation) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, extracted, discarded, err := parseModelResponseExt(tc.raw)
			if err != nil {
				t.Fatalf("%s: neočakávaná chyba: %v", tc.name, err)
			}
			if extracted || discarded != 0 {
				t.Fatalf("%s: extracted=%v discarded=%d, čakám false/0 (konverzia nie je JSON extrakcia)", tc.name, extracted, discarded)
			}
			if resp.Action != tc.wantAction || resp.Tool != tc.wantTool {
				t.Fatalf("%s: resp=%+v, čakám action=%q tool=%q", tc.name, resp, tc.wantAction, tc.wantTool)
			}
			checkDSMLArgs(t, resp.Args, tc.wantArgsJSON)
		})
	}
}

// checkDSMLGreenPathParse — validný JSON musí prejsť green path: bez chyby,
// bez extrakcie a s očakávanou akciou.
func checkDSMLGreenPathParse(t *testing.T, raw string, wantAction ModelAction) {
	t.Helper()
	resp, extracted, discarded, err := parseModelResponseExt(raw)
	if err != nil {
		t.Fatalf("neočakávaná chyba: %v", err)
	}
	if extracted || discarded != 0 {
		t.Fatalf("extracted=%v discarded=%d, čakám false/0 (green path)", extracted, discarded)
	}
	if resp == nil || resp.Action != wantAction {
		t.Fatalf("resp=%+v, čakám action=%q", resp, wantAction)
	}
}

// dsmlFallThroughCase — prípad, ktorý musí prepadnúť na pôvodnú error cestu.
type dsmlFallThroughCase struct {
	name            string
	raw             string
	wantErrContains string
}

// runDSMLFallThrough — každý prípad musí zlyhať pôvodnou chybou (fail-closed):
// nil resp, žiadna JSON extrakcia, text chyby z pôvodnej cesty.
func runDSMLFallThrough(t *testing.T, cases []dsmlFallThroughCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, extracted, discarded, err := parseModelResponseExt(tc.raw)
			if err == nil {
				t.Fatalf("%s: err=nil, čakám pôvodnú chybu (fail-closed)", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("%s: err=%v, čakám %q", tc.name, err, tc.wantErrContains)
			}
			if resp != nil || extracted || discarded != 0 {
				t.Fatalf("%s: resp=%+v extracted=%v discarded=%d, čakám nil/false/0", tc.name, resp, extracted, discarded)
			}
		})
	}
}

// TestDSMLEnvelopeSignature_Gate — pure predikát: pozitívny na live drift
// (medzery, blok "calls"), kanonický tvar, všetkých 5 mien bloku a invoke
// spelling "tool"; negatívny na validný JSON, plain XML bez tokenu, prózu
// a prázdny vstup.
func TestDSMLEnvelopeSignature_Gate(t *testing.T) {
	positives := []string{
		dsmlLiveDrift,
		dsmlLiveBlock,
		dsmlCanonicalBlock,
		`<｜DSML｜toolcalls><｜DSML｜invoke name="x"></｜DSML｜invoke></｜DSML｜toolcalls>`,
		`<｜DSML｜tool><｜DSML｜invoke name="x"></｜DSML｜invoke></｜DSML｜tool>`,
		`<｜DSML｜function_calls><｜DSML｜invoke name="x"></｜DSML｜invoke></｜DSML｜function_calls>`,
		`<｜DSML｜tool_calls><｜DSML｜tool name="loki_query"><｜DSML｜parameter name="args" string="false">{"query":"up"}</｜DSML｜parameter></｜DSML｜tool></｜DSML｜tool_calls>`,
		`<｜DSML｜tool_calls><｜DSML｜invoke name="loki_query"><｜DSML｜parameter name="query">up</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
	}
	for _, raw := range positives {
		if !dsmlEnvelopeSignature(raw) {
			t.Fatalf("dsmlEnvelopeSignature(%q)=false, čakám true", raw)
		}
	}
	negatives := []string{
		`{"action":"plan"}`,
		`{"action":"finding","finding":"<｜DSML｜tool_calls>"}`,
		`<tool_call><invoke name="tool_call"><parameter name="args">{}</parameter></invoke></tool_call>`,
		"Model používa ｜DSML｜ token v próze bez značky.",
		"Here is my answer without any envelope.",
		"",
		"   \n\t ",
		"<html><body>hi</body></html>",
	}
	for _, raw := range negatives {
		if dsmlEnvelopeSignature(raw) {
			t.Fatalf("dsmlEnvelopeSignature(%q)=true, čakám false", raw)
		}
	}
	if xmlEnvelopeSignature(dsmlLiveBlock) {
		t.Fatalf("xmlEnvelopeSignature(dsmlLiveBlock)=true — DSML nesmie prejsť cez XML gate")
	}
}

// TestConvertDSMLEnvelope_ToolCallConversion — konverzia tool_call obálky: live
// drift blok, kanonický blok, JSON parameter s string="false", chýbajúci
// atribút (JSON aj literal fallback), string="true" literál, ktorý vyzerá ako
// JSON, a literál so špeciálnymi znakmi vrátane plnoširokej zvislej čiary.
func TestConvertDSMLEnvelope_ToolCallConversion(t *testing.T) {
	runDSMLToolCases(t, []dsmlToolExpectation{
		{
			name:         "live drift blok (calls, string=true)",
			raw:          dsmlLiveBlock,
			wantTool:     "call_agent",
			wantArgsJSON: `{"type":"skip"}`,
		},
		{
			name:         "kanonický blok, args objekt string=false",
			raw:          dsmlCanonicalBlock,
			wantTool:     "loki_query",
			wantArgsJSON: `{"limit":5,"query":"up"}`,
		},
		{
			name:         "chýbajúci string atribút → JSON",
			raw:          `<｜DSML｜tool_calls><｜DSML｜invoke name="zabbix_api"><｜DSML｜parameter name="since">3600</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantTool:     "zabbix_api",
			wantArgsJSON: `{"since":3600}`,
		},
		{
			name:         "chýbajúci string atribút → literal fallback",
			raw:          `<｜DSML｜tool_calls><｜DSML｜invoke name="zabbix_api"><｜DSML｜parameter name="host">plain-text</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantTool:     "zabbix_api",
			wantArgsJSON: `{"host":"plain-text"}`,
		},
		{
			name:         "string=true literál, ktorý vyzerá ako JSON",
			raw:          `<｜DSML｜tool_calls><｜DSML｜invoke name="call_agent"><｜DSML｜parameter name="payload" string="true">{"a":1}</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantTool:     "call_agent",
			wantArgsJSON: `{"payload":"{\"a\":1}"}`,
		},
		{
			name:         "literál so špeciálnymi znakmi a ｜",
			raw:          `<｜DSML｜tool_calls><｜DSML｜invoke name="call_agent"><｜DSML｜parameter name="expr" string="true">a ｜ b <c> & "d"</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantTool:     "call_agent",
			wantArgsJSON: `{"expr":"a ｜ b \u003cc\u003e \u0026 \"d\""}`,
		},
	})
}

// TestConvertDSMLEnvelope_FirstInvokeAuthoritative — prvý invoke blok vyhráva,
// ďalšie sa zahadzujú (protokol pripúšťa práve jednu akciu).
func TestConvertDSMLEnvelope_FirstInvokeAuthoritative(t *testing.T) {
	raw := `<｜DSML｜tool_calls>` +
		`<｜DSML｜invoke name="loki_query"><｜DSML｜parameter name="args" string="false">{"query":"up"}</｜DSML｜parameter></｜DSML｜invoke>` +
		`<｜DSML｜invoke name="zabbix_api"><｜DSML｜parameter name="args" string="false">{"host":"a"}</｜DSML｜parameter></｜DSML｜invoke>` +
		`</｜DSML｜tool_calls>`
	resp, ok := convertDSMLEnvelope(raw)
	if !ok {
		t.Fatalf("convertDSMLEnvelope=false, čakám konverziu")
	}
	if resp.Tool != "loki_query" {
		t.Fatalf("tool=%q, čakám prvý invoke loki_query", resp.Tool)
	}
	got, _ := json.Marshal(resp.Args)
	if string(got) != `{"query":"up"}` {
		t.Fatalf("args=%s, čakám {\"query\":\"up\"}", got)
	}
}

// TestConvertDSMLEnvelope_ActionMapping — invoke@name sa mapuje tou istou
// funkciou ako XML cesta: známe akčné slová (finding/final_report/plan, legacy
// "tool") → tá akcia; neznáme meno → tool_call s Tool=meno.
func TestConvertDSMLEnvelope_ActionMapping(t *testing.T) {
	runDSMLActionCases(t, []dsmlActionExpectation{
		{
			name:        "finding",
			raw:         `<｜DSML｜tool_calls><｜DSML｜invoke name="finding"><｜DSML｜parameter name="finding" string="true">x</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantAction:  ActionFinding,
			wantFinding: "x",
		},
		{
			name:       "final_report",
			raw:        `<｜DSML｜tool_calls><｜DSML｜invoke name="final_report"><｜DSML｜parameter name="report" string="false">{"root_cause":{"statement":"s"}}</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantAction: ActionFinalReport,
			wantStmt:   "s",
		},
		{
			name:       "plan",
			raw:        `<｜DSML｜tool_calls><｜DSML｜invoke name="plan"></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantAction: ActionPlan,
		},
		{
			name:       "legacy tool alias s parametrom tool",
			raw:        `<｜DSML｜tool_calls><｜DSML｜invoke name="tool"><｜DSML｜parameter name="tool" string="true">loki_query</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantAction: ActionToolCall,
			wantTool:   "loki_query",
		},
		{
			name:       "neznáme meno → tool_call s Tool=meno",
			raw:        `<｜DSML｜tool_calls><｜DSML｜invoke name="memory_write"><｜DSML｜parameter name="fact" string="true">abc</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantAction: ActionToolCall,
			wantTool:   "memory_write",
		},
	})
}

// TestConvertDSMLEnvelope_MalformedReturnsFalse — ok=false pre truncated
// značku, nevybalansovaný blok, neplatné norenie, chýbajúci invoke, prázdny
// invoke a nerezolvovateľný nástroj — caller ide pôvodnou error cestou.
func TestConvertDSMLEnvelope_MalformedReturnsFalse(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"truncated značka", `<｜DSML｜ calls`},
		{"truncated parameter", `<｜DSML｜tool_calls><｜DSML｜invoke name="call_agent"><｜DSML｜parameter name="type" string="true">skip`},
		{"nevybalansovaný blok", `<｜DSML｜tool_calls><｜DSML｜invoke name="call_agent"><｜DSML｜parameter name="type" string="true">skip</｜DSML｜parameter></｜DSML｜invoke>`},
		{"parameter mimo invoke", `<｜DSML｜tool_calls><｜DSML｜parameter name="x">y</｜DSML｜parameter></｜DSML｜tool_calls>`},
		{"invoke zatvorený počas parametra", `<｜DSML｜tool_calls><｜DSML｜invoke name="x"><｜DSML｜parameter name="a">b</｜DSML｜invoke></｜DSML｜tool_calls>`},
		{"žiadny invoke", `<｜DSML｜tool_calls></｜DSML｜tool_calls>`},
		{"invoke bez parametrov", `<｜DSML｜tool_calls><｜DSML｜invoke name="tool_call"></｜DSML｜invoke></｜DSML｜tool_calls>`},
		{"tool sa nedá rezolvovať", `<｜DSML｜tool_calls><｜DSML｜invoke name="tool_call"><｜DSML｜parameter name="x">y</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`},
		{"próza", "No envelope here."},
		{"prázdny vstup", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if resp, ok := convertDSMLEnvelope(tc.raw); ok {
				t.Fatalf("%s: convertDSMLEnvelope=(%+v, true), čakám (nil, false)", tc.name, resp)
			}
		})
	}
}

// TestParseModelResponseExt_DSMLEnvelopeTolerance — integrácia: DSML obsah
// (aj s úvodnou prózou) sa skonvertuje na platný ModelAction; konverzia nie je
// JSON extrakcia (extracted=false, discarded=0).
func TestParseModelResponseExt_DSMLEnvelopeTolerance(t *testing.T) {
	runDSMLParseSuccess(t, []dsmlParseExpectation{
		{
			name:         "live drift blok s úvodnou prózou",
			raw:          "Pozerám sa na dáta.\n\n" + dsmlLiveBlock + "\n\nHotovo.",
			wantAction:   ActionToolCall,
			wantTool:     "call_agent",
			wantArgsJSON: `{"type":"skip"}`,
		},
		{
			name:         "kanonický blok bez prózy",
			raw:          dsmlCanonicalBlock,
			wantAction:   ActionToolCall,
			wantTool:     "loki_query",
			wantArgsJSON: `{"limit":5,"query":"up"}`,
		},
	})
}

// TestParseModelResponseExt_DSMLFailClosed — truncated DSML aj nevalidná
// štruktúra prepadnú na pôvodnú error cestu; truncation klasifikácia ostáva
// živá (text chyby nezmenený).
func TestParseModelResponseExt_DSMLFailClosed(t *testing.T) {
	runDSMLFallThrough(t, []dsmlFallThroughCase{
		{
			name:            "X1 truncated blok",
			raw:             `<｜DSML｜ calls>` + "\n" + `<｜DSML｜ invoke name="call_agent">` + "\n" + `<｜DSML｜ parameter name="type" string="true">skip`,
			wantErrContains: "invalid JSON",
		},
		{
			name:            "truncated značka",
			raw:             `<｜DSML｜ calls`,
			wantErrContains: "invalid JSON",
		},
		{
			name:            "truncated parameter s JSON telom",
			raw:             `<｜DSML｜tool_calls><｜DSML｜invoke name="loki_query"><｜DSML｜parameter name="args" string="false">{"query":`,
			wantErrContains: "invalid JSON",
		},
		{
			name:            "X2 prázdny invoke",
			raw:             `<｜DSML｜tool_calls><｜DSML｜invoke name="tool_call"></｜DSML｜invoke></｜DSML｜tool_calls>`,
			wantErrContains: "invalid envelope field",
		},
	})
}

// TestParseModelResponseExt_DSMLNeverFiresOnValidJSON — hard gate: validný JSON
// sa NIKDY nekonvertuje, ani keď DSML token nesie ako stringovú hodnotu; green
// path (raw json.Unmarshal) ostáva nedotknutá.
func TestParseModelResponseExt_DSMLNeverFiresOnValidJSON(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantAction ModelAction
	}{
		{"plan", `{"action":"plan"}`, ActionPlan},
		{"tool_call", `{"action":"tool_call","tool":"loki_query","args":{}}`, ActionToolCall},
		{"DSML token len v JSON stringu", `{"action":"finding","finding":"<｜DSML｜tool_calls>"}`, ActionFinding},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if dsmlEnvelopeSignature(tc.raw) {
				t.Fatalf("%s: dsmlEnvelopeSignature=true pre validný JSON, čakám false", tc.name)
			}
			if resp, ok := convertDSMLEnvelope(tc.raw); ok {
				t.Fatalf("%s: convertDSMLEnvelope prekonal validný JSON: %+v", tc.name, resp)
			}
			checkDSMLGreenPathParse(t, tc.raw, tc.wantAction)
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
