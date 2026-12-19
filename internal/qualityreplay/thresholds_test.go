package qualityreplay

import (
	"math"
	"testing"
)

// rateMetric — podielová metrika s hodnotou konzistentnou s num/den (rovnaká
// cesta ako ComputeMetrics; hodnota, ktorá nie je podielom, je absolútna).
func rateMetric(name string, num, den int) Metric {
	m := Metric{Name: name, Numerator: num, Denominator: den, Status: StatusOK}
	m.Value = ratio(num, den)
	return m
}

// TestNoiseBandEdges — p̂∈{0,1} nesmie dať nulové pásmo: naivné σ=0 by každý
// posun vyhlásilo za materiálny, preto Agrestiho korekcia (k+1)/(n+2) drží
// pásmo > 0 aj na hranici. Prázdny menovateľ a absolútna hodnota pásmo nemajú.
func TestNoiseBandEdges(t *testing.T) {
	const n = 20
	for _, num := range []int{0, n} {
		m := rateMetric("edge", num, n)
		band, ok := NoiseBand(m)
		if !ok || band <= 0 {
			t.Fatalf("num=%d/%d: band=%v ok=%v, chcem pásmo > 0", num, n, band, ok)
		}
		pEff := (float64(num) + 1) / (n + 2)
		want := bandSigma * math.Sqrt(pEff*(1-pEff)/n)
		if math.Abs(band-want) > 1e-12 {
			t.Fatalf("num=%d/%d: band=%v, chcem %v", num, n, band, want)
		}
	}

	if _, ok := NoiseBand(Metric{Name: "no-value", Denominator: n}); ok {
		t.Fatalf("null hodnota nesmie mať pásmo")
	}
	if _, ok := NoiseBand(Metric{Name: "no-den", Value: fp64(0.5)}); ok {
		t.Fatalf("prázdny menovateľ nesmie mať pásmo")
	}
	absolute := Metric{Name: "false_veto", Value: fp64(3), Numerator: 3, Denominator: 40}
	if _, ok := NoiseBand(absolute); ok {
		t.Fatalf("absolútny počet (value=3, num/den=3/40) nesmie mať pásmo")
	}
}

// TestClassifyDelta — ok/review/low-n/manual + neklasifikované prípady
// (null hodnota, chýbajúci referenčný cyklus = prázdny label, render "—").
func TestClassifyDelta(t *testing.T) {
	zero := 0.0
	cases := []struct {
		name  string
		m     Metric
		delta *float64
		want  string
	}{
		{"nulová zmena", rateMetric("m1a", 466, 466), &zero, BandOK},
		{"pokles m8 0.963→0.80", rateMetric("m8", 43, 54), fp64(43.0/54 - 52.0/54), BandReview},
		{"malé n (9)", rateMetric("m4", 1, 9), fp64(0.5), BandLowN},
		{"absolútna metrika", Metric{Name: "false_veto", Value: fp64(3), Numerator: 3, Denominator: 40}, fp64(2), BandManual},
		{"null hodnota", Metric{Name: "recall_provable", Denominator: 10}, fp64(0.1), ""},
		{"chýbajúci referenčný cyklus", rateMetric("m5", 28, 80), nil, ""},
	}
	for _, tc := range cases {
		if got := ClassifyDelta(tc.m, tc.delta); got != tc.want {
			t.Fatalf("%s: ClassifyDelta = %q, chcem %q", tc.name, got, tc.want)
		}
	}
}

// TestClassifyDeltaBandBoundary — |Δ| presne na hranici pásma je ešte ok
// (klasifikácia je ≤ pásmo), tesne nad hranicou je review.
func TestClassifyDeltaBandBoundary(t *testing.T) {
	m := rateMetric("m1b", 4, 52)
	band, ok := NoiseBand(m)
	if !ok {
		t.Fatalf("pásmo pre 4/52 neexistuje")
	}
	if got := ClassifyDelta(m, fp64(band*(1-1e-9))); got != BandOK {
		t.Fatalf("tesne pod pásmom = %q, chcem %q", got, BandOK)
	}
	if got := ClassifyDelta(m, fp64(band*(1+1e-9))); got != BandReview {
		t.Fatalf("tesne nad pásmom = %q, chcem %q", got, BandReview)
	}
}

// TestOneFlipInsideNoiseBand — jedno otočené pozorovanie pri n=466 (m1a
// 466/466 → 465/466, Δ≈-0.0021) je VNÚTRI 2σ pásma, teda "ok", nie "review".
// Toto je očakávaný dôsledok kalibrácie (jeden flip je štatisticky
// nerozoznateľný od šumu pri tomto n) — zámerne zdokumentované; ak sa má
// prehodnotiť, patrí to do kalibračného docs MR, nie do tichého ladenia prahu.
func TestOneFlipInsideNoiseBand(t *testing.T) {
	current := rateMetric("citation_integrity", 465, 466)
	delta := 465.0/466 - 1.0
	if math.Abs(delta) > 0.0025 {
		t.Fatalf("predpoklad testu: jedno otočenie ≈ 0.0021, vyšlo %v", delta)
	}
	if got := ClassifyDelta(current, &delta); got != BandOK {
		t.Fatalf("jedno otočenie pri n=466 = %q, chcem %q (vo vnútri 2σ pásma)", got, BandOK)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
