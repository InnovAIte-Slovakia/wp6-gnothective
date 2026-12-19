// review finding (S5) — cmd adaptér citationRepairMetric: napojenie
// agentloop.CitationRepairRecorder seamu na kontraktové countery
// gnothective_citation_repair_total{outcome,reason} a
// gnothective_citation_claim_dropped_total{reason}. Testy overujú počet
// inkrementov, bounded label sadu (žiadny investigation/evidence ID) a
// nil-seam no-op — rovnaký vzor ako llm_empty_output_adapter_test.go.
package main

import (
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// newCitationRepairTestMetrics — telemetry.Metrics nad ManualReaderom (vzor
// TestLLMEmptyOutputMetricCountsEmptyStop).
func newCitationRepairTestMetrics(t *testing.T) (*telemetry.Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("er62-s5-adapter-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	return m, reader
}

// citationRepairTotal — súčet VŠETKÝCH dátových bodov
// gnothective_citation_repair_total (counter má viac sérií podľa
// outcome+reason; counterSum vracia len prvú sériu).
func citationRepairTotal(t *testing.T, reader *sdkmetric.ManualReader) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			if met.Name != telemetry.MetricCitationRepairTotal {
				continue
			}
			sum, ok := met.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s dátový typ %T, očakávam Sum[int64]", met.Name, met.Data)
			}
			for _, dp := range sum.DataPoints {
				total += dp.Value
			}
		}
	}
	return total
}

// TestCitationRepairMetricRecordsOutcome — jeden repair turn = +1 v
// gnothective_citation_repair_total s práve dvoma bounded labelmi
// (outcome, reason); druhý turn s iným outcome je DRUHÁ séria.
func TestCitationRepairMetricRecordsOutcome(t *testing.T) {
	m, reader := newCitationRepairTestMetrics(t)
	rec := newCitationRepairMetric(m)

	rec.RecordRepairOutcome(t.Context(), telemetry.CitationRepairOutcomeApplied,
		telemetry.CitationRepairReasonNumberMismatch)
	rec.RecordRepairOutcome(t.Context(), telemetry.CitationRepairOutcomeApplied,
		telemetry.CitationRepairReasonNumberMismatch)
	rec.RecordRepairOutcome(t.Context(), telemetry.CitationRepairOutcomeSkipped,
		telemetry.CitationRepairReasonStatementNotGrounded)

	// Dve série (applied + skipped) — súčet dátových bodov, nie prvý bod
	// (counterSum vracia prvú sériu; tu ich je viac podľa outcome/reason).
	if got := citationRepairTotal(t, reader); got != 3 {
		t.Fatalf("citation_repair_total = %d, očakávam 3 (2× applied + 1× skipped)", got)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	series := 0
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			if met.Name != telemetry.MetricCitationRepairTotal {
				continue
			}
			sum, ok := met.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s dátový typ %T, očakávam Sum[int64]", met.Name, met.Data)
			}
			series = len(sum.DataPoints)
			for _, dp := range sum.DataPoints {
				// §2.8 kardinalita: práve dve labely, obe z bounded slovníka.
				if n := dp.Attributes.Len(); n != 2 {
					t.Fatalf("%s: %d atribútov, čakám 2 (outcome,reason)", met.Name, n)
				}
				if _, ok := dp.Attributes.Value(attribute.Key("outcome")); !ok {
					t.Fatalf("%s: chýba label outcome", met.Name)
				}
				if _, ok := dp.Attributes.Value(attribute.Key("reason")); !ok {
					t.Fatalf("%s: chýba label reason", met.Name)
				}
			}
		}
	}
	if series != 2 {
		t.Fatalf("%s: %d sérií, čakám 2 (applied+number_mismatch, skipped+statement_not_grounded)", telemetry.MetricCitationRepairTotal, series)
	}
}

// TestCitationRepairMetricRecordsClaimDrop — drop counter má JEDINÝ label
// (reason) a počíta jednotlivé dropy (dva dropy = 2), nie turny.
func TestCitationRepairMetricRecordsClaimDrop(t *testing.T) {
	m, reader := newCitationRepairTestMetrics(t)
	rec := newCitationRepairMetric(m)

	rec.RecordClaimDrop(t.Context(), telemetry.CitationRepairReasonExcerptMismatch)
	rec.RecordClaimDrop(t.Context(), telemetry.CitationRepairReasonExcerptMismatch)

	if got := counterSum(t, reader, telemetry.MetricCitationClaimDroppedTotal); got != 2 {
		t.Fatalf("citation_claim_dropped_total = %d, očakávam 2 (dva dropy)", got)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			if met.Name != telemetry.MetricCitationClaimDroppedTotal {
				continue
			}
			sum, ok := met.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s dátový typ %T, očakávam Sum[int64]", met.Name, met.Data)
			}
			if len(sum.DataPoints) != 1 {
				t.Fatalf("%s: %d sérií, chcem práve 1 (rovnaký reason)", met.Name, len(sum.DataPoints))
			}
			attrs := sum.DataPoints[0].Attributes
			if n := attrs.Len(); n != 1 {
				t.Fatalf("%s: %d atribútov, čakám 1 (reason) — §2.8 kardinalita", met.Name, n)
			}
			reason, ok := attrs.Value(attribute.Key("reason"))
			if !ok {
				t.Fatalf("%s: chýba label reason", met.Name)
			}
			if got := reason.AsString(); got != telemetry.CitationRepairReasonExcerptMismatch {
				t.Fatalf("%s: reason=%q, čakám %q", met.Name, got, telemetry.CitationRepairReasonExcerptMismatch)
			}
		}
	}
}

// TestCitationRepairMetricNilMetricsNoop — nil Metrics = TICHO, nie panic
// (nil-seam kultúra; cmd beží aj bez metrík — testy, CLI cesty).
func TestCitationRepairMetricNilMetricsNoop(t *testing.T) {
	rec := citationRepairMetric{}
	rec.RecordRepairOutcome(t.Context(), telemetry.CitationRepairOutcomeApplied,
		telemetry.CitationRepairReasonExcerptMismatch)
	rec.RecordClaimDrop(t.Context(), telemetry.CitationRepairReasonExcerptMismatch)
}

// TestCitationRepairLabelVocabPin — pin bounded slovníka: reason menovky
// telemetry MUSIA byť zhodné s citation.Reason* (telemetry nesmie importovať
// citation, vrstvenie §4.5 — preto pin tu, v kompozičnom koreni) a
// outcome menovky s literálmi, ktoré agentloop posiela
// (citationRepairOutcome*, pin v internal/core/agentloop teste).
func TestCitationRepairLabelVocabPin(t *testing.T) {
	for _, tc := range []struct{ telemetryValue, citationValue string }{
		{telemetry.CitationRepairReasonEvidenceNotFound, citation.ReasonEvidenceNotFound},
		{telemetry.CitationRepairReasonExcerptMismatch, citation.ReasonExcerptMismatch},
		{telemetry.CitationRepairReasonEntityMismatch, citation.ReasonEntityMismatch},
		{telemetry.CitationRepairReasonNumberMismatch, citation.ReasonNumberMismatch},
		{telemetry.CitationRepairReasonLabelMismatch, "label_mismatch"},
		{telemetry.CitationRepairReasonStatementNotGrounded, citation.ReasonStatementNotGrounded},
		// review finding AK-5: okrajový citation-gate drop je DRUHÝ
		// producent claim-drop countera — dôvod nesie citation konštanta.
		{telemetry.CitationRepairReasonPeripheralCitationFail, citation.ClaimDropReasonPeripheralCitationFail},
	} {
		if tc.telemetryValue != tc.citationValue {
			t.Fatalf("reason label drift: telemetry=%q, čakám %q (bounded slovník nesmie divergovať)",
				tc.telemetryValue, tc.citationValue)
		}
	}
	for _, tc := range []struct{ telemetryValue, want string }{
		{telemetry.CitationRepairOutcomeApplied, "applied"},
		{telemetry.CitationRepairOutcomeRejected, "rejected"},
		{telemetry.CitationRepairOutcomeFailed, "failed"},
		{telemetry.CitationRepairOutcomeSkipped, "skipped"},
	} {
		if tc.telemetryValue != tc.want {
			t.Fatalf("outcome label drift: telemetry=%q, čakám %q", tc.telemetryValue, tc.want)
		}
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S4/AK-5: TestCitationRepairLabelVocabPin — pin rozšírený o telemetry.CitationRepairReasonPeripheralCitationFail ↔ citation.ClaimDropReasonPeripheralCitationFail (druhý producent claim-drop countera))
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
