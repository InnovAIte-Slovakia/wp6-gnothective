//go:build ct1

// CT-1 DELIVERABLE 8 — integračná kompozičná brána (build tag `ct1`
// REÁLNY Postgres, blokujúca CI úloha ct1-exit-check).
//
// Brána chytá to, čo fake ani untagged test nemôže: že kompozičný koreň skladá
// rovnaký graf workerov, aký skladá serve() (startCapacityGuard → mountWorkers
// → mountFunnelInvestigate), nad skutočným poolom a migrovanou schémou, a že
// tento graf sa po zrušení kontextu ODPOČÍTA — inak defer pool.Close() v serve
// zavrie bazén pod aktívnym dopytom (pull tx, queue count, db health ping).
//
// DSN brána je kópia m2/m3/m4 vzoru (pitfall note): v CI bez DSN a bez
// dockera Fatalf (brána sa nesmie tváriť zelená), lokálne bez dockera SKIP.
//
// Pomôcky bez tagu (newBareTarget, eventuallyTrue, waitGroupWithin, ct8Buf,
// ct8Trim, newIngestLagCache) pochádzajú z tohto istého balíka — tagované
// súbory sa kompilujú spolu s netagovanými, preto tu nesmie vzniknúť kolízia
// mien (nové symboly majú výhradne prefix ct1).
package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/deps"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	// ct1DSNEnv — externá DB (CI postgres service). Hodnota sa nikdy nevypisuje.
	ct1DSNEnv = "GNOT_CT1_DB_DSN"
	// ct1MigrationsDir — migračné súbory na disku (CWD je cmd/gnothective).
	ct1MigrationsDir = "../../internal/store/migrations"
	// ct1WantMigrations — zmrazený rozsah schémy (parita s m4 bránou, requirement #90).
	ct1WantMigrations = 23
	// ct1BootTimeout — strop jedného odpočtu: CI runner je pomalší a pool má
	// len 4 spojene, preto 60 s (kompromis medzi citlivosťou a flakiness).
	ct1BootTimeout = 60 * time.Second
	// ct1TickTimeout — strop dôkazu prvého ticku (závisí od latencie kontajnera).
	ct1TickTimeout = 45 * time.Second
	// ct1PullSource — jediné meno zdroja, ktoré montáž registruje do E-11.
	ct1PullSource = "ct1-wiring-source"
)

// TestCT1WiringCheck — CT-1 exit brána. Poradie viazané: migruje sa raz
// (drahé) a obe subtesty zdieľajú ten istý migrovaný zásobník s poolom.
func TestCT1WiringCheck(t *testing.T) {
	dsn := ct1DBGate(t)
	ct1EnsureMigrated(t, dsn)

	st := ct1BootStack(t, dsn)

	t.Run("kompozicia tikne a odpočita sa", st.subComposition)
	t.Run("investigate flag ON namontuje workera", st.subInvestigateOn)
}

// -------------------------------------------------------------------- brána --

// ct1DBGate — DSN zásobne (kópia m4DBGate, iná premenná aj iná CI úloha).
// Vetvy: GNOT_CT1_DB_DSN → externá DB; docker dostupný → testcontainers;
// bez dockera + CI → Fatalf; bez dockera + lokál → SKIP.
func ct1DBGate(t *testing.T) string {
	t.Helper()

	if dsn := strings.TrimSpace(os.Getenv(ct1DSNEnv)); dsn != "" {
		t.Logf("%s nastavený — externá DB, testcontainers vynechané", ct1DSNEnv)
		return dsn
	}

	reason := goldenDBSkipReason(context.Background())
	if reason == "" {
		t.Log("docker daemon dostupný — lokálna cesta: testcontainers Postgres")
		return ct1StartPostgres(t)
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("%s nie je nastavený a docker nie je dostupný — CT-1 brána sa nesmie skipnúť (PIT-2026-0076): %s. "+
			"V CI to nastavuje postgres service kontajner (job ct1-exit-check v .gitlab-ci.yml).",
			ct1DSNEnv, reason)
	}
	t.Skipf("lokálny dev bez DB aj bez Dockera — CT-1 brána nemá čo merať: %s", reason)
	return "" // Fatalf/Skipf ukončujú test (runtime.Goexit); kompilátor to nevie
}

// ct1StartPostgres — testcontainers vetva (bez WithUsername/WithPassword,
// teda žiadny kredenčný literal v repozitári).
func ct1StartPostgres(t *testing.T) string {
	t.Helper()

	image := strings.TrimSpace(os.Getenv("GNOT_TEST_POSTGRES_IMAGE"))
	if image == "" {
		image = "postgres:17.10-alpine"
	}

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	ctr, err := postgres.Run(setupCtx, image,
		postgres.WithDatabase("gnothective_ct1_test"),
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
	t.Logf("postgres %s pripravený (testcontainers)", image)
	return dsn
}

// ct1EnsureMigrated — MigrateUp plus parity troch pohľadov (disk, embed FS,
// verzia DB). Tichý drift schémy by bol kompozičnú bránu bezpredmetný.
func ct1EnsureMigrated(t *testing.T, dsn string) {
	t.Helper()

	upFiles, downFiles, cerr := ct1CountMigrationFiles()
	if cerr != nil {
		t.Fatalf("počet migračných súborov: %v", cerr)
	}
	if upFiles < ct1WantMigrations {
		t.Errorf("up.sql súborov = %d, zmrazený rozsah vyžaduje aspoň %d", upFiles, ct1WantMigrations)
	}
	if downFiles != upFiles {
		t.Errorf("down.sql súborov = %d, up.sql = %d — migrácie musia byť v pároch", downFiles, upFiles)
	}

	applied, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("store.MigrateUp: %v", err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("store.LatestMigration: %v", err)
	}
	if applied != latest {
		t.Errorf("verzia po up = %d, LatestMigration() = %d — DB nedosiahla maximum embed FS", applied, latest)
	}
	if uint(upFiles) != applied {
		t.Errorf("verzia po up = %d, up.sql súborov na disku = %d — embed FS a disk sa nezhodujú", applied, upFiles)
	}
	t.Logf("migrácie aplikované testom, schéma v%d (up.sql=%d down.sql=%d latest=%d)", applied, upFiles, downFiles, latest)
}

// ct1CountMigrationFiles — spočíta up/down SQL na disku (CWD cmd/gnothective).
func ct1CountMigrationFiles() (up, down int, err error) {
	entries, rerr := os.ReadDir(ct1MigrationsDir)
	if rerr != nil {
		return 0, 0, rerr
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		switch {
		case strings.HasSuffix(ent.Name(), ".up.sql"):
			up++
		case strings.HasSuffix(ent.Name(), ".down.sql"):
			down++
		}
	}
	return up, down, nil
}

// ------------------------------------------------------------------ zásobník --

// ct1Stack — zdieľaný zásobník subtestov. Pool registrujeme na RODIČOVI, aby
// LIFO upratovanie bežalo až po oboch subtestoch (m4 precedens).
type ct1Stack struct {
	pool  *pgxpool.Pool
	repos store.Repos
}

// ct1BootStack — pool nad DSN z brány (rovnaké ladné parametre ako startGoldenSchema).
func ct1BootStack(t *testing.T, dsn string) *ct1Stack {
	t.Helper()

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	pool, err := store.NewPool(setupCtx, store.Config{
		DatabaseURL:     dsn,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-ct1-check",
	})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)

	return &ct1Stack{pool: pool, repos: store.NewRepos(pool)}
}

// --------------------------------------------------------------- subtest 1 --

// subComposition — celá main-sekvancia (orbit sync → capacity guard → deps →
// FlowAck → funnel/loki pull/investigate → digest → outbox) na reálnom pooli.
// Dôkazy sú produktové, nie formálne:
//   - E-11 zdroj MUSÍ vzniknúť sám (auto-CREATE v LoadSource) = loki pull
//     worker namontovaný v funnelStage reálne tika; bez riadka by watermark
//     nikde nežil a poll by sa donekonečna reštartoval od nuly,
//   - deps MUSÍ odpingnúť jednotku db na STATE_OK = registry číta ten istý
//     pool, nie fiktívny (deps je jediná fatálna závislosť F-803),
//   - po cancel sa MUSÍ odpočítať všetkých 10 WaitGroupov, inak by
//     defer pool.Close() zavrel bazén pod aktívnym dopytom,
//   - pool MUSÍ byť po odpočte stále použiteľný (dôkaz, že nič nevisí).
func (s *ct1Stack) subComposition(t *testing.T) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tgt := newBareTarget(t)
	cfg := ct1AppCfg()
	rt := cfg.Runtime()
	metrics, mOK := newBusinessMetrics(ctx, tgt.tel.Logger("api"), tgt.tel)
	if !mOK {
		t.Fatal("newBusinessMetrics zlyhal — bez metrík sa montáž nesmie skladať")
	}
	stage := serveStage{
		ctx: ctx, logger: tgt.tel.Logger("api"), appCfg: cfg, pool: s.pool,
		tel: tgt.tel, stop: cancel,
	}

	var syncWG, pullWG, capWG, depsWG, flowAckWG, funnelWG, funnelTickWG, investigateWG, digestWG, outboxWG sync.WaitGroup
	startOrbitSync(ctx, &syncWG, cfg, s.pool, tgt.tel)

	lagCache, capCode := startCapacityGuard(stage, rt, &syncWG, &pullWG, &capWG,
		&slotBusyProvider{}, &outboxDepthProvider{})
	if capCode != 0 {
		t.Fatalf("startCapacityGuard = code %d, chcem 0", capCode)
	}
	if lagCache == nil {
		t.Fatal("capacity guard musí vrátiť lagCache (producent Q-101 gauge)")
	}

	flowAck, depsReg, code, ok := mountWorkers(mountArgs{
		stage: stage, appCfg: cfg, rt: rt, flows: newFlowInventory(cfg), metrics: metrics,
		tel: tgt.tel, lagCache: lagCache, slotBusy: &slotBusyProvider{},
		outboxDepth: &outboxDepthProvider{},
		syncWG:      &syncWG, pullWG: &pullWG, capWG: &capWG, depsWG: &depsWG,
		flowAckWG: &flowAckWG, funnelWG: &funnelWG, funnelTickWG: &funnelTickWG,
		investigateWG: &investigateWG, digestWG: &digestWG, outboxWG: &outboxWG,
	})
	if !ok || code != 0 {
		t.Fatalf("mountWorkers = ok %v code %d, chcem true/0", ok, code)
	}
	if flowAck == nil || depsReg == nil {
		t.Fatal("mountWorkers musí vrátiť zmontovaný FlowAck aj deps registry")
	}

	if !eventuallyTrue(ct1TickTimeout, func() bool {
		qCtx, qCancel := context.WithTimeout(ctx, 5*time.Second)
		defer qCancel()
		_, gErr := s.repos.IngestSources.Get(qCtx, ct1PullSource)
		return gErr == nil
	}) {
		t.Error("montovaný loki pull nezaregistroval E-11 zdroj — worker v kompozícii netika")
	}

	if !eventuallyTrue(ct1TickTimeout, func() bool {
		for _, st := range depsReg.Snapshot() {
			if st.Name == "db" && st.State == deps.StateOK && !st.CheckedAt.IsZero() {
				return true
			}
		}
		return false
	}) {
		t.Error("deps registry neodpingol jednotku db na STATE_OK — montáž nečíta reálny pool")
	}

	// Pred odpočtom musia byť workeri živí, inak by nasledujúci Wait bol
	// no-op a tvrdenie o graceful shutdown by bolo prázdne.
	wgs := []*sync.WaitGroup{
		&syncWG, &pullWG, &capWG, &depsWG, &flowAckWG,
		&funnelWG, &funnelTickWG, &investigateWG, &digestWG, &outboxWG,
	}
	live := 0
	for _, wg := range wgs {
		if ct7WGBusy(wg) {
			live++
		}
	}
	if live < 8 {
		t.Errorf("živých workerov = %d z 10, montáž má naskočiť takmer celá", live)
	}

	cancel()
	names := []string{"sync", "pull", "cap", "deps", "flowack", "funnel", "funnel-tick", "investigate", "digest", "outbox"}
	for i, wg := range wgs {
		if !waitGroupWithin(wg, ct1BootTimeout) {
			t.Errorf("%s worker nekončí po ctx cancel — pool.Close() by zavrel pod dopytom", names[i])
		}
	}

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer pingCancel()
	if pErr := s.pool.Ping(pingCtx); pErr != nil {
		t.Errorf("pool nie je po odpočte workerov zdravý: %v", pErr)
	}
}

// --------------------------------------------------------------- subtest 2 --

// subInvestigateOn — flag-gated montáž (GNOT_INVESTIGATE_ENABLED=true). Jediný
// rozdiel oproti subtestu 1 je zapnutý investigate worker. Inertný mód (LLM
// trojica neúplná) MUSÍ byť počuteľný WARN, nie ticho; Recover beží proti
// reálnej schéme a worker sa MUSÍ odpočítať.
func (s *ct1Stack) subInvestigateOn(t *testing.T) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logs := &ct1Buf{}
	tel := ct1Tel(t, logs)
	logger := ct1Logger(logs)
	cfg := ct1AppCfg()
	cfg.InvestigateEnabled = true
	cfg.AgentModel = "" // zámerná neúplná LLM trojica → inertný worker (D4)

	rt := cfg.Runtime()
	metrics, mOK := newBusinessMetrics(ctx, logger, tel)
	if !mOK {
		t.Fatal("newBusinessMetrics zlyhal")
	}
	stage := serveStage{
		ctx: ctx, logger: logger, appCfg: cfg, pool: s.pool, tel: tel, stop: cancel,
	}

	var syncWG, pullWG, capWG, depsWG, flowAckWG sync.WaitGroup
	flowAck, faCode := mountFlowAck(stage, metrics, &syncWG, &pullWG, &capWG, &depsWG, &flowAckWG)
	if faCode != 0 || flowAck == nil {
		t.Fatalf("mountFlowAck = %v/%d, chcem FlowAck/0 (obnova z E-10 je podmienka /flows)", flowAck, faCode)
	}

	var funnelWG, funnelTickWG, investigateWG sync.WaitGroup
	mountFunnelInvestigate(funnelStage{
		ctx: ctx, appCfg: cfg, flows: newFlowInventory(cfg), flowAck: flowAck,
		pool: s.pool, metrics: metrics, tel: tel, lagCache: newIngestLagCache(),
	}, rt, &slotBusyProvider{}, &pullWG, &funnelWG, &funnelTickWG, &investigateWG)

	if !ct7WGBusy(&investigateWG) {
		t.Error("investigate worker nenabehol ani pri GNOT_INVESTIGATE_ENABLED=true")
	}
	if !eventuallyTrue(ct1TickTimeout, func() bool {
		return strings.Contains(logs.String(), "LLM konfigurácia neúplná")
	}) {
		t.Error("inertný mód musí byť WARN počuteľný (tichý worker = klamlivá montáž)")
	}

	// Invariant behovej fázy: Recover/Q-203/L3/L4 proti reálnej schéme musia
	// bežať bez ERROR — prázdna schéma nie je dôvod na poplach a šum
	// znehodnocuje skutočné chyby. SNÍMKA MUSÍ byť PRED zrušením: funnel
	// recomputeTick nefiltruje kontextovú chybu (na rozdiel od Manager.Run a
	// Q-203), takže tick prichytený pri zrušení hlási ERROR „L3 korelácia
	// zlyhala" — známy product-noise nález (OUT_OF_SCOPE_FINDING 2026-09-14,
	// oprava mimo #92: žiadne produkčné zmeny), brána ho nesmie maskovať.
	if first := ct1FirstErr(logs.String()); first != "" {
		t.Errorf("inertná montáž na prázdnej schéme musí bežať bez ERROR, prvá: %s", first)
	}

	cancel()
	if !waitGroupWithin(&investigateWG, ct1BootTimeout) {
		t.Error("investigate worker nekončí po ctx cancel")
	}
	if !waitGroupWithin(&funnelWG, ct1BootTimeout) {
		t.Error("funnel worker nekončí po ctx cancel")
	}
	if !waitGroupWithin(&funnelTickWG, ct1BootTimeout) {
		t.Error("funnel recompute tick nekončí po ctx cancel")
	}
}

// ct1FirstErr — prvý ERROR záznam v logu (prázdny reťazec = žiadny). Úsk
// 400 znakov stačí na msg+err; stack by zaplavil výstup.
func ct1FirstErr(all string) string {
	for _, line := range strings.Split(all, "\n") {
		if i := strings.Index(line, `"level":"ERROR"`); i >= 0 {
			if len(line) > 400 {
				return line[:400]
			}
			return line
		}
	}
	return ""
}

// ------------------------------------------------------------------ pomôcky --

// ct1Buf — mutex-chránený log buffer. Workeri píšu zo svojich gorutín a test
// ich číta počas tickovania (poll) → bez zámku by -race hlásil data race a
// čítanie by videlo aj polovičný záznam.
type ct1Buf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (c *ct1Buf) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.Write(p)
}

// String — snímka celého logu (volané aj behom práce workerov).
func (c *ct1Buf) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}

// ct1Tel — telemetria bez globálnej registrácie, ktorej logger provider píše
// do w. Nevyhnutné: workeri logujú cez tel.Logger(component), NIE cez
// stage.logger — kto by čítal len stage.logger, ten by hlásil ticho aj pri
// kričiaceho workera (presne táto chyba bránu najprv prelomila).
func ct1Tel(t *testing.T, w io.Writer) *telemetry.Telemetry {
	t.Helper()
	cfg := testTelConfig()
	tel, err := telemetry.Init(t.Context(), cfg,
		telemetry.WithoutGlobalRegistration(),
		telemetry.WithLoggerProvider(telemetry.NewLoggerProvider(cfg, w)),
	)
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	return tel
}

// ct1Logger — bootový logger rovnakej etapy (ten istý writer, iný vstup).
func ct1Logger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, nil))
}

// ct1AppCfg — konfigurácia brány: krátky ingest tick (dôkaz ticku nesmie
// čakať na hodinový default), nedostupné externiny (jediná reálna závislosť je
// DB), Orbit API a Loki nedosiahnuteľné — chybové ticky musia prežiť.
func ct1AppCfg() config.Config {
	cfg := depsTestConfig()
	cfg.MaxConcurrent = 2
	cfg.IngestInterval = 50 * time.Millisecond
	cfg.IngestSources = []string{ct1PullSource}
	// #342: filter prostredia na zdroj (produkčný tvar GNOT_INGEST_SOURCES
	// `meno:filter`); bez neho sa pull loop v non-local-dev nespustí.
	cfg.IngestSourceFilters = map[string]string{ct1PullSource: `deployment_environment_name="dev"`}
	cfg.TriageAckRevalidate = time.Hour
	cfg.AckTTLMaxHours = 24
	cfg.TriageAvgInvestigationHours = 0.33
	cfg.NotifyOutboxBatchLimit = 10
	cfg.OrbitAPIBase = "http://127.0.0.1:1/orbit"
	cfg.LokiBaseURL = "http://127.0.0.1:1/loki"
	return cfg
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: ct1 app config nastavuje IngestSourceFilters, inak by pull loop v non-local-dev neštartoval)
