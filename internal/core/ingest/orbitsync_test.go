// Orbit sync loop testy (requirement) — ticker, chybová politika
// (WARNING + continue, nie crash), graceful exit na ctx, ukladanie VŠETKÝCH
// stavov (AC "TROUBLED trendy v DB" je podmnožina), 404→WARNING s pripomienkou
// cesty. DB sa nenahráva — seam fake-om; DB strana repo_orbit_test.go.
package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSink — zaznamenané snapshotty + voliteľná injektovaná chyba.
type fakeSink struct {
	mu    sync.Mutex
	calls []EnvSnapshot
	err   error // nastavená pred testom; volania vracajú ju
}

func (f *fakeSink) UpsertEnvSnapshot(_ context.Context, s EnvSnapshot) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
	return f.err
}

func (f *fakeSink) recorded() []EnvSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]EnvSnapshot, len(f.calls))
	copy(out, f.calls)
	return out
}

// waitFor — polling s deadline (žiadne sleep-and-pray).
func waitFor(t *testing.T, what string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("podmienka %q nevstúpila do 3 s", what)
}

// newCountingClient — klient + počet volaní (potrebuje to väčšina testov).
type countingOrbit struct {
	client *OrbitClient
	calls  func() int
}

func newCountingOrbit(t *testing.T, status int, body string) *countingOrbit {
	t.Helper()
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		if status != http.StatusOK {
			http.Error(w, body, status)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return &countingOrbit{
		client: NewOrbitClient(srv.URL+"/api", nil),
		calls: func() int {
			mu.Lock()
			defer mu.Unlock()
			return n
		},
	}
}

func bufLogger() (*slog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return slog.New(slog.NewJSONHandler(buf, nil)), buf
}

const syncBody = `{"sources": [
	{"source": "loki", "state": "TROUBLED", "trend": [{"count": 2}],
	 "lastFinding": {"severity": "high"}, "maxSeverityRecent": "high"},
	{"source": "prometheus", "state": "NOISY", "trend": [], "maxSeverityRecent": ""},
	{"source": "tempo", "state": "SILENT"}
]}`

// TestRunOrbitSyncStoresAllStates — every tick upserts ALL sources (nie len
// TROUBLED); state/trend/lastFinding/maxSeverity/SyncedAt idú cez seam.
func TestRunOrbitSyncStoresAllStates(t *testing.T) {
	co := newCountingOrbit(t, http.StatusOK, syncBody)
	sink := &fakeSink{}
	logger, _ := bufLogger()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunOrbitSync(ctx, co.client, sink, 10*time.Millisecond, logger)
	}()

	waitFor(t, "aspoň 2 ticky × 3 zdroje", func() bool { return len(sink.recorded()) >= 6 })
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker neukončil po zrušení ctx do 2 s")
	}

	states := map[string]string{}
	for _, s := range sink.recorded() {
		states[s.Source] = s.State
	}
	for src, want := range map[string]string{"loki": "TROUBLED", "prometheus": "NOISY", "tempo": "SILENT"} {
		if states[src] != want {
			t.Errorf("zdroj %s: stav = %q, chcelo sa %q", src, states[src], want)
		}
	}
	for _, s := range sink.recorded() {
		if s.SyncedAt.IsZero() {
			t.Fatalf("SyncedAt nulový (tick bez pečiatky): %+v", s)
		}
		if s.Source == "loki" && (s.MaxSeverityRecent != "high" || len(s.LastFinding) == 0) {
			t.Errorf("loki snapshot neúplný: %+v", s)
		}
	}
}

// TestRunOrbitSync404WarnsAndContinues — path discrepancy vs
// 404 musí byť WARNING s pripomienkou normatívnej cesty a loop BEŽÍ ĎALEJ.
func TestRunOrbitSync404WarnsAndContinues(t *testing.T) {
	co := newCountingOrbit(t, http.StatusNotFound, `no route`)
	sink := &fakeSink{}
	logger, buf := bufLogger()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunOrbitSync(ctx, co.client, sink, 10*time.Millisecond, logger)
	}()

	waitFor(t, "viaceré 404 ticky bez pádu", func() bool { return co.calls() >= 3 })
	cancel()
	<-done

	logs := buf.String()
	if !strings.Contains(logs, `"level":"WARN"`) {
		t.Errorf("404 bez WARN logu: %s", logs)
	}
	if !strings.Contains(logs, "environment-summary 404") {
		t.Errorf("WARN neoznačil 404 vetvu explicitne: %s", logs)
	}
	if len(sink.recorded()) != 0 {
		t.Error("pri 404 sa nič zapisovať nemá")
	}
}

// TestRunOrbitSyncSurvivesErrors — 5xx aj zlyhania zápisu: WARNING, continue,
// žiadny panic, žiadne ticho.
func TestRunOrbitSyncSurvivesErrors(t *testing.T) {
	co := newCountingOrbit(t, http.StatusOK, syncBody)
	sink := &fakeSink{err: errors.New("db down")}
	logger, buf := bufLogger()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunOrbitSync(ctx, co.client, sink, 10*time.Millisecond, logger)
	}()

	waitFor(t, "pokusy o zápis aj po chybe", func() bool { return len(sink.recorded()) >= 6 })
	cancel()
	<-done

	logs := buf.String()
	if !strings.Contains(logs, `"level":"WARN"`) || !strings.Contains(logs, "db down") {
		t.Errorf("zlyhanie zápisu nebolo WARNING: %s", logs)
	}

	// 5xx veta (iný stub):
	co5 := newCountingOrbit(t, http.StatusInternalServerError, `boom`)
	sink2 := &fakeSink{}
	logger2, buf2 := bufLogger()
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		RunOrbitSync(ctx2, co5.client, sink2, 10*time.Millisecond, logger2)
	}()
	waitFor(t, "5xx ticky pokračujú", func() bool { return co5.calls() >= 3 })
	cancel2()
	<-done2
	if !strings.Contains(buf2.String(), `"level":"WARN"`) {
		t.Error("5xx bez WARN logu")
	}
}

// TestRunOrbitSyncExitsOnCancelledCtx — zrušené okolie pred štartom: jedny
// (neúspešný) tick je prípustný, potom okamžitý exit — worker nesmie prežiť
// shutdown.
func TestRunOrbitSyncExitsOnCancelledCtx(t *testing.T) {
	co := newCountingOrbit(t, http.StatusOK, syncBody)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		RunOrbitSync(ctx, co.client, &fakeSink{}, time.Hour, slog.Default())
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunOrbitSync neukončil so zrušeným ctx")
	}
}

// TestRunOrbitSyncNilGuards — nil client/sink = wiring chyba: worker hneď
// skončí s ERROR (naprázdno tikajúci worker by klamal health).
func TestRunOrbitSyncNilGuards(t *testing.T) {
	logger, buf := bufLogger()
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunOrbitSync(context.Background(), nil, &fakeSink{}, time.Second, logger)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("nil-guard worker neskončil")
	}
	if !strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Error("nil wiring bez ERROR logu")
	}
}

// TestRunOrbitSyncImmediateFirstTick + default interval — prvý tick prebieha
// hneď (žiadne čakanie 5 min na prvý snapshot); interval<=0 → DefaultSyncInterval.
func TestRunOrbitSyncImmediateFirstTick(t *testing.T) {
	co := newCountingOrbit(t, http.StatusOK, syncBody)
	sink := &fakeSink{}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunOrbitSync(ctx, co.client, sink, 0, nil) // 0 → DefaultSyncInterval, logger → Default
	}()

	waitFor(t, "imediálny prvý tick (3 zdroje)", func() bool { return len(sink.recorded()) >= 3 })
	cancel()
	<-done
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
