package ingest

// Unit testy baseline/compare primitíva (review finding STAGE-3b, test plán
// S3a §6 body 1–4): parsovanie argumentu, výpočet posunutého okna, štatistika
// (Welch z pre prom, Poisson z pre loki, minimum support, výber série,
// tie-break) a formát jedného `baseline:` riadku.

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// obsTestRows — renderované riadky tvaru "ts | hodnota | labels" (presne to,
// čo produkuje promMatrixFiltered) pre zadané kumulatívne hodnoty.
func obsTestRows(labels string, start time.Time, step time.Duration, values []float64) string {
	lines := make([]string, 0, len(values))
	for i, v := range values {
		ts := start.Add(time.Duration(i) * step).UTC().Format(time.RFC3339Nano)
		line := ts + obsSep + strconv.FormatFloat(v, 'f', -1, 64)
		if labels != "" {
			line += obsSep + labels
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// obsTestStart — fixný čas (determinizmus; štatistika používa len rozdiely).
var obsTestStart = time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)

// parseBaselineCase — jeden riadok tabuľkového testu ParseObsBaseline.
type parseBaselineCase struct {
	name    string
	args    map[string]any
	wantD   time.Duration
	wantOK  bool
	wantErr string
}

// TestParseObsBaseline_Table — validné/invalidné duration hodnoty; chýbajúci
// aj explicitný null = "neposlané" (žiadny druhý ťah).
func TestParseObsBaseline_Table(t *testing.T) {
	cases := []parseBaselineCase{
		{name: "absent", args: map[string]any{"query": "up"}, wantOK: false},
		{name: "nil", args: map[string]any{"query": "up", "baseline": nil}, wantOK: false},
		{name: "30m", args: map[string]any{"baseline": "30m"}, wantD: 30 * time.Minute, wantOK: true},
		{name: "1h", args: map[string]any{"baseline": "1h"}, wantD: time.Hour, wantOK: true},
		{name: "168h", args: map[string]any{"baseline": "168h"}, wantD: 168 * time.Hour, wantOK: true},
		{name: "empty", args: map[string]any{"baseline": "  "}, wantErr: "tool arg invalid: baseline: empty duration"},
		{name: "zero", args: map[string]any{"baseline": "0s"}, wantErr: "tool arg invalid: baseline: must be positive duration"},
		{name: "negative", args: map[string]any{"baseline": "-5m"}, wantErr: "tool arg invalid: baseline: must be positive duration"},
		{name: "too-large", args: map[string]any{"baseline": "169h"}, wantErr: "tool arg invalid: baseline: max lookback 168h"},
		{name: "rfc3339", args: map[string]any{"baseline": "2026-11-08T10:00:00Z"}, wantErr: "tool arg invalid: baseline: invalid duration"},
		{name: "non-string", args: map[string]any{"baseline": 30}, wantErr: "tool arg invalid: baseline: must be duration string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkParseObsBaselineCase(t, tc) })
	}
}

// checkParseObsBaselineCase — jedno tvrdenie tabuľky (chyba vs hodnota).
func checkParseObsBaselineCase(t *testing.T, tc parseBaselineCase) {
	t.Helper()
	d, ok, err := ParseObsBaseline(tc.args)
	if tc.wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("err = %v, čakám %q", err, tc.wantErr)
		}
		return
	}
	if err != nil {
		t.Fatalf("neočakávaná chyba: %v", err)
	}
	if ok != tc.wantOK || d != tc.wantD {
		t.Fatalf("got (%v,%v), čakám (%v,%v)", d, ok, tc.wantD, tc.wantOK)
	}
}

// TestObsBaselineWindow_Shift — kontrolné okno je [from-d, to-d], rovnaká dĺžka.
func TestObsBaselineWindow_Shift(t *testing.T) {
	to := obsTestStart
	from := to.Add(-30 * time.Minute)
	bFrom, bTo := ObsBaselineWindow(from, to, time.Hour)
	if !bFrom.Equal(from.Add(-time.Hour)) || !bTo.Equal(to.Add(-time.Hour)) {
		t.Fatalf("okno = %v..%v, čakám %v..%v", bFrom, bTo, from.Add(-time.Hour), to.Add(-time.Hour))
	}
	if bTo.Sub(bFrom) != to.Sub(from) {
		t.Fatalf("dĺžka okna sa zmenila: %v vs %v", bTo.Sub(bFrom), to.Sub(from))
	}
}

// TestCompareObsBaseline_Prom_CounterSignificant — counter s variabilnými
// prírastkami: kontrolné okno pomaly, aktuálne rýchlo → |z| >= 3 → COUNTER,
// delta = rozdiel priemerných rate, n = min pozorovaní.
func TestCompareObsBaseline_Prom_CounterSignificant(t *testing.T) {
	labels := "__name__=litellm_deployment_failure_responses_total,api_provider=hosted_vllm"
	base := obsTestRows(labels, obsTestStart, time.Minute, []float64{0, 1, 3, 6, 10})
	cur := obsTestRows(labels, obsTestStart, time.Minute, []float64{0, 20, 50, 90, 140})
	stat := CompareObsBaseline("prom_query", cur, base, "litellm_deployment_failure_responses_total")
	if !stat.Comparable {
		t.Fatalf("stat nie je comparable: %+v", stat)
	}
	if stat.Series != labels {
		t.Fatalf("series = %q, čakám %q", stat.Series, labels)
	}
	if stat.N != 4 {
		t.Fatalf("n = %d, čakám 4 (min pozorovaní)", stat.N)
	}
	if stat.Verdict != ObsBaselineVerdictCounter {
		t.Fatalf("verdict = %q, čakám COUNTER (z=%v)", stat.Verdict, stat.Z)
	}
	if stat.Delta <= 0 {
		t.Fatalf("delta = %v, čakám kladný rozdiel rate", stat.Delta)
	}
	if stat.BaseSamples != 5 || stat.CurSamples != 5 {
		t.Fatalf("samples base/cur = %d/%d, čakám 5/5", stat.BaseSamples, stat.CurSamples)
	}
}

// TestCompareObsBaseline_Prom_GaugeEqual — gauge bez zmeny → z=0 → SUPPORT.
func TestCompareObsBaseline_Prom_GaugeEqual(t *testing.T) {
	labels := "__name__=litellm_deployment_state,api_provider=hosted_vllm"
	base := obsTestRows(labels, obsTestStart, time.Minute, []float64{1, 1, 1, 1})
	cur := obsTestRows(labels, obsTestStart, time.Minute, []float64{1, 1, 1, 1})
	stat := CompareObsBaseline("prom_query", cur, base, "litellm_deployment_state")
	if !stat.Comparable || stat.Z != 0 || stat.Verdict != ObsBaselineVerdictSupport {
		t.Fatalf("stat = %+v, čakám comparable z=0 SUPPORT", stat)
	}
}

// TestCompareObsBaseline_Prom_MinimumSupport — jednovzorková séria nie je
// porovnateľná; n = baseline vzorky, verdict none.
func TestCompareObsBaseline_Prom_MinimumSupport(t *testing.T) {
	labels := "__name__=up,job=api"
	base := obsTestRows(labels, obsTestStart, time.Minute, []float64{1})
	cur := obsTestRows(labels, obsTestStart, time.Minute, []float64{0})
	stat := CompareObsBaseline("prom_query", cur, base, "up")
	if stat.Comparable {
		t.Fatalf("jednovzorková séria nesmie byť comparable: %+v", stat)
	}
	if stat.Verdict != ObsBaselineVerdictNone || stat.N != 1 {
		t.Fatalf("stat = %+v, čakám none/n=1", stat)
	}
	if stat.BaseSamples != 1 || stat.CurSamples != 1 {
		t.Fatalf("samples = %d/%d, čakám 1/1", stat.BaseSamples, stat.CurSamples)
	}
}

// TestCompareObsBaseline_Prom_SeriesSelection — vyberá sa séria s max |z|.
func TestCompareObsBaseline_Prom_SeriesSelection(t *testing.T) {
	labelsA := "__name__=x_total,id=a"
	labelsB := "__name__=y_gauge,id=b"
	base := strings.Join([]string{
		obsTestRows(labelsA, obsTestStart, time.Minute, []float64{0, 1, 2, 3}),
		obsTestRows(labelsB, obsTestStart, time.Minute, []float64{5, 5, 5, 5}),
	}, "\n")
	cur := strings.Join([]string{
		obsTestRows(labelsA, obsTestStart, time.Minute, []float64{0, 30, 70, 120}),
		obsTestRows(labelsB, obsTestStart, time.Minute, []float64{5, 5, 5, 5}),
	}, "\n")
	stat := CompareObsBaseline("prom_query", cur, base, "x_total")
	if !stat.Comparable || stat.Series != labelsA {
		t.Fatalf("stat = %+v, čakám výber %q (max |z|)", stat, labelsA)
	}
}

// TestCompareObsBaseline_Prom_TieBreakLexicographic — rovnaké |z| → prvý
// lexikografický label (deterministické).
func TestCompareObsBaseline_Prom_TieBreakLexicographic(t *testing.T) {
	labelsA := "__name__=x_total,id=a"
	labelsB := "__name__=x_total,id=b"
	base := strings.Join([]string{
		obsTestRows(labelsA, obsTestStart, time.Minute, []float64{0, 1, 3, 6}),
		obsTestRows(labelsB, obsTestStart, time.Minute, []float64{0, 1, 3, 6}),
	}, "\n")
	cur := strings.Join([]string{
		obsTestRows(labelsA, obsTestStart, time.Minute, []float64{0, 20, 50, 90}),
		obsTestRows(labelsB, obsTestStart, time.Minute, []float64{0, 20, 50, 90}),
	}, "\n")
	stat := CompareObsBaseline("prom_query", cur, base, "x_total")
	if stat.Series != labelsA {
		t.Fatalf("series = %q, čakám lexikograficky prvý %q", stat.Series, labelsA)
	}
}

// TestCompareObsBaseline_Prom_SkipsInvalidRows — neplatné riadky a counter
// reset sa preskočia (žiadna panika, žiadna falošná vzorka).
func TestCompareObsBaseline_Prom_SkipsInvalidRows(t *testing.T) {
	labels := "__name__=restarts_total,pod=tempo-0"
	base := strings.Join([]string{
		"not-a-timestamp | 1 | " + labels,
		obsTestStart.Format(time.RFC3339Nano) + " | NaN | " + labels,
		obsTestRows(labels, obsTestStart, time.Minute, []float64{5, 1, 2, 3}),
	}, "\n")
	cur := obsTestRows(labels, obsTestStart, time.Minute, []float64{0, 1, 2, 3})
	stat := CompareObsBaseline("prom_query", cur, base, "restarts_total")
	if stat.BaseSamples != 4 {
		t.Fatalf("BaseSamples = %d, čakám 4 (neplatné riadky preskočené)", stat.BaseSamples)
	}
	if !stat.Comparable {
		t.Fatalf("stat nie je comparable: %+v", stat)
	}
}

// TestCompareObsBaseline_Loki — agregátny Poisson z: 12 baseline riadkov vs 0
// aktuálnych → |z| >= 3 → COUNTER; n = n_cur + n_base.
func TestCompareObsBaseline_Loki(t *testing.T) {
	base := strings.Repeat("2026-11-08T09:00:00Z | line\n", 12)
	stat := CompareObsBaseline("loki_query", "", base, `{app="x"}`)
	if !stat.Comparable || stat.Verdict != ObsBaselineVerdictCounter {
		t.Fatalf("stat = %+v, čakám comparable COUNTER", stat)
	}
	if stat.N != 12 || stat.BaseSamples != 12 || stat.CurSamples != 0 {
		t.Fatalf("n/samples = %d/%d/%d, čakám 12/12/0", stat.N, stat.BaseSamples, stat.CurSamples)
	}
	if stat.Series != `{app="x"}` {
		t.Fatalf("series = %q, čakám query fallback", stat.Series)
	}
}

// TestCompareObsBaseline_Loki_MinimumSupport — n_cur + n_base < 6 → none.
func TestCompareObsBaseline_Loki_MinimumSupport(t *testing.T) {
	cur := "2026-11-08T10:00:00Z | a\n2026-11-08T10:00:01Z | b\n"
	base := "2026-11-08T09:00:00Z | a\n2026-11-08T09:00:01Z | b\n2026-11-08T09:00:02Z | c\n"
	stat := CompareObsBaseline("loki_query", cur, base, `{app="x"}`)
	if stat.Comparable || stat.Verdict != ObsBaselineVerdictNone {
		t.Fatalf("stat = %+v, čakám none (support 5 < 6)", stat)
	}
}

// TestCompareObsBaseline_Loki_Support — malý rozdiel (5 vs 1) → SUPPORT.
func TestCompareObsBaseline_Loki_Support(t *testing.T) {
	cur := strings.Repeat("2026-11-08T10:00:00Z | line\n", 5)
	base := "2026-11-08T09:00:00Z | line\n"
	stat := CompareObsBaseline("loki_query", cur, base, `{app="x"}`)
	if !stat.Comparable || stat.Verdict != ObsBaselineVerdictSupport {
		t.Fatalf("stat = %+v, čakám SUPPORT (z≈1.63)", stat)
	}
}

// TestObsBaselineStat_Line — presný formát hlavičky (comparable aj n/a vetva)
// a strop 120 znakov série.
func TestObsBaselineStat_Line(t *testing.T) {
	from := time.Date(2026, 11, 8, 20, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 8, 20, 30, 0, 0, time.UTC)
	comparable := ObsBaselineStat{
		From: from, To: to, Series: `up{job="x"}`, Comparable: true,
		Delta: 0.25, Z: 4.123, N: 30, Verdict: ObsBaselineVerdictCounter,
	}
	want := `baseline: 2026-11-08T20:00:00Z..2026-11-08T20:30:00Z series="up{job=\"x\"}" delta=+0.250 z=+4.12 n=30 verdict_hint=COUNTER`
	if got := comparable.Line(); got != want {
		t.Fatalf("line:\ngot:  %s\nwant: %s", got, want)
	}
	notComparable := ObsBaselineStat{From: from, To: to, Series: "x", N: 12}
	wantNone := `baseline: 2026-11-08T20:00:00Z..2026-11-08T20:30:00Z series="x" delta=n/a z=n/a n=12 verdict_hint=none`
	if got := notComparable.Line(); got != wantNone {
		t.Fatalf("line:\ngot:  %s\nwant: %s", got, wantNone)
	}
	long := ObsBaselineStat{From: from, To: to, Series: strings.Repeat("a", 200), N: 1}
	line := long.Line()
	if !strings.Contains(line, `series="`+strings.Repeat("a", obsBaselineSeriesMax-1)+`…"`) {
		t.Fatalf("séria nie je orezaná na %d znakov + elipsa: %s", obsBaselineSeriesMax, line)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
