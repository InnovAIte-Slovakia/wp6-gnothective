package qualityreplay

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

// TestMetricsM8ViolationsDetail — mini korpus má presne 1 ELIMINATED hypotézu
// bez evidence_id (mini-proven-multisurvivor/h-ms3); violations[] ju musí
// vymenovať (FS2a, AK-2).
func TestMetricsM8ViolationsDetail(t *testing.T) {
	m, _, _ := miniMetrics(t)
	assertRatio(t, m.M8, 1, 2)
	want := []EliminationViolation{{
		InvestigationID: "mini-proven-multisurvivor",
		HypothesisID:    "h-ms3",
	}}
	if !reflect.DeepEqual(m.M8.Violations, want) {
		t.Fatalf("M8 violations = %+v, chcem %+v", m.M8.Violations, want)
	}
	if wantNote := "INV-02 violations=1"; !contains(m.M8.Note, wantNote) {
		t.Fatalf("note %q neobsahuje %q", m.M8.Note, wantNote)
	}
}

// TestMetricsM8ViolationsSorted — poradie vstupu (investigation aj hypotézy) je
// zámerne obrátené; výstup musí byť zoradený podľa (investigation_id,
// hypothesis_id) — bajtová stabilita metrics.json.
func TestMetricsM8ViolationsSorted(t *testing.T) {
	c := &Corpus{Investigations: []Investigation{
		{InvestigationID: "inv-b", Hypotheses: []Hypothesis{
			{ID: "h-2", Status: hypothesisEliminated},
			{ID: "h-1", Status: hypothesisEliminated},
		}},
		{InvestigationID: "inv-a", Hypotheses: []Hypothesis{
			{ID: "h-9", Status: hypothesisEliminated},
		}},
	}}
	m := metricM8(c)
	want := []EliminationViolation{
		{InvestigationID: "inv-a", HypothesisID: "h-9"},
		{InvestigationID: "inv-b", HypothesisID: "h-1"},
		{InvestigationID: "inv-b", HypothesisID: "h-2"},
	}
	if !reflect.DeepEqual(m.Violations, want) {
		t.Fatalf("violations nie sú zoradené: %+v", m.Violations)
	}
	assertRatio(t, m, 0, 3)
}

// TestMetricsM10KindDistribution — syntetický report.json (in-memory; korpusové
// súbory sa NEMENIA) s all-5 kindmi + mix valid/invalid evidence_id. 6 failures:
// 4 s reálnym evidence_id (numerator), distribúcia 5 kindov (missing_quote 2×).
func TestMetricsM10KindDistribution(t *testing.T) {
	c, err := LoadCorpus(filepath.Join("testdata", "mini"))
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	failures := []map[string]string{
		{"evidence_id": "ev-p1", "kind": citationKindMissingQuote},
		{"evidence_id": "ev-p1", "kind": citationKindMissingQuote},
		{"evidence_id": "ev-p1", "kind": citationKindQuoteDoesNotSupport},
		{"evidence_id": "ev-m1", "kind": citationKindNumberNotInQuote},
		{"evidence_id": "ev-unknown", "kind": citationKindUnknownEvidence},
		{"evidence_id": "", "kind": citationKindStatementFactNotInEvidence},
	}
	raw, err := json.Marshal(map[string]any{"citation_failures": failures})
	if err != nil {
		t.Fatalf("marshal synthetic report: %v", err)
	}
	if c.Investigations[0].Report == nil {
		t.Fatalf("mini korpus #0 nemá report")
	}
	c.Investigations[0].Report.JSON = raw

	m := metricM10(c)
	if m.Status != StatusOK {
		t.Fatalf("status = %s, chcem %s", m.Status, StatusOK)
	}
	assertRatio(t, m, 4, 6)
	want := []CountEntry{
		{Name: citationKindMissingQuote, Count: 2},
		{Name: citationKindNumberNotInQuote, Count: 1},
		{Name: citationKindQuoteDoesNotSupport, Count: 1},
		{Name: citationKindStatementFactNotInEvidence, Count: 1},
		{Name: citationKindUnknownEvidence, Count: 1},
	}
	if !reflect.DeepEqual(m.KindCounts, want) {
		t.Fatalf("kind_counts = %+v, chcem %+v", m.KindCounts, want)
	}
}

// TestMetricsM9VerdictDistribution — pomer M9 ostáva 3/6 (definícia issue), k
// tomu ADITÍVNA distribúcia E-07: mini má 2 PROVEN + 4 UNRESOLVED; kanonické
// verdicty s nulou sú explicitné a zoradené.
func TestMetricsM9VerdictDistribution(t *testing.T) {
	m, _, _ := miniMetrics(t)
	assertRatio(t, m.M9, 3, 6)
	want := []CountEntry{
		{Name: verdictEliminatedAll, Count: 0},
		{Name: verdictPotentialCandidate, Count: 0},
		{Name: verdictProven, Count: 2},
		{Name: verdictUnproven, Count: 0},
		{Name: verdictUnresolved, Count: 4},
	}
	if !reflect.DeepEqual(m.M9.RootCauseStatusCounts, want) {
		t.Fatalf("root_cause_status_counts = %+v, chcem %+v", m.M9.RootCauseStatusCounts, want)
	}
}

// TestMetricsM2M6EmptyArbitration — prázdne entries (korpus v1 stub): hodnota
// musí ostať null a status awaiting_arbitration, nikdy 0 (FS2d).
func TestMetricsM2M6EmptyArbitration(t *testing.T) {
	m, _, _ := miniMetrics(t)
	for name, metric := range map[string]Metric{"M2": m.M2, "M6": m.M6} {
		if metric.Status != StatusAwaitingArbitration {
			t.Fatalf("%s: status = %q, chcem %q", name, metric.Status, StatusAwaitingArbitration)
		}
		if metric.Value != nil {
			t.Fatalf("%s: value musí byť null pri prázdnej arbitráži", name)
		}
		if metric.Note == "" {
			t.Fatalf("%s: musí niesť vysvetlenie v note", name)
		}
	}
}

// TestMetricsM2M6ProvenOnlyStaysAwaiting — entries pokrývajú LEN PROVEN
// investigácie: recall/missed_proven sa nedá dokázať (chýba non-PROVEN
// menovateľová trieda) → awaiting_arbitration s vysvetlením, žiadne falošné 1.0.
func TestMetricsM2M6ProvenOnlyStaysAwaiting(t *testing.T) {
	_, c, res := miniMetrics(t)
	c.Arbitration.Entries = []ArbitrationEntry{
		{InvestigationID: "mini-proven-clean", TrueProven: true},
		{InvestigationID: "mini-proven-multisurvivor", TrueProven: true},
	}
	m := ComputeMetrics(c, res)
	for name, metric := range map[string]Metric{"M2": m.M2, "M6": m.M6} {
		if metric.Status != StatusAwaitingArbitration {
			t.Fatalf("%s: PROVEN-only entries musia ostať awaiting, dostal %q", name, metric.Status)
		}
		if metric.Value != nil {
			t.Fatalf("%s: PROVEN-only entries nesmú vyrobiť hodnotu", name)
		}
		if !contains(metric.Note, "non-PROVEN") {
			t.Fatalf("%s: note %q musí vysvetliť chýbajúce non-PROVEN pokrytie", name, metric.Note)
		}
	}
}

// TestMetricsM2M6MixedArbitration — TP=1 (clean), false_proven=1
// (multisurvivor label false), missed_proven=1 (unresolved-multi label true),
// true negative=1. M2 = 1/2, M6 = count 1 over 4 entries; dva behy identické.
func TestMetricsM2M6MixedArbitration(t *testing.T) {
	_, c, res := miniMetrics(t)
	c.Arbitration.Entries = []ArbitrationEntry{
		{InvestigationID: "mini-proven-clean", TrueProven: true},
		{InvestigationID: "mini-proven-multisurvivor", TrueProven: false},
		{InvestigationID: "mini-unresolved-multi", TrueProven: true},
		{InvestigationID: "mini-unresolved-budget", TrueProven: false},
	}
	m := ComputeMetrics(c, res)
	assertRatio(t, m.M2, 1, 2)
	if m.M6.Status != StatusOK {
		t.Fatalf("M6: status = %q, chcem %q", m.M6.Status, StatusOK)
	}
	if m.M6.Value == nil || *m.M6.Value != 1 {
		t.Fatalf("M6: value = %v, chcem count 1", m.M6.Value)
	}
	assertCounts(t, m.M6, 1, 4)
	if !contains(m.M6.Note, "false_proven=1") {
		t.Fatalf("M6 note %q musí niesť false_proven diagnostiku", m.M6.Note)
	}

	first, err := json.Marshal(m.M2)
	if err != nil {
		t.Fatalf("marshal M2 #1: %v", err)
	}
	second, err := json.Marshal(ComputeMetrics(c, res).M2)
	if err != nil {
		t.Fatalf("marshal M2 #2: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("M2 nie je deterministická: %s vs %s", first, second)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
