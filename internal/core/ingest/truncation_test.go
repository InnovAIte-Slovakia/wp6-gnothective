// Test line-level truncation (requirement F-103, plan D2).
// Dve urovne, co spolu suvisia: (a) parser salvage flag sa nesie na evente
// a FetchWindow ho pocita po riadkoch (TruncatedLines), (b) pull loop pouziva
// line-level pocet s PREDNOSTOU pred window odhadom LokiMaxRows (ten ostava
// len pre residual overflow, ktoreho riadky nikdy neprišli).
//
// Ziadna DB, ziadny realny Loki: httptest + fake-y, cas je vstup (pitfall note).
package ingest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// salvageableLine — neuplny JSON (Loki 256 KB strop); parser z neho urobia
// salvage extract (logger + timestamp prezivaju, su na zaciatku riadku).
var salvageableLine = `{"timestamp":"2026-09-02T16:01:19Z","level":"error","logger":"orbit.flows.prometheus_node_health","message":"Anomalies found","context":{"metric_snapshot":{"cpu":"` + strings.Repeat("x", 200)

// lokiMixedEnvelope — jeden stream s polom plnych a polom salvage riadkov
// (poradie: OK, SALVAGE, OK). ts radky sa lis po ns, aby sa lis aj dedup kluca.
func lokiMixedEnvelope() string {
	base := int64(1725290478900000000)
	vals := []string{
		fmt.Sprintf(`["%d",%q]`, base, lokiLine),
		fmt.Sprintf(`["%d",%q]`, base+1, salvageableLine),
		fmt.Sprintf(`["%d",%q]`, base+2, lokiLine),
	}
	return fmt.Sprintf(`{"status":"success","data":{"result":[{"stream":{"logger":"orbit.flows.loki_app_logs"},"values":[%s]}]}}`,
		strings.Join(vals, ","))
}

// TestFetchWindowCarriesSalvageFlagPerLine — AC requirement "truncated line → event
// s flagom, non-truncated → false": flag žije na udalosti, nie len na
// ParseResult (parser ho doteraz stratil pri apende).
func TestFetchWindowCarriesSalvageFlagPerLine(t *testing.T) {
	stub := newLokiStub(t, lokiMixedEnvelope())
	from, to := lokiWindowTimes(t)

	res, err := stub.src.FetchWindow(context.Background(), WindowQuery{From: from, To: to, Limit: 10})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if len(res.Events) != 3 || res.Rows != 3 {
		t.Fatalf("Events/Rows = %d/%d, chcelo sa 3/3", len(res.Events), res.Rows)
	}
	wantFlags := []bool{false, true, false}
	for i, want := range wantFlags {
		if res.Events[i].Truncated != want {
			t.Errorf("event %d: Truncated = %v, chcelo sa %v", i, res.Events[i].Truncated, want)
		}
	}
	if res.TruncatedLines != 1 {
		t.Errorf("TruncatedLines = %d, chcelo sa 1 (line-level, nie okno)", res.TruncatedLines)
	}
	// okno NARAZILO na strop nie je totžné s "niečo bolo krátené" — tu je
	// limit 10 a 3 riadky, takže okno Truncated musí ostať false.
	if res.Truncated {
		t.Error("Truncated (okno nad limit) = true pri 3 riadkoch s limitom 10")
	}
}

// TestFetchWindowCleanLinesCountZero — žiadny salvage riadok = počítadlo 0;
// inak by line-level meranie falošne hlásilo Orbit dump bug (F-702 alert).
func TestFetchWindowCleanLinesCountZero(t *testing.T) {
	stub := newLokiStub(t, lokiEnvelopeWith(4, ""))
	from, to := lokiWindowTimes(t)

	res, err := stub.src.FetchWindow(context.Background(), WindowQuery{From: from, To: to, Limit: 10})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if res.TruncatedLines != 0 {
		t.Errorf("TruncatedLines = %d pri čistých riadkoch, chcelo sa 0", res.TruncatedLines)
	}
	for i, ev := range res.Events {
		if ev.Truncated {
			t.Errorf("event %d: Truncated = true, chcelo sa false", i)
		}
	}
}

// salvageResult — okno so zmesou uložených a salvage riadkov (Rows=3, 2 z nich
// krátené), OKNE príznak Truncated vypnutý — meriam line-level cestu.
func salvageResult(q WindowQuery) (WindowResult, error) {
	return WindowResult{
		Events: []domain.OrbitEvent{
			{Timestamp: q.From, Truncated: true},
			{Timestamp: q.From.Add(time.Second)},
			{Timestamp: q.From.Add(2 * time.Second), Truncated: true},
		},
		Rows:           3,
		TruncatedLines: 2,
		Streams:        1,
	}, nil
}

// TestPullCountsTruncatedLinesPerLine — gnothective_ingest_truncated_lines_total
// žerie SKUTOČNÝ počet riadkov (2), nie odhad stropu (LokiMaxRows): F-702
// alert má rásť s počtom krátených riadkov (Orbit dump bug), nie s počtom okien.
func TestPullCountsTruncatedLinesPerLine(t *testing.T) {
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-5)}
	st, rec := newFakeStore(src), &fakeRecorder{}
	logger, buf := pullLogger()

	p := &puller{deps: PullDeps{Fetcher: &fakeFetcher{result: salvageResult}, Store: st, Recorder: rec},
		log: logger, now: func() time.Time { return pullAt(0) }}
	var stats TickStats
	w := Window{From: pullAt(-5), To: pullAt(0)}
	if err := p.window(context.Background(), src, w, &stats); err != nil {
		t.Fatalf("window: %v", err)
	}

	rows, n := rec.total()
	if n != 1 || rows != 2 {
		t.Errorf("počítadlo = %d riadkov v %d volaniach, chcelo sa 2 v 1", rows, n)
	}
	if stats.TruncatedLines != 2 {
		t.Errorf("stats.TruncatedLines = %d, chcelo sa 2", stats.TruncatedLines)
	}
	if stats.Truncated != 0 {
		t.Errorf("stats.Truncated (oknový odhad) = %d, chcelo sa 0 — žiadny residual overflow", stats.Truncated)
	}
	if stats.Rows != 3 || stats.Committed != 1 {
		t.Errorf("stats = %+v, chcelo sa Rows 3 / Committed 1", stats)
	}
	if !strings.Contains(buf.String(), `"level":"WARN"`) || !strings.Contains(buf.String(), "truncated") {
		t.Errorf("krátené riadky musia byť viditeľné aj v logu (nikdy ticho): %s", buf.String())
	}
}

// TestPullDoesNotCountTruncatedLinesBeforeCommit — metrika sa merí až po
// úspešnom commite: zlyhaný sub-chunk sa zopakuje ďalším tickom a skôr
// meraný počet by narástol dvakrát (at-least-once replay).
func TestPullDoesNotCountTruncatedLinesBeforeCommit(t *testing.T) {
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-5)}
	st := newFakeStore(src)
	st.commitErr = errors.New("db down")
	rec := &fakeRecorder{}
	logger, _ := pullLogger()

	p := &puller{deps: PullDeps{Fetcher: &fakeFetcher{result: salvageResult}, Store: st, Recorder: rec},
		log: logger, now: func() time.Time { return pullAt(0) }}
	var stats TickStats
	w := Window{From: pullAt(-5), To: pullAt(0)}
	if err := p.window(context.Background(), src, w, &stats); err == nil {
		t.Fatal("zlyhanie commitu sa musí preniesť na volajúceho (watermark neposunutý)")
	}
	if rows, n := rec.total(); rows != 0 || n != 0 {
		t.Errorf("po zlyhanom commite = %d riadkov v %d volaniach, chcelo sa 0/0 (žiaden double count)", rows, n)
	}
	if stats.TruncatedLines != 0 {
		t.Errorf("stats.TruncatedLines = %d po zlyhanom commite, chcelo sa 0", stats.TruncatedLines)
	}
}

// TestPullLineLevelWinsOverWindowEstimate — zmie sémantika (plan D2): okno
// 20 min (rebríček vyčerpaný) s KRÁTENÝMI riadkami, čo prišli + residual
// overflow nad limit. Počítadlo dostane oboje a NIČ sa nepočíta dvakrát:
// line-level z uložených riadkov, odhad z riadkov ZA stropom (disjunktné).
func TestPullLineLevelWinsOverWindowEstimate(t *testing.T) {
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-20)}
	st, rec := newFakeStore(src), &fakeRecorder{}
	logger, _ := pullLogger()

	// 20 min okno už nedokáže krájať rebríček → recordTruncation (odhad) +
	// commit (line-level). Obe cesty musia byť hlásené samostatne.
	over := func(q WindowQuery) (WindowResult, error) {
		res, err := salvageResult(q)
		res.Truncated = true
		res.Rows = LokiMaxRows
		return res, err
	}

	p := &puller{deps: PullDeps{Fetcher: &fakeFetcher{result: over}, Store: st, Recorder: rec},
		log: logger, now: func() time.Time { return pullAt(0) }}
	var stats TickStats
	w := Window{From: pullAt(0), To: pullAt(20)}
	if err := p.window(context.Background(), src, w, &stats); err != nil {
		t.Fatalf("window: %v", err)
	}

	want := int64(LokiMaxRows) + 2
	rows, n := rec.total()
	if n != 2 || rows != want {
		t.Errorf("počítadlo = %d riadkov v %d volaniach, chcelo sa %d v 2 (odhad %d + line-level 2)",
			rows, n, want, LokiMaxRows)
	}
	if stats.TruncatedLines != 2 || stats.Truncated != int64(LokiMaxRows) {
		t.Errorf("stats = %+v, chcelo sa TruncatedLines 2 / Truncated %d", stats.Truncated, LokiMaxRows)
	}
	if stats.Skipped != 1 {
		t.Errorf("stats.Skipped = %d, chcelo sa 1 (degradácia residual overflow)", stats.Skipped)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
