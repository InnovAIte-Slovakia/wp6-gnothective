// requirement AK-3b deliverable — wiring potlačenia SO obálky do
// metriky. wiring-only test (rovnaký vzor ako TestVerifierVerdictMetricCounts-
// PerVerdict / TestRunInvestigateStageSuppressNotError): adaptér
// soEnvelopeMetric (agentloop.SOEnvelopeDisabledRecorder nad kontraktovým
// counterom gnothective_so_envelope_disabled_total) pripočíta 1 na každé
// potlačenie; counter je bez labelov (§2.8 kardinalita).
package main

import (
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestSOEnvelopeMetricCountsSuppressions — counter
// gnothective_so_envelope_disabled_total je kontraktový (§2.8, requirement
// AK-3b): každé potlačenie response_format obálky (model bez structured
// outputs) pripočíta 1; žiadne business labely (kardinalita §2.8 — žiadne
// per-model labely, žiadne cluster ID).
func TestSOEnvelopeMetricCountsSuppressions(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t929-ak3b-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	rec := newSOEnvelopeMetric(m)

	rec.RecordSOEnvelopeDisabled(t.Context())
	rec.RecordSOEnvelopeDisabled(t.Context())

	if got := counterSum(t, reader, telemetry.MetricSOEnvelopeDisabledTotal); got != 2 {
		t.Fatalf("so_envelope_disabled_total = %v, očakávam 2 (dve potlačenia)", got)
	}

	// Presne jedna séria bez business labelov — kontrakt §2.8 (žiadna
	// kardinalita podľa modelu ani kopy).
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			if met.Name != telemetry.MetricSOEnvelopeDisabledTotal {
				continue
			}
			found = true
			sum, ok := met.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s dátový typ %T, očakávam Sum[int64]", met.Name, met.Data)
			}
			if len(sum.DataPoints) != 1 {
				t.Fatalf("%s: %d sérií, chcem práve 1 (bez labelov)", met.Name, len(sum.DataPoints))
			}
			if n := sum.DataPoints[0].Attributes.Len(); n != 0 {
				t.Fatalf("%s: %d atribútov série, kontrakt §2.8 žiada bez labelov", met.Name, n)
			}
		}
	}
	if !found {
		t.Fatalf("chýba %s v zbere", telemetry.MetricSOEnvelopeDisabledTotal)
	}

	// nil metrika = TICHO, nie panic: agentloop musí bežať aj keď metrika nie
	// je zainštalovaná (nil-seam kultúra; rozhodovanie o obálke ostáva
	// behavior-preserving). Rovnaká guard ako verdictMetricsRecorder.
	soEnvelopeMetric{}.RecordSOEnvelopeDisabled(t.Context())
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
