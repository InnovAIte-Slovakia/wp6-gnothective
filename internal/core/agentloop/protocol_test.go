// Testy tolerantného parsovania modelovej odpovede (F3/AK3).
// Čisto in-memory, deterministické: testujú PURE extrakčné funkcie
// (extractJSONCandidate/unbalancedJSON) a parseModelResponseExt (vracia príznak
// extrakcie) — žiadne log scraping. Kľúčová vlastnosť: truncation PRED extrakciou.
package agentloop

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// TestParseModelResponseExt_FencedJSON — ```json {…} ``` blok sa parsuje a
// príznak extrakcie je true.
func TestParseModelResponseExt_FencedJSON(t *testing.T) {
	raw := "```json\n{\"action\":\"plan\"}\n```"
	resp, extracted, _, err := parseModelResponseExt(raw)
	if err != nil {
		t.Fatalf("fenced JSON: neočakávaná chyba: %v", err)
	}
	if resp == nil || resp.Action != ActionPlan {
		t.Fatalf("fenced JSON: resp=%+v, čakám action=plan", resp)
	}
	if !extracted {
		t.Fatalf("fenced JSON: extracted=false, čakám true")
	}
}

// TestParseModelResponseExt_GenericFence — generická ``` ohrada (bez json tagu).
func TestParseModelResponseExt_GenericFence(t *testing.T) {
	raw := "```\n{\"action\":\"plan\"}\n```"
	resp, extracted, _, err := parseModelResponseExt(raw)
	if err != nil {
		t.Fatalf("generic fence: neočakávaná chyba: %v", err)
	}
	if resp == nil || resp.Action != ActionPlan {
		t.Fatalf("generic fence: resp=%+v, čakám action=plan", resp)
	}
	if !extracted {
		t.Fatalf("generic fence: extracted=false, čakám true")
	}
}

// TestParseModelResponseExt_ProseWrapped — JSON obalený prózou sa extrahuje
// (prvý `{` … posledný `}`).
func TestParseModelResponseExt_ProseWrapped(t *testing.T) {
	raw := "Here is the JSON: {\"action\":\"finding\",\"finding\":\"x\"} hope that helps"
	resp, extracted, _, err := parseModelResponseExt(raw)
	if err != nil {
		t.Fatalf("prose-wrapped: neočakávaná chyba: %v", err)
	}
	if resp == nil || resp.Action != ActionFinding || resp.Finding != "x" {
		t.Fatalf("prose-wrapped: resp=%+v, čakám finding/x", resp)
	}
	if !extracted {
		t.Fatalf("prose-wrapped: extracted=false, čakám true")
	}
}

// TestParseModelResponseExt_Concatenated — dva konkatenované JSON objekty: berie
// sa IBA prvý (semantics vedúceho call site; objekty sa nemergujú).
func TestParseModelResponseExt_Concatenated(t *testing.T) {
	raw := `{"action":"plan"}{"action":"final_report","final_report":{"root_cause":{"statement":"s"}}}`
	resp, extracted, _, err := parseModelResponseExt(raw)
	if err != nil {
		t.Fatalf("concatenated: neočakávaná chyba: %v", err)
	}
	if resp == nil || resp.Action != ActionPlan {
		t.Fatalf("concatenated: action=%q, čakám plan (prvý objekt)", resp.Action)
	}
	if !extracted {
		t.Fatalf("concatenated: extracted=false, čakám true")
	}
}

// TestParseModelResponseExt_TruncatedFencedNotSwallowed — AK3 ordering: odrezaný
// fenced JSON sa NESMIE prehltnúť extrakciou. Musí vrátiť chybu (nevybalansovaný
// vstup → truncation klasifikácia downstream ostáva živá pre S3).
func TestParseModelResponseExt_TruncatedFencedNotSwallowed(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"unterminated fence", "```json\n{\"action\":\"tool_call\",\"tool\":\"loki\""},
		{"closed fence unbalanced body", "```json\n{\"action\":\"tool_call\",\"tool\":\n```"},
		{"raw truncated object", `{"action":"tool_call","tool":"loki"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, extracted, _, err := parseModelResponseExt(tc.raw)
			if err == nil {
				t.Fatalf("truncated vstup %q: err=nil (extrakcia prehltla truncation), resp=%+v", tc.raw, resp)
			}
			if extracted {
				t.Fatalf("truncated vstup %q: extracted=true, čakám false", tc.raw)
			}
			if !strings.Contains(err.Error(), "invalid JSON") {
				t.Fatalf("truncated vstup %q: err=%v, čakám 'invalid JSON' envelope", tc.raw, err)
			}
		})
	}
}

// TestParseModelResponseExt_AK2FirstObjectExtraction — AK2: ak je
// PRVÝ top-level objekt kompletný, vstup NIE je truncation bez ohľadu na zvyšok —
// extrahuje sa prvý objekt a zvyšné kompletné/truncované objekty sa zahodia
// (extra_objects_discarded). "concatenated then truncated" z (prvý
// objekt + truncovaný druhý) už NIE je chyba: prvý objekt sa rescue-ne.
func TestParseModelResponseExt_AK2FirstObjectExtraction(t *testing.T) {
	cases := []struct {
		name          string
		raw           string
		wantAction    ModelAction
		wantExtracted bool
		wantDiscarded int
	}{
		{
			"balanced concat",
			`{"action":"plan"}{"action":"final_report","final_report":{"root_cause":{"statement":"s"}}}`,
			ActionPlan, true, 1,
		},
		{
			"first balanced + second truncated (issue #136)",
			`{"action":"plan"}{"action":"tool_call","tool":"lo`,
			ActionPlan, true, 1,
		},
		{
			"three balanced objects",
			`{"action":"plan"}{"action":"finding","finding":"f"}{"action":"final_report","final_report":{"root_cause":{"statement":"s"}}}`,
			ActionPlan, true, 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, extracted, discarded, err := parseModelResponseExt(tc.raw)
			if err != nil {
				t.Fatalf("AK2 %q: neočakávaná chyba %v (prvý objekt sa mal rescue-núť)", tc.name, err)
			}
			if extracted != tc.wantExtracted {
				t.Fatalf("AK2 %q: extracted=%v, čakám %v", tc.name, extracted, tc.wantExtracted)
			}
			if resp == nil || resp.Action != tc.wantAction {
				t.Fatalf("AK2 %q: action=%q, čakám %q (prvý objekt)", tc.name, resp.Action, tc.wantAction)
			}
			if discarded != tc.wantDiscarded {
				t.Fatalf("AK2 %q: discarded=%d, čakám %d (extra_objects_discarded)", tc.name, discarded, tc.wantDiscarded)
			}
		})
	}
}

// TestParseModelResponseExt_SingleObjectTruncatedStillError — regresný guard
// (AK2 MUST NOT regress): genuine truncovaný JEDNOOBJEKTOVÝ vstup ostáva
// truncation chyba bez extrakcie (prvý objekt nie je kompletný).
func TestParseModelResponseExt_SingleObjectTruncatedStillError(t *testing.T) {
	resp, extracted, discarded, err := parseModelResponseExt(`{"action":"tool_call","tool":"loki"`)
	if err == nil {
		t.Fatalf("single truncated: err=nil, čakám truncation chybu")
	}
	if extracted {
		t.Fatalf("single truncated: extracted=true, čakám false")
	}
	if discarded != 0 {
		t.Fatalf("single truncated: discarded=%d, čakám 0", discarded)
	}
	if resp != nil {
		t.Fatalf("single truncated: resp=%+v, čakám nil", resp)
	}
}

// TestParseModelResponseExt_AK2FirstObjectInvalidEnvelope — AK2: prvý objekt je
// KOMPLETNÝ JSON, ale obálka je nevalidná (tool_call bez tool) a za ním je ďalší
// objekt → envelope chyba sa surface-uje (extracted=false, err!=nil) a ďalší
// objekt sa započíta ako discarded (nie truncation, nie strata prvého objektu).
func TestParseModelResponseExt_AK2FirstObjectInvalidEnvelope(t *testing.T) {
	raw := `{"action":"tool_call"}{"action":"plan"}`
	resp, extracted, discarded, err := parseModelResponseExt(raw)
	if err == nil {
		t.Fatalf("first invalid + extra: err=nil, čakám envelope chybu")
	}
	if extracted {
		t.Fatalf("first invalid + extra: extracted=true, čakám false")
	}
	if resp != nil {
		t.Fatalf("first invalid + extra: resp=%+v, čakám nil", resp)
	}
	if discarded != 1 {
		t.Fatalf("first invalid + extra: discarded=%d, čakám 1 (druhý objekt zahodený)", discarded)
	}
}

// TestParseModelResponseExt_RawValidNoExtraction — validný raw JSON nevyžaduje
// extrakciu (extracted=false) — behavior-preserving voči pôvodnému parseru.
func TestParseModelResponseExt_RawValidNoExtraction(t *testing.T) {
	_, extracted, _, err := parseModelResponseExt(`{"action":"plan"}`)
	if err != nil {
		t.Fatalf("raw valid: neočakávaná chyba: %v", err)
	}
	if extracted {
		t.Fatalf("raw valid: extracted=true, čakám false")
	}
}

// TestParseModelResponseExt_EnvelopeErrorsNotMasked — validný JSON s nevalidnou
// obálkou naďalej vracia ErrInvalidEnvelope (repair trigger), aj po extrakcii.
func TestParseModelResponseExt_EnvelopeErrorsNotMasked(t *testing.T) {
	// Raw validný, neznáma akcia → envelope error, žiadna extrakcia.
	if _, extracted, _, err := parseModelResponseExt(`{"action":"frobnicate"}`); err == nil || extracted {
		t.Fatalf("unknown action: err=%v extracted=%v, čakám envelope error bez extrakcie", err, extracted)
	}
	// Fenced JSON s neznámou akciou → extrahované, ale Validácia zlyhá.
	raw := "```json\n{\"action\":\"frobnicate\"}\n```"
	if _, _, _, err := parseModelResponseExt(raw); err == nil {
		t.Fatalf("fenced unknown action: err=nil, čakám envelope error")
	}
}

// TestParseModelResponse_WrapperParity — tenký wrapper parseModelResponse
// zachováva pôvodné dvojhodnotové API.
func TestParseModelResponse_WrapperParity(t *testing.T) {
	resp, err := parseModelResponse(`{"action":"plan"}`)
	if err != nil || resp == nil || resp.Action != ActionPlan {
		t.Fatalf("wrapper: resp=%+v err=%v", resp, err)
	}
	if _, err := parseModelResponse(`{not json`); err == nil {
		t.Fatalf("wrapper malformed: err=nil, čakám chybu")
	}
}

// TestExtractJSONCandidate_Pure — pure extrakčná funkcia: vybrané kandidáty.
func TestExtractJSONCandidate_Pure(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"fenced", "```json\n{\"a\":1}\n```", true},
		{"prose", "prefix {\"a\":1} suffix", true},
		{"concatenated", `{"a":1}{"b":2}`, true},
		{"no json", "just prose without braces", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cand, ok := extractJSONCandidate(tc.raw)
			if ok != tc.want {
				t.Fatalf("extractJSONCandidate(%q) ok=%v, čakám %v", tc.raw, ok, tc.want)
			}
			if ok && cand == "" {
				t.Fatalf("extractJSONCandidate(%q) vrátil prázdny kandidát", tc.raw)
			}
		})
	}
}

// TestModelAction_Normalization — AK1: normalizácia tvaru akcie
// pred enum-matchom. Prípady dokumentované v menách: whitespace/hyphen folding,
// case-folding ("TOOL CALL" → tool_call je povolený), leading/trailing medzery,
// legacy "tool"→tool_call, kanonické identity a zamietnutie neznámych/prázdnych
// hodnôt s PÔVODNÝM reťazcom v Detail.
func TestModelAction_Normalization(t *testing.T) {
	cases := []struct {
		name    string
		input   string // hodnota v JSON (bez úvodzoviek)
		want    ModelAction
		wantErr bool
	}{
		{"space fold", `"tool call"`, ActionToolCall, false},
		{"hyphen fold", `"tool-call"`, ActionToolCall, false},
		{"case fold", `"TOOL CALL"`, ActionToolCall, false}, // case-folding povolený
		{"leading trailing space", `" tool_call "`, ActionToolCall, false},
		{"multi space run", `"tool   call"`, ActionToolCall, false},
		{"legacy tool", `"tool"`, ActionToolCall, false},
		{"plan identity", `"plan"`, ActionPlan, false},
		{"finding identity", `"finding"`, ActionFinding, false},
		{"final report identity", `"final_report"`, ActionFinalReport, false},
		{"unknown stays error", `"toolxyz"`, "", true},
		{"empty error", `""`, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var r ModelResponse
			err := json.Unmarshal([]byte(`{"action":`+tc.input+`}`), &r)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("normalizácia(%s): err=nil, čakám ErrInvalidEnvelope", tc.input)
				}
				// Detail musí niesť PÔVODNÝ (nenormalizovaný) reťazec.
				var env *ErrInvalidEnvelope
				if !errors.As(err, &env) || !strings.Contains(err.Error(), tc.input) {
					t.Fatalf("normalizácia(%s): err=%v, čakám original %q v Detail", tc.input, err, tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizácia(%s): neočakávaná chyba %v", tc.input, err)
			}
			if r.Action != tc.want {
				t.Fatalf("normalizácia(%s)=%q, čakám %q", tc.input, r.Action, tc.want)
			}
		})
	}
}

// TestUnbalancedJSON_Pure — pure truncation heuristika (vrátane stringov).
func TestUnbalancedJSON_Pure(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"balanced object", `{"a":1}`, false},
		{"balanced nested", `{"a":{"b":[1,2]}}`, false},
		{"open object", `{"a":1`, true},
		{"extra close", `{"a":1}}`, true},
		{"braces in string ignored", `{"a":"}{"}`, false},
		{"escaped quote in string", `{"a":"\"}{"}`, false},
		{"no braces", "plain text", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := unbalancedJSON(tc.in); got != tc.want {
				t.Fatalf("unbalancedJSON(%q)=%v, čakám %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestHypothesis_EliminatedByJSON — review finding Q7 B7
// hypotheses[] eliminated_by prechádza JSON roundtripom; prázdna hodnota sa
// NEserializuje (omitempty → staré reporty bez kľúča ostávajú čitateľné).
// Issue #204 note 8341 item 5: polarity_refutes bolo zmazané (mŕtve pole) —
// legacy reporty s kľúčom musia ostať čitateľné (encoding/json neznámy kľúč ignoruje).
func TestHypothesis_EliminatedByJSON(t *testing.T) {
	in := Hypothesis{
		ID:           "h1",
		Text:         "DB pool exhaustion",
		Status:       StatusEliminatedAll,
		EvidenceIDs:  []string{"ev-h1"},
		EliminatedBy: []string{"ev-a", "ev-b"},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if want := `"eliminated_by":["ev-a","ev-b"]`; !strings.Contains(string(raw), want) {
		t.Fatalf("JSON %s neobsahuje %s", raw, want)
	}
	var out Hypothesis
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.EliminatedBy) != 2 || out.EliminatedBy[0] != "ev-a" || out.EliminatedBy[1] != "ev-b" {
		t.Fatalf("eliminated_by roundtrip=%v", out.EliminatedBy)
	}

	empty, err := json.Marshal(Hypothesis{ID: "h2", Text: "t", Status: StatusActive})
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	if strings.Contains(string(empty), "eliminated_by") {
		t.Fatalf("prázdne pole sa serializovalo: %s", empty)
	}
}

// TestHypothesis_LegacyPolarityRefutesJSON — note 8341 item 5
// zmazané pole polarity_refutes nesmie rozbiť čítanie starých reportov —
// legacy JSON s kľúčom sa unmarshaluje bez chyby a kľúč sa zahodí.
func TestHypothesis_LegacyPolarityRefutesJSON(t *testing.T) {
	legacy := `{"id":"h1","text":"t","status":"ELIMINATED","evidence_ids":["ev-h1"],` +
		`"eliminated_by":["ev-a"],"polarity_refutes":true}`
	var out Hypothesis
	if err := json.Unmarshal([]byte(legacy), &out); err != nil {
		t.Fatalf("legacy JSON s polarity_refutes: neočakávaná chyba: %v", err)
	}
	if len(out.EliminatedBy) != 1 || out.EliminatedBy[0] != "ev-a" {
		t.Fatalf("legacy eliminated_by=%v", out.EliminatedBy)
	}
	re, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	if strings.Contains(string(re), "polarity_refutes") {
		t.Fatalf("zmazané pole sa re-serializovalo: %s", re)
	}
}

// TestFinalReport_DecisiveEvidenceIDsJSON — B9: decisive_evidence_ids
// je flag-only field (roundtrip + omitempty pri prázdnom zozname).
func TestFinalReport_DecisiveEvidenceIDsJSON(t *testing.T) {
	raw, err := json.Marshal(FinalReport{
		RootCause:           RootCause{Status: StatusProven, Statement: "s"},
		DecisiveEvidenceIDs: []string{"ev-1", "ev-2"},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"decisive_evidence_ids":["ev-1","ev-2"]`) {
		t.Fatalf("JSON %s neobsahuje decisive_evidence_ids", raw)
	}
	var out FinalReport
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.DecisiveEvidenceIDs) != 2 || out.DecisiveEvidenceIDs[1] != "ev-2" {
		t.Fatalf("decisive_evidence_ids roundtrip=%v", out.DecisiveEvidenceIDs)
	}

	empty, err := json.Marshal(FinalReport{RootCause: RootCause{Status: StatusUnresolved, Statement: "s"}})
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	if strings.Contains(string(empty), "decisive_evidence_ids") {
		t.Fatalf("prázdny zoznam sa serializoval: %s", empty)
	}
}

// TestFinalReport_QuoteSupportFlagsJSON — I2 (requirement): JSON kontrakt
// quote_support_flags[] — nil pole kľúč NEobsahuje (staré reporty / serializácia
// bez flagu je bez zmeny tvaru), neprázdne pole roundtripuje všetky hodnoty.
func TestFinalReport_QuoteSupportFlagsJSON(t *testing.T) {
	plain, err := json.Marshal(FinalReport{RootCause: RootCause{Status: StatusUnproven, Statement: "s"}})
	if err != nil {
		t.Fatalf("marshal nil: %v", err)
	}
	if strings.Contains(string(plain), "quote_support_flags") {
		t.Fatalf("nil pole sa serializovalo: %s", plain)
	}

	flags := []QuoteSupportFlag{{
		ClaimIndex: 1,
		EvidenceID: "ev-9",
		Kind:       "quote_does_not_support",
		Quote:      "unrelated quote",
		Reason:     "sharedAnchors=0 sharedNumbers=0 tokenOverlap=0",
	}}
	raw, err := json.Marshal(FinalReport{
		RootCause:         RootCause{Status: StatusUnproven, Statement: "s"},
		QuoteSupportFlags: flags,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"quote_support_flags":[{"claim_index":1,"evidence_id":"ev-9","kind":"quote_does_not_support"`) {
		t.Fatalf("JSON %s neobsahuje quote_support_flags", raw)
	}
	var out FinalReport
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.QuoteSupportFlags) != 1 || out.QuoteSupportFlags[0] != flags[0] {
		t.Fatalf("quote_support_flags roundtrip=%+v", out.QuoteSupportFlags)
	}
}

// TestErrFreeTextResponse_StallReason — free-text klasifikácia musí ísť cez
// explicitnú metódu (StallReasoner seam volá priamo metódu, ak existuje) a
// vracať ROVNAKÚ klasifikáciu ako ErrInvalidEnvelope (protocol_error).
func TestErrFreeTextResponse_StallReason(t *testing.T) {
	inner := &ErrInvalidEnvelope{Field: "action", Detail: "invalid JSON: prose"}
	err := &ErrFreeTextResponse{Err: inner}
	if got, want := err.StallReason(), inner.StallReason(); got != want {
		t.Fatalf("StallReason() = %q, chcem %q (rovnaká klasifikácia ako ErrInvalidEnvelope)", got, want)
	}
	if !errors.Is(err, inner) {
		t.Fatalf("Unwrap reťaz musí viesť na ErrInvalidEnvelope")
	}
}

// TestExtractJSONCandidate_FencedNonObjectJSON — ohrada s platným JSON value,
// ktorý NIE je objekt (číslo/reťazec): próza-brace okno nemá `{`, preto sa
// vracia vnútro ohrady, ak je json.Valid.
func TestExtractJSONCandidate_FencedNonObjectJSON(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "cislo", raw: "```json\n42\n```", want: "42"},
		{name: "retazec", raw: "```json\n\"just-a-string\"\n```", want: `"just-a-string"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cand, ok := extractJSONCandidate(tc.raw)
			if !ok || cand != tc.want {
				t.Fatalf("extractJSONCandidate(%q) = (%q, %v), chcem (%q, true)", tc.raw, cand, ok, tc.want)
			}
		})
	}
}

// TestFencedBlock_Unterminated — neuzavretá ohrada (truncated) nesmie extrahovať:
// (a) otváracia ohrada bez nového riadku, (b) chýbajúca zatváracia ohrada.
func TestFencedBlock_Unterminated(t *testing.T) {
	for _, raw := range []string{"```json {\"action\":\"plan\"}", "```json\n{\"action\":\"plan\"}"} {
		if inner, ok := fencedBlock(raw); ok {
			t.Fatalf("fencedBlock(%q) = (%q, true), chcem (\"\", false) — neuzavretá ohrada", raw, inner)
		}
	}
}

// TestModelAction_UnmarshalJSONNonString — action, ktorý nie je JSON reťazec
// (číslo), musí vrátiť ErrInvalidEnvelope s detailom "not a JSON string".
func TestModelAction_UnmarshalJSONNonString(t *testing.T) {
	var a ModelAction
	err := json.Unmarshal([]byte(`42`), &a)
	var env *ErrInvalidEnvelope
	if !errors.As(err, &env) {
		t.Fatalf("chyba = %T %v, chcem *ErrInvalidEnvelope", err, err)
	}
	if env.Field != "action" || env.Detail != "not a JSON string" {
		t.Fatalf("envelope = %+v, chcem field=action detail='not a JSON string'", env)
	}
}

// TestModelResponseValidate_UnknownAction — neznáma akcia je nevalidná obálka
// (default vetva switchu), detail nesie hodnotu.
func TestModelResponseValidate_UnknownAction(t *testing.T) {
	resp := &ModelResponse{Action: ModelAction("bogus")}
	err := resp.Validate()
	var env *ErrInvalidEnvelope
	if !errors.As(err, &env) {
		t.Fatalf("chyba = %T %v, chcem *ErrInvalidEnvelope", err, err)
	}
	if !strings.Contains(env.Detail, "bogus") {
		t.Fatalf("detail %q neobsahuje akciu", env.Detail)
	}
}

// TestAppendVerdictReason_Accumulator — nil report aj prázdny segment sú no-op;
// segmenty sa akumulujú joinom "; " (deterministické poradie volaní).
func TestAppendVerdictReason_Accumulator(t *testing.T) {
	appendVerdictReason(nil, "x") // nesmie panic
	if got := (&FinalReport{}).VerdictReason; got != "" {
		t.Fatalf("zero report má mať prázdny reason, dostal %q", got)
	}
	r := &FinalReport{}
	appendVerdictReason(r, "")
	if r.VerdictReason != "" {
		t.Fatalf("prázdny segment nesmie nič pridať, dostal %q", r.VerdictReason)
	}
	appendVerdictReason(r, "quorum_disagreement")
	if r.VerdictReason != "quorum_disagreement" {
		t.Fatalf("prvý segment = %q", r.VerdictReason)
	}
	appendVerdictReason(r, "phantom_claims_downgraded")
	if want := "quorum_disagreement; phantom_claims_downgraded"; r.VerdictReason != want {
		t.Fatalf("akumulácia = %q, chcem %q", r.VerdictReason, want)
	}
}

// TestFinalReportVerdictReasonJSONOmitEmpty — review finding (#218 nález 2/AK-2)
// verdict_reason je omitempty — report bez dôvodu kľúč nenesie (spätná
// kompatibilita starých reportov), report s dôvodom ho serializuje.
func TestFinalReportVerdictReasonJSONOmitEmpty(t *testing.T) {
	b, err := json.Marshal(FinalReport{RootCause: RootCause{Status: StatusUnresolved}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), "verdict_reason") {
		t.Fatalf("prázdny VerdictReason sa nesmie serializovať: %s", b)
	}
	b, err = json.Marshal(FinalReport{
		RootCause:     RootCause{Status: StatusUnresolved},
		VerdictReason: "quorum verifier failed: transport",
	})
	if err != nil {
		t.Fatalf("marshal s reason: %v", err)
	}
	if !strings.Contains(string(b), `"verdict_reason":"quorum verifier failed: transport"`) {
		t.Fatalf("VerdictReason sa musí serializovať: %s", b)
	}
}

// TestDegradedKindContract — review finding (#218 nález 8/D2): bounded enum
// degraded_kind je JSON kontrakt (report.json) — hodnoty sa pinujú presne,
// prázdna hodnota sa neserializuje (staré reporty bez kľúča zostávajú validné).
func TestDegradedKindContract(t *testing.T) {
	want := map[string]string{
		DegradedKindQuorumChainCollision:         "quorum_chain_collision",
		DegradedKindVerifierUnsupportedRejection: "verifier_unsupported_rejection",
		DegradedKindVerifierDegraded:             "verifier_degraded",
		DegradedKindVerifierFailed:               "verifier_failed",
		DegradedKindBudgetExhausted:              "budget_exhausted",
	}
	for got, exp := range want {
		if got != exp {
			t.Fatalf("DegradedKind konštanta = %q, čakám %q", got, exp)
		}
	}
	b, err := json.Marshal(FinalReport{Degraded: true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), "degraded_kind") {
		t.Fatalf("prázdny DegradedKind sa nesmie serializovať: %s", b)
	}
	b, err = json.Marshal(FinalReport{Degraded: true, DegradedKind: DegradedKindVerifierFailed})
	if err != nil {
		t.Fatalf("marshal s kind: %v", err)
	}
	if !strings.Contains(string(b), `"degraded_kind":"verifier_failed"`) {
		t.Fatalf("DegradedKind sa musí serializovať: %s", b)
	}
}

// TestParseModelResponseExt_ExtractedInvalidEnvelopeSurfaced — próza-obal
// obsahuje parsovateľný JSON s PLATNOU akciou, ale nevalidnou obálkou (tool_call
// bez tool): chyba obálky sa surface-uje (nie pôvodná raw JSON chyba).
func TestParseModelResponseExt_ExtractedInvalidEnvelopeSurfaced(t *testing.T) {
	resp, extracted, discarded, err := parseModelResponseExt(`Here you go: {"action":"tool_call"}`)
	if resp != nil || extracted || discarded != 0 {
		t.Fatalf("resp=%+v extracted=%v discarded=%d, chcem nil/false/0", resp, extracted, discarded)
	}
	var env *ErrInvalidEnvelope
	if !errors.As(err, &env) {
		t.Fatalf("chyba = %T %v, chcem *ErrInvalidEnvelope", err, err)
	}
	if env.Field != "tool" {
		t.Fatalf("envelope field = %q, chcem 'tool' (validácia extrahovaného JSONu)", env.Field)
	}
}

// TestCountExtraJSONValues_FirstValueIncomplete — vstup bez jediného
// kompletného top-level value → 0 (caller už overil prvý objekt; defenzívna
// vetva nesmie panikovať ani počítať).
func TestCountExtraJSONValues_FirstValueIncomplete(t *testing.T) {
	if got := countExtraJSONValues("not json at all"); got != 0 {
		t.Fatalf("countExtraJSONValues(non-JSON) = %d, chcem 0", got)
	}
}

// TestParseModelResponseExt_XMLEnvelopeTolerance —: tolerancia
// Claude-style XML obálky (konverzia na ModelResponse v parseModelResponseExt,
// seam pred AK2). S1 = OBSERVED fragment z post-deploy auditu A:84 (v zdroji
// elidovaný, tu minimálne doplnený na dekódovateľný tvar); S2–S5 a shortcut =
// DERIVED shape z ai_docs/tasks/TASK-2026-11-27-issues-330-326/evidence/
// xml-samples.md — NIE sú zachytená produkčná prevádzka. X1–X2 = fail-closed
// (pôvodná error cesta textovo nezmenená).
func TestParseModelResponseExt_XMLEnvelopeTolerance(t *testing.T) {
	cases := []struct {
		name            string
		raw             string
		wantAction      ModelAction
		wantTool        string
		wantFinding     string
		wantArgsJSON    string
		wantErr         bool
		wantErrContains string
	}{
		{
			name:         "S1 OBSERVED fragment (doplnený na dekódovateľný tvar)",
			raw:          `<tool_call><invoke name="tool_call"><parameter name="args">{"tool":"refetch_evidence","args":{"evidence_id":"E7"}}</parameter></invoke></tool_call>`,
			wantAction:   ActionToolCall,
			wantTool:     "refetch_evidence",
			wantArgsJSON: `{"args":{"evidence_id":"E7"}}`,
		},
		{
			name: "S2 DERIVED fenced XML obálka",
			raw: "```xml\n<tool_call>\n<invoke name=\"tool_call\">\n" +
				"<parameter name=\"args\">{\"tool\":\"refetch_evidence\",\"args\":{\"evidence_id\":\"E7\"}}</parameter>\n" +
				"</invoke>\n</tool_call>\n```",
			wantAction:   ActionToolCall,
			wantTool:     "refetch_evidence",
			wantArgsJSON: `{"args":{"evidence_id":"E7"}}`,
		},
		{
			name:         "S3 DERIVED bare XML (jednoriadkový)",
			raw:          `<tool_call><invoke name="tool_call"><parameter name="args">{"tool":"loki_query","args":{"query":"{app=\"gnothective\"}"}}</parameter></invoke></tool_call>`,
			wantAction:   ActionToolCall,
			wantTool:     "loki_query",
			wantArgsJSON: `{"args":{"query":"{app=\"gnothective\"}"}}`,
		},
		{
			name:         "S4 DERIVED invoke@name = tool + named parametre",
			raw:          `<tool_call><invoke name="refetch_evidence"><parameter name="evidence_id">E7</parameter></invoke></tool_call>`,
			wantAction:   ActionToolCall,
			wantTool:     "refetch_evidence",
			wantArgsJSON: `{"evidence_id":"E7"}`,
		},
		{
			name:         "S5 DERIVED dva invoke bloky — prvý vyhráva",
			raw:          `<tool_call><invoke name="loki_query"><parameter name="args">{"query":"up"}</parameter></invoke><invoke name="zabbix_api"><parameter name="args">{"host":"a"}</parameter></invoke></tool_call>`,
			wantAction:   ActionToolCall,
			wantTool:     "loki_query",
			wantArgsJSON: `{"query":"up"}`,
		},
		{
			name:        "DERIVED parameter body je kompletná ModelResponse (shortcut C3)",
			raw:         `<tool_call><invoke name="tool_call"><parameter name="args">{"action":"finding","finding":"x"}</parameter></invoke></tool_call>`,
			wantAction:  ActionFinding,
			wantFinding: "x",
		},
		{
			name:            "X1 truncated XML (odrezané JSON telo) — fail-closed",
			raw:             `<tool_call><invoke name="tool_call"><parameter name="args">{"tool":`,
			wantErr:         true,
			wantErrContains: "invalid JSON",
		},
		{
			name:            "X2 prázdny invoke (bez parametrov) — fail-closed",
			raw:             `<tool_call><invoke name="tool_call"></invoke></tool_call>`,
			wantErr:         true,
			wantErrContains: "invalid envelope field",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, extracted, discarded, err := parseModelResponseExt(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("%s: err=nil, čakám pôvodnú chybu (fail-closed)", tc.name)
				}
				if !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Fatalf("%s: err=%v, čakám %q (pôvodná error cesta)", tc.name, err, tc.wantErrContains)
				}
				if resp != nil || extracted || discarded != 0 {
					t.Fatalf("%s: resp=%+v extracted=%v discarded=%d, čakám nil/false/0", tc.name, resp, extracted, discarded)
				}
				return
			}
			if err != nil {
				t.Fatalf("%s: neočakávaná chyba: %v", tc.name, err)
			}
			if verr := resp.Validate(); verr != nil {
				t.Fatalf("%s: Validate()=%v, čakám platnú obálku", tc.name, verr)
			}
			if extracted {
				t.Fatalf("%s: extracted=true, čakám false (C10: XML konverzia nie je JSON extrakcia)", tc.name)
			}
			if resp.Action != tc.wantAction {
				t.Fatalf("%s: action=%q, čakám %q", tc.name, resp.Action, tc.wantAction)
			}
			if resp.Tool != tc.wantTool {
				t.Fatalf("%s: tool=%q, čakám %q", tc.name, resp.Tool, tc.wantTool)
			}
			if tc.wantFinding != "" && resp.Finding != tc.wantFinding {
				t.Fatalf("%s: finding=%q, čakám %q", tc.name, resp.Finding, tc.wantFinding)
			}
			if tc.wantArgsJSON != "" {
				got, merr := json.Marshal(resp.Args)
				if merr != nil || string(got) != tc.wantArgsJSON {
					t.Fatalf("%s: args=%s (err=%v), čakám %s", tc.name, got, merr, tc.wantArgsJSON)
				}
			}
		})
	}
}

// TestParseModelResponseExt_XMLNeverFiresOnValidJSON — hard gate (§3): validný
// JSON sa NIKDY nekonvertuje, a to ani keď XML tokeny nesie ako stringovú
// hodnotu. Green path (raw json.Unmarshal) ostáva nedotknutá: extracted=false,
// discarded=0.
func TestParseModelResponseExt_XMLNeverFiresOnValidJSON(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantAction ModelAction
		wantTool   string
	}{
		{"X3 plan", `{"action":"plan"}`, ActionPlan, ""},
		{"X4 tool_call", `{"action":"tool_call","tool":"loki_query","args":{}}`, ActionToolCall, "loki_query"},
		{"finding", `{"action":"finding","finding":"x"}`, ActionFinding, ""},
		{"final_report", `{"action":"final_report","final_report":{"root_cause":{"statement":"s"}}}`, ActionFinalReport, ""},
		{
			"XML tokeny len v JSON stringu",
			`{"action":"finding","finding":"<tool_call><invoke name=\"x\"><parameter name=\"args\">y</parameter></invoke></tool_call>"}`,
			ActionFinding,
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if xmlEnvelopeSignature(tc.raw) {
				t.Fatalf("%s: xmlEnvelopeSignature=true pre validný JSON, čakám false", tc.name)
			}
			if resp, ok := convertXMLEnvelope(tc.raw); ok {
				t.Fatalf("%s: convertXMLEnvelope prekonal validný JSON: %+v", tc.name, resp)
			}
			resp, extracted, discarded, err := parseModelResponseExt(tc.raw)
			if err != nil {
				t.Fatalf("%s: neočakávaná chyba: %v", tc.name, err)
			}
			if extracted || discarded != 0 {
				t.Fatalf("%s: extracted=%v discarded=%d, čakám false/0 (green path)", tc.name, extracted, discarded)
			}
			if resp == nil || resp.Action != tc.wantAction || resp.Tool != tc.wantTool {
				t.Fatalf("%s: resp=%+v, čakám action=%q tool=%q", tc.name, resp, tc.wantAction, tc.wantTool)
			}
		})
	}
}

// TestParseModelResponseExt_XMLTruncatedFallsThrough — truncation ostáva
// klasifikovaná: neúplná XML obálka sa NEkonvertuje a chyba prichádza z
// pôvodnej cesty (text ErrInvalidEnvelope nezmenený — "invalid JSON" pre
// odrezané telo; produkčná Q1 "invalid envelope field \"action\": missing", keď
// je JSON telo vybalansované a vyzdvihne ho extrakcia).
func TestParseModelResponseExt_XMLTruncatedFallsThrough(t *testing.T) {
	cases := []struct {
		name            string
		raw             string
		wantErrContains string
	}{
		{"odrezané JSON telo", `<tool_call><invoke name="tool_call"><parameter name="args">{"tool":`, "invalid JSON"},
		{"odrezaný tag, vybalansované JSON telo", `<tool_call><invoke name="tool_call"><parameter name="args">{"tool":"x"}`, "invalid envelope field"},
		{"odrezaný fenced blok", "```xml\n<tool_call><invoke name=\"tool_call\"><parameter name=\"args\">{\"tool\":\n```", "invalid JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, extracted, discarded, err := parseModelResponseExt(tc.raw)
			if err == nil {
				t.Fatalf("%s: err=nil, čakám pôvodnú chybu (truncation sa nesmie prehltnúť)", tc.name)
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

// TestXMLEnvelopeSignature_Gate — pure predikát (§3): pozitívny na S1–S5
// rodinu (root tool_call aj tool_response, function_calls, antml, case-fold),
// negatívny na validný JSON, prózu, prázdny vstup, HTML a invoke bez
// <parameter> (diskriminačná dvojica).
func TestXMLEnvelopeSignature_Gate(t *testing.T) {
	positives := []string{
		`<tool_call><invoke name="tool_call"><parameter name="args">{}</parameter></invoke></tool_call>`,
		"```xml\n<tool_call><invoke name=\"tool_call\"><parameter name=\"args\">{}</parameter></invoke></tool_call>\n```",
		`<tool_response><invoke name="loki_query"><parameter name="args">{"query":"up"}</parameter></invoke></tool_response>`,
		`<function_calls><invoke name="t"><parameter name="a">b</parameter></invoke></function_calls>`,
		`<antml:invoke name="t"><parameter name="a">b</parameter></antml:invoke>`,
		`<TOOL_CALL><INVOKE name="tool_call"><PARAMETER name="args">{}</PARAMETER></INVOKE></TOOL_CALL>`,
	}
	for _, raw := range positives {
		if !xmlEnvelopeSignature(raw) {
			t.Fatalf("xmlEnvelopeSignature(%q)=false, čakám true", raw)
		}
	}
	negatives := []string{
		`{"action":"plan"}`,
		`{"action":"finding","finding":"<invoke name=\"x\"><parameter name=\"args\">y</parameter></invoke>"}`,
		"Here is my answer without any envelope.",
		"",
		"   \n\t ",
		"<html><body>hi</body></html>",
		`<invoke name="tool_call"></invoke>`,
	}
	for _, raw := range negatives {
		if xmlEnvelopeSignature(raw) {
			t.Fatalf("xmlEnvelopeSignature(%q)=true, čakám false", raw)
		}
	}
}

// TestConvertXMLEnvelope_MalformedReturnsFalse — ok=false pre všetko, čo
// nesplní signatúru alebo mapovanie (žiadny invoke / žiadny parameter / tool sa
// nedá rezolvovať / truncated / nevalidný JSON) — caller ide pôvodnou error
// cestou.
func TestConvertXMLEnvelope_MalformedReturnsFalse(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"žiadny invoke", `<tool_call><parameter name="x">y</parameter></tool_call>`},
		{"invoke bez parametrov", `<tool_call><invoke name="tool_call"></invoke></tool_call>`},
		{"tool sa nedá rezolvovať", `<tool_call><invoke name="tool_call"><parameter name="x">y</parameter></invoke></tool_call>`},
		{"truncated XML", `<tool_call><invoke name="tool_call"><parameter name="args">{"tool":`},
		{"nevalidný JSON", `{not json`},
		{"próza", "No envelope here."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if resp, ok := convertXMLEnvelope(tc.raw); ok {
				t.Fatalf("%s: convertXMLEnvelope=(%+v, true), čakám (nil, false)", tc.name, resp)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
