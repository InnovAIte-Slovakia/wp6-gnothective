// CT-1 DELIVERABLE 7c/7d — životný cyklus kompozičného koreňa
// doménový snapshot, telemetrický boot s Prometheus readerom, HTTP montáž read
// seam-ov a útlaková sekvencia. Tieto tri funkcie rozhodujú o dvoch veciach,
// ktoré inak nikto neoverí: (a) /metrics slúži tú istú registry, akú zbiera
// MeterProvider, (b) proces skončí s kódom podľa dôvodu — pád servera nie je
// to isté čo signál, a worker MUSÍ byť odpočítaný pred pool.Close().
package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestServeDomainConfigIsRtSnapshot — doména dostáva POČIATOČNÚ hodnotu
// slidra (immutable snapshot); dynamickí konzumenti čítajú rt priamo. Ak by sa
// tu montaž posunula na živú hodnotu, domain.Config by prestal byť immutable.
func TestServeDomainConfigIsRtSnapshot(t *testing.T) {
	t.Parallel()
	cfg := depsTestConfig()
	cfg.IngestInterval = 7 * time.Minute
	cfg.MaxConcurrent = 5
	rt := cfg.Runtime()

	got := serveDomainConfig(cfg, rt)
	if got.Version != domain.ServiceVersion {
		t.Errorf("verzia = %q, chcem build-info %q", got.Version, domain.ServiceVersion)
	}
	if got.IngestInterval != 7*time.Minute {
		t.Errorf("ingest interval = %v, chcem 7m", got.IngestInterval)
	}
	if got.MaxConcurrent != 5 {
		t.Errorf("max_concurrent snapshot = %d, chcem počiatočných 5", got.MaxConcurrent)
	}

	// Snapshot sa nesmie hýbať so živým slidrom (doména je immutable).
	if err := rt.SetMaxConcurrent(9); err != nil {
		t.Fatalf("SetMaxConcurrent(9): %v", err)
	}
	if again := serveDomainConfig(cfg, rt); again.MaxConcurrent != 9 {
		t.Errorf("nový snapshot = %d, chcem 9 (živá hodnota až v momente montáže)", again.MaxConcurrent)
	}
	if got.MaxConcurrent != 5 {
		t.Errorf("skorší snapshot sa zmenil na %d, chcem nemenných 5", got.MaxConcurrent)
	}
}

// TestInitTelemetryServesSameRegistry — initTelemetry musí dostať Prometheus
// reader, inak MeterProvider zbiera do prázdna a /metrics je tichá diera
// (§2.8). Dôkaz: počítadlo cez tel.Meter() sa objaví na handleri z tej istej
// montáže.
func TestInitTelemetryServesSameRegistry(t *testing.T) {
	// Nie t.Parallel: Init mení globálne providery (test zámerné, bez
	// WithoutGlobalRegistration — presne ako v produkcii).
	// Identita §2.8 sa číta z prostredia (presne ako v produkcii): bez
	// GNOT_DEPLOY_ENV initTelemetry zlyhá na validácii — čo je správne,
	// test preto nastaví len nevyhnutné minimum.
	t.Setenv("GNOT_DEPLOY_ENV", "dev")
	transport, err := newMetricTransport()
	if err != nil {
		t.Fatalf("newMetricTransport: %v", err)
	}
	tel, err := initTelemetry(transport.reader)
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	t.Cleanup(func() { _ = flushTelemetry(tel) })

	if tel.Config().ServiceVersion != domain.ServiceVersion {
		t.Errorf("service.version = %q, chcem %q (ldflags build-info)",
			tel.Config().ServiceVersion, domain.ServiceVersion)
	}
	metrics, err := telemetry.NewMetrics(tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	// Zero-observation ⇒ žiadna séria (pitfall note): musí aspoň jednu
	// observáciu vykonal produkčný cestou, inak scrape prázdny nie je dôkaz.
	metrics.IngestTruncatedLinesTotal.Add(context.Background(), 1)

	body := ct7ScrapeHandler(t, transport.handler)
	if !strings.Contains(body, "gnothective_") {
		t.Errorf("/metrics neobsahuje kontraktové family (prefix gnothective_): %s", ct7Trim(body))
	}
}

// TestFlushTelemetryBoundsAndIdempotent — flush musí stihnúť batcher v strop
// a Musí byť volateľný druhykrát bez paniky (útlaková cesta beží aj po
// fatálnej štartovej chybe).
func TestFlushTelemetryBoundsAndIdempotent(t *testing.T) {
	t.Parallel()
	tel, err := telemetry.Init(t.Context(), testTelConfig(), telemetry.WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	if err := flushTelemetry(tel); err != nil {
		t.Errorf("flush = %v, chcem nil", err)
	}
	// Druhý flush: SDK reader je už zavretý → vráti chybu, NESMIE panikať
	// (útlaková cesta beží aj po fatálnej štartovej chybe).
	if err := flushTelemetry(tel); err != nil && !strings.Contains(err.Error(), "shutdown") {
		t.Errorf("druhý flush = %v, chcem nil alebo 'reader is shutdown'", err)
	}
}

// TestGracefulShutdownWaitsInFlight — Shutdown MUSÍ dočkať in-flight request
// (inak by útlak useklo odpoveď klientovi) a vrátiť nil pri normálnom behu.
func TestGracefulShutdownWaitsInFlight(t *testing.T) {
	t.Parallel()
	finished := &atomicBool{}
	// Handshake: handler signalizuje vstup do tela, test naň čaká
	// pred armovaním shutdownu. Blind wall-clock lead nemal happens-before hranu
	// na "request dorazil do handlera" — pod loadom CI runnera (-race,
	// t.Parallel, zdieľaný node) dial ešte prebiehal, Shutdown zavrel listener
	// a klient dostal chybu namiesto 418 (job 30830 / pipeline 3304).
	entered := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		time.Sleep(150 * time.Millisecond)
		finished.set(true)
		w.WriteHeader(http.StatusTeapot)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()

	respCh := make(chan int, 1)
	go func() {
		resp, gErr := http.Get("http://" + ln.Addr().String() + "/x")
		if gErr != nil {
			respCh <- 0
			return
		}
		defer func() { _ = resp.Body.Close() }()
		respCh <- resp.StatusCode
	}()

	// Utlak MUSÍ počkať na in-flight request — voláme ho hneď po prijatí
	// požiadavky, teda v momente, keď je handler uprostred práce.
	shutErr := make(chan error, 1)
	go func() { <-entered; shutErr <- gracefulShutdown(srv) }()

	code := <-respCh
	if code != http.StatusTeapot {
		t.Errorf("in-flight odpoveď = %d, chcem 418 (útlak ju nesmie useknúť)", code)
	}
	// Reziduum E011 (#211): pri environmentálnej chybe dialu sa arm
	// goroutine nikdy nezobudí (<-entered sa neuzavrie), takže blokujúci príjem
	// <-shutErr nechá test visieť do 10-min go test timeoutu namiesto rýchleho
	// zlyhania. Select so stropom mení hang na fatál s oboma príčinami v hláške.
	select {
	case err := <-shutErr:
		if err != nil {
			t.Errorf("gracefulShutdown = %v, chcem nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("in-flight odpoveď = %d a shutdown sa nikdy neozbrojil "+
			"(dial zlyhal v tomto prostredí, arm goroutine uviazla na <-entered); "+
			"gracefulShutdown sa nespustil", code)
	}
	if !finished.get() {
		t.Error("handler nedokončil — útlak by klamal")
	}

	// Shutdown na nepoužívanom serveri = nil (žiadne otvorené spojene).
	idle := &http.Server{Addr: "127.0.0.1:0"}
	if err := gracefulShutdown(idle); err != nil {
		t.Errorf("gracefulShutdown idle = %v, chcem nil", err)
	}
}

// TestWaitForShutdownSignalAndServeFailure — dve výstupné vetvy musia sedieť:
// signal ctx → 0 po graceful shutdown, pád ListenAndServe → 1 + zrušenie ctx
// a odpočet workerov (inak defer pool.Close() zavrie pod aktívnym dopytom).
func TestWaitForShutdownSignalAndServeFailure(t *testing.T) {
	t.Parallel()
	t.Run("signal ukončí s kodom 0", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		tel := ct7LoggerOnlyTel(t)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); <-ctx.Done() }()

		srv := &http.Server{Addr: "127.0.0.1:0", Handler: http.NewServeMux()}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		go func() { _ = srv.Serve(ln) }()

		stage := serveStage{ctx: ctx, logger: discardLogger(), appCfg: depsTestConfig(), tel: tel, stop: cancel}
		go func() { time.Sleep(80 * time.Millisecond); cancel() }()

		if code := waitForShutdown(stage, srv, domain.Config{MaxConcurrent: 2}, &wg); code != 0 {
			t.Errorf("code = %d, chcem 0", code)
		}
		if !waitGroupWithin(&wg, 5*time.Second) {
			t.Error("worker musí byť odpočítaný pred návratom")
		}
	})

	t.Run("pád servera ukončí s kodom 1", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tel := ct7LoggerOnlyTel(t)
		var wg sync.WaitGroup
		stopped := false

		// ListenAndServe MUSÍ zlyhať na EADDRINUSE, nie na privilegovanom porte:
		// v CI (k8s pod) beží proces ako root, takže bind portu 1 by prešiel
		// úspešne a serve goroutine by uviazla v Accept naveky (hang, job 10396,
		// 600s timeout). Pred-bind ephemeral portu + ListenAndServe na tú istú
		// adresu vráti EADDRINUSE na každom UID — prenosné správanie pádu.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("occupy ephemeral port: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		srv := &http.Server{Addr: ln.Addr().String(), Handler: http.NewServeMux()}
		stage := serveStage{
			ctx: ctx, logger: discardLogger(), appCfg: depsTestConfig(), tel: tel,
			stop: func() { stopped = true; cancel() },
		}
		if code := waitForShutdown(stage, srv, domain.Config{MaxConcurrent: 2}, &wg); code != 1 {
			t.Errorf("code = %d, chcem 1 (pád servera nie je normálny útlak)", code)
		}
		if !stopped {
			t.Error("pád servera MUSÍ zrušiť signal ctx (inak workeri visia)")
		}
	})
}

// ------------------------------------------------------------- pomôcky ------

// ct7LoggerOnlyTel — telemetria bez global registrácie len pre logger/scrape.
func ct7LoggerOnlyTel(t *testing.T) *telemetry.Telemetry {
	t.Helper()
	tel, err := telemetry.Init(t.Context(), testTelConfig(), telemetry.WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	return tel
}

// ct7ScrapeHandler — GET na priamo na promhttp handleri (bez HTTP servera).
func ct7ScrapeHandler(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", bytes.NewReader(nil)))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, výstup: %s", rec.Code, ct7Trim(rec.Body.String()))
	}
	return rec.Body.String()
}

// ct7Trim — krátky úryzok pre chybové hlášky (aby scrape nezaplavil výstup).
func ct7Trim(s string) string {
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// atomicBool — minimálnyn flags (test nesmie závisieť na produkčnom type).
type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (a *atomicBool) set(v bool) {
	a.mu.Lock()
	a.v = v
	a.mu.Unlock()
}

func (a *atomicBool) get() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.v
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
