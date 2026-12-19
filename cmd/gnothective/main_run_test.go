// CT-1 DELIVERABLE 9 — cesty `run` a `serve`: exit kód MUSÍ
// sedieť na dôvod, prečo proces skončil. Kompozičný koreň je jediné miesto,
// kde sa rozhoduje medzi „štart bol zlý" a „služba bežala a dostala signál";
// obe vetvy štartových chýb (config, telemetria) musia padnúť FATÁLNE a
// OBSADENÝ PORT musí padnúť tiež — nie čakať, neskúsiť znova, nevydať 0.
//
// Prečo sa nedá ísť po koreni bez obsadeného portu: serve() viaže signálny
// kontext na SIGINT/SIGTERM (main.go signal.NotifyContext) a listenAddr je
// konštanta :8080 (Phase 0 bez env flagu). Signálové hacky (posielanie
// SIGINT testovaciemu procesu) zadanie zakazuje, preto je obsadený port
// jediná poctivá cesta, ktorá prepchá celú montáž (bootStore → capacity guard
// → mountWorkers → newReadAPIServer → waitForShutdown) a vráti 1. Graceful
// cesta signálom pokrýva TestWaitForShutdownSignalAndServeFailure priamo a
// kompozične ct1 brána (ct1_wiring_check_test.go).
//
// Testy SÚ serial (t.Setenv + globálni providery + konštantný port), preto
// žiadny t.Parallel.
package main

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// ct9ExitTimeout — strop na jedno zavolanie run()/serve(). Serve po obsadenom
// porte vráti v stotinách sekundy; hodnota je len proti zaveseniu (watchdog
// musí padnúť skôr, ako -timeout zabije celý balík).
const ct9ExitTimeout = 90 * time.Second

// TestRunFailFastOnInvalidConfig — neplatná §4.3 konfigurácia MUSÍ ukončiť
// proces s kódom 1 SKÔR, než sa stihne otvoriť telemetria alebo DB (fail-fast
// kultúra requirement). Chyba mení premennú, nikdy hodnotu.
func TestRunFailFastOnInvalidConfig(t *testing.T) {
	ct9PinEnv(t)
	t.Setenv("GNOT_LITELLM_KEY", "") // povinné secret → „is required but is empty"

	if code := ct9Run(t); code != 1 {
		t.Errorf("run() so zlým configom = %d, chcem 1", code)
	}
}

// TestRunFailFastOnMixedTelemetryProfile — miešanie logovacích profilov
// (§2.8: local-dev = Loki push + verejné HTTPS Tempo) MUSÍ byť fatálne.
// config.Load túto kombináciu nepozná — jediná brána je telemetria, a keby
// tu chybu prešla, služba by logovala do dvoch profilov naraz.
func TestRunFailFastOnMixedTelemetryProfile(t *testing.T) {
	ct9PinEnv(t)
	t.Setenv("GNOT_DEPLOY_ENV", config.DeployLocalDev)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector.svc:4317")

	if code := ct9Run(t); code != 1 {
		t.Errorf("run() so zmiešaným profilom = %d, chcem 1", code)
	}
}

// TestServeFailFastOnOccupiedPort — :8080 obsadené → serve MUSÍ vrátiť 1 a
// cestou MUSÍ odpočítať všetkých naskladaných workerov (waitAll pred
// návratom, inak by volajúci zavrel pool pod aktívnym dopytom). Služba Nesmie
// skúšať iný port ani vrátiť 0 — K8s liveness je na tom, že sa proces zrúti.
func TestServeFailFastOnOccupiedPort(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("serve testuje celý bootový graf, potrebuje Postgres: %s", reason)
	}
	dsn := ct9SchemaDSN(t)
	t.Setenv("GNOT_DATABASE_URL", dsn)

	tgt := newBareTarget(t)
	cfg := ct7AppCfg()
	ct9OccupyPort(t)

	code := ct9Serve(t, tgt.tel, cfg)
	if code != 1 {
		t.Errorf("serve() s obsadeným portom = %d, chcem 1", code)
	}
	// Pád servera musí byť počuteľný (tichý exit by dal zelenú deploy bez
	// toho, aby niekto vedel, že služba nikdy neobsłužila jeden request).
	if !strings.Contains(tgt.logs.String(), "server failed") {
		t.Error("pád ListenAndServe musí byť ERROR 'server failed'")
	}
}

// TestRunFailFastOnOccupiedPort — celá produkčná cesta od env po exit kód:
// config → metric transport → initTelemetry (globálni providery, preto
// serial) → serve na reálnej schéme → obsadený port → 1. Najdrahší test
// brány, ale jediný, ktorý dokáže, že defer flush + waitAll + pool.Close()
// poradie sedia v produkcii, nie len v pomocných funkciách.
func TestRunFailFastOnOccupiedPort(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("run() potrebuje reálnu schému (bootStore pinguje): %s", reason)
	}
	dsn := ct9SchemaDSN(t)
	ct9PinEnv(t)
	t.Setenv("GNOT_DATABASE_URL", dsn)
	ct9OccupyPort(t)

	if code := ct9Run(t); code != 1 {
		t.Errorf("run() s obsadeným portom = %d, chcem 1", code)
	}
}

// ------------------------------------------------------------- pomôcky ------

// ct9PinEnv — biely zoznam povinných §4.3 premenných (vzor functest
// serviceEnv: hodnoty „dummy" nie sú tajomstvá, AGENTS.md). t.Setenv prepíše
// aj dedičské GNOT_* z dev shellu, preto pinujeme investigate na vypnuty —
// inak by zdedený flag naštartoval workera s reálnou LiteLLM proxy.
func ct9PinEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GNOT_DATABASE_URL", "postgres://127.0.0.1:1/none?sslmode=disable")
	t.Setenv("ORBIT_DB_DSN", "dummy")
	t.Setenv("GNOT_LITELLM_KEY", "dummy")
	t.Setenv("GNOT_OIDC_ISSUER", "https://kc.ashlin.test/realms/ashlin")
	t.Setenv("GNOT_CURSOR_HMAC_KEY", strings.Repeat("11", 32))
	t.Setenv("GNOT_DEPLOY_ENV", "dev")
	t.Setenv("GNOT_INVESTIGATE_ENABLED", "false")
	t.Setenv("LITELLM_BASE_URL", "http://127.0.0.1:1/litellm")
	t.Setenv("LOKI_BASE_URL", "http://127.0.0.1:1/loki")
	t.Setenv("ORBIT_API_BASE", "http://127.0.0.1:1/orbit")
}

// ct9SchemaDSN — testcontainers Postgres + MigrateUp, vráti DSN (NIE pool):
// run()/serve() si pool stavajú samé z GNOT_DATABASE_URL a kontrolujú to
// pingom v bootStore, teda musia dostať reťazec.
func ct9SchemaDSN(t *testing.T) string {
	t.Helper()

	// CI bez docker socketu: postgres service + GNOT_TEST_DB_DSN —
	// čerstvá migrovaná scratch DB namiesto testcontainers.
	if externalTestDBDSN() != "" {
		return provisionExternalDatabase(t, externalTestDBDSN(), true)
	}

	image := strings.TrimSpace(os.Getenv("GNOT_TEST_POSTGRES_IMAGE"))
	if image == "" {
		image = "postgres:17.10-alpine"
	}

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	ctr, err := postgres.Run(setupCtx, image,
		postgres.WithDatabase("gnothective_run_test"),
		postgres.BasicWaitStrategies(),
	)
	if ctr != nil {
		t.Cleanup(func() {
			termCtx, termCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer termCancel()
			if terr := ctr.Terminate(termCtx); terr != nil {
				t.Errorf("terminate container: %v", terr)
			}
		})
	}
	if err != nil {
		t.Fatalf("postgres container (obraz %s): %v", image, err)
	}
	dsn, err := ctr.ConnectionString(setupCtx, "sslmode=disable", "timezone=UTC")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	version, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	t.Logf("schéma v%d pripravená pre bootStore", version)
	return dsn
}

// ct9OccupyPort — zaber listenAddr, aby ListenAndServe spadol hneď. Ak je
// port už obsadený iným procesom, je to ten istý účinok — test to len zaznamená.
func ct9OccupyPort(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		t.Logf(":8080 obsadené iným procesom (%v) — ten istý účinok, bind padne", err)
		return
	}
	t.Cleanup(func() { _ = ln.Close() })
}

// ct9Run — run() s watchdogom: nesmie visieť donekonečna (signál nikto
// neposiela), inak by test zabil celý balík.
func ct9Run(t *testing.T) int {
	t.Helper()
	return ct9Await(t, run)
}

// ct9Serve — serve() s watchdogom a rovnakými argumentmi, aké posiela run().
func ct9Serve(t *testing.T, tel *telemetry.Telemetry, appCfg config.Config) int {
	t.Helper()
	transport, err := newMetricTransport()
	if err != nil {
		t.Fatalf("newMetricTransport: %v", err)
	}
	rt := appCfg.Runtime()
	return ct9Await(t, func() int { return serve(tel, appCfg, rt, transport.handler) })
}

// ct9Await — beh funkcie mimo test gorutiny + strop. Vyčerpaný strop je
// tvrdé zlyhanie (žiadny t.Fatal z inej gorutiny).
func ct9Await(t *testing.T, fn func() int) int {
	t.Helper()
	ch := make(chan int, 1)
	go func() { ch <- fn() }()
	select {
	case code := <-ch:
		return code
	case <-time.After(ct9ExitTimeout):
		t.Fatalf("bootová cesta sa neukončila do %v (žiadny signál sa neposiela — čakanie je chyba)", ct9ExitTimeout)
		return 0
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
