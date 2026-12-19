// (S3/AC5) — cmd adaptér closureRepairMetric wiring test. Overuje
// že agentloop.ClosureRepairRecorder adaptér pripočíta do kontraktových
// counterov gnothective_closure_repair_rounds_total,
// gnothective_hypotheses_undecided_at_final_total (o zadaný počet) a
// gnothective_closure_repair_success_total — všetky bez labelov (§2.8
// kardinalita: žiadne investigation/cluster ID) — a že nil Metrics = tichý
// no-op (nil-seam kultúra). Rovnaký vzor ako protocol_parse_metric_test.go /
// citation_repair_adapter_test.go.
package main

import (
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestClosureRepairAdapterCounts — dve repair kolá, dva úspechy a jeden
// posledný stav nerozhodnutých hypotéz (2) prežijú SDK cestu s presnými
// scenármi: rounds=2, success=2, undecided=2, každý práve 1 séria bez
// atribútov (meno série = kontraktové gnothective_* meno, žiadny cluster ID).
func TestClosureRepairAdapterCounts(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("issue334-closure-repair-metric-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	rec := newClosureRepairMetric(m)

	rec.RecordClosureRepairRound(t.Context(), 3)
	rec.RecordClosureRepairRound(t.Context(), 1)
	rec.RecordClosureRepairSuccess(t.Context())
	rec.RecordClosureRepairSuccess(t.Context())
	rec.RecordHypothesesUndecidedAtFinal(t.Context(), 2)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			sum, ok := met.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s dátový typ %T, očakávam Sum[int64] (counter)", met.Name, met.Data)
			}
			if len(sum.DataPoints) != 1 {
				t.Fatalf("%s: %d sérií, čakám práve 1 (bez labelov)", met.Name, len(sum.DataPoints))
			}
			if n := sum.DataPoints[0].Attributes.Len(); n != 0 {
				t.Fatalf("%s: %d atribútov, čakám 0 (§2.8 — žiadne investigation ID)", met.Name, n)
			}
			got[met.Name] += sum.DataPoints[0].Value
		}
	}
	want := map[string]int64{
		telemetry.MetricClosureRepairRoundsTotal:        2,
		telemetry.MetricClosureRepairSuccessTotal:       2,
		telemetry.MetricHypothesesUndecidedAtFinalTotal: 2,
	}
	if len(got) != len(want) {
		t.Fatalf("exponovaných %d sérií %v, čakám práve %d (rounds/success/undecided)", len(got), got, len(want))
	}
	for name, w := range want {
		if got[name] != w {
			t.Fatalf("%s = %v, očakávam %v", name, got[name], w)
		}
	}

	// nil metrika = TICHO, nie panic (nil-seam kultúra).
	closureRepairMetric{}.RecordClosureRepairRound(t.Context(), 1)
	closureRepairMetric{}.RecordClosureRepairSuccess(t.Context())
	closureRepairMetric{}.RecordHypothesesUndecidedAtFinal(t.Context(), 1)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
