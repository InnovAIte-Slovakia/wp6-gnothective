package citation

// review finding (AK-1/AK-2/AK-3-adjacent) — IsAbsenceLike klasifikátor
// kanonický absence text BEZ príznaku empty=true je absencia (single-key
// obálka {"text":"0 entries for …"} / JSON string / plain string), kým reálny
// obsah, ktorý absence text len OBSAHUJE (súčasť väčšej správy), zostáva
// dôkaz. review finding: tvary už nie sú zrkadlom cmd literálov — jediný
// zdroj je absence_forms.go; test preto navyše stráži úplnosť registra voči
// konštantám Absence* (nový tvar nemôže ticho vypadnúť).

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// TestIsAbsenceLikeCanonicalFormsFlagless — všetky kanonické tvary bez flagu
// v troch vstupných podobách (single-key obálka, JSON string, plain text) →
// true; tvar s TAIL help blokom (P-1) takisto. review finding
// + tri prázdne hlášky litellm klienta (logs / no-match s filter suffixom /
// cold notice) — práve tie pred #237 z registra chýbali.
func TestIsAbsenceLikeCanonicalFormsFlagless(t *testing.T) {
	texts := []string{
		`0 entries for {app="checkout"} in from 1h`,
		`0 series for up{job="node"}`,
		`0 spans for deadbeef`,
		`0 label names`,
		`tag service.name has no values`,
		`tag has no values`,
		`label cluster has no values`,
		`empty run history for node-health`,
		`query up returned 12 series, none matched filter up{job="a"}`,
		`no data (no DB backend or empty window)`,
		`no deployments match`,
		`no deployments match (api_base=https://a.example/v1, model=glm-5.3-flash)`,
		`no per-deployment samples (cold counters or per-deployment metrics disabled)`,
	}
	for _, text := range texts {
		cases := map[string]string{
			"single-key obálka": `{"text":` + jsonQuote(text) + `}`,
			"JSON string":       jsonQuote(text),
			"plain text":        text,
		}
		for shape, raw := range cases {
			if !IsAbsenceLike(raw) {
				t.Errorf("%s %q: IsAbsenceLike=false, očakávam true (kanonický absence tvar bez flagu)", shape, text)
			}
		}
	}
}

// TestIsAbsenceLikeHelpTail — kanonické absence texty nesú VNÚTRI obálky TAIL
// help blok (P-1: "\nlabel help: …" / "\ntag help: …" /
// "\nmetric help: …") — stále absence, kým akýkoľvek iný druhý riadok je
// reálny obsah.
func TestIsAbsenceLikeHelpTail(t *testing.T) {
	raw := `{"text":"0 entries for q\nlabel help: cluster=prod tag help: env=prod metric help: up"}` + "\n"
	if !IsAbsenceLike(raw) {
		t.Fatal("help TAIL blok: IsAbsenceLike=false, očakávam true (kanonický tvar + help riadky)")
	}
	notAbsence := "0 entries for q\nretried with a wider window"
	if IsAbsenceLike(notAbsence) {
		t.Fatal("ne-help druhý riadok: IsAbsenceLike=true, očakávam false (reálny obsah, nie kanonický tvar)")
	}
}

// TestIsAbsenceLikeRealContentStaysEvidence — AK-2: reálny obsah, ktorý
// absence text len obsahuje (prefix/suffix väčšej správy), NIE je absencia.
func TestIsAbsenceLikeRealContentStaysEvidence(t *testing.T) {
	for _, raw := range []string{
		`litellm logs contain 0 entries for pod="api-7d9f"`,
		"checked litellm logs: 0 entries for pod=api-7d9f in the last hour, retried with wider window",
		"summary of probes\n0 entries for q",
		`{"text":"probe summary: 0 entries for pod=api-7d9f"}`,
		`{"status":"no match for 0 entries for q"}`,
	} {
		if IsAbsenceLike(raw) {
			t.Errorf("%q: IsAbsenceLike=true, očakávam false (AK-2: reálny obsah s podobným prefixom ostáva dôkaz)", raw)
		}
	}
}

// TestIsAbsenceLikeFlaggedAndNonAbsenceShapes — flag empty:true (kanonická
// cesta) ani iné štruktúry sa NEklasifikujú týmto klasifikátorom: absence s
// flagom rieši IsCitableEmpty, viac-kľúčový JSON/pole/null nemajú textový tvar.
func TestIsAbsenceLikeFlaggedAndNonAbsenceShapes(t *testing.T) {
	for _, raw := range []string{
		`{"text":"0 entries for q","empty":true}`,
		`{"text":"0 entries for q","empty":false}`,
		`{"text":"0 entries for q","lines":[]}`,
		`{"text":""}`,
		`["0 entries for q"]`,
		`null`,
		`42`,
		``,
		`   `,
		`timeout exceeded for service checkout-api`,
		`0 entries for `,
		`0 entries for`,
	} {
		if IsAbsenceLike(raw) {
			t.Errorf("%q: IsAbsenceLike=true, očakávam false", raw)
		}
	}
}

// TestIsAbsenceLikeDisjointFromCitableEmpty — flag a bez-flag tvary sú
// disjunktné: kanonická obálka je IsCitableEmpty (a NIE IsAbsenceLike), jej
// bez-flag dvojča je IsAbsenceLike (a NIE IsCitableEmpty) — konzumenti preto
// skladajú OR bez dvojitého počítania.
func TestIsAbsenceLikeDisjointFromCitableEmpty(t *testing.T) {
	flagged := []byte(`{"text":"0 entries for q","empty":true}`)
	unflagged := `{"text":"0 entries for q"}`
	if !IsCitableEmpty(flagged) || IsAbsenceLike(string(flagged)) {
		t.Fatalf("flagged: IsCitableEmpty=%v IsAbsenceLike=%v, očakávam true/false", IsCitableEmpty(flagged), IsAbsenceLike(string(flagged)))
	}
	if IsCitableEmpty([]byte(unflagged)) || !IsAbsenceLike(unflagged) {
		t.Fatalf("unflagged: IsCitableEmpty=%v IsAbsenceLike=%v, očakávam false/true", IsCitableEmpty([]byte(unflagged)), IsAbsenceLike(unflagged))
	}
}

// litellmRealContent — AK-2 negatívne fixtúry: reálny litellm obsah musí
// ostať dôkaz (render formáty klienta: deployment health riadok, Prometheus
// exposition s vzorkami, /spend/logs riadok, /model/info riadok) + dve texty,
// ktoré hlášku len OBSAHUJÚ (prefix/suffix väčšej správy).
var litellmRealContent = []string{
	`glm-5.3-flash | api_base=https://a.example/v1 | state=1 | success=3 | failure=0 | cooled_down=0`,
	`# HELP litellm_deployment_success_responses_total total` + "\n" +
		`litellm_deployment_success_responses_total{api_base="https://a.example/v1",litellm_model_name="glm-5.3-flash",pid="compacted"} 42`,
	`req-A | glm-5.3-flash | spend=0.500000 | tokens=10 | start=2026-10-19T04:00:00Z`,
	`glm-5.3-flash | id=glm-5.3-flash | mode=chat`,
	`no deployments match anything in the nightly export`,
	`no data (no DB backend or empty window) but retried with wider window`,
}

// TestIsAbsenceLikeRealLiteLLMContentStaysEvidence — AK-2 hranica pre litellm:
// reálny obsah (dáta deploymentov, metrics vzorky, log riadky) NIE je absence
// ani citovateľná prázdna obálka — eliminácia ním podložená ostáva podložená.
func TestIsAbsenceLikeRealLiteLLMContentStaysEvidence(t *testing.T) {
	for _, raw := range litellmRealContent {
		if IsAbsenceLike(raw) {
			t.Errorf("%q: IsAbsenceLike=true, očakávam false (AK-2: reálny litellm obsah ostáva dôkaz)", raw)
		}
		if IsCitableEmpty([]byte(raw)) {
			t.Errorf("%q: IsCitableEmpty=true, očakávam false (reálny obsah nie je prázdna obálka)", raw)
		}
	}
}

// TestAbsenceFormRegistryCoversAllTemplateConsts — AK-3 mechanizmus úplnosti:
// KAŽDÁ konštanta Absence* v absence_forms.go musí mať práve jeden registrovaný
// form (a naopak) a jej pattern musí sedieť na reprezentatívny sample render.
// Nový producentský tvar preto nemôže ticho vypadnúť z registra — buď ho
// test zhodi, alebo ho producent nemá ako pomenovať (konzumuje konštantu).
func TestAbsenceFormRegistryCoversAllTemplateConsts(t *testing.T) {
	values := absenceTemplateConsts(t)
	registered := make(map[string]string, len(absenceFormSpecs))
	for _, spec := range absenceFormSpecs {
		if _, dup := registered[spec.template]; dup {
			t.Errorf("template %q je v absenceFormSpecs dvakrát", spec.template)
		}
		registered[spec.template] = spec.sample
		if !spec.pattern.MatchString(spec.sample) {
			t.Errorf("template %q: sample %q nesedí na pattern %s", spec.template, spec.sample, spec.pattern)
		}
	}
	for name, val := range values {
		if _, ok := registered[val]; !ok {
			t.Errorf("konštanta %s (%q) nemá registrovaný absence form — AK-3: nový tvar nesmie ticho vypadnúť", name, val)
		}
	}
	for tmpl := range registered {
		found := false
		for _, val := range values {
			if val == tmpl {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("registrovaný template %q nie je Absence* konštanta — AK-3: druhý zdroj tvaru", tmpl)
		}
	}
}

// absenceTemplateConsts — AST čítanie deklarácií Absence* z absence_forms.go
// (žiadny ručný zoznam v teste — zoznam by bol tretím zrkadlom tvarov).
func absenceTemplateConsts(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "absence_forms.go", nil, 0)
	if err != nil {
		t.Fatalf("parse absence_forms.go: %v", err)
	}
	out := make(map[string]string)
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Absence") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				val, uerr := strconv.Unquote(lit.Value)
				if uerr != nil {
					t.Fatalf("%s: unquote: %v", name.Name, uerr)
				}
				out[name.Name] = val
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("absence_forms.go: žiadne Absence* konštanty — test by bol vákny")
	}
	return out
}

// jsonQuote — JSON string literal pre test fixtures (bez JSON importu v teste).
func jsonQuote(s string) string {
	b := make([]byte, 0, len(s)+2)
	b = append(b, '"')
	for _, r := range s {
		switch r {
		case '"':
			b = append(b, '\\', '"')
		case '\\':
			b = append(b, '\\', '\\')
		case '\n':
			b = append(b, '\\', 'n')
		default:
			b = append(b, string(r)...)
		}
	}
	b = append(b, '"')
	return string(b)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
