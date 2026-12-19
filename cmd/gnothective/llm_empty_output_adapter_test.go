// review finding F4b (AK-3) — cmd adaptér llmEmptyOutputMetric wiring test.
// Overuje, že agentloop.LLMEmptyOutputRecorder adaptér pripočíta 1 do
// kontraktového counteru gnothective_llm_empty_output_total{model,role,class} s bounded
// labelmi a že nil Metrics = tichý no-op (nil-seam kultúra). Rovnaký vzor ako
// TestFallbackEventRecorderCountsFallback / TestSOEnvelopeMetricCountsSuppressions.
package main

import (
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestLLMEmptyOutputMetricCountsEmptyStop — dva empty-stop eventy = counter 2;
// séria nesie presne 3 bounded labely (model, role, class), žiadny investigation ID.
func TestLLMEmptyOutputMetricCountsEmptyStop(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("er39-f4b-adapter-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	rec := newLLMEmptyOutputMetric(m)

	rec.RecordLLMEmptyOutput(t.Context(), "deepseek-v4.1-flash", "lead", "E-stop")
	rec.RecordLLMEmptyOutput(t.Context(), "deepseek-v4.1-flash", "lead", "E-stop")

	if got := counterSum(t, reader, telemetry.MetricLLMEmptyOutputTotal); got != 2 {
		t.Fatalf("llm_empty_output_total = %v, očakávam 2 (dva empty-stop eventy)", got)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			if met.Name != telemetry.MetricLLMEmptyOutputTotal {
				continue
			}
			found = true
			sum, ok := met.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s dátový typ %T, očakávam Sum[int64]", met.Name, met.Data)
			}
			if len(sum.DataPoints) != 1 {
				t.Fatalf("%s: %d sérií, chcem práve 1 (rovnaké labely)", met.Name, len(sum.DataPoints))
			}
			attrs := sum.DataPoints[0].Attributes
			if n := attrs.Len(); n != 3 {
				t.Fatalf("%s: %d atribútov, čakám 3 (model,role,class) — §2.8 kardinalita", met.Name, n)
			}
			for _, want := range []struct{ key, val string }{
				{"model", "deepseek-v4.1-flash"},
				{"role", "lead"},
				{"class", "E-stop"},
			} {
				v, ok := attrs.Value(attribute.Key(want.key))
				if !ok {
					t.Fatalf("%s: chýba label %q", met.Name, want.key)
				}
				if got := v.AsString(); got != want.val {
					t.Fatalf("%s: label %q = %q, čakám %q", met.Name, want.key, got, want.val)
				}
			}
		}
	}
	if !found {
		t.Fatalf("chýba %s v zbere", telemetry.MetricLLMEmptyOutputTotal)
	}

	// nil metrika = TICHO, nie panic (nil-seam kultúra).
	llmEmptyOutputMetric{}.RecordLLMEmptyOutput(t.Context(), "m", "lead", "E-length")
}

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding AK-5/D2: adapter test overuje 3 bounded labely model+role+class (class=E-stop), séria zostáva 1 pri rovnakých labeloch).
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
