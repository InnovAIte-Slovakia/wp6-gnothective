// Testy pull loopu (requirement, krok 1.2): oknová matematika
// (PullWindow), delenie chunkov (SplitChunks/nextSplit, F-101 8 h +
// rebríček 2 h → 1 h → 30 min), truncation accounting (DS-04: počítadlo +
// degradácia, nikdy ticho) a watermark semantika (DS-05 atomicita,
// AC requirement: prázdny dotaz watermark neposunie).
//
// Žiadny DB, žiadny Loki, žiadne reálne hodiny: fetcher/store sú fake-y a
// čas je vstup (PullDeps.Now). pitfall note: helper berie ČISTÝ počet
// minút (int) a násobí sám — volajuci neposielava Duration.
package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// pullBase - fixny zaklad testov (UTC, ziadna zavislost na stenovych hodinach).
var pullBase = time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)

// pullAt — čas o m minút neskôr ako pullBase. m je ČISTÝ počet minút
// (pitfall note: volajci neposiela 31*time.Minute, inak dvojite
// násobenie pretečie int64).
func pullAt(m int) time.Time {
	return pullBase.Add(time.Duration(m) * time.Minute)
}

// pullAtH — čas o h hodín neskôr ako pullBase (ČISTÝ počet hodín).
func pullAtH(h int) time.Time {
	return pullBase.Add(time.Duration(h) * time.Hour)
}

func pullLogger() (*slog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return slog.New(slog.NewJSONHandler(buf, nil)), buf
}

// ---------------------------------------------------------------------------
// fake-y
// ---------------------------------------------------------------------------

// fakeFetcher — deterministický generátor výsledku okna; zaznamenáva dotazy.
type fakeFetcher struct {
	mu    sync.Mutex
	calls []WindowQuery
	// result — funkcia na výpočet výsledku (žiadna implicitná "všetko trunc").
	result func(q WindowQuery) (WindowResult, error)
}

func (f *fakeFetcher) FetchWindow(_ context.Context, q WindowQuery) (WindowResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, q)
	fn := f.result
	f.mu.Unlock()
	if fn == nil {
		return WindowResult{}, nil
	}
	return fn(q)
}

func (f *fakeFetcher) queried() []WindowQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]WindowQuery, len(f.calls))
	copy(out, f.calls)
	return out
}

// fakeStore — PullStore fake: drží watermarky a commits.
type fakeStore struct {
	mu        sync.Mutex
	sources   map[string]SourceState
	commits   []ChunkCommit
	loadErr   error
	commitErr error
}

func newFakeStore(src ...SourceState) *fakeStore {
	st := &fakeStore{sources: map[string]SourceState{}}
	for _, s := range src {
		st.sources[s.Name] = s
	}
	return st
}

func (s *fakeStore) LoadSource(_ context.Context, name string) (SourceState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return SourceState{}, s.loadErr
	}
	src, ok := s.sources[name]
	if !ok {
		return SourceState{}, errors.New("store: record not found")
	}
	return src, nil
}

func (s *fakeStore) CommitChunk(_ context.Context, c ChunkCommit) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitErr != nil {
		return s.commitErr
	}
	s.commits = append(s.commits, c)
	// simulácia DB: watermark ide len dopredu (forward-only guard repo_ingest.go).
	if c.Advance {
		cur := s.sources[c.Source]
		if cur.Watermark.IsZero() || !c.Watermark.Before(cur.Watermark) {
			cur.Watermark = c.Watermark
			s.sources[c.Source] = cur
		}
	}
	return nil
}

func (s *fakeStore) written() []ChunkCommit {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ChunkCommit, len(s.commits))
	copy(out, s.commits)
	return out
}

// fakeRecorder / fakeDegradation — sledujú meranie degradácie.
type fakeRecorder struct {
	mu   sync.Mutex
	rows int64
	n    int
}

func (r *fakeRecorder) RecordTruncated(_ context.Context, _ string, lines int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows += lines
	r.n++
}

func (r *fakeRecorder) total() (int64, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rows, r.n
}

type fakeDegradation struct {
	mu     sync.Mutex
	events []Degradation
}

func (d *fakeDegradation) Degraded(_ context.Context, ev Degradation) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, ev)
}

func (d *fakeDegradation) recorded() []Degradation {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Degradation(nil), d.events...)
}

// lagCall — jedno ReportLag volanie (zdroj + namerany lag).
type lagCall struct {
	source string
	lag    time.Duration
}

// fakeLag — LagReporter fake: zaznamenava (zdroj, lag) po kazdom ticku.
type fakeLag struct {
	mu    sync.Mutex
	calls []lagCall
}

func (l *fakeLag) ReportLag(_ context.Context, source string, lag time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, lagCall{source: source, lag: lag})
}

func (l *fakeLag) reported() []lagCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]lagCall(nil), l.calls...)
}

// runWindow — priamy volací helper na p.window (bez ticker/clock hier).
func runWindow(t *testing.T, d PullDeps, src SourceState, w Window) (TickStats, error) {
	t.Helper()
	logger, _ := pullLogger()
	p := &puller{deps: d, log: logger, now: func() time.Time { return pullBase }}
	var st TickStats
	return st, p.window(context.Background(), src, w, &st)
}

// ---------------------------------------------------------------------------
// oknová matematika
// ---------------------------------------------------------------------------

func TestPullWindowSeedsFromNowWhenWatermarkNull(t *testing.T) {
	// NULL watermark → seed now-1 min, NIE now (skok na now = diera, §2.1).
	now := pullAt(0)
	got := PullWindow(time.Time{}, now, 0)
	if !got.From.Equal(now.Add(-time.Minute)) || !got.To.Equal(now) {
		t.Errorf("NULL watermark: okno = %s, chcelo sa %s .. %s",
			got, now.Add(-time.Minute).UTC(), now.UTC())
	}
	if got.To.After(now) || got.From.Equal(now) {
		t.Errorf("seed nesmie skočiť na now ako začiatok: %s", got)
	}
}

func TestPullWindowStartsAtWatermarkMinusOverlap(t *testing.T) {
	wm := pullAt(-60) // watermark pred hodinou
	now := pullAt(0)
	got := PullWindow(wm, now, 0)
	if !got.From.Equal(pullAt(-61)) {
		t.Errorf("From = %s, chcelo sa %s (watermark-1 min)", got.From.UTC(), pullAt(-61).UTC())
	}
	if !got.To.Equal(now) {
		t.Errorf("To = %s, chcelo sa now %s", got.To.UTC(), now.UTC())
	}
}

func TestPullWindowCustomOverlapAndNonPositive(t *testing.T) {
	wm := pullAt(0)
	now := pullAt(240)
	if got := PullWindow(wm, now, 30*time.Minute); !got.From.Equal(pullAt(-30)) {
		t.Errorf("vlastny overlap 30 min: From = %s, chcelo sa %s (watermark-30min)", got.From.UTC(), pullAt(-30).UTC())
	}
	// overlap <= 0 → default 1 min (žiadne nulové okno, žiadny záporný overlap).
	if got := PullWindow(wm, now, 0); !got.From.Equal(pullAt(-1)) {
		t.Errorf("overlap 0: From = %s, chcelo sa %s", got.From.UTC(), pullAt(-1).UTC())
	}
}

func TestPullWindowFutureWatermarkDoesNotGoNegative(t *testing.T) {
	// Posun hodín / replay: watermark v budúcnosti → prázdne okno, nie záporné.
	now := pullAt(0)
	got := PullWindow(pullAt(5), now, 0)
	if !got.From.Equal(now) || !got.To.Equal(now) {
		t.Errorf("watermark v budúcnosti: okno = %s, chcelo sa prázdne [now, now]", got)
	}
	if got.Dur() < 0 {
		t.Errorf("záporné okno: %s", got.Dur())
	}
}

// ---------------------------------------------------------------------------
// delenie chunkov
// ---------------------------------------------------------------------------

func TestSplitChunksWithinMaxUnchanged(t *testing.T) {
	w := Window{From: pullAt(0), To: pullAt(30)}
	got := SplitChunks(w, MaxChunkWindow)
	if len(got) != 1 || got[0] != w {
		t.Errorf("okno pod stropom sa nema delit: %v", got)
	}
}

func TestSplitChunksBoundaryExactlyMax(t *testing.T) {
	w := Window{From: pullAtH(0), To: pullAtH(8)}
	if got := SplitChunks(w, MaxChunkWindow); len(got) != 1 {
		t.Errorf("8 h okno = 1 chunk (strop je inclusívny), dostali sme %d: %v", len(got), got)
	}
	w2 := Window{From: pullAtH(0), To: pullAtH(8).Add(time.Nanosecond)}
	got := SplitChunks(w2, MaxChunkWindow)
	if len(got) != 2 {
		t.Fatalf("8 h + 1 ns musi byt 2 chunky, dostali sme %d: %v", len(got), got)
	}
	for _, c := range got {
		if c.Dur() > MaxChunkWindow {
			t.Errorf("chunk %s presahuje 8 h strop", c)
		}
	}
}

func TestSplitChunksBackfillIsGaplessAndBounded(t *testing.T) {
	// 30 h backfill po vypadku (F-101): ceil(30/8) = 4 kusy, suvisle, zadny
	// vacsi ako 8 h, zjednotenie = povodné okno (ziadna diera, ziade prekrytie).
	w := Window{From: pullAtH(0), To: pullAtH(30)}
	got := SplitChunks(w, MaxChunkWindow)
	if len(got) != 4 {
		t.Fatalf("chunks = %d, chcelo sa 4: %v", len(got), got)
	}
	if !got[0].From.Equal(w.From) || !got[len(got)-1].To.Equal(w.To) {
		t.Errorf("kraje okna musia ostat: %s .. %s", got[0].From.UTC(), got[len(got)-1].To.UTC())
	}
	for i, c := range got {
		if c.Dur() > MaxChunkWindow {
			t.Errorf("chunk %d (%s) presahuje strop", i, c)
		}
		if i > 0 && !c.From.Equal(got[i-1].To) {
			t.Errorf("chunk %d zacina %s, predosly konci %s — diera/prekrytie",
				i, c.From.UTC(), got[i-1].To.UTC())
		}
	}
}

func TestSplitChunksOddRemainderReachesEnd(t *testing.T) {
	// Nedelenitelny zaklad: posledny kus musi dotiahnut presne na To
	// (inak by zvysok okna nikdy nic necerpal = diera).
	w := Window{From: pullAt(0), To: pullAt(100)}
	got := SplitChunks(w, 30*time.Minute)
	if len(got) != 4 {
		t.Fatalf("chunks = %d, chcelo sa 4 (ceil(100/30))", len(got))
	}
	if !got[len(got)-1].To.Equal(w.To) {
		t.Errorf("posledny chunk konci %s, chcelo sa %s", got[len(got)-1].To.UTC(), w.To.UTC())
	}
}

func TestSplitChunksEmptyAndInverted(t *testing.T) {
	if got := SplitChunks(Window{From: pullAt(0), To: pullAt(0)}, time.Hour); got != nil {
		t.Errorf("prazdne okno: %v, chcelo sa ziadne kusy", got)
	}
	if got := SplitChunks(Window{From: pullAt(5), To: pullAt(0)}, time.Hour); got != nil {
		t.Errorf("zvratené okno: %v, chcelo sa ziadne kusy", got)
	}
}

func TestNextSplitLadder(t *testing.T) {
	cases := []struct {
		name string
		h    time.Duration
		want time.Duration
		ok   bool
	}{
		{"8h na 2h", 8 * time.Hour, 2 * time.Hour, true},
		{"2h na 1h", 2 * time.Hour, time.Hour, true},
		{"1h na 30min", time.Hour, 30 * time.Minute, true},
		{"45min na 30min", 45 * time.Minute, 30 * time.Minute, true},
		{"30min uz nie", 30 * time.Minute, 0, false},
		{"10min uz nie", 10 * time.Minute, 0, false},
	}
	for _, c := range cases {
		got, ok := nextSplit(Window{From: pullAt(0), To: pullAt(0).Add(c.h)})
		if ok != c.ok || got != c.want {
			t.Errorf("%s: nextSplit = (%s,%v), chcelo sa (%s,%v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

// ---------------------------------------------------------------------------
// watermark semantika (DS-05 + AC requirement)
// ---------------------------------------------------------------------------

func oneEvent(q WindowQuery) (WindowResult, error) {
	return WindowResult{
		Events:     []domain.OrbitEvent{{Timestamp: q.From}},
		Rows:       1,
		StreamHint: "orbit.flows.loki_app_logs",
	}, nil
}

func emptyResult(WindowQuery) (WindowResult, error) { return WindowResult{}, nil }

func TestWindowCommitsAndAdvancesWatermark(t *testing.T) {
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-10)}
	st := newFakeStore(src)
	f := &fakeFetcher{result: oneEvent}
	rec, deg := &fakeRecorder{}, &fakeDegradation{}

	w := PullWindow(src.Watermark, pullAt(0), 0)
	stats, err := runWindow(t, PullDeps{Fetcher: f, Store: st, Recorder: rec, Degraded: deg}, src, w)
	if err != nil {
		t.Fatalf("window: %v", err)
	}

	writes := st.written()
	if len(writes) != 1 {
		t.Fatalf("commits = %d, chcelo sa 1", len(writes))
	}
	c := writes[0]
	if !c.Advance {
		t.Error("neprazdny dotaz musi Advance=true")
	}
	if !c.Watermark.Equal(w.To) {
		t.Errorf("watermark = %s, chcelo sa koniec okna %s", c.Watermark.UTC(), w.To.UTC())
	}
	if c.Source != "orbit-dev" || c.Window != w {
		t.Errorf("zaznam neidentifikuje zdroj+okno: %+v", c)
	}
	if len(c.Events) != 1 {
		t.Errorf("events = %d, chcelo sa 1", len(c.Events))
	}
	if stats.Committed != 1 || stats.Watermarks != 1 || stats.Rows != 1 {
		t.Errorf("stats = %+v, chcelo sa Committed/Watermarks/Rows 1/1/1", stats)
	}
	if n, _ := rec.total(); n != 0 || deg.recorded() != nil {
		t.Error("bez truncacie ziade metriky/degradacie")
	}
	if q := f.queried(); len(q) != 1 || !q[0].From.Equal(w.From) || q[0].Limit != LokiMaxRows {
		t.Errorf("dotaz = %+v, chcelo sa 1 x okno s limitom %d", q, LokiMaxRows)
	}
}

func TestWindowEmptyQueryDoesNotAdvanceWatermark(t *testing.T) {
	// AC requirement + §2.10 (Loki): prazdny dotaz watermark NEPOSUNE.
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-10)}
	st := newFakeStore(src)

	w := PullWindow(src.Watermark, pullAt(0), 0)
	stats, err := runWindow(t, PullDeps{Fetcher: &fakeFetcher{result: emptyResult}, Store: st}, src, w)
	if err != nil {
		t.Fatalf("window: %v", err)
	}
	c := st.written()[0]
	if c.Advance {
		t.Error("prazdny dotaz nesmie Advance=true")
	}
	if !c.Watermark.Equal(src.Watermark) {
		t.Errorf("watermark zapisany %s, chcelo sucast %s (bez posunu)", c.Watermark.UTC(), src.Watermark.UTC())
	}
	if !c.HasWatermark {
		t.Error("HasWatermark=true — adaptér má obnovit last_poll_at")
	}
	if stats.Watermarks != 0 {
		t.Errorf("Watermarks = %d, chcelo sa 0", stats.Watermarks)
	}
}

func TestWindowNullWatermarkEmptyDoesNotSeed(t *testing.T) {
	// NULL watermark + prazdny dotaz: nesmime zasievat now (AC "nikdy skok na
	// now") — adaptér preto pri !HasWatermark && !Advance nema zapisovat vobec.
	src := SourceState{Name: "orbit-dev", Enabled: true}
	st := newFakeStore(src)

	w := PullWindow(src.Watermark, pullAt(0), 0)
	if _, err := runWindow(t, PullDeps{Fetcher: &fakeFetcher{result: emptyResult}, Store: st}, src, w); err != nil {
		t.Fatalf("window: %v", err)
	}
	c := st.written()[0]
	if c.Advance || c.HasWatermark {
		t.Errorf("NULL watermark + prazdny dotaz: %+v, chcelo sa Advance=false HasWatermark=false", c)
	}
	if !c.Watermark.IsZero() {
		t.Errorf("Watermark = %s, chcelo sa nulova hodnota (zadny zapis)", c.Watermark.UTC())
	}
}

func TestWindowFetchErrorKeepsWatermarkAndWarns(t *testing.T) {
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-10)}
	st := newFakeStore(src)
	logger, buf := pullLogger()
	f := &fakeFetcher{result: func(WindowQuery) (WindowResult, error) {
		return WindowResult{}, errors.New("loki 503")
	}}

	p := &puller{deps: PullDeps{Fetcher: f, Store: st}, log: logger, now: func() time.Time { return pullAt(0) }}
	var stats TickStats
	w := PullWindow(src.Watermark, pullAt(0), 0)
	if err := p.window(context.Background(), src, w, &stats); err == nil {
		t.Fatal("chyba dotazu sa musi sinalizovat (watermark ostane az na volajucom)")
	}
	if len(st.written()) != 0 {
		t.Error("pri chybe ziadny zapis — inak by sme posunuli watermark bez dat (diera)")
	}
	if stats.Committed != 0 || stats.Watermarks != 0 {
		t.Errorf("stats = %+v, chcelo sa nuly", stats)
	}
	if !strings.Contains(buf.String(), `"level":"WARN"`) || !strings.Contains(buf.String(), "loki 503") {
		t.Errorf("chyba musi byt WARN s dovodom: %s", buf.String())
	}
}

func TestWindowCommitErrorKeepsWatermark(t *testing.T) {
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-10)}
	st := newFakeStore(src)
	st.commitErr = errors.New("db down")
	logger, buf := pullLogger()

	p := &puller{deps: PullDeps{Fetcher: &fakeFetcher{result: oneEvent}, Store: st}, log: logger,
		now: func() time.Time { return pullAt(0) }}
	var stats TickStats
	if err := p.window(context.Background(), src, PullWindow(src.Watermark, pullAt(0), 0), &stats); err == nil {
		t.Fatal("zlyhanie zapisu musi byt chyba")
	}
	if stats.Committed != 0 || stats.Watermarks != 0 {
		t.Errorf("stats = %+v, chcelo sa nuly (watermark sa nesmie tvarit ako posunuty)", stats)
	}
	if !strings.Contains(buf.String(), "db down") {
		t.Errorf("WARN musi nest dovod zapisu: %s", buf.String())
	}
}

// ---------------------------------------------------------------------------
// chunkovanie + truncation accounting (F-101 DS-04)
// ---------------------------------------------------------------------------

func alwaysTruncated(q WindowQuery) (WindowResult, error) {
	// Loki dal prvych `limit` riadkov a hlasi orezanie; udajove pole drzime
	// 1 event (realny pocet riadkov riesi Rows, nie Events).
	return WindowResult{
		Events:    []domain.OrbitEvent{{Timestamp: q.From}},
		Rows:      LokiMaxRows,
		Truncated: true,
		Streams:   1,
	}, nil
}

func TestOverflowRecursesThroughLadder(t *testing.T) {
	// 8 h okno s limitom riadkov: sub-chunky 2h -> 1h -> 30min (F-101 DS-04).
	// Dotazy: 1x8h + 4x2h + 8x1h + 16x30min = 29; commitov: 16 listov.
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAtH(-8)}
	st := newFakeStore(src)
	f := &fakeFetcher{result: alwaysTruncated}
	rec, deg := &fakeRecorder{}, &fakeDegradation{}
	logger, buf := pullLogger()

	p := &puller{deps: PullDeps{Fetcher: f, Store: st, Recorder: rec, Degraded: deg}, log: logger,
		now: func() time.Time { return pullAt(0) }}
	var stats TickStats
	w := Window{From: pullAtH(0), To: pullAtH(8)}
	if err := p.window(context.Background(), src, w, &stats); err != nil {
		t.Fatalf("window: %v", err)
	}

	wantQueries := 1 + 4 + 8 + 16
	if got := len(f.queried()); got != wantQueries {
		t.Errorf("dotazov = %d, chcelo sa %d (rebrick 2h->1h->30min)", got, wantQueries)
	}
	widths := map[time.Duration]int{}
	for _, q := range f.queried() {
		widths[q.To.Sub(q.From)]++
	}
	for step, n := range map[time.Duration]int{
		8 * time.Hour: 1, 2 * time.Hour: 4, time.Hour: 8, 30 * time.Minute: 16,
	} {
		if widths[step] != n {
			t.Errorf("sirka %s: %d dotazov, chcelo sa %d", step, widths[step], n)
		}
	}

	// Accounting: 16 listov = 16 degradacii, vzdy so spodnym odhadom LokiMaxRows.
	if stats.Committed != 16 || stats.Skipped != 16 {
		t.Errorf("Committed/Skipped = %d/%d, chcelo sa 16/16", stats.Committed, stats.Skipped)
	}
	if want := int64(16 * LokiMaxRows); stats.Truncated != want {
		t.Errorf("Truncated = %d, chcelo sa %d", stats.Truncated, want)
	}
	rows, n := rec.total()
	if n != 16 || rows != int64(16*LokiMaxRows) {
		t.Errorf("pocitadlo: %d volani / %d riadkov, chcelo sa 16 / %d", n, rows, 16*LokiMaxRows)
	}
	if got := len(deg.recorded()); got != 16 {
		t.Errorf("degradacii = %d, chcelo sa 16", got)
	}
	if !strings.Contains(buf.String(), "DEGRAD\u00c1CIA") {
		t.Errorf("musi byt WARN s DEGRADACIA (nikdy ticho): %s", buf.String())
	}

	// Watermark ide len po listoch, po riadku dopredu (DS-05 atomicita).
	c := st.written()
	if len(c) != 16 {
		t.Fatalf("zapisov = %d, chcelo sa 16", len(c))
	}
	for i, cc := range c {
		if !cc.Advance || !cc.Watermark.Equal(cc.Window.To) {
			t.Errorf("zapis %d: watermark %s nesedi s oknom %s", i, cc.Watermark.UTC(), cc.Window)
		}
		if i > 0 && !cc.Window.From.Equal(c[i-1].Window.To) {
			t.Errorf("zapis %d nie je suvisly s predoslim (%s)", i, cc.Window)
		}
	}
	if !c[15].Watermark.Equal(w.To) {
		t.Errorf("finalny watermark = %s, chcelo sa %s", c[15].Watermark.UTC(), w.To.UTC())
	}
}

func TestResidualOverflowIsNeverSilent(t *testing.T) {
	// 20 min okno (uz sa nedá krájať rebríčkom) s limitom: metrika +
	// degradacia + commit toho, co Loki dal (AC "nikdy tiche zahodenie").
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-20)}
	st := newFakeStore(src)
	rec, deg := &fakeRecorder{}, &fakeDegradation{}
	logger, buf := pullLogger()

	p := &puller{deps: PullDeps{Fetcher: &fakeFetcher{result: alwaysTruncated}, Store: st,
		Recorder: rec, Degraded: deg}, log: logger, now: func() time.Time { return pullAt(0) }}
	var stats TickStats
	w := Window{From: pullAt(0), To: pullAt(20)}
	if err := p.window(context.Background(), src, w, &stats); err != nil {
		t.Fatalf("window: %v", err)
	}
	if rows, n := rec.total(); n != 1 || rows != int64(LokiMaxRows) {
		t.Errorf("pocitadlo = %d/%d, chcelo sa 1/%d", n, rows, LokiMaxRows)
	}
	ev := deg.recorded()
	if len(ev) != 1 || ev[0].Source != "orbit-dev" || ev[0].Reason == "" {
		t.Errorf("degradacia = %+v, chcelo sa 1 s zdrojom a dovodom", ev)
	}
	if !strings.Contains(buf.String(), `"level":"WARN"`) {
		t.Errorf(" residual overflow bez WARN: %s", buf.String())
	}
	c := st.written()[0]
	if !c.Advance || !c.Watermark.Equal(w.To) {
		t.Errorf("sub-chunk po degradacii sa musi ulozit a posunut watermark inak sa tick zaseka: %+v", c)
	}
}

func TestWindowPassesSourceLabelFilter(t *testing.T) {
	// druha inštancia = label filter z E-11, nie zmena kodu (§2.1).
	cases := []struct {
		name   string
		filter string
	}{
		{"version label", `version="docker"`},
		// #342: filter prostredia — riadok označený deployment_environment_name=
		// "local-dev" selektor NEVYBERIE (Loki filtruje v selektore), takže sa
		// do ingestu nedostane; overuje sa tvar selektora, ktorý ide na drôt.
		{"environment filter", `deployment_environment_name="dev"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := SourceState{Name: "orbit-docker", Enabled: true, LabelFilter: c.filter, Watermark: pullAt(-5)}
			f := &fakeFetcher{result: emptyResult}
			_, err := runWindow(t, PullDeps{Fetcher: f, Store: newFakeStore(src)}, src,
				PullWindow(src.Watermark, pullAt(0), 0))
			if err != nil {
				t.Fatalf("window: %v", err)
			}
			got := f.queried()[0].LabelFilter
			if got != c.filter {
				t.Errorf("LabelFilter = %q, chcelo sa %q", got, c.filter)
			}
			selector := LokiQueryWith(got)
			if !strings.Contains(selector, c.filter) {
				t.Errorf("selektor neobsahuje filter %q: %q", c.filter, selector)
			}
			if c.name == "environment filter" && strings.Contains(selector, "local-dev") {
				t.Errorf("selektor nesmie vyberať local-dev riadky: %q", selector)
			}
		})
	}
}

// TestEffectiveLabelFilterPrecedence — #342: DB override (ingest_source.
// loki_label_filter) má prednosť pred config filtrom; prázdne obe = "".
func TestEffectiveLabelFilterPrecedence(t *testing.T) {
	cases := []struct {
		name, db, cfg, want string
	}{
		{"config filter bez DB override", "", `deployment_environment_name="dev"`, `deployment_environment_name="dev"`},
		{"DB override vyhráva", `version="docker"`, `deployment_environment_name="dev"`, `version="docker"`},
		{"obe prázdne", "", "", ""},
		{"medzery = prázdno", "   ", "  ", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EffectiveLabelFilter(c.db, c.cfg); got != c.want {
				t.Errorf("EffectiveLabelFilter(%q, %q) = %q, chcelo sa %q", c.db, c.cfg, got, c.want)
			}
		})
	}
}

// runPullUntilWrites — spustí RunLokiPull na pozadí, počká na `want` zápisov
// (prvý tick je imediátny) a potom loop zruší. Ticker je hodinový, aby test
// nemeral opakované ticky.
func runPullUntilWrites(t *testing.T, deps PullDeps, st *fakeStore, want int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunLokiPull(ctx, deps)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("RunLokiPull sa po zrušení ctx neukončil")
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(st.written()) < want {
		time.Sleep(5 * time.Millisecond)
	}
	if got := len(st.written()); got < want {
		t.Fatalf("zápisov = %d, chcelo sa aspoň %d", got, want)
	}
}

// TestRunLokiPullRefusesWithoutEnvironmentFilter — #342 D1: zdroj bez
// efektívneho filtra v NON-local-dev nasadení = ERROR a žiadny tick (prvý
// tick by práve tú chybu zapísal do E-01: findings z každého prostredia).
func TestRunLokiPullRefusesWithoutEnvironmentFilter(t *testing.T) {
	st := newFakeStore(SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-2)})
	f := &fakeFetcher{result: oneEvent}
	logger, buf := pullLogger()

	done := make(chan struct{})
	go func() {
		defer close(done)
		RunLokiPull(context.Background(), PullDeps{Fetcher: f, Store: st,
			Sources: []string{"orbit-dev"}, Logger: logger})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pull loop s chýbajúcim environment filtrom NESMIE naštartovať")
	}

	if got := len(f.queried()); got != 0 {
		t.Errorf("dotazov = %d, chcelo sa 0 (validácia musí predbehnúť prvý tick)", got)
	}
	if got := len(st.written()); got != 0 {
		t.Errorf("zápisov = %d, chcelo sa 0", got)
	}
	logs := buf.String()
	if !strings.Contains(logs, `"level":"ERROR"`) {
		t.Errorf("chýbajúci ERROR pri chýbajúcom filtri: %s", logs)
	}
	if !strings.Contains(logs, "orbit-dev") || !strings.Contains(logs, "GNOT_INGEST_SOURCES") {
		t.Errorf("chyba musí menovať zdroj aj nápravu: %s", logs)
	}
}

// TestRunLokiPullLocalDevAllowsMissingFilter — #342 D1 výnimka: local-dev
// (lokálny vývoj) smie bežať bez environment filtra.
func TestRunLokiPullLocalDevAllowsMissingFilter(t *testing.T) {
	st := newFakeStore(SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-2)})
	f := &fakeFetcher{result: oneEvent}
	logger, buf := pullLogger()

	runPullUntilWrites(t, PullDeps{Fetcher: f, Store: st, Sources: []string{"orbit-dev"},
		Interval: time.Hour, Logger: logger, DeployLocalDev: true}, st, 1)

	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("local-dev výnimka nesmie hlásiť ERROR: %s", buf.String())
	}
}

// TestRunLokiPullAcceptsDBOverrideWithoutConfigFilter — #342: explicitný DB
// override (ingest_source.loki_label_filter) je platná náhrada config filtra
// aj mimo local-dev; do dotazu ide override, nie prázdny selektor.
func TestRunLokiPullAcceptsDBOverrideWithoutConfigFilter(t *testing.T) {
	override := `deployment_environment_name="dev"`
	st := newFakeStore(SourceState{Name: "orbit-docker", Enabled: true,
		LabelFilter: override, Watermark: pullAt(-2)})
	f := &fakeFetcher{result: oneEvent}
	logger, buf := pullLogger()

	runPullUntilWrites(t, PullDeps{Fetcher: f, Store: st, Sources: []string{"orbit-docker"},
		Interval: time.Hour, Logger: logger}, st, 1)

	if got := f.queried()[0].LabelFilter; got != override {
		t.Errorf("LabelFilter = %q, chcelo sa DB override %q", got, override)
	}
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("DB override nesmie hlásiť ERROR: %s", buf.String())
	}
}

// TestRunLokiPullLogsEffectiveSelector — #342: štart vypíše per-zdroj INFO
// s efektívnym filtrom aj selektorom, ktorý ingest reálne posiela (prevádzka
// musí vidieť, čo sa ťahá — práve ticho skrylo pôvodnú chybu).
func TestRunLokiPullLogsEffectiveSelector(t *testing.T) {
	filter := `deployment_environment_name="dev"`
	st := newFakeStore(SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-2)})
	f := &fakeFetcher{result: oneEvent}
	logger, buf := pullLogger()

	runPullUntilWrites(t, PullDeps{Fetcher: f, Store: st, Sources: []string{"orbit-dev"},
		Interval: time.Hour, Logger: logger,
		SourceFilters: map[string]string{"orbit-dev": filter}}, st, 1)

	logs := buf.String()
	if !strings.Contains(logs, `"label_filter":"deployment_environment_name=\"dev\""`) {
		t.Errorf("INFO nemá efektívny filter: %s", logs)
	}
	if !strings.Contains(logs, `"query":"{service_name=\"orbit-agent\", deployment_environment_name=\"dev\"}`) {
		t.Errorf("INFO nemá efektívny selektor: %s", logs)
	}
}

// ---------------------------------------------------------------------------
// tick + loop (tvar RunOrbitSync, graceful shutdown)
// ---------------------------------------------------------------------------

func TestTickIteratesWhitelistAndSkipsDisabled(t *testing.T) {
	st := newFakeStore(
		SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-2)},
		SourceState{Name: "orbit-docker", Enabled: false, Watermark: pullAt(-2)},
	)
	f := &fakeFetcher{result: oneEvent}
	logger, _ := pullLogger()
	p := &puller{deps: PullDeps{Fetcher: f, Store: st,
		Sources: []string{"orbit-dev", "orbit-docker"}}, log: logger,
		now: func() time.Time { return pullAt(0) }}

	stats := p.run(context.Background(), pullAt(0))
	if stats.Sources != 1 {
		t.Errorf("Sources = %d, chcelo sa 1 (enabled=false preskocit)", stats.Sources)
	}
	if got := len(f.queried()); got != 1 {
		t.Errorf("dotazov = %d, chcelo sa 1", got)
	}
	if got := st.written()[0].Source; got != "orbit-dev" {
		t.Errorf("zapis pre zdroj %q", got)
	}
}

func TestTickUnknownSourceDoesNotBlockOthers(t *testing.T) {
	// biely zdroj bez riadka E-11 = WARN a pokracuj (ziaden tichy chod,
	// ziade blokowanie ostatnych).
	st := newFakeStore(SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-2)})
	logger, buf := pullLogger()
	f := &fakeFetcher{result: oneEvent}
	p := &puller{deps: PullDeps{Fetcher: f, Store: st,
		Sources: []string{"orbit-nezname", "orbit-dev"}}, log: logger,
		now: func() time.Time { return pullAt(0) }}

	stats := p.run(context.Background(), pullAt(0))
	if stats.Sources != 1 || stats.Committed != 1 {
		t.Errorf("stats = %+v, chcelo sa Sources=1 Committed=1", stats)
	}
	if !strings.Contains(buf.String(), "orbit-nezname") {
		t.Errorf("chybajuci zdroj musi byt vidiet v WARN: %s", buf.String())
	}
}

func TestRunLokiPullFirstTickAndExitOnCancel(t *testing.T) {
	st := newFakeStore(SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-2)})
	f := &fakeFetcher{result: oneEvent}
	logger, buf := pullLogger()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunLokiPull(ctx, PullDeps{
			Fetcher:  f,
			Store:    st,
			Sources:  []string{"orbit-dev"},
			Interval: 10 * time.Millisecond,
			Now:      func() time.Time { return pullAt(0) },
			Logger:   logger,
			// #342 D1: test simuluje lokálny beh bez environment filtra.
			DeployLocalDev: true,
		})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(st.written()) < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunLokiPull neukoncil po zruseni ctx do 2 s")
	}

	if len(st.written()) < 2 {
		t.Errorf("zapisov = %d, chcelo sa aspon 2 (imediarny prvy tick + ticker)", len(st.written()))
	}
	if !strings.Contains(buf.String(), `"level":"INFO"`) ||
		!strings.Contains(buf.String(), "kontext zru\u0161en\u00fd") {
		t.Errorf("ukoncenie bez INFO logu: %s", buf.String())
	}
}

func TestRunLokiPullNilGuards(t *testing.T) {
	logger, buf := pullLogger()
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunLokiPull(context.Background(), PullDeps{Fetcher: nil, Store: nil,
			Sources: []string{"orbit-dev"}, Logger: logger})
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("nil-guard worker neskoncil")
	}

	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		RunLokiPull(context.Background(), PullDeps{Fetcher: &fakeFetcher{}, Store: newFakeStore(),
			Sources: nil, Logger: logger})
	}()
	select {
	case <-done2:
	case <-time.After(time.Second):
		t.Fatal("prazdna whitelist neskoncila")
	}

	if got := strings.Count(buf.String(), `"level":"ERROR"`); got != 2 {
		t.Errorf("ERROR logov = %d, chcelo sa 2 (nil wiring + prazdna whitelist): %s", got, buf.String())
	}
}

func TestRunLokiPullCancelDuringBackfillStopsPromptly(t *testing.T) {
	// 30 h backfill (4 chunky x rekurzia): zrusenie ctx uprostred musi loop
	// ukoncit — a to, co uz bolo ulozene, musi mat watermark (ziadna diera).
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAtH(-30)}
	st := newFakeStore(src)
	logger, _ := pullLogger()

	ctx, cancel := context.WithCancel(context.Background())
	f := &fakeFetcher{}
	f.result = func(q WindowQuery) (WindowResult, error) {
		if len(f.queried()) > 3 {
			cancel()
		}
		return alwaysTruncated(q)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunLokiPull(ctx, PullDeps{Fetcher: f, Store: st, Sources: []string{"orbit-dev"},
			Interval: time.Hour, Logger: logger,
			// #342 D1: bez environment filtra je local-dev jediná povolená
			// výnimka — test simuluje lokálny beh, preto ju deklaruje.
			DeployLocalDev: true})
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("backfill neukoncil po zruseni ctx")
	}
	writes := st.written()
	for i, c := range writes {
		if !c.Advance || !c.Watermark.Equal(c.Window.To) {
			t.Errorf("zapis %d bez atomickeho watermarku: %+v", i, c)
		}
	}
	if len(f.queried()) > 29+4 {
		t.Errorf("po zruseni sa muselo zastavit, dotazov %d", len(f.queried()))
	}
}

func TestBackfillChunksAreEightHourBoundedFromWatermark(t *testing.T) {
	// 30-h watermark: tick musi robit dotazy <= 8 h (F-101), nikdy jeden
	// 30-h dotaz a nikdy skok na now.
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAtH(-30)}
	st := newFakeStore(src)
	f := &fakeFetcher{result: oneEvent}
	logger, _ := pullLogger()

	p := &puller{deps: PullDeps{Fetcher: f, Store: st, Sources: []string{"orbit-dev"}},
		log: logger, now: func() time.Time { return pullAt(0) }}
	p.run(context.Background(), pullAt(0))

	qs := f.queried()
	if len(qs) != 4 {
		t.Fatalf("dotazov = %d, chcelo sa 4 (ceil(30h+1m / 8h))", len(qs))
	}
	for i, q := range qs {
		if q.To.Sub(q.From) > MaxChunkWindow {
			t.Errorf("dotaz %d (%s) presahuje 8 h", i, Window{From: q.From, To: q.To})
		}
		if q.To.After(pullAt(0)) {
			t.Errorf("dotaz %d ide do buducnosti: %s", i, q.To.UTC())
		}
		if i > 0 && !q.From.Equal(qs[i-1].To) {
			t.Errorf("dotaz %2d nie je suvisly: %s .. %s", i, q.From.UTC(), q.To.UTC())
		}
	}
	if !qs[0].From.Equal(pullAtH(-30).Add(-time.Minute)) {
		t.Errorf("backfill zacinna %s, chcelo sa watermark-1min %s",
			qs[0].From.UTC(), pullAtH(-30).Add(-time.Minute).UTC())
	}
}

// ---------------------------------------------------------------------------
// ingest lag seam (Q-101 < 1 min)
// ---------------------------------------------------------------------------

func TestTickReportsLagOncePerTickPerEnabledSource(t *testing.T) {
	// Enabled zdroj s watermarkom => prave jeden ReportLag na tick a
	// lag = now - watermark. Casy su CISTE pocty minut (pullAt,
	// pitfall note); fetcher vracia prazdny vysledok, aby sa watermark
	// neposunul (AC requirement) a druhy tick nameral ten isty lag.
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-2)}
	st := newFakeStore(src)
	lag := &fakeLag{}
	logger, _ := pullLogger()
	p := &puller{deps: PullDeps{Fetcher: &fakeFetcher{result: emptyResult}, Store: st,
		Sources: []string{"orbit-dev"}, Lag: lag}, log: logger,
		now: func() time.Time { return pullAt(0) }}

	for i := 1; i <= 2; i++ {
		stats := p.run(context.Background(), pullAt(0))
		if stats.Sources != 1 {
			t.Fatalf("tick %d: Sources = %d, chcelo sa 1", i, stats.Sources)
		}
		got := lag.reported()
		if len(got) != i {
			t.Fatalf("tick %d: ReportLag = %d volani, chcelo sa %d (prave jedno na tick)", i, len(got), i)
		}
		if got[i-1].source != "orbit-dev" {
			t.Errorf("tick %d: zdroj = %q, chcelo sa orbit-dev", i, got[i-1].source)
		}
		if want := pullAt(0).Sub(pullAt(-2)); got[i-1].lag != want {
			t.Errorf("tick %d: lag = %s, chcelo sa %s (now - watermark)", i, got[i-1].lag, want)
		}
	}
}

func TestTickZeroWatermarkIsNotReported(t *testing.T) {
	// Novy zdroj (watermark NULL) nema ziaden meratelny lag: hlásit 0 by
	// bol falošný "healthy 0" pre nikdy nečerpaný zdroj — zamrznuté
	// rozhodnutie (Step A). Zdroj sa obsluzi dalej, len bez merania.
	src := SourceState{Name: "orbit-dev", Enabled: true}
	st := newFakeStore(src)
	lag := &fakeLag{}
	logger, _ := pullLogger()
	p := &puller{deps: PullDeps{Fetcher: &fakeFetcher{result: emptyResult}, Store: st,
		Sources: []string{"orbit-dev"}, Lag: lag}, log: logger,
		now: func() time.Time { return pullAt(0) }}

	stats := p.run(context.Background(), pullAt(0))
	if stats.Sources != 1 {
		t.Errorf("Sources = %d, chcelo sa 1 (zdroj sa obsluhuje, len bez lag reportu)", stats.Sources)
	}
	if got := lag.reported(); got != nil {
		t.Errorf("ReportLag = %+v, chcelo sa 0 volani (nulovy watermark)", got)
	}
}

func TestTickDisabledSourceIsNotReported(t *testing.T) {
	// enabled=false sa preskakuje pred st.Sources++ => ani meranie (inak by
	// zakazany zdroj vydaval lag a alarm na nom rastol).
	st := newFakeStore(
		SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-2)},
		SourceState{Name: "orbit-docker", Enabled: false, Watermark: pullAt(-90)},
	)
	lag := &fakeLag{}
	logger, _ := pullLogger()
	p := &puller{deps: PullDeps{Fetcher: &fakeFetcher{result: emptyResult}, Store: st,
		Sources: []string{"orbit-dev", "orbit-docker"}, Lag: lag}, log: logger,
		now: func() time.Time { return pullAt(0) }}

	stats := p.run(context.Background(), pullAt(0))
	if stats.Sources != 1 {
		t.Errorf("Sources = %d, chcelo sa 1 (enabled=false preskocit)", stats.Sources)
	}
	if got := lag.reported(); len(got) != 1 || got[0].source != "orbit-dev" {
		t.Errorf("ReportLag = %+v, chcelo sa prave 1 volanie pre orbit-dev", got)
	}
}

func TestTickNilLagReporterIsSafe(t *testing.T) {
	// Nil-safe kontrakt seamu (vzor Recorder/Degraded): bez napojenej
	// metriky tick bezi bez paniky a s rovnakymi statystikami.
	src := SourceState{Name: "orbit-dev", Enabled: true, Watermark: pullAt(-2)}
	st := newFakeStore(src)
	logger, _ := pullLogger()
	p := &puller{deps: PullDeps{Fetcher: &fakeFetcher{result: oneEvent}, Store: st,
		Sources: []string{"orbit-dev"}}, log: logger, // Lag zamerne nil
		now: func() time.Time { return pullAt(0) }}

	stats := p.run(context.Background(), pullAt(0))
	if stats.Sources != 1 || stats.Committed != 1 || stats.Rows != 1 {
		t.Errorf("stats = %+v, chcelo sa Sources/Committed/Rows 1/1/1", stats)
	}
	if got := st.written(); len(got) != 1 || !got[0].Advance {
		t.Errorf("tick bez seamu musi zapisat a posunut watermark: %+v", got)
	}
}

// ---------------------------------------------------------------------------
// AC requirement (bod 7): 2 h výpadok Loki → po návrate úplné dočítanie od
// watermarku, žiadna diera.
// ---------------------------------------------------------------------------

// watermark — súčasný watermark zdroja vo fake DB (forward-only simulácia).
func (s *fakeStore) watermark(name string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sources[name].Watermark
}

// fakeClock — falošné hodiny zdieľané tickom aj fetcherom: „Loki je mimo“ je
// vlastnosť servisu v ČASE dotazu, nie vlastnosť dátového rozsahu. Test preto
// nepotrebuje reálne hodiny ani spánok (pitfall note: čas je vstup).
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// outageCall — jeden dotaz fake Loki s výsledkom (úspech / chyba).
type outageCall struct {
	window Window
	failed bool
}

// outageFetcher — Loki fake: kým hodiny stoja v [outageFrom, outageTo),
// každý dotaz zlyhá (503 = výpadok servisu). Inok vráti jeden event.
type outageFetcher struct {
	clock      *fakeClock
	outageFrom time.Time
	outageTo   time.Time

	mu    sync.Mutex
	calls []outageCall
}

func (f *outageFetcher) FetchWindow(_ context.Context, q WindowQuery) (WindowResult, error) {
	failed := func() bool {
		t := f.clock.now()
		return !t.Before(f.outageFrom) && t.Before(f.outageTo)
	}()

	f.mu.Lock()
	f.calls = append(f.calls, outageCall{window: Window{From: q.From, To: q.To}, failed: failed})
	f.mu.Unlock()

	if failed {
		return WindowResult{}, errors.New("loki 503 service unavailable")
	}
	return oneEvent(q)
}

func (f *outageFetcher) all() []outageCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]outageCall(nil), f.calls...)
}

// successes — okná úspešných dotazov (v poradí, v akom boli odoslané).
func (f *outageFetcher) successes() []Window {
	out := []Window{}
	for _, c := range f.all() {
		if !c.failed {
			out = append(out, c.window)
		}
	}
	return out
}

func (f *outageFetcher) failureCount() int {
	n := 0
	for _, c := range f.all() {
		if c.failed {
			n++
		}
	}
	return n
}

func TestLokiTwoHourOutageRepullsCompleteWindowFromWatermark(t *testing.T) {
	// AC requirement: 2 h výpadok Loki → po návrate ÚPLNÉ dočítanie OD watermarku
	// nikdy skok na now. TestBackfillChunksAreEightHourBoundedFromWatermark
	// drží ŠÍRKU chunkov; tento dokladá KOMPLETNOSŤ pokrytia (žiadna diera)
	// a to, že watermark počas výpadku stojí (at-least-once, žiadna diera).
	const source = "orbit-dev"

	wm0 := pullAtH(0)                                  // watermark tesne pred výpadkom
	outage := Window{From: pullAtH(0), To: pullAtH(2)} // 2 h výpadok Loki
	caught := pullAtH(2).Add(30 * time.Minute)         // prvý tick po návrate

	src := SourceState{Name: source, Enabled: true, Watermark: wm0}
	st := newFakeStore(src)
	clock := &fakeClock{}
	clock.set(wm0)
	f := &outageFetcher{clock: clock, outageFrom: outage.From, outageTo: outage.To}
	rec, deg := &fakeRecorder{}, &fakeDegradation{}
	logger, buf := pullLogger()

	p := &puller{deps: PullDeps{Fetcher: f, Store: st, Sources: []string{source},
		Recorder: rec, Degraded: deg}, log: logger, now: clock.now}

	// Dva ticky uprostred výpadku: zlyhajú HLASNO, žiadny zápis, watermark stojí.
	for _, tk := range []time.Time{pullAtH(0).Add(30 * time.Minute), pullAtH(1).Add(30 * time.Minute)} {
		clock.set(tk)
		p.run(context.Background(), tk)
		if got := st.watermark(source); !got.Equal(wm0) {
			t.Fatalf("výpadok %s: watermark posunutý na %s, musel ostať %s (bez dát = diera)",
				tk.UTC(), got.UTC(), wm0.UTC())
		}
	}
	if w := st.written(); len(w) != 0 {
		t.Fatalf("výpadok: %d zápisov, chcelo sa 0: %v", len(w), w)
	}
	if n := f.failureCount(); n != 2 {
		t.Errorf("zlyhaní = %d, chcelo sa 2 (dva ticky v okne výpadku)", n)
	}
	if got := strings.Count(buf.String(), "loki 503"); got != 2 {
		t.Errorf("WARN o zlyhaní = %d, chcelo sa 2 (nikdy ticho): %s", got, buf.String())
	}

	// Návrat: jeden tick musí dočítať celé okno od watermarku až po now.
	clock.set(caught)
	p.run(context.Background(), caught)

	if got := st.watermark(source); !got.Equal(caught) {
		t.Errorf("watermark po návrate = %s, chcelo sa dočerpať na now %s", got.UTC(), caught.UTC())
	}

	// Dôležitý dôraz: výpadok NIE je prečerpanie limitu → žiadna truncácia,
	// žiadna degradácia (tie majú vlastné testy, nesmieme ich miešať).
	if rows, n := rec.total(); n != 0 || rows != 0 {
		t.Errorf("truncation počítadlo = %d/%d, chcelo sa 0/0 (výpadok != overflow)", n, rows)
	}
	if ev := deg.recorded(); ev != nil {
		t.Errorf("degradácie = %d, chcelo sa 0 (výpadok != overflow): %+v", len(ev), ev)
	}

	// Pokrytie: zjednotenie ÚSPEŠNÝCH dotazov = [watermark-1min .. now],
	// súvislé (žiadna medzera, žiadne prekrytie), každý ≤ 8 h strop.
	oks := f.successes()
	if len(oks) == 0 {
		t.Fatalf("po návrate ani jeden úspešný dotaz: %+v", f.all())
	}
	wantFrom := wm0.Add(-time.Minute)
	if !oks[0].From.Equal(wantFrom) {
		t.Errorf("dočítanie začína %s, chcelo sa watermark-1min %s (nikdy skok na now)",
			oks[0].From.UTC(), wantFrom.UTC())
	}
	var covered time.Duration
	for i, w := range oks {
		if w.Dur() > MaxChunkWindow {
			t.Errorf("dotaz %d (%s) presahuje 8 h strop", i, w)
		}
		if i > 0 && !w.From.Equal(oks[i-1].To) {
			t.Errorf("dotaz %d začína %s, predchádzajúci končí %s — diera %s",
				i, w.From.UTC(), oks[i-1].To.UTC(), w.From.Sub(oks[i-1].To))
		}
		covered += w.Dur()
	}
	last := oks[len(oks)-1]
	if !last.To.Equal(caught) {
		t.Errorf("dočítanie končí %s, chcelo sa now %s", last.To.UTC(), caught.UTC())
	}
	if want := caught.Sub(wantFrom); covered != want {
		t.Errorf("pokrytie %s, chcelo sa %s (súvislé okno bez medzery a bez prekrytia)", covered, want)
	}
	if oks[0].From.After(outage.From) || last.To.Before(outage.To) {
		t.Errorf("výpadok %s nie je celý vnútri pokrytia [%s .. %s]",
			outage, oks[0].From.UTC(), last.To.UTC())
	}

	// Zapisaný sub-chunk zodpovedá dočítanému oknu (DS-05: watermark + dáta).
	writes := st.written()
	if len(writes) != 1 {
		t.Fatalf("zápisov = %d, chcelo sa 1: %v", len(writes), writes)
	}
	c := writes[0]
	if !c.Advance || !c.Watermark.Equal(caught) || !c.Window.To.Equal(caught) {
		t.Errorf("zapis neatomický: %+v", c)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: testy refusal / DB override / INFO efektívneho selektora / single-matcher syntaxe)
