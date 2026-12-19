// requirement deliverable 1 — wiring kvórum verdiktov do metriky.
// wiring-only test (rovnaký vzor ako TestTruncationMetricCountsPerSource):
// adaptér verdictMetricsRecorder (agentloop.VerifierVerdictRecorder nad
// kontraktovým counterom gnothective_verifier_verdicts_total{verdict}) pripočíta 1 na
// každý reálny verdikt; label verdict je bounded (tri série, §2.8 kardinalita).
package main

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestVerifierVerdictMetricCountsPerVerdict — counter gnothective_verifier_verdicts_total
// je kontraktový (F-702, §2.8, requirement D1) a MUSÍ mať label verdict
// ∈ {approved,rejected,degraded} (bounded, kvórum konštanty quorum.go; telemetry
// nesmie importovať agentloop — one-way seam). Sčítanie po labeloch: tri verdikty
// sa nelíčia do jednej série (žiadna cluster-kardinalita, §2.8).
func TestVerifierVerdictMetricCountsPerVerdict(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	m, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	rec := newVerifierVerdictMetric(m)

	rec.RecordVerdict(t.Context(), "approved")
	rec.RecordVerdict(t.Context(), "approved")
	rec.RecordVerdict(t.Context(), "rejected")
	rec.RecordVerdict(t.Context(), "degraded")

	ex := parseExposition(t, tgt.scrape(t))
	if typ, ok := ex.familyType(telemetry.MetricVerifierVerdictsTotal); !ok {
		t.Fatalf("chýba kontraktový counter, scrape obsahuje %v", ex.familyNames())
	} else if typ != "counter" {
		t.Errorf("druh family = %q, chcem counter", typ)
	}
	got := map[string]float64{}
	for _, s := range ex.samplesNamed(telemetry.MetricVerifierVerdictsTotal) {
		got[s.labels["verdict"]] += s.value
	}
	if got["approved"] != 2 || got["rejected"] != 1 || got["degraded"] != 1 {
		t.Errorf("počty po verdikte = %v, chcem approved=2, rejected=1, degraded=1", got)
	}

	// nil metrika = TICHO, nie panic: agentloop musí bežať aj keď metrika nie je
	// zainštalovaná (nil-seam kultúra; kvórum rozhodovanie ostáva behavior-
	// preserving). Rovnaká guard ako truncationMetric / fallbackEventRecorder.
	verdictMetricsRecorder{}.RecordVerdict(t.Context(), "approved")
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
