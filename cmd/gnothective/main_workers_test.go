// CT-1 DELIVERABLE 7a — worker-start wrappers a montážne pomôcky
// kompozičného koreňa, ktoré nepotrebujú DB. Ich jediná práca je Add/Done
// párovanie a viazanie ctx: práve to určuje, či pool.Close() (defer v serve)
// nezavrie spojenie pod aktívnym dopytom. Testy preto merajú WG counter a
// skončenie po zrušení ctx — nie vnútro core loopov (tie majú vlastné testy).
package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestStartFunnelCountsAndStops — worker sa MUSÍ odpočítať: Add prebehne
// synchrone (inak waitAll môže odpočítavať 0 a pool sa zavrie podbehnuto) a
// Done po zrušení ctx (drain bufferu, nie strata eventov).
func TestStartFunnelCountsAndStops(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	f := newFunnel(l1ChannelsFromConfig(depsTestConfig()), newFlowInventory(depsTestConfig()),
		nil, store.Repos{}, nil, discardLogger())

	startFunnel(ctx, &wg, f)
	if !ct7AddHappened(&wg) {
		t.Fatal("startFunnel musí pridať gorutinu (Add skôr, ako sa vráti)")
	}
	cancel()
	if !waitGroupWithin(&wg, 5*time.Second) {
		t.Fatal("po zrušení ctx musí funnel odpočítať (drain a return)")
	}
}

// TestStartFunnelRecomputeCountsAndStops — L3/L4 tick worker: interval musí
// byť platný (0 → default, nie immediate-smrčka) a ctx MUSÍ ukončiť slučku
// aj mimo ticku (inak drain pred pool.Close() neskončí).
func TestStartFunnelRecomputeCountsAndStops(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	f := newFunnel(l1ChannelsFromConfig(depsTestConfig()), newFlowInventory(depsTestConfig()),
		nil, store.Repos{}, nil, discardLogger())

	// Veľký interval: žiadny tick, takže test meria práve Add/Done a reakciu na
	// ctx (tick sám testuje funnel_l4 cluster s reálnou DB).
	startFunnelRecompute(ctx, &wg, f, time.Hour)
	if !ct7AddHappened(&wg) {
		t.Fatal("recompute worker musí byť registrovaný vo WG")
	}
	cancel()
	if !waitGroupWithin(&wg, 5*time.Second) {
		t.Fatal("recompute worker musí skončiť na ctx")
	}
}

// TestStartDepsRunPingsAndStops — health dohľad musí (a) reálne pingovať
// registry (inak je gnothective_deps_state tichá nula), (b) odpočítať na ctx.
func TestStartDepsRunPingsAndStops(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	reg, pingers := stubRegistry(t, depsTestConfig(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup

	startDepsRun(ctx, &wg, reg, tgt.tel)
	if !eventuallyTrue(10*time.Second, func() bool {
		var total int64
		for _, p := range pingers {
			total += p.calls.Load()
		}
		return total > 0
	}) {
		t.Fatal("deps.Run musí pingnúť aspoň jednu závislosť")
	}
	cancel()
	if !waitGroupWithin(&wg, 10*time.Second) {
		t.Fatal("deps.Run musí skončiť na ctx")
	}
}

// TestStartFlowAckEngineTicksAndGuards — revalidačný engine musí tikať (inak
// mute pretrváva navždy) a MUSÍ odpočítať aj v odmietnutých montážach (nil
// engine / nil AckStore) — inak waitAll zamrzne drain.
func TestStartFlowAckEngineTicksAndGuards(t *testing.T) {
	t.Parallel()
	cfg := depsTestConfig()
	cfg.TriageAckRevalidate = 10 * time.Millisecond
	// Utlmený flow MUSÍ byť obnovený z E-10 (Restore), inak RevalidateAll
	// nemá čo kontrolovať a ani by nesiahol do E-01 — test by potom meral
	// prázdnu slučku.
	ackRepo := &ct6AckRepo{listActive: []store.Acknowledgement{{
		ID: store.NewID(), Kind: flowAckKind, Target: "ct7-muted-flow", TTLHours: 24,
		CreatedBy: "ops", ExpiresAt: time.Now().UTC().Add(2 * time.Hour),
	}}}
	statsRepo := &ct7StatsRepo{}
	ack := triage.NewFlowAck(
		triage.FlowAckConfig{TTLMaxHours: 24, RevalidateEvery: 10 * time.Millisecond},
		triage.FlowAckDeps{
			Acks:   flowAckStore{acks: ackRepo},
			Stats:  flowAckStats{stats: statsRepo},
			Logger: discardLogger(),
		},
	)
	if err := ack.Restore(t.Context()); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	startFlowAck(ctx, &wg, cfg, ack)
	if !eventuallyTrue(10*time.Second, func() bool { return statsRepo.calls() > 0 }) {
		t.Fatal("engine musí revalidovať utlmený flow (E-01 distribúcia aspoň raz)")
	}
	cancel()
	if !waitGroupWithin(&wg, 5*time.Second) {
		t.Fatal("engine musí odpočítať na ctx")
	}

	// Odmietnuté montáže (deterministické poradie, nie map-iterácia): gorutina
	// sa nepracuje, ale WG MUSÍ byť vyrovnaná — inak drain zamrzne.
	noStore := triage.NewFlowAck(triage.FlowAckConfig{TTLMaxHours: 24},
		triage.FlowAckDeps{Logger: discardLogger()})
	for _, tc := range []struct {
		name string
		ack  *triage.FlowAck
	}{
		{"nil engine", nil},
		{"bez AckStore", noStore},
	} {
		var guardWG sync.WaitGroup
		startFlowAck(t.Context(), &guardWG, cfg, tc.ack)
		if !waitGroupWithin(&guardWG, 5*time.Second) {
			t.Errorf("%s: aj odmietnutá montáž musí odpočítať", tc.name)
		}
	}
}

// TestStartOrbitSyncStopsOnCancel — orbit worker musí odpočítať aj pri
// nedostupnej API (chyba ticku je WARN, nie koniec procesu).
func TestStartOrbitSyncStopsOnCancel(t *testing.T) {
	t.Parallel()
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	closed.Close() // zámerne nedostupná adresa (chybová vetva bez fixného spánku)

	appCfg := depsTestConfig()
	appCfg.OrbitAPIBase = closed.URL
	appCfg.IngestInterval = time.Hour

	tgt := newBareTarget(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	startOrbitSync(ctx, &wg, appCfg, nil, tgt.tel)
	if !ct7AddHappened(&wg) {
		t.Fatal("orbit sync musí byť registrovaný vo WG")
	}
	cancel()
	if !waitGroupWithin(&wg, 10*time.Second) {
		t.Fatal("orbit sync musí skončiť na ctx (chyba API nesmie zabiť worker)")
	}
}

// TestShutdownWorkersAndWaitAllAndStopOrder — útlak pri fatálnej chode: stop
// MUSÍ predchádzať čakaniu (namerané poradie, nie dohad) — inak waitAll čaká
// na workery, ktoré nemajú signál, a pool.Close() nikdy neprebehne.
func TestShutdownWorkersAndWaitAllAndStopOrder(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	defer close(release)

	var first, second sync.WaitGroup
	first.Add(1)
	second.Add(2)

	var mu sync.Mutex
	order := []string{}
	record := func(what string) {
		mu.Lock()
		order = append(order, what)
		mu.Unlock()
	}
	go func() { defer first.Done(); <-ctx.Done(); record("prvy done") }()
	go func() { defer second.Done(); <-ctx.Done(); record("druhy done") }()
	go func() { defer second.Done(); <-ctx.Done(); record("druhy done") }()

	shutdownWorkers(func() { record("stop"); cancel() }, &first, &second)
	record("vratil sa")

	mu.Lock()
	defer mu.Unlock()
	if len(order) < 4 || order[0] != "stop" || order[len(order)-1] != "vratil sa" {
		t.Fatalf("poradie = %v, chcem stop → odpočty → návrat", order)
	}

	// waitAll s prázdnym zoznamom = žiadny čakací efekt.
	done := make(chan struct{})
	go func() { waitAll(nil); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("waitAll(nil) musí vrátiť okamžite")
	}
}

// TestNewBusinessMetricsAndCapacityGauges — kontrakt §2.8: business počítadlá
// a L5 gauge musia existovať jeszcze pred workermi (fail-fast) a voliteľný
// zlyhaný útlak NIE je súčasť tejto cesty.
func TestNewBusinessMetricsAndCapacityGauges(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	metrics, ok := newBusinessMetrics(t.Context(), discardLogger(), tgt.tel)
	if !ok || metrics == nil {
		t.Fatal("nová telemetria musí dodať business metriky")
	}
	// (záporná vetva — zlyhanie registrácie inštrumentu — nie je v procese
	// dosiahnuteľná bez zásahu do produkcie; tu sa meria kladná cesta kontraktu.)

	m2, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	depth := &triage.DepthGauge{}
	depth.Set(4)
	busy := &slotBusyProvider{}
	outbox := &outboxDepthProvider{}
	if msg, gErr := registerCapacityGauges(tgt.tel.Meter(), depth, busy, outbox); gErr != nil {
		t.Fatalf("registerCapacityGauges: %v (%s)", gErr, msg)
	}
	m2.IngestTruncatedLinesTotal.Add(t.Context(), 1)

	ex := parseExposition(t, tgt.scrape(t))
	for _, family := range []string{
		"gnothective_queue_depth", "gnothective_agent_slots_busy",
		"gnothective_outbox_depth", "gnothective_ingest_truncated_lines_total",
	} {
		if _, ok := ex.familyType(family); !ok {
			t.Errorf("chýba kontraktová family %s; scrape má %v", family, ex.familyNames())
		}
	}
	if got := ct5GaugeValue(ex, "gnothective_queue_depth"); got != 4 {
		t.Errorf("queue_depth = %v, chcem 4 (živá hodnota DepthGauge)", got)
	}
}

// TestServerExtrasCursorAndIdempotency — GNOT_CURSOR_HMAC_KEY je voliteľná,
// povinnosť je viazaná na ROUTU: bez kľúča s kurzorovými routami MUSÍ ísť
// WARN (inak binárka odpovie 500 potichu). Idempotency store sa montuje len
// keď existuje.
func TestServerExtrasCursorAndIdempotency(t *testing.T) {
	t.Parallel()
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(logs, nil))

	withKey := config.Config{CursorHMACKey: []byte("k-1234567890")}
	if opts := serverExtras(withKey, log, true, nil, nil); len(opts) != 1 {
		t.Errorf("s kľúčom = %d volieb, chcem 1 (HMAC)", len(opts))
	}
	if logs.Len() != 0 {
		t.Errorf("s kľúčom sa nesmie WARN-ovať: %s", logs)
	}

	serverExtras(config.Config{}, log, true, nil, nil)
	if !strings.Contains(logs.String(), "GNOT_CURSOR_HMAC_KEY") {
		t.Errorf("bez kľúča s kurzorovými routami musí byť WARN: %s", logs)
	}

	logs.Reset()
	serverExtras(config.Config{}, log, false, nil, nil)
	if logs.Len() != 0 {
		t.Errorf("bez kurzorových routa bez kľúča = ticho (binárka bez týchto routa je platná): %s", logs)
	}

	idem := &ct6IdemRepo{}
	if opts := serverExtras(config.Config{CursorHMACKey: []byte("k")}, log, false, idem, nil); len(opts) != 2 {
		t.Errorf("s idempotency store = %d volieb, chcem 2 (HMAC + idempotency)", len(opts))
	}

	// Audit store (S2, requirement): namontovaný audit repo = WithAuditStore option navyše
	// (auditStore{repo: audit} plní api.AuditStore — compile-time check v audit.go).
	audit := &ctAuditRepo{}
	if opts := serverExtras(config.Config{}, log, false, nil, audit); len(opts) != 1 {
		t.Errorf("s audit store = %d volieb, chcem 1 (audit)", len(opts))
	}
}

// ctAuditRepo — E-14 audit_log s riaditeľným stavom Create (pre wiring testy
// bez DB). Embednuté rozhranie dopĺňa zvyšné metódy (Get/ListBySubject/ListRecent),
// ktoré serverExtras wiring nepotrebuje; Create len počíta a posledný záznam
// pamätá (dôkaz, že adaptér auditStore{repo: audit} plní api.AuditStore).
type ctAuditRepo struct {
	store.AuditRepository

	mu     sync.Mutex
	count  int
	last   store.AuditLog
	create error
}

func (r *ctAuditRepo) Create(ctx context.Context, entry store.AuditLog) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.count++
	r.last = entry
	return r.create
}

// TestNewHTTPServerServesContract — HTTP montáž musí sedieť kontraktu
// (adresa, ReadHeaderTimeout proti slow-loris, inbound middleware a route
// základne) — inak by test overoval inú binárku, než aká beží.
func TestNewHTTPServerServesContract(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	srv := newHTTPServer(tgt.tel, domain.Config{Version: domain.ServiceVersion, MaxConcurrent: 3},
		nil, nil, nil, nil)
	if srv.Addr != listenAddr {
		t.Errorf("Addr = %q, chcem %q", srv.Addr, listenAddr)
	}
	if srv.ReadHeaderTimeout <= 0 {
		t.Error("ReadHeaderTimeout musí byť nastavený (slow-loris ochrana)")
	}

	front := httptest.NewServer(srv.Handler)
	t.Cleanup(front.Close)
	resp, err := front.Client().Get(front.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("healthz = %d, chcem 200", resp.StatusCode)
	}
}

// ct7StatsRepo — E-01 distribúcia s počítadlom volaní (dôkaz, že engine
// reálne revaliduje, nie len tiká do prázdna).
type ct7StatsRepo struct {
	store.FlowFingerprintStatsRepository

	mu    sync.Mutex
	count int
}

func (r *ct7StatsRepo) FingerprintStats(context.Context, string, time.Time, time.Time) ([]store.FlowFingerprintRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.count++
	return nil, nil
}

func (r *ct7StatsRepo) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

// ct7AddHappened — Add prebehol synchrone: wg.Wait nesmie okamžite prejsť.
// Strop je dôkazová hranica (150 ms), nie fixný spánok — workerek tu nemá
// čo robiť (ctx nezrušený), takže čaká donekonečna.
func ct7AddHappened(wg *sync.WaitGroup) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return false
	case <-time.After(150 * time.Millisecond):
		return true
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
