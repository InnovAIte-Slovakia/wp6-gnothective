// CT-1 DELIVERABLE 4 — wiring adaptéry Loki pułu, ktoré
// nezakrýva ani core test (ten nepozná telemetriu), ani DB test (ten nemá
// zapojený tee). Zásadná invariancia: truncácie a degradácie sú POČÍTANÉ a
// VIDITEĽNÉ, a zlyhanie tee nesmie meniť chybovú cestu zápisu.
package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestTruncationMetricCountsPerSource — counter gnothective_ingest_truncated_lines_total
// je kontraktový (F-702, §2.8) a MUSÍ mať label source (kardinalita
// bounded z whitelisty). Sčítanie po labeloch: dva zdroje sa nesmú zliať.
// nil Metrics = no-op (loop aj tak loguje WARN, tj degradácia nie je tichá).
func TestTruncationMetricCountsPerSource(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	m, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	rec := truncationMetric{m: m}

	rec.RecordTruncated(t.Context(), "orbit-dev", 7)
	rec.RecordTruncated(t.Context(), "orbit-dev", 3)
	rec.RecordTruncated(t.Context(), "orbit-lab", 5)

	ex := parseExposition(t, tgt.scrape(t))
	if typ, ok := ex.familyType("gnothective_ingest_truncated_lines_total"); !ok {
		t.Fatalf("chýba kontraktový counter, scrape obsahuje %v", ex.familyNames())
	} else if typ != "counter" {
		t.Errorf("druh family = %q, chcem counter", typ)
	}
	got := map[string]float64{}
	for _, s := range ex.samplesNamed("gnothective_ingest_truncated_lines_total") {
		got[s.labels["source"]] += s.value
	}
	if got["orbit-dev"] != 10 || got["orbit-lab"] != 5 {
		t.Errorf("počty po zdroji = %v, chcem orbit-dev=10, orbit-lab=5", got)
	}

	// nil metrika = TICHO, ale NIE panic: ingest loop musí bežať aj pred
	// inicializáciou telemetrie (štartovací sled).
	truncationMetric{}.RecordTruncated(t.Context(), "orbit-dev", 1)
}

// TestDedupMetricCountsPerSource — countre gnothective_ingest_events_total a
// gnothective_ingest_duplicates_total sú kontraktové (F-702
// §2.8, requirement D2) a MUSIA mať label source (kardinalita bounded z whitelisty).
// inserted → events_total, !inserted → duplicates_total (ON CONFLICT DO
// NOTHING dedup kolízia); dva zdroje sa nesmú zliať.
func TestDedupMetricCountsPerSource(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	m, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	rec := dedupMetric{m: m}

	// orbit-dev: 2 nové + 1 duplicita; orbit-lab: 1 nový (žiadna duplicita).
	rec.RecordCommit(t.Context(), "orbit-dev", true)
	rec.RecordCommit(t.Context(), "orbit-dev", false)
	rec.RecordCommit(t.Context(), "orbit-dev", true)
	rec.RecordCommit(t.Context(), "orbit-lab", true)

	ex := parseExposition(t, tgt.scrape(t))
	if typ, ok := ex.familyType("gnothective_ingest_events_total"); !ok {
		t.Fatalf("chýba kontraktový counter events_total, scrape obsahuje %v", ex.familyNames())
	} else if typ != "counter" {
		t.Errorf("druh family events_total = %q, chcem counter", typ)
	}
	if typ, ok := ex.familyType("gnothective_ingest_duplicates_total"); !ok {
		t.Fatalf("chýba kontraktový counter duplicates_total, scrape obsahuje %v", ex.familyNames())
	} else if typ != "counter" {
		t.Errorf("druh family duplicates_total = %q, chcem counter", typ)
	}
	events := map[string]float64{}
	for _, s := range ex.samplesNamed("gnothective_ingest_events_total") {
		events[s.labels["source"]] += s.value
	}
	dups := map[string]float64{}
	for _, s := range ex.samplesNamed("gnothective_ingest_duplicates_total") {
		dups[s.labels["source"]] += s.value
	}
	if events["orbit-dev"] != 2 || events["orbit-lab"] != 1 {
		t.Errorf("events po zdroji = %v, chcem orbit-dev=2, orbit-lab=1", events)
	}
	if dups["orbit-dev"] != 1 {
		t.Errorf("duplicates po zdroji = %v, chcem orbit-dev=1", dups)
	}
	if _, ok := dups["orbit-lab"]; ok {
		t.Errorf("orbit-lab nemá mať duplikáty (iba insertované eventy)")
	}

	// nil metrika = TICHO, ale NIE panic: ingest loop musí bežať aj pred
	// inicializáciou telemetrie (štartovací sled).
	dedupMetric{}.RecordCommit(t.Context(), "orbit-dev", true)
}

// TestForwardTeeNilAndRejectedWarnOnly — tee je odberateľ perzistentného stavu,
// nie participant tx: zamietnuté eventy (canceled ctx) MUSIA ostať WARN bez
// chyby, inak by zlyhanie funnela markerilo úspešný zápis E-01 (F-101 DS-04).
// nil tee a prázdny zoznam = žiadna práca (bez alokácie, bez logu).
func TestForwardTeeNilAndRejectedWarnOnly(t *testing.T) {
	t.Parallel()
	logs := &bytes.Buffer{}
	storeAdapter := lokiPullStore{log: slog.New(slog.NewJSONHandler(logs, nil))}
	chunk := ingest.ChunkCommit{Source: "orbit-dev", Window: ingest.Window{
		From: time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 9, 14, 8, 5, 0, 0, time.UTC),
	}}
	ev := []domain.OrbitEvent{{
		Timestamp: chunk.Window.To, Flow: "ct1-flow", FlowType: domain.FlowTypeCondition,
		Source: "orbit-dev", Raw: []byte(`{"a":1}`),
	}}

	// (a) nil tee + (b) prázdny zoznam: žiadny log, žiadny panic.
	storeAdapter.forward(t.Context(), chunk, nil)
	storeAdapter.forward(t.Context(), chunk, ev)
	if logs.Len() != 0 {
		t.Fatalf("bez tee a bez eventov sa nesmie logovať: %s", logs.String())
	}

	// (c) tee so zrušeným ctx: Submit vráti chybu → WARN s kontextom, žiadna
	// pena, žiadne Info (úspech sa nesmie tváriť, že funnel prijal).
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	storeAdapter.tee = newFunnel(triage.L1Channels{}, nil, nil, store.Repos{}, nil,
		slog.New(slog.NewJSONHandler(logs, nil)))
	storeAdapter.forward(canceled, chunk, ev)

	out := logs.String()
	if !strings.Contains(out, "WARN") || !strings.Contains(out, "funnel prijmutie eventov zlyhalo") {
		t.Fatalf("zlyhanie tee musí byť WARN, log: %s", out)
	}
	if !strings.Contains(out, "orbit-dev") || !strings.Contains(out, "context canceled") {
		t.Errorf("WARN musí niesť source a príčinu (inak je na linke nepoužiteľné): %s", out)
	}
	if strings.Contains(out, `"INFO"`) {
		t.Errorf("zamietnuté eventy sa nesmie tváriť ako prijaté: %s", out)
	}
}

// TestTstzTimeNullMeansNoWatermark — NULL watermark (nový zdroj E-11) musí dať
// nulový čas: core podľa IsZero rozlišuje „watermark ešte nie je"
// a seedne okno od spodnej hranice dotazu. Inak by nula znamenala 1970 a prvý
// dotaz by čerpal 56 rokov.
func TestTstzTimeNullMeansNoWatermark(t *testing.T) {
	t.Parallel()
	if got := tstzTime(pgtype.Timestamptz{}); !got.IsZero() {
		t.Errorf("NULL watermark = %v, chcem nulový čas", got)
	}
	at := time.Date(2026, 9, 14, 8, 5, 0, 0, time.UTC)
	if got := tstzTime(pgtype.Timestamptz{Time: at, Valid: true}); !got.Equal(at) {
		t.Errorf("watermark = %v, chcem %v", got, at)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
