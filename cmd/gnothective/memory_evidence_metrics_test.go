// Testy metrík pamäte investigácie a retencie dôkazov (review finding S6
// owner addendum merateľnosť). Každý test overuje PRESNÝ kontrakt novej série:
//
//	memory_facts_total / memory_facts_with_full_evidence_total — SaveFact;
//	evidence_bytes_total — uložená forma pri Record (presne N bajtov);
//	evidence_downsized_bytes_total — close hook aj retention-run backstop
//	(store-om vrátené bytesRemoved, žiadny odhad);
//	EvidenceRenderSurface* — parita agentloop ↔ telemetry (bounded slovník).
//
// Manuálny reader + counterSum (existujúci vzor cmd metric testov) drží asserty
// na hodnote série, nie na logoch.
package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// newMetricsWithReader — telemetry.Metrics nad ManualReaderom pre asserty série.
func newMetricsWithReader(t *testing.T) (*telemetry.Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	m, err := telemetry.NewMetrics(sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(reader)).Meter("er69b-s6-metrics-test"))
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	return m, reader
}

// TestInvestigationMemoryAdapterSaveFactCounters — plne podložený fakt
// (všetky evidence_ids complete=true) inkrementuje OBA countery; fakt s jedným
// neplným dôkazom (Complete=false, bez full_loaded_at) inkrementuje LEN
// facts_total (P3 predikát Exists && (Complete || FullLoaded)).
func TestInvestigationMemoryAdapterSaveFactCounters(t *testing.T) {
	invID := store.NewID()
	fullID := store.NewID()
	partialID := store.NewID()
	evRepo := &fakeEvidenceRepo{byID: map[pgtype.UUID]store.Evidence{
		fullID:    {ID: fullID, InvestigationID: invID, Complete: true},
		partialID: {ID: partialID, InvestigationID: invID},
	}}
	memRepo := &fakeInvestigationMemoryRepo{}
	m, reader := newMetricsWithReader(t)
	adapter := newInvestigationMemoryAdapter(store.Repos{
		InvestigationMemory: memRepo,
		Evidence:            evRepo,
	})
	adapter.metrics = m

	res, err := adapter.SaveFact(context.Background(), invID.String(), 1,
		"fakt s plnou podlozenostou", []string{fullID.String()})
	if err != nil || res.FactID == "" {
		t.Fatalf("SaveFact(full) = (%+v, %v), čakám uložený fakt", res, err)
	}
	if got := counterSum(t, reader, telemetry.MetricMemoryFactsTotal); got != 1 {
		t.Fatalf("memory_facts_total = %d, čakám 1", got)
	}
	if got := counterSum(t, reader, telemetry.MetricMemoryFactsWithFullEvidenceTotal); got != 1 {
		t.Fatalf("memory_facts_with_full_evidence_total = %d, čakám 1", got)
	}

	res, err = adapter.SaveFact(context.Background(), invID.String(), 2,
		"fakt s ciastocnou podlozenostou", []string{fullID.String(), partialID.String()})
	if err != nil || res.FactID == "" {
		t.Fatalf("SaveFact(partial) = (%+v, %v), čakám uložený fakt", res, err)
	}
	if got := counterSum(t, reader, telemetry.MetricMemoryFactsTotal); got != 2 {
		t.Fatalf("memory_facts_total = %d, čakám 2 (fakt sa uložil)", got)
	}
	if got := counterSum(t, reader, telemetry.MetricMemoryFactsWithFullEvidenceTotal); got != 1 {
		t.Fatalf("memory_facts_with_full_evidence_total = %d, čakám 1 (jeden dôkaz nie je plný)", got)
	}
	if len(memRepo.created) != 2 {
		t.Fatalf("uložené fakty = %d, čakám 2", len(memRepo.created))
	}
}

// TestEvidenceRecorderByteMetric — recorder uloží N-bajtovú formu a counter
// dostane PRESNE N (platné JSON sa ukladá verbatim, obálka sa neuplatní).
func TestEvidenceRecorderByteMetric(t *testing.T) {
	invID := store.NewID()
	repo := &fakeEvidenceRepo{}
	m, reader := newMetricsWithReader(t)
	rec := newEvidenceRecorder(repo, nil, invID.String(), nil)
	rec.metrics = m

	raw := []byte(`{"data":"` + strings.Repeat("x", 512) + `"}`)
	if _, err := rec.Record(context.Background(), "loki_query", "q", time.Now(), raw); err != nil {
		t.Fatalf("Record: %v", err)
	}
	want := int64(len(raw))
	if repo.last == nil || len(repo.last.RawResult) != int(want) {
		t.Fatalf("uložená forma = %d B, čakám %d B (verbatim JSON)", len(repo.last.RawResult), want)
	}
	if got := counterSum(t, reader, telemetry.MetricEvidenceBytesTotal); got != want {
		t.Fatalf("evidence_bytes_total = %d, čakám %d", got, want)
	}
}

// TestOnClosedRetentionDownsizedBytesCounter — close hook inkrementuje
// evidence_downsized_bytes_total presne o store-om vrátené bytesRemoved.
func TestOnClosedRetentionDownsizedBytesCounter(t *testing.T) {
	invID := store.NewID()
	raw := bigRawForTest("m")
	status := &fakeEvidenceStatusRepo{
		candidates: []store.EvidenceDownsizeCandidate{
			{ID: store.NewID(), RawResult: raw, RawBytes: int64(len(raw))},
		},
		batchBytes: 777,
	}
	repos := reportingRepos(`{"claims":[],"root_cause":{"evidence_ids":[]}}`)
	repos.EvidenceStatus = status
	m, reader := newMetricsWithReader(t)

	hook := onClosedMemoryRetention(repos, m, invLogger{log: discardLogger()})
	hook(context.Background(), invID.String())

	if got := counterSum(t, reader, telemetry.MetricEvidenceDownsizedBytesTotal); got != 777 {
		t.Fatalf("evidence_downsized_bytes_total = %d, čakám 777 (store bytesRemoved)", got)
	}
}

// TestRetentionDownsizeBackstopMetric — retention-run backstop downsizinguje
// toho istého countera ako close hook (jedna séria, jeden význam).
func TestRetentionDownsizeBackstopMetric(t *testing.T) {
	closedInv := store.NewID()
	raw := bigRawForTest("b")
	status := &fakeEvidenceStatusRepo{
		candidates: []store.EvidenceDownsizeCandidate{
			{ID: store.NewID(), RawResult: raw, RawBytes: int64(len(raw))},
		},
		batchBytes: 4321,
	}
	repos := store.Repos{
		Retention:           &fakeRetentionRepo{listIDs: []pgtype.UUID{closedInv}, delSeq: []int64{0}, completeIDs: []pgtype.UUID{closedInv}},
		Evidence:            retFakeEvidence{found: true},
		Events:              fakeEventsRepo{delN: 0},
		EvidenceStatus:      status,
		Reports:             &fakeReportRepo{existing: &store.Report{JSON: []byte(`{"claims":[],"root_cause":{"evidence_ids":[]}}`)}},
		Hypotheses:          &fakeHypothesisRepo{},
		InvestigationMemory: &fakeInvestigationMemoryRepo{},
	}
	m, reader := newMetricsWithReader(t)
	deps := retDeps(t, repos, retentionConfig{Batch: 500}, nil, retBootFixedNow())
	deps.downsizedBytes = m.EvidenceDownsizedBytesTotal

	s, code := runRetentionOnce(deps, retBootFixedNow())
	if code != 0 {
		t.Fatalf("exit = %d, ErrCount = %d", code, s.ErrCount)
	}
	if s.DownsizedBytes != 4321 {
		t.Fatalf("summary DownsizedBytes = %d, čakám 4321", s.DownsizedBytes)
	}
	if got := counterSum(t, reader, telemetry.MetricEvidenceDownsizedBytesTotal); got != 4321 {
		t.Fatalf("evidence_downsized_bytes_total = %d, čakám 4321 (backstop)", got)
	}
}

// TestEvidenceRenderSurfaceConstParity — bounded label surface musí byť v
// agentloop (call-site konštanty) a telemetrii (label slovník) totožný; inak by
// cmd adaptér projektoval platný surface na "unknown".
func TestEvidenceRenderSurfaceConstParity(t *testing.T) {
	pairs := []struct {
		name      string
		agentloop string
		telemetry string
	}{
		{"lead", agentloop.EvidenceRenderSurfaceLead, telemetry.EvidenceRenderSurfaceLead},
		{"subagent", agentloop.EvidenceRenderSurfaceSubagent, telemetry.EvidenceRenderSurfaceSubagent},
		{"refetch", agentloop.EvidenceRenderSurfaceRefetch, telemetry.EvidenceRenderSurfaceRefetch},
	}
	for _, p := range pairs {
		if p.agentloop != p.telemetry {
			t.Fatalf("surface %s: agentloop=%q telemetry=%q (parita porušená)", p.name, p.agentloop, p.telemetry)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
