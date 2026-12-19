package citation

// D4 (review finding) testy verifier seamu: hint riadky NIE sú dôkaz —
// strip v absenceKindText, legálny TAIL v IsAbsenceLike, a rovnocenná
// klasifikácia ClassifyAbsence pre payload s hintom aj bez neho.

import (
	"encoding/json"
	"testing"
)

// hintTail — hint blok presne podľa D4 formátu (tail za kanonickým textom).
const hintTail = "\n" + HintLinePrefix + "empty — cause=no_data_window ({app=\"x\"})" +
	"\n" + HintLinePrefix + "window: widen from/to (default 30m may hide slow activity)"

// TestStripHintLines — hint riadky sa odstránia, ostatné riadky ostávajú
// verbatim; text bez hintov je bajtovo nezmenený; "hint: " vnútri riadku nie
// je hint riadok.
func TestStripHintLines(t *testing.T) {
	base := `0 entries for {app="x"}`
	if got := StripHintLines(base); got != base {
		t.Fatalf("text bez hintov sa zmenil: %q", got)
	}
	if got, want := StripHintLines(base+hintTail), base; got != want {
		t.Fatalf("strip = %q, want %q", got, want)
	}
	literal := `0 entries for {app="x"} |= "hint: not-a-tail"`
	if got := StripHintLines(literal); got != literal {
		t.Fatalf("literál s hint: vnútri riadku sa nesmie stripať: %q", got)
	}
	if got := StripHintLines(HintLinePrefix + "empty — cause=no_data_window (problem.get)"); got != "" {
		t.Fatalf("hint-only text po stripe = %q, want empty", got)
	}
}

// TestIsAbsenceLikeAcceptsHintTail — hint-bearing kanonický absence tvar
// ostáva absence-like (inak by surface gate pustil hintovanú obálku ako
// verbatim dôkaz — opak D4 bodu 7).
func TestIsAbsenceLikeAcceptsHintTail(t *testing.T) {
	raw := `{"text":"0 entries for {app=\"x\"}` + `\n` + HintLinePrefix + `empty — cause=no_data_window ({app=\"x\"})"}`
	if !IsAbsenceLike(raw) {
		t.Fatalf("hint-bearing absence text nie je IsAbsenceLike: %s", raw)
	}
	if !IsAbsenceLike(`{"text":"0 entries for {app=\"x\"}` + `\n` + HintLinePrefix + `labels: job: api"}`) {
		t.Fatal("hint labels TAIL nie je akceptovaný")
	}
}

// TestAbsencePayloadTextStripsHint — verifier text extraction je hint-free
// (kotva/okno/stream predikáty nesmú vidieť discovery metadata).
func TestAbsencePayloadTextStripsHint(t *testing.T) {
	env := `{"text":"0 entries for {app=\"x\"}` + `\n` + HintLinePrefix + `empty — cause=no_data_window ({app=\"x\"})","empty":true}`
	text, ok := AbsencePayloadText([]byte(env))
	if !ok {
		t.Fatal("payload nemá textový tvar")
	}
	if got, want := text, `0 entries for {app="x"}`; got != want {
		t.Fatalf("AbsencePayloadText = %q, want %q", got, want)
	}
}

// TestClassifyAbsenceIgnoresHint — rovnaký verdikt s hintom aj bez neho
// (hint nie je dôkaz ani protidôkaz).
func TestClassifyAbsenceIgnoresHint(t *testing.T) {
	ctx := AbsenceContext{
		Tool:           "loki_query",
		Query:          `{app="x"}`,
		HypothesisKind: HypothesisExistence,
		EntityExists:   true,
		DomainActive:   true,
		WindowCovers:   true,
	}
	without := envelopeJSON(t, `0 entries for {app="x"}`)
	with := envelopeJSON(t, `0 entries for {app="x"}`+hintTail)
	kindWithout, reasonWithout := ClassifyAbsence(without, ctx)
	kindWith, reasonWith := ClassifyAbsence(with, ctx)
	if kindWith != kindWithout || reasonWith != reasonWithout {
		t.Fatalf("hint zmenil verdikt: bez %s/%s, s hintom %s/%s",
			kindWithout, reasonWithout, kindWith, reasonWith)
	}
	if kindWithout != AbsenceFalsifiesExistence {
		t.Fatalf("baseline verdict = %s/%s, čakám falsifies_existence", kindWithout, reasonWithout)
	}
	envWith := map[string]any{"text": `0 entries for {app="x"}` + hintTail, "empty": true}
	if !IsCitableEmpty(envelopeRaw(t, envWith)) {
		t.Fatal("hint-bearing obálka nie je IsCitableEmpty")
	}
}

// envelopeRaw — map → JSON obálka (deterministické poradie kľúčov netreba,
// testy len parsujú).
func envelopeRaw(t *testing.T, env map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// envelopeJSON — citovateľná prázdna obálka s daným textom (tvar podľa
// producenta, kľúče text+empty).
func envelopeJSON(t *testing.T, text string) []byte {
	t.Helper()
	env := struct {
		Text  string `json:"text"`
		Empty bool   `json:"empty"`
	}{Text: text, Empty: true}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// TestAbsenceQueryLabelValues — D4 support parser: pozitívne hodnoty per kľúč,
// negované a prázdne sa preskakujú, prvá hodnota vyhráva.
func TestAbsenceQueryLabelValues(t *testing.T) {
	got := AbsenceQueryLabelValues(`up{job="api",instance!="x",pod=~"p.*",empty=""}`)
	if got["job"] != "api" {
		t.Fatalf("job = %q, want api", got["job"])
	}
	if got["pod"] != "p.*" {
		t.Fatalf("pod = %q, want p.*", got["pod"])
	}
	if _, ok := got["instance"]; ok {
		t.Fatal("negovaný matcher nesmie mať pozitívnu hodnotu")
	}
	if _, ok := got["empty"]; ok {
		t.Fatal("prázdna hodnota sa nesmie registrovať")
	}
	if len(AbsenceQueryLabelValues("no-selector")) != 0 {
		t.Fatal("query bez selectora má prázdnu mapu")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
