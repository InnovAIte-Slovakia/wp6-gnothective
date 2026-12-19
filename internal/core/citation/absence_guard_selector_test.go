package citation

// FD-2 (review finding addendum 2026-11-06) — anti-false-elimination guard
// `selector_never_returned_data`.
//
// Pravidlo: absencia založená na počte riadkov nemá váhu, keď jej selector
// identity (normalizovaný nástroj + selector) nemá v CELEJ investigácii ani
// jeden neprázdny dôkaz — najčastejšie preklep v hodnote labelu, ktorý vráti
// prázdny výsledok bez vypovedacej hodnoty. Guard demuje klasifikáciu na
// nekonkluzívnu (partial), takže eliminácia ostáva unbacked a ide repair/
// downgrade cestou (mirror trieda false-PROVEN guardu z #256).
//
// Testy sú in-package (pitfall note: sonar new_coverage je per-package).

import (
	"testing"
)

const (
	// guardAbsencePromQuery — prom row-count tvrdenie s preklepom v pod-e
	// (`typo` sa nikde inde ako selector neobjaví).
	guardAbsencePromQuery = `restarts{pod="typo"}`
	// guardPositivePromQuery — pozitívny prom riadok: entita `typo` je
	// pozorovaná cez iný label (deployment), takže AnchorActive je true, ale
	// SELECTOR identity `typo` (prioritný label pod) nikdy nič nevrátil.
	guardPositivePromQuery = `up{pod="api-1",deployment="typo"}`
	// guardCountByQuery — úplná enumerácia (closed_world) nad preklepnutým
	// selectorom.
	guardCountByQuery = `count by (pod) (restarts{pod="typo"})`
)

// guardIndexRows — index s jediným pozitívnym prom riadkom a absenčným
// riadkom preklepnutého selectora.
func guardIndexRows() []AbsenceEvidenceRow {
	return []AbsenceEvidenceRow{
		{Tool: "prometheus", Query: guardPositivePromQuery, Raw: []byte(`{"text":"up=1 for api-1"}`)},
		{
			Tool: "prometheus", Query: guardAbsencePromQuery,
			Raw: []byte(AbsencePromZeroSeriesPrefix + guardAbsencePromQuery),
		},
	}
}

// TestSelectorNeverReturnedDataFiresOnClosedWorld — baseline klasifikácia je
// closed_world (konkluzívna), guard ju demuje na partial s novým reasonom.
// Eliminácia sa tak stáva unbacked (IsConclusiveAbsenceKind false).
func TestSelectorNeverReturnedDataFiresOnClosedWorld(t *testing.T) {
	ix := NewAbsenceEvidenceIndex(guardIndexRows())
	raw := akEnvelope(AbsencePromZeroSeriesPrefix + guardCountByQuery)
	text, _ := AbsencePayloadText(raw)

	// Baseline (bez guardu): ten istý kontext s vypnutým guard poľom — dnešné
	// správanie musí byť closed_world (dôkaz, že guard je jediný rozdiel).
	base := BuildAbsenceContext(raw, "prometheus", guardCountByQuery, "the metric appears for typo", ix)
	base.SelectorNeverReturnedData = false
	kind, _ := ClassifyAbsence(raw, base)
	if kind != AbsenceClosedWorld {
		t.Fatalf("baseline kind=%q, čakám %q (guard musí byť jediný rozdiel)", kind, AbsenceClosedWorld)
	}

	// Produkčný kontext (guard počíta BuildAbsenceContext).
	ctx := BuildAbsenceContext(raw, "prometheus", guardCountByQuery, "the metric appears for typo", ix)
	if !ctx.SelectorNeverReturnedData {
		t.Fatalf("SelectorNeverReturnedData=false, čakám true (selector %q nikdy nič nevrátil)", text)
	}
	kind, reason := ClassifyAbsence(raw, ctx)
	if kind != AbsencePartial {
		t.Fatalf("kind=%q, čakám %q (guard demuje na nekonkluzívnu)", kind, AbsencePartial)
	}
	if reason != absenceReasonSelectorNeverReturnedData {
		t.Fatalf("reason=%q, čakám %q", reason, absenceReasonSelectorNeverReturnedData)
	}
	if IsConclusiveAbsenceKind(kind) {
		t.Fatal("demovaná absencia nesmie byť konkluzívna (eliminácia nesmie ostať backed)")
	}
}

// TestSelectorNeverReturnedDataFiresOnVacuous — guard override reason pre
// nekonkluzívne triedy (FD-2: „incl. vacuous, partial"): vacuous sa zmení na
// partial s dôvodom guard-u.
func TestSelectorNeverReturnedDataFiresOnVacuous(t *testing.T) {
	ix := NewAbsenceEvidenceIndex([]AbsenceEvidenceRow{{
		Tool: "loki_query", Query: `{service_name="litelm"} |= "error"`,
		Raw: akEnvelope(AbsenceLokiZeroRowsPrefix + `{service_name="litelm"} |= "error"`),
	}})
	raw := akEnvelope(AbsenceLokiZeroRowsPrefix + `{service_name="litelm"} |= "error"`)
	ctx := BuildAbsenceContext(raw, "loki_query", `{service_name="litelm"} |= "error"`,
		"The litellm proxy returns errors", ix)
	if !ctx.SelectorNeverReturnedData {
		t.Fatal("preklepnutý selector musí guard spustiť")
	}
	kind, reason := ClassifyAbsence(raw, ctx)
	if kind != AbsencePartial || reason != absenceReasonSelectorNeverReturnedData {
		t.Fatalf("kind/reason=%q/%q, čakám %q/%q", kind, reason, AbsencePartial, absenceReasonSelectorNeverReturnedData)
	}
}

// TestSelectorNeverReturnedDataDoesNotFireWhenSelectorObserved — pozitívny
// riadok TOHO ISTÉHO selectora kdekoľvek v investigácii = guard mlčí a
// konkluzívna klasifikácia ostáva.
func TestSelectorNeverReturnedDataDoesNotFireWhenSelectorObserved(t *testing.T) {
	ix := NewAbsenceEvidenceIndex([]AbsenceEvidenceRow{
		{Tool: "prometheus", Query: `up{pod="api-1"}`, Raw: []byte(`{"text":"up=1 for api-1"}`)},
		{
			Tool: "prometheus", Query: `restarts{pod="api-1"}`,
			Raw: akEnvelope(AbsencePromZeroSeriesPrefix + `count by (pod) (restarts{pod="api-1"})`),
		},
	})
	raw := akEnvelope(AbsencePromZeroSeriesPrefix + `count by (pod) (restarts{pod="api-1"})`)
	ctx := BuildAbsenceContext(raw, "prometheus", `count by (pod) (restarts{pod="api-1"})`,
		"the metric appears for api-1", ix)
	if ctx.SelectorNeverReturnedData {
		t.Fatal("selector api-1 má pozitívny riadok → guard nesmie fire")
	}
	kind, _ := ClassifyAbsence(raw, ctx)
	if kind != AbsenceClosedWorld {
		t.Fatalf("kind=%q, čakám %q (guard nemá meniť konkluzívnu klasifikáciu)", kind, AbsenceClosedWorld)
	}
}

// TestSelectorNeverReturnedDataWholeInvestigationScope — guard je globálny
// fakt („nikde v investigácii"), nie per-okno: pozitívny riadok s VLASTNÝM
// explicitným oknom guard vypne, hoci StreamLive ho (konzervatívne) neuzná.
func TestSelectorNeverReturnedDataWholeInvestigationScope(t *testing.T) {
	// Explicitné time argumenty v query = užšie okno (absenceWindowArgs).
	positiveNarrowWindow := `up{pod="api-1"} {"from":"2026-11-02T18:00:00Z","to":"2026-11-02T18:30:00Z"}`
	ix := NewAbsenceEvidenceIndex([]AbsenceEvidenceRow{
		{Tool: "prometheus", Query: positiveNarrowWindow, Raw: []byte(`{"text":"up=1 for api-1"}`)},
	})
	absenceQuery := `restarts{pod="api-1"}`
	if ix.StreamLive("prometheus", absenceQuery, "") {
		t.Fatal("fixture drift: užšie okno má StreamLive neuznať (konzervatívne)")
	}
	if ix.SelectorNeverReturnedData("prometheus", absenceQuery, "") {
		t.Fatal("guard musí vidieť pozitívny riadok kdekolvek v investigácii (nie per-okno)")
	}
}

// TestSelectorNeverReturnedDataExemptLabelTools — nula loki_label_values/
// loki_label_names je úplná enumerácia (pozitívny closed-world dôkaz), guard
// ju nesmie demovať (FD-2 výnimka).
func TestSelectorNeverReturnedDataExemptLabelTools(t *testing.T) {
	var ix AbsenceEvidenceIndex
	cases := []struct{ tool, query string }{
		{"loki_label_values", `{"label":"service_name"}`},
		{"loki_label_names", `{}`},
	}
	for _, c := range cases {
		if ix.SelectorNeverReturnedData(c.tool, c.query, "") {
			t.Fatalf("%s: label-tool enumerácia nesmie byť demovaná guardom", c.tool)
		}
	}
}

// TestSelectorNeverReturnedDataExemptPromMetadataPath — prom nula série bez
// labelového selectora (menina metriky) je práve dôkaz neexistencie meniny;
// guard sa na metric-name (metadata) cestu neaplikuje.
func TestSelectorNeverReturnedDataExemptPromMetadataPath(t *testing.T) {
	var ix AbsenceEvidenceIndex
	if ix.SelectorNeverReturnedData("prometheus", "some_metric_total", "") {
		t.Fatal("prom metric-name cesta nesmie byť demovaná guardom (metadata výnimka)")
	}
	if ix.SelectorNeverReturnedData("loki_query", `{app=~".+"}`, "") {
		t.Fatal("loki query bez prioritného labelu nemá selector identitu → guard nemá fire")
	}
	if ix.SelectorNeverReturnedData("tempo_trace", `{}`, "") {
		t.Fatal("guard sa týka len loki_query/prom_query (FD-2 scope)")
	}
}

// TestSelectorNeverReturnedDataE3Consistency — #274 (review finding): E3 vetva už
// nekončí konkluzívne bez meraného porovnania, takže guard a demócia sa
// navzájom nekryjú — pinuje sa ich PORADIE a to, že guard pri živom streame
// nefire-uje (reason ostáva demócia E3 vetvy, nie selector_never_returned_data).
func TestSelectorNeverReturnedDataE3Consistency(t *testing.T) {
	ix := NewAbsenceEvidenceIndex([]AbsenceEvidenceRow{
		{Tool: "loki_query", Query: e3WebserviceQuery, Raw: []byte(`{"message":"request handled","app":"webservice"}`)},
		{Tool: "loki_query", Query: e3WebserviceQuery, Raw: akEnvelope(e3WebserviceText)},
	})
	raw := akEnvelope(e3WebserviceText)
	ctx := BuildAbsenceContext(raw, "loki_query", e3WebserviceQuery, e3WebserviceHypothesis, ix)
	if ctx.SelectorNeverReturnedData {
		t.Fatal("živý stream toho istého selectora → guard nesmie fire")
	}
	kind, reason := ClassifyAbsence(raw, ctx)
	// #274 (review finding): prázdny výsledok bez meraného porovnania = slabá absencia
	// reason pomenúva CHÝBAJÚCE porovnanie (nie selector guard — ten nefire-ol).
	if kind != AbsencePartial || reason != absenceReasonEmptyWithoutComparison {
		t.Fatalf("kind/reason=%q/%q, čakám %q/%q", kind, reason,
			AbsencePartial, absenceReasonEmptyWithoutComparison)
	}
}

// TestSelectorNeverReturnedDataReasonPin — reason je verejný kontrakt
// report.absence_kinds[].reason (stabilný snake_case marker).
func TestSelectorNeverReturnedDataReasonPin(t *testing.T) {
	if absenceReasonSelectorNeverReturnedData != "selector_never_returned_data" {
		t.Fatalf("reason=%q, čakám selector_never_returned_data", absenceReasonSelectorNeverReturnedData)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
