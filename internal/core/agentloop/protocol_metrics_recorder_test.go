// (D3) — gnothective_protocol_parse_failed_total{model,role,class} a
// gnothective_protocol_xml_converted_total{model,role} seam testy. Overujú
// bounded failure taxonómiu (free_text/malformed_json/truncated — XML tu
// zámerne NIE je, konverzia je success), že XML konverzný counter emituje len
// pre XML-signature output (valid JSON ani próza nikdy) a že nil seam je
// no-op (nil-seam kultúra). Bez LLM/httptest — seam je pure nad raw stringom.
package agentloop

import (
	"context"
	"errors"
	"testing"
)

// fakeProtocolRecorder — capture volaní ProtocolParseRecorder (seam je
// one-way; testy overujú počet + label hodnoty).
type fakeProtocolRecorder struct {
	failed    []protocolFailedCall
	converted []protocolConvertedCall
	dsml      []protocolConvertedCall
	alias     []string
	unknown   []string
	didactic  int
}

type protocolFailedCall struct{ model, role, class string }

type protocolConvertedCall struct{ model, role string }

func (f *fakeProtocolRecorder) RecordParseFailed(_ context.Context, model, role, class string) {
	f.failed = append(f.failed, protocolFailedCall{model: model, role: role, class: class})
}

func (f *fakeProtocolRecorder) RecordXMLConverted(_ context.Context, model, role string) {
	f.converted = append(f.converted, protocolConvertedCall{model: model, role: role})
}

func (f *fakeProtocolRecorder) RecordDSMLConverted(_ context.Context, model, role string) {
	f.dsml = append(f.dsml, protocolConvertedCall{model: model, role: role})
}

func (f *fakeProtocolRecorder) RecordAliasHit(alias string) {
	f.alias = append(f.alias, alias)
}

func (f *fakeProtocolRecorder) RecordUnknownAction(action string) {
	f.unknown = append(f.unknown, action)
}

func (f *fakeProtocolRecorder) RecordDidacticRepairSuccess() {
	f.didactic++
}

// freeTextErr — ErrFreeTextResponse tak, ako ho vyrába parseModelResponseExt
// fallthrough (wrap pôvodného JSON envelope erroru; Error() deleguje).
func freeTextErr() error {
	return &ErrFreeTextResponse{Err: invalidJSONEnvelope(errors.New("invalid character 'H' looking for beginning of value"))}
}

// TestProtocolParseFailedClass_Taxonomy — bounded trojica tried: free-text je
// vlastná trieda, truncation reuse presne tú istú hranicu ako truncation gate
// (truncatedInput: nevybalansované zátvorky ALEBO kanonický JSON error text),
// všetko ostatné = malformed_json.
func TestProtocolParseFailedClass_Taxonomy(t *testing.T) {
	cases := []struct {
		name string
		err  error
		raw  string
		want string
	}{
		{"free_text", freeTextErr(), "Here is my answer: nothing found.", ProtocolParseClassFreeText},
		{"truncated_unbalanced", &ErrInvalidEnvelope{Field: "action", Detail: "invalid JSON: unexpected end of JSON input"}, `{"action":"tool_call","args":{`, ProtocolParseClassTruncated},
		{"truncated_canonical_text", &ErrInvalidEnvelope{Field: "action", Detail: "invalid JSON: unexpected end of JSON input"}, `{"action":"plan"}`, ProtocolParseClassTruncated},
		{"malformed_envelope", &ErrInvalidEnvelope{Field: "action", Detail: "missing"}, `{"tool":"loki_query"}`, ProtocolParseClassMalformedJSON},
		{"malformed_prose", errors.New("invalid envelope"), "no json here", ProtocolParseClassMalformedJSON},
		{"malformed_xml_fallthrough", &ErrInvalidEnvelope{Field: "action", Detail: "missing"}, `<tool_call><invoke name="a"><parameter name="b">1</parameter></invoke></tool_call>`, ProtocolParseClassMalformedJSON},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := protocolParseFailedClass(tc.err, tc.raw); got != tc.want {
				t.Fatalf("class = %q, čakám %q (bounded slovník sa rozišiel)", got, tc.want)
			}
		})
	}
}

// TestRecordProtocolParseFailed_EmitsBoundedClass — failure site emituje jednu
// observáciu s model+role kontextom a bounded class labelom.
func TestRecordProtocolParseFailed_EmitsBoundedClass(t *testing.T) {
	f := &fakeProtocolRecorder{}
	l := &AgentLoop{protocolRec: f}
	l.recordProtocolParseFailed(context.Background(), "deepseek-v4.1-flash", "search", freeTextErr(), "Here is my answer.")
	if len(f.failed) != 1 {
		t.Fatalf("počet failure observácií = %d, čakám 1", len(f.failed))
	}
	got := f.failed[0]
	if got.model != "deepseek-v4.1-flash" || got.role != "search" || got.class != ProtocolParseClassFreeText {
		t.Fatalf("observácia = %+v, čakám model=deepseek-v4.1-flash role=search class=%s", got, ProtocolParseClassFreeText)
	}
}

// TestRecordProtocolXMLConverted_XMLSignatureOnly — success counter emituje len
// pre XML-signature output: valid JSON (aj keď v stringu spomína XML tokeny) a
// próza sa NIKDY nepočítajú (post-hoc diskriminátor = xmlEnvelopeSignature).
func TestRecordProtocolXMLConverted_XMLSignatureOnly(t *testing.T) {
	f := &fakeProtocolRecorder{}
	l := &AgentLoop{protocolRec: f}
	ctx := context.Background()

	xmlRaw := `<tool_call><invoke name="tool_call"><parameter name="args">{"tool":"refetch_evidence"}</parameter></invoke></tool_call>`
	l.recordProtocolXMLConverted(ctx, "deepseek-v4.1-flash", "lead", xmlRaw)
	if len(f.converted) != 1 {
		t.Fatalf("počet XML konverzných observácií = %d, čakám 1", len(f.converted))
	}
	if got := f.converted[0]; got.model != "deepseek-v4.1-flash" || got.role != "lead" {
		t.Fatalf("observácia = %+v, čakám model=deepseek-v4.1-flash role=lead", got)
	}

	// valid JSON, ktorý vo vnútri stringu obsahuje XML tokeny — NIE je XML obálka.
	validJSON := `{"action":"tool_call","tool":"loki_query","args":{"q":"<invoke name=\"x\"><parameter name=\"y\">1</parameter></invoke>"}}`
	l.recordProtocolXMLConverted(ctx, "m", "lead", validJSON)
	// próza bez XML.
	l.recordProtocolXMLConverted(ctx, "m", "lead", "No envelope here, just prose.")
	// XML bez <parameter> (signature vyžaduje invoke+parameter pár).
	l.recordProtocolXMLConverted(ctx, "m", "lead", `<tool_call><invoke name="tool_call"></invoke></tool_call>`)
	if len(f.converted) != 1 {
		t.Fatalf("počet XML konverzných observácií = %d po non-XML vstupoch, čakám 1", len(f.converted))
	}
}

// TestRecordProtocolDSMLConverted_DSMLSignatureOnly — DSML success counter
// (AC2) emituje LEN pre DSML-signature output: DSML surovina → dsml
// observácia a ŽIADNA xml; XML surovina → xml observácia a ŽIADNA dsml
// (diskriminátory sú vzájomne výlučné); valid JSON ani próza s tokenom → nič.
func TestRecordProtocolDSMLConverted_DSMLSignatureOnly(t *testing.T) {
	f := &fakeProtocolRecorder{}
	l := &AgentLoop{protocolRec: f}
	ctx := context.Background()

	l.recordProtocolDSMLConverted(ctx, "deepseek-v4.1-flash", "search", dsmlLiveBlock)
	if len(f.dsml) != 1 {
		t.Fatalf("počet DSML konverzných observácií = %d, čakám 1", len(f.dsml))
	}
	if got := f.dsml[0]; got.model != "deepseek-v4.1-flash" || got.role != "search" {
		t.Fatalf("observácia = %+v, čakám model=deepseek-v4.1-flash role=search", got)
	}
	// DSML vstup NESMIE zapnúť XML counter (vzájomná výlučnosť diskriminátorov).
	l.recordProtocolXMLConverted(ctx, "deepseek-v4.1-flash", "search", dsmlLiveBlock)
	if len(f.converted) != 0 {
		t.Fatalf("počet XML observácií po DSML vstupe = %d, čakám 0", len(f.converted))
	}

	// XML surovina NESMIE zapnúť DSML counter.
	xmlRaw := `<tool_call><invoke name="tool_call"><parameter name="args">{"tool":"refetch_evidence"}</parameter></invoke></tool_call>`
	l.recordProtocolDSMLConverted(ctx, "m", "lead", xmlRaw)
	l.recordProtocolXMLConverted(ctx, "m", "lead", xmlRaw)
	if len(f.dsml) != 1 || len(f.converted) != 1 {
		t.Fatalf("dsml=%d xml=%d po XML vstupe, čakám dsml=1 xml=1", len(f.dsml), len(f.converted))
	}

	// valid JSON (aj s DSML tokenom v stringu) → žiadny konverzný counter.
	validJSON := `{"action":"finding","finding":"použitý ｜DSML｜ token v tele"}`
	l.recordProtocolDSMLConverted(ctx, "m", "lead", validJSON)
	// próza s tokenom bez otváracej značky → žiadny DSML counter.
	l.recordProtocolDSMLConverted(ctx, "m", "lead", "Model spomína ｜DSML｜ token v próze.")
	if len(f.dsml) != 1 {
		t.Fatalf("počet DSML observácií = %d po non-DSML vstupoch, čakám 1", len(f.dsml))
	}
}

// TestRecordProtocolAliasHit_AliasOnly — (AC3): alias counter
// emituje LEN keď action pole použilo alias meno; kanonická akcia (aj keď
// payload obsahuje aliasové slová) a neznáma akcia NIKDY (bounded label).
func TestRecordProtocolAliasHit_AliasOnly(t *testing.T) {
	f := &fakeProtocolRecorder{}
	l := &AgentLoop{protocolRec: f}

	l.recordProtocolAliasHit(`{"action":"invoke","tool":"loki_query"}`)
	l.recordProtocolAliasHit(`{"action":"tool","tool":"x"}`)
	if len(f.alias) != 2 || f.alias[0] != "invoke" || f.alias[1] != "tool" {
		t.Fatalf("alias observácie = %v, čakám [invoke tool]", f.alias)
	}
	l.recordProtocolAliasHit(`{"action":"tool_call","tool":"invoke","args":{"call":"x"}}`)
	l.recordProtocolAliasHit(`{"action":"memory_write","tool":"x"}`)
	l.recordProtocolAliasHit("No envelope here.")
	if len(f.alias) != 2 {
		t.Fatalf("alias observácie = %v po non-alias vstupoch, čakám 2", f.alias)
	}
}

// TestProtocolRecorder_NilSeamNoOp — nil recorder = tichý no-op (nil-seam
// kultúra): žiadna panika, žiadna observácia.
func TestProtocolRecorder_NilSeamNoOp(t *testing.T) {
	l := &AgentLoop{}
	ctx := context.Background()
	l.recordProtocolParseFailed(ctx, "m", "lead", errors.New("x"), "{")
	l.recordProtocolXMLConverted(ctx, "m", "lead", `<tool_call><invoke name="a"><parameter name="b">1</parameter></invoke></tool_call>`)
	l.recordProtocolDSMLConverted(ctx, "m", "lead", dsmlLiveBlock)
	l.recordProtocolAliasHit(`{"action":"invoke","tool":"x"}`)
	l.recordDidacticRepairOutcome(repairFailure{Field: "action", Detail: `unknown action "memory_write"`},
		&ModelResponse{Action: ActionFinding}, nil)
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
