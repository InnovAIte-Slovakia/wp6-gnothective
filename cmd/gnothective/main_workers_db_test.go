// CT-1 DELIVERABLE 7b-7d — montážne funkcie kompozičného koreňa na
// REÁLNEJ schéme (startGoldenSchema, jeden kontajner pre všetky podskupiny).
// Dôvod, prečo faky nestačia: tieto funkcie len skladajú zdroje (pool, meter,
// runtime slider, flag-gates) a jediná chyba, ktorou môžu zlyhať, je, že
// nmontovaný zdroj ostane TICHO (gauge na nule, worker bez gorutiny, ingest
// bez E-11 riadku). To fake neodhalí — fake má všetko nil-safe.
//
// Bez dockeru sa SKIPNE s dôvodom (rovnaká brána ako funnel_golden_db_test;
// nikdy Fatalf, lebo v `test` jobe by to bola červená bez dôvodu).
package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// ct7BootTimeout — strop jednej montáže (indexované čakanie, nie fixný spánok).
const ct7BootTimeout = 20 * time.Second

// ct7EnvFilter — environment filter zdroja, aký v produkcii dodáva
// GNOT_INGEST_SOURCES (`meno:filter`); #342 ho od tejto zmeny vyžaduje mimo
// local-dev, inak pull loop odmietne štart.
const ct7EnvFilter = `deployment_environment_name="dev"`

// TestCT1WorkerMountsOnRealStore — montáž workera nad migrovanou schémou.
// Podskupiny sú viazané poradím (zdieľajú DB), žiadna z nich nič neruší.
func TestCT1WorkerMountsOnRealStore(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("montážne testy vyžadujú docker: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)

	t.Run("l3l4 recompute tik prepíše prioritu", func(t *testing.T) {
		ct7RecomputeTick(t, pool, repos)
	})
	t.Run("capacity guard a supervisor držia živú hĺbku", func(t *testing.T) {
		ct7CapacityGuard(t, pool, repos)
	})
	t.Run("loki pull zaregistruje zdroj E-11", func(t *testing.T) {
		ct7LokiPullMount(t, pool, repos)
	})
	t.Run("mountDeps a mountFlowAck fail-fast", func(t *testing.T) {
		ct7MountDepsAndAck(t, pool)
	})
	t.Run("mountFunnelInvestigate je investigate gated off", func(t *testing.T) {
		ct7MountFunnel(t, pool)
	})
	t.Run("mountWorkers zmontuje všetko a odpočíta", func(t *testing.T) {
		ct7MountWorkers(t, pool)
	})
	t.Run("bootStore a bootStorePool fail-fast na DSN", func(t *testing.T) {
		ct7BootStore(t)
	})
	t.Run("read api a healthz agregát nad reálnou DB", func(t *testing.T) {
		ct7ReadAPIServer(t, pool)
	})
}

// ct7RecomputeTick — L3→L4 tick musí zapísať prioritu (inak by fronta ostala
// naveky nezoskupená a L4 alert by nemal čo vyhodnocovať). Uchopíme sa problému
// s reálnou kotvou a overíme, že PriorityScore pribudol.
func ct7RecomputeTick(t *testing.T, pool *pgxpool.Pool, repos store.Repos) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Fronta MUSÍ mať čo usporiadať — inak by tik nechal prázdny výsledok a
	// test by meral nič (polootvorená mriežka L4 sa overuje nad problémami).
	ct7SeedProblems(t, ctx, repos, 3)

	f := newFunnel(l1ChannelsFromConfig(ct7AppCfg()), newFlowInventory(ct7AppCfg()),
		nil, store.NewRepos(pool), nil, discardLogger())
	startFunnelRecompute(ctx, &sync.WaitGroup{}, f, time.Hour) // tik je okamžitý

	// Cakáme na výsledok (nie na spánok): priorita musí byť spočítaná.
	deadline := time.Now().Add(ct7BootTimeout)
	var scored *store.ProblemInstance
	for time.Now().Before(deadline) {
		rows, err := repos.Problems.ListQueueOldest(ctx, 50)
		if err != nil {
			t.Fatalf("ListQueueOldest: %v", err)
		}
		for i := range rows {
			if rows[i].PriorityScore != nil {
				got := rows[i]
				scored = &got
				break
			}
		}
		if scored != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if scored == nil {
		t.Fatal("recompute tik nespolil prioritu (L4 nevznikla)")
	}
	if scored.PriorityScore != nil && *scored.PriorityScore < 0 {
		t.Errorf("priority = %v, chcem nezápornú", *scored.PriorityScore)
	}
}

// ct7CapacityGuard — startCapacityGuard musí (a) neregistrovať gauge až po
// workerovi (inaq scrape vidí nulu, o ktorej dohľad nerozhodoval), (b) vrátiť
// lagCache pre producenta, (c) kode 0, (d) worker odpočítať na ctx.
func ct7CapacityGuard(t *testing.T, pool *pgxpool.Pool, repos store.Repos) {
	t.Helper()
	tgt := newBareTarget(t)
	cfg := ct7AppCfg()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var syncWG, pullWG, capWG sync.WaitGroup
	stage := serveStage{ctx: ctx, logger: discardLogger(), appCfg: cfg, pool: pool, tel: tgt.tel, stop: cancel}

	lag, code := startCapacityGuard(stage, cfg.Runtime(), &syncWG, &pullWG, &capWG,
		&slotBusyProvider{}, &outboxDepthProvider{})
	if code != 0 || lag == nil {
		t.Fatalf("startCapacityGuard = lag %v code %d, chcem cache a 0", lag, code)
	}
	lag.ReportLag(ctx, "ct7-source", 12*time.Second)

	ex := parseExposition(t, tgt.scrape(t))
	if _, ok := ex.familyType("gnothective_ingest_lag_seconds"); !ok {
		t.Errorf("chýba gnothective_ingest_lag_seconds (Q-101), scrape má %v", ex.familyNames())
	}
	// Hĺbka gauge musí sedieť hodnote, ktorú vidí store (spološný DepthGauge).
	depth, err := repos.Problems.CountQueue(ctx)
	if err != nil {
		t.Fatalf("CountQueue: %v", err)
	}
	if !eventuallyTrue(ct7BootTimeout, func() bool {
		return ct5GaugeValue(parseExposition(t, tgt.scrape(t)), "gnothective_queue_depth") == float64(depth)
	}) {
		t.Errorf("queue_depth gauge ≠ store hĺbka %d (dohľad rozhoduje o inej hodnote, ako exponuje)", depth)
	}

	cancel()
	if !waitGroupWithin(&capWG, ct7BootTimeout) {
		t.Error("supervisor musí odpočítať na ctx")
	}
}

// ct7LokiPullMount — pull worker musí mieriť na REÁLNY E-11 (auto-create
// zdroja), inak by ingest pre zdroj nikdy nebežal. Loki je zámerne nedostupné
// — chybová vetva je legitímny stav a worker musí odpočítať.
func ct7LokiPullMount(t *testing.T, pool *pgxpool.Pool, repos store.Repos) {
	t.Helper()
	tgt := newBareTarget(t)
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()

	cfg := ct7AppCfg()
	cfg.LokiBaseURL = closed.URL
	cfg.IngestSources = []string{"ct7-mount-source"}
	// #342: environment filter je od tejto zmeny POVINNÝ mimo local-dev —
	// bez neho by pull loop odmietol štart (fail loud), takže by tento test
	// nemeral montáž, ale validáciu.
	cfg.IngestSourceFilters = map[string]string{"ct7-mount-source": ct7EnvFilter}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	metrics, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	var wg sync.WaitGroup
	startLokiPull(funnelStage{
		ctx: ctx, appCfg: cfg, flows: newFlowInventory(cfg), pool: pool,
		metrics: metrics, tel: tgt.tel, lagCache: newIngestLagCache(),
	}, &wg, nil)

	if !eventuallyTrue(ct7BootTimeout, func() bool {
		_, err := repos.IngestSources.Get(ctx, "ct7-mount-source")
		return err == nil
	}) {
		t.Fatal("worker nezaregistroval zdroj do E-11 (watermark nemá kde žiť)")
	}
	// #342: nový riadok E-11 sa seeduje S config filtrom (prázdny seed by
	// zopakoval pôvodnú chybu — findings z každého prostredia).
	seeded, err := repos.IngestSources.Get(ctx, "ct7-mount-source")
	if err != nil {
		t.Fatalf("IngestSources.Get: %v", err)
	}
	if seeded.LokiLabelFilter != ct7EnvFilter {
		t.Errorf("seed loki_label_filter = %q, chcelo sa %q (config filter)", seeded.LokiLabelFilter, ct7EnvFilter)
	}
	cancel()
	if !waitGroupWithin(&wg, ct7BootTimeout) {
		t.Error("pull worker musí odpočítať aj pri nedostupnom Loki")
	}
}

// ct7MountDepsAndAck — fail-fast montáže: s funkčnou DB kódy 0; s uzavretým
// poolom MUSÍ mountFlowAck vrátiť 1 a zavolať stop (inaq by proces bežal bez
// obnovených mutov — presne ten klamlivý stav, čo requirement zakazuje).
func ct7MountDepsAndAck(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	tgt := newBareTarget(t)
	metrics, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	cfg := ct7AppCfg()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var syncWG, pullWG, capWG, depsWG, ackWG sync.WaitGroup
	stage := serveStage{ctx: ctx, logger: discardLogger(), appCfg: cfg, pool: pool, tel: tgt.tel, stop: cancel}

	reg, code := mountDeps(stage, &syncWG, &pullWG, &capWG, &depsWG)
	if code != 0 || reg == nil {
		t.Fatalf("mountDeps = code %d, chcem 0 s registry", code)
	}
	ack, faCode := mountFlowAck(stage, metrics, &syncWG, &pullWG, &capWG, &depsWG, &ackWG)
	if faCode != 0 || ack == nil {
		t.Fatalf("mountFlowAck = code %d, chcem 0 s flowackom", faCode)
	}

	// Zavretý pool = E-10 nečitateľné → Restore musí zlyhať fatálne.
	dead, dErr := pgxpool.NewWithConfig(ctx, pool.Config())
	if dErr != nil {
		t.Fatalf("NewWithConfig: %v", dErr)
	}
	dead.Close()

	stopCalled := false
	badStage := serveStage{
		ctx: ctx, logger: discardLogger(), appCfg: cfg, pool: dead, tel: tgt.tel,
		stop: func() { stopCalled = true },
	}
	var bSync, bPull, bCap, bDeps, bAck sync.WaitGroup
	gotAck, badCode := mountFlowAck(badStage, metrics, &bSync, &bPull, &bCap, &bDeps, &bAck)
	if badCode == 0 || gotAck != nil {
		t.Errorf("mountFlowAck s nedostupnou DB = code %d, chcem 1 a nil", badCode)
	}
	if !stopCalled {
		t.Error("fatálna montáž MUSÍ zrušiť signal ctx (inaq workeri prežijú útlak)")
	}
}

// ct7MountFunnel — funnel+investigate montáž: investigate je defaultne
// FLAG-GATED (VYPNUTÝ) a nesmie pridať gorutinu naprázdno; funnel a tick
// worker pridávať MUSIA. Presne to rozhoduje, či drain pred pool.Close()
// skončí včas.
func ct7MountFunnel(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	tgt := newBareTarget(t)
	metrics, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	cfg := ct7AppCfg()
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()
	cfg.LokiBaseURL = closed.URL
	cfg.IngestSources = []string{"ct7-funnel-source"}
	cfg.IngestSourceFilters = map[string]string{"ct7-funnel-source": ct7EnvFilter}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var pullWG, funnelWG, tickWG, invWG sync.WaitGroup
	ack := triage.NewFlowAck(triage.FlowAckConfig{TTLMaxHours: 24},
		triage.FlowAckDeps{Acks: flowAckStore{acks: &ct6AckRepo{}}, Logger: discardLogger()})

	mountFunnelInvestigate(funnelStage{
		ctx: ctx, appCfg: cfg, flows: newFlowInventory(cfg), flowAck: ack, pool: pool,
		metrics: metrics, tel: tgt.tel, lagCache: newIngestLagCache(),
	}, cfg.Runtime(), &slotBusyProvider{}, &pullWG, &funnelWG, &tickWG, &invWG)

	if !ct7WGBusy(&funnelWG) || !ct7WGBusy(&tickWG) || !ct7WGBusy(&pullWG) {
		t.Error("funnel/tick/pull workeri musia byť registrované")
	}
	if ct7WGBusy(&invWG) {
		t.Error("investigate je default VYPNUTÝ — nesmie pridať gorutinu naprázdno")
	}
	cancel()
	for name, wg := range map[string]*sync.WaitGroup{
		"funnel": &funnelWG, "tick": &tickWG, "pull": &pullWG, "investigate": &invWG,
	} {
		if !waitGroupWithin(wg, ct7BootTimeout) {
			t.Errorf("%s worker nekončí na ctx", name)
		}
	}
}

// ct7MountWorkers — kompletná montáž (deps → flowack → funnel/investigate →
// digest → outbox). Kód 0 a VŠETKY workery odpočítané: to je jediná
// vlastnosť, ktorá bráni pool.Close() pod aktívnym dopytom.
func ct7MountWorkers(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	tgt := newBareTarget(t)
	metrics, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	cfg := ct7AppCfg()
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()
	cfg.LokiBaseURL = closed.URL
	cfg.IngestSources = []string{"ct7-all-source"}
	cfg.IngestSourceFilters = map[string]string{"ct7-all-source": ct7EnvFilter}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var syncWG, pullWG, capWG, depsWG, ackWG, funnelWG, tickWG, invWG, digestWG, outboxWG sync.WaitGroup

	flowAck, reg, code, ok := mountWorkers(mountArgs{
		stage: serveStage{
			ctx: ctx, logger: discardLogger(), appCfg: cfg, pool: pool, tel: tgt.tel, stop: cancel,
		},
		appCfg: cfg, rt: cfg.Runtime(), flows: newFlowInventory(cfg), metrics: metrics,
		tel: tgt.tel, lagCache: newIngestLagCache(), slotBusy: &slotBusyProvider{},
		outboxDepth: &outboxDepthProvider{},
		syncWG:      &syncWG, pullWG: &pullWG, capWG: &capWG, depsWG: &depsWG,
		flowAckWG: &ackWG, funnelWG: &funnelWG, funnelTickWG: &tickWG,
		investigateWG: &invWG, digestWG: &digestWG, outboxWG: &outboxWG,
	})
	if !ok || code != 0 {
		t.Fatalf("mountWorkers = ok %v code %d, chcem true/0", ok, code)
	}
	if flowAck == nil || reg == nil {
		t.Fatal("mountWorkers musí vrátiť zmontovaný FlowAck aj deps registry")
	}

	cancel()
	wgs := map[string]*sync.WaitGroup{
		"sync": &syncWG, "pull": &pullWG, "cap": &capWG, "deps": &depsWG, "ack": &ackWG,
		"funnel": &funnelWG, "tick": &tickWG, "investigate": &invWG,
		"digest": &digestWG, "outbox": &outboxWG,
	}
	for name, wg := range wgs {
		if !waitGroupWithin(wg, ct7BootTimeout) {
			t.Errorf("%s worker nekončí na ctx (pool.Close() by zavrel pod dopytom)", name)
		}
	}
}

// ct7BootStore — DSN brána: nedostupné/neplatné prostredie MUSÍ ukončiť štart
// (exit 1) s fatálnym logom, nie ticho bez poolu. Úspešná cesta je krytá
// nepriamo — všetky ostatné podskupiny bežia nad tou istou montážou.
func ct7BootStore(t *testing.T) {
	t.Helper()
	orig, hadOrig := os.LookupEnv("GNOT_DATABASE_URL")
	t.Cleanup(func() {
		if hadOrig {
			_ = os.Setenv("GNOT_DATABASE_URL", orig)
			return
		}
		_ = os.Unsetenv("GNOT_DATABASE_URL")
	})

	_ = os.Setenv("GNOT_DATABASE_URL", "not-a-valid-dsn")
	pool, code, ok := bootStore(discardLogger())
	if ok || code != 1 || pool != nil {
		t.Errorf("neplatné DSN = pool %v code %d ok %v, chcem nil/1/false", pool, code, ok)
	}

	// Platný tvar, nedosiahnuteľný hostiteľ → pool vznikne, Ping zlyhá.
	_ = os.Setenv("GNOT_DATABASE_URL",
		"postgres://gnot:heslo@127.0.0.1:1/gnothective_unreachable?sslmode=disable&connect_timeout=1")
	pool2, code2, ok2 := bootStore(discardLogger())
	if pool2 != nil {
		pool2.Close()
	}
	if ok2 || code2 != 1 {
		t.Errorf("nedostupná DB = code %d ok %v, chcem 1/false", code2, ok2)
	}
	if _, err := bootStorePool(store.Config{DatabaseURL: "not-a-valid-dsn"}); err == nil {
		t.Error("bootStorePool musí odmietnuť neplatné DSN")
	}
}

// ct7ReadAPIServer — read seam-y + F-803 healthz nad migrovanou schémou.
// Kurzorové route MUSIA odpovedať 500 bez GNOT_CURSOR_HMAC_KEY (cursorGuard):
// 200 by znamenalo nepodpísaný kurzor, 404 by tichú absenciu routy.
func ct7ReadAPIServer(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	tgt := newBareTarget(t)
	reg, _ := stubRegistry(t, depsTestConfig(), nil)
	cfg := ct7AppCfg()
	cfg.TriageAvgInvestigationHours = 0.33

	s := serveStage{
		ctx: t.Context(), logger: discardLogger(), appCfg: cfg, pool: pool, tel: tgt.tel,
		stop: func() {},
	}
	srv, code, ok := newReadAPIServer(readServerArgs{
		s: s, cfg: serveDomainConfig(cfg, cfg.Runtime()), metricsHandler: nil,
		rt: cfg.Runtime(), flows: newFlowInventory(cfg), flowAck: nil, depsReg: reg,
	})
	if !ok || code != 0 || srv == nil {
		t.Fatalf("newReadAPIServer = srv %v code %d ok %v", srv, code, ok)
	}

	front := httptest.NewServer(srv.Handler)
	t.Cleanup(front.Close)

	for _, path := range []string{"/openapi.json"} {
		resp, err := front.Client().Get(front.URL + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s = %d, chcem 200 (openapi kontrakt musí slúžiť)", path, resp.StatusCode)
		}
	}
	for _, path := range []string{"/api/v1/problems", "/api/v1/acknowledgements"} {
		resp, err := front.Client().Get(front.URL + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s = %d, chcem 500 (bez GNOT_CURSOR_HMAC_KEY je kurzor chránený)", path, resp.StatusCode)
		}
	}

	// healthz: readiness padá LEN pri DB down (F-803) — tu je DB živá, teda
	// 503 je prípustné len kvôli neznámemu stavu závislostí (nikdy nie 500).
	resp, err := front.Client().Get(front.URL + "/healthz")
	if err != nil {
		t.Fatalf("/healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusInternalServerError {
		t.Errorf("/healthz = 500, chcem 200/503 (zdravotný agregát nesmie zlyhať vnútorne)")
	}
}

// ct7SeedProblems — aktivne problemy s kotvou (E-02) pre L3/L4 tik.
func ct7SeedProblems(t *testing.T, ctx context.Context, repos store.Repos, n int) {
	t.Helper()
	now := time.Now().UTC()
	for i := range n {
		id := store.NewID()
		if err := repos.Problems.Create(ctx, store.ProblemInstance{
			ID: id, Fingerprint: "ct7-fp-" + id.String(), FirstSeen: now, LastSeen: now,
			SeverityMedian: store.Text("high"), State: "active",
			// host kotva = clusterovateľná inštancia v percentilovej populácii
			// (B-135-2): svc/err-only by bol ghost a L4 filter by ho
			// vyradil. Unikátne hodnoty -> L3 ich nespája do kopy (singletons).
			Anchors: []byte(`[{"type":"host","value":"ct7-` + id.String() + `"}]`), LastChange: now,
		}); err != nil {
			t.Fatalf("seed problem %d: %v", i, err)
		}
	}
}

// ct7WGBusy — counter > 0 (Add prebehol synchrone a gorutina ešte beží).
func ct7WGBusy(wg *sync.WaitGroup) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return false
	case <-time.After(150 * time.Millisecond):
		return true
	}
}

// ct7AppCfg — konfigurácia montáže: dlhé periódy (žiadny fixný tick v teste),
// nedostupné externiny (chybové vetvy), investigate VYPNUTÝ (default).
func ct7AppCfg() config.Config {
	cfg := depsTestConfig()
	cfg.MaxConcurrent = 2
	cfg.IngestInterval = time.Hour
	cfg.TriageAckRevalidate = time.Hour
	cfg.AckTTLMaxHours = 24
	cfg.TriageAvgInvestigationHours = 0.33
	cfg.NotifyOutboxBatchLimit = 10
	cfg.OrbitAPIBase = "http://127.0.0.1:1/orbit"
	return cfg
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: ct7 montážne testy: povinný environment filter + overenie seedu E-11)
