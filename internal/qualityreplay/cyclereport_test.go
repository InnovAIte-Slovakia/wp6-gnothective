package qualityreplay

import (
	"encoding/json"
	"strings"
	"testing"
)

// cycleReportFixture — reálny mini korpus prevedený na MetricsFile (rovnaká
// cesta ako CLI), s prepísaným digestom a detailmi, ktoré mini korpus prirodzene
// nemá (M10 kindy).
func cycleReportFixture(t *testing.T, digest string) MetricsFile {
	t.Helper()
	_, c, replay := miniMetrics(t)
	f := c.MetricsFile(replay)
	f.CorpusDigest = digest
	f.Metrics.M10.KindCounts = []CountEntry{{Name: citationKindMissingQuote, Count: 2}}
	return f
}

// fp64 — smerník na float64 pre syntetické hodnoty metrík.
func fp64(v float64) *float64 { return &v }

// TestCycleReportMarkdownFull — report s baseline AJ prev-cycle: hlavička s
// digest-match flagmi, tabuľka všetkých M1a–M10, delty, detail sekcie M8/M9/M10.
func TestCycleReportMarkdownFull(t *testing.T) {
	current := cycleReportFixture(t, "digest-current")
	current.Metrics.M1a.Value = fp64(1.0)
	baseline := current
	baseline.Metrics.M1a.Value = fp64(0.5)
	prev := current
	prev.CorpusDigest = "digest-prev"
	prev.Metrics.M1a.Value = fp64(0.75)

	md := CycleReport{Current: current, Baseline: &baseline, Previous: &prev}.Markdown()

	wants := []string{
		"# Citation quality cycle report (ER-28, issue #207)",
		"corpus_digest: `digest-current`",
		"baseline_digest: `digest-current` (match)",
		"prev_cycle_digest: `digest-prev` (MISMATCH",
		"counts: metrics=11",
		"| metric | value | num/den | status | Δ baseline | Δ prev-cycle | note |",
		// all M1a–M10 metric names
		"| citation_integrity |", "| proven_validity |", "| recall_provable |",
		"| completion |", "| justified_unresolved |", "| degraded_share |",
		"| false_veto |", "| golden_false_flip |", "| elimination_integrity |",
		"| multi_survivor_share |", "| verifier_citation_compliance |",
		// delta vs baseline (+1.0000 - 0.5000) and vs prev-cycle (+0.2500)
		"+0.5000", "+0.2500",
		// M8 violations detail
		"## M8 — elimination_integrity: INV-02 violations",
		"| mini-proven-multisurvivor | h-ms3 |",
		// M9 verdict distribution
		"## M9 — multi_survivor_share: root_cause_status distribution",
		"| PROVEN |",
		// M10 kind distribution
		"## M10 — verifier_citation_compliance: citation_failures kind distribution",
		"| missing_quote | 2 |",
	}
	for _, want := range wants {
		if !strings.Contains(md, want) {
			t.Fatalf("report neobsahuje %q\n---\n%s", want, md)
		}
	}
}

// TestCycleReportPrevOnly — bez baseline: prev-cycle delty sedia, baseline
// hlavička aj stĺpec sú explicitne "—" (žiadne vyfabrikované porovnanie).
func TestCycleReportPrevOnly(t *testing.T) {
	current := cycleReportFixture(t, "digest-current")
	current.Metrics.M1a.Value = fp64(1.0)
	prev := current
	prev.Metrics.M1a.Value = fp64(0.8)

	md := CycleReport{Current: current, Previous: &prev}.Markdown()

	if !strings.Contains(md, "baseline_digest: — (absent)") {
		t.Fatalf("chýba absent baseline hlavička:\n%s", md)
	}
	if !strings.Contains(md, "+0.2000") {
		t.Fatalf("chýba delta voči prev-cycle:\n%s", md)
	}
	if !strings.Contains(md, "| citation_integrity | 1.0000 | 3/4 | ok | — | +0.2000 |") {
		t.Fatalf("baseline stĺpec musí byť — pri prev-cycle-only:\n%s", md)
	}
}

// TestCycleReportOlderSchemaTolerance — metrics.json zo staršej schémy (bez
// IMPL-1 detail polí, neúplný set metrík) nesmie spadnúť: chýbajúce detail
// sekcie renderujú "—", chýbajúce metriky v prev-cycle = "—" delta.
func TestCycleReportOlderSchemaTolerance(t *testing.T) {
	raw := []byte(`{
	  "schema_version": 1,
	  "corpus_digest": "digest-old",
	  "freeze_ts": "2026-01-01T00:00:00Z",
	  "metrics": {
	    "m1a": {"name": "citation_integrity", "value": 0.5, "numerator": 1, "denominator": 2, "status": "ok", "note": "legacy report"}
	  }
	}`)
	var oldFile MetricsFile
	if err := json.Unmarshal(raw, &oldFile); err != nil {
		t.Fatalf("unmarshal older schema: %v", err)
	}
	md := CycleReport{Current: oldFile, Baseline: &oldFile, Previous: &oldFile}.Markdown()

	if !strings.Contains(md, "counts: metrics=11, claims=2, reports=0") {
		t.Fatalf("counts z older schema zle:\n%s", md)
	}
	if !strings.Contains(md, "## M8 — m8: INV-02 violations\n\n—\n") {
		t.Fatalf("M8 detail pri older schema musí byť —:\n%s", md)
	}
	if !strings.Contains(md, "## M9 — m9: root_cause_status distribution\n\n—\n") {
		t.Fatalf("M9 detail pri older schema musí byť —:\n%s", md)
	}
	if !strings.Contains(md, "## M10 — m10: citation_failures kind distribution\n\n—\n") {
		t.Fatalf("M10 detail pri older schema musí byť —:\n%s", md)
	}
	if !strings.Contains(md, "| m2 | — | — | — | — | — | — |") {
		t.Fatalf("chýbajúca metrika v starej schéme musí mať kanonický kľúč a — vo všetkých stĺpcoch:\n%s", md)
	}
}

// TestCycleReportByteStable — dva behy nad identickými vstupmi = bajtová zhoda
// (determinizmus cycle_report.md; žiadny čas behu, žiadna iterácia mapy).
func TestCycleReportByteStable(t *testing.T) {
	current := cycleReportFixture(t, "digest-current")
	baseline := current
	prev := current
	first := CycleReport{Current: current, Baseline: &baseline, Previous: &prev}.Markdown()
	second := CycleReport{Current: current, Baseline: &baseline, Previous: &prev}.Markdown()
	if first != second {
		t.Fatalf("cycle report nie je bajtovo stabilný (len %d vs %d)", len(first), len(second))
	}
}

// TestCycleReportNoteSummary — note-summary escapuje pipe (M1a nota ich má) a
// reže sa na prvý ';' — tabuľka nesmie mať rozbité stĺpce.
func TestCycleReportNoteSummary(t *testing.T) {
	note := "a|b|c; gate_errors=1 counted as failures"
	got := cycleNote(note)
	if strings.Contains(got, " | ") || !strings.Contains(got, `a\|b\|c`) {
		t.Fatalf("pipe nie je escapnutý: %q", got)
	}
	if strings.Contains(got, "gate_errors") {
		t.Fatalf("summary má obsahovať len prvý segment: %q", got)
	}
	long := cycleNote(strings.Repeat("x", cycleNoteMaxRunes+10))
	if !strings.HasSuffix(long, "…") || len([]rune(long)) != cycleNoteMaxRunes+1 {
		t.Fatalf("strop summary zlyhal: %q", long)
	}
}

// TestCycleReportBandMarkers — delta bunky nesú značku pásma: review (⚠) pri
// zmene mimo 2σ pásma, low-n (~) pri n < 10, ok bez značky; legenda pod
// tabuľkou značky vysvetľuje. Hlavička tabuľky ostáva nezmenená.
func TestCycleReportBandMarkers(t *testing.T) {
	current := cycleReportFixture(t, "digest-current")
	// M8: 43/54 = 0.7963 voči baseline 52/54 = 0.963 → pokles mimo pásma.
	m8 := current.Metrics.M8
	m8.Numerator, m8.Denominator = 43, 54
	m8.Value = ratio(43, 54)
	current.Metrics.M8 = m8

	baseline := current
	bm8 := baseline.Metrics.M8
	bm8.Numerator, bm8.Denominator = 52, 54
	bm8.Value = ratio(52, 54)
	baseline.Metrics.M8 = bm8
	// M1a: 3/4 (n=4) → pásmo bezvýznamné aj pri veľkej zmene = low-n.
	bm1a := baseline.Metrics.M1a
	bm1a.Numerator, bm1a.Denominator = 2, 4
	bm1a.Value = ratio(2, 4)
	baseline.Metrics.M1a = bm1a

	md := CycleReport{Current: current, Baseline: &baseline}.Markdown()

	wants := []string{
		"| metric | value | num/den | status | Δ baseline | Δ prev-cycle | note |",
		"-0.1667 " + cycleReviewMarker + " |", // M8 review
		"+0.2500 " + cycleLowNMarker + " |",   // M1a low-n
		"Δ band: 2σ binomické pásmo",          // legenda
	}
	for _, want := range wants {
		if !strings.Contains(md, want) {
			t.Fatalf("report neobsahuje %q\n---\n%s", want, md)
		}
	}
	// Delta v rámci pásma (M5 28/80 nezmenená) nesie len číslo.
	if !strings.Contains(md, "+0.0000") {
		t.Fatalf("chýba delta v rámci pásma:\n%s", md)
	}
}

// TestCycleReportDeltaZeroControl — kontrolný beh nad identickým súborom
// (rovnaký korpus 2×, dôkaz z MR !207) = samé nulové delty a ŽIADNA review
// značka; kalibrácia nesmie vyrábať falošné ⚠.
func TestCycleReportDeltaZeroControl(t *testing.T) {
	current := cycleReportFixture(t, "digest-current")
	same := current
	md := CycleReport{Current: current, Baseline: &same, Previous: &same}.Markdown()

	if strings.Contains(md, cycleReviewMarker+" |") {
		t.Fatalf("nulová delta nesmie byť review:\n%s", md)
	}
	if !strings.Contains(md, "| citation_integrity | 0.7500 | 3/4 | ok | +0.0000 "+cycleLowNMarker+" |") {
		t.Fatalf("M1a (n=4) musí byť low-n aj pri nulovej delte:\n%s", md)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
