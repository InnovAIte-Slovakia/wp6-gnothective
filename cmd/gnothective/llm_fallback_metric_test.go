// review finding F4c — fallback share-view counter wiring test. Overuje, že
// cmd adaptér fallbackEventRecorder (agentloop.FallbackRecorder) pripočíta 1 do
// kontraktového counteru gnothective_llm_fallback_total{from,to,reason} na každý
// fallback prepín, s bounded labelmi (model identita + fallbackReason slovník;
// investigation_id sa do labelov NEDÁVA — §2.8 kardinalita). Rovnaký vzor ako
// TestSOEnvelopeMetricCountsSuppressions (ManualReader + counterSum).
package main

import (
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestFallbackEventRecorderCountsFallback — jeden prepín = jedna observácia
// s labelmi from/to/reason; nil Metrics = tichý no-op (nil-seam kultúra).
func TestFallbackEventRecorderCountsFallback(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("er39-f4c-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	rec := fallbackEventRecorder{m: m}

	rec.RecordFallback(t.Context(), "lead", "deepseek-v4.1-flash", "glm-5.3", "empty output")

	if got := counterSum(t, reader, telemetry.MetricLLMFallbackTotal); got != 1 {
		t.Fatalf("llm_fallback_total = %v, očakávam 1 (jeden prepín)", got)
	}

	// Presne jedna séria s bounded labelmi from/to/reason (§2.8 kardinalita —
	// žiadne investigation/cluster ID).
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			if met.Name != telemetry.MetricLLMFallbackTotal {
				continue
			}
			found = true
			sum, ok := met.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s dátový typ %T, očakávam Sum[int64]", met.Name, met.Data)
			}
			if len(sum.DataPoints) != 1 {
				t.Fatalf("%s: %d sérií, chcem práve 1", met.Name, len(sum.DataPoints))
			}
			attrs := sum.DataPoints[0].Attributes
			if n := attrs.Len(); n != 3 {
				t.Fatalf("%s: %d atribútov, čakám 3 (from,to,reason)", met.Name, n)
			}
			for _, want := range []struct{ key, val string }{
				{"from", "deepseek-v4.1-flash"},
				{"to", "glm-5.3"},
				{"reason", "empty output"},
			} {
				v, ok := attrs.Value(attribute.Key(want.key))
				if !ok {
					t.Fatalf("%s: chýba label %q", met.Name, want.key)
				}
				if got := v.AsString(); got != want.val {
					t.Fatalf("%s: label %q = %q, čakám %q (bounded hodnota)", met.Name, want.key, got, want.val)
				}
			}
		}
	}
	if !found {
		t.Fatalf("chýba %s v zbere", telemetry.MetricLLMFallbackTotal)
	}

	// nil metrika = TICHO, nie panic (nil-seam kultúra).
	fallbackEventRecorder{}.RecordFallback(t.Context(), "lead", "a", "b", "c")
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
