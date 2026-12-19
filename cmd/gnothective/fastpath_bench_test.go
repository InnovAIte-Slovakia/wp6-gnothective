// Funnel fast-path — requirement S5: known_pattern REPLAY benchmark +
// TTFA replay test.
//
// Cieľ (AC1): dokázať sekundovú TTFA (zrod known-critical kopy → Tier-1 outbox)
// na known_pattern replay benchmarke — meria sa fast-path rozhodnutie+emit,
// NIE čakanie na plný L1→L4 funnel/investigáciu (minúty). TTFA = bornAt (zrod
// pri fast-path matchi, fastPathRegistry.mark) → Tier-1 outbox insert
// (emit-at-birth, emitNotifyAtBirth → applyTierDecision → insertOutbox).
//
// Dva benchmarky (oba replay známeho known_pattern scenára):
//
//   - BenchmarkFastPathTTFA: in-memory fast-path cesta (matcher + registry mark
//   - emit-at-birth cez fake wiring) — beží VŽDY (žiadny Docker), meria čistú
//     fast-path rozhodovaciu+emit latenciu (in-process sub-milisekundovú).
//   - BenchmarkFastPathTTFA_DB: REÁLNA cesta (testcontainers Postgres: List
//     aktivovaných known_patternov + Tier-1 outbox insert + tier-state write) —
//     SKIP keď Docker nie je dostupný (goldenDBSkipReason, ten istý guard ako
//     golden replay, nie fatal; benchmark sa v bežnom `go test` nespúšťa).
//
// TTFA test (TestFastPathReplayTTFA): replay scenár → bornAt→outbox elapsed →
// assert < 1 s (AC1: sekundová; in-process je to ~µs–ms, takže hranica je na
// bežiacej ceste fér a nezávisí od zaťaženia stroja).
//
// Cooldown úcta: 1h cooldown je per-cluster (ResultSuppressedCooldown), preto
// každá iterácia/beh pracuje s UNIKÁTNYM clusterID — známá recidíva sa meria
// ako nová kopa, cooldown ju neberie do úvahy (inak by druhý emit bol suppressed
// a TTFA by sa nedala namerať).
package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// fastPathTTFAAssertLimit — AC1 hranica: sekundová TTFA. In-process fast-path
// je sub-milisekundový, takže < 1 s je na bežiacej in-memory+emit ceste fér
// (nezávisí od zaťaženia stroja; plný funnel by bol minúty, nie sekundy).
const fastPathTTFAAssertLimit = 1 * time.Second

// fastPathReplayFixture — syntetický známy problém pre replay: flow + finding s
// realistickými anchorami (host/svc/err/ip — kanonické anchor typy). Z findingu
// sa odvodí per-finding fingerprint (signature aktivovaného known_patternu);
// replayovaná nová kopa nesie členov s týmto fingerprintom → fast-path match.
type fastPathReplayFixture struct {
	signature string
	rows      []store.ProblemInstance
	group     []int
}

// newFastPathReplayFixture — zostaví replay scenár „litellm ECONNREFUSED" na
// konkrétnom node: per-finding fingerprint ako signature known_patternu a dvaja
// členovia kopy zdieľajú host+svc anchor (sharedAnchors ich prepustí). Druhý
// člen je korelovaný finding (iný fingerprint, tie isté zdieľané anchory).
func newFastPathReplayFixture() fastPathReplayFixture {
	const (
		flow    = "loki_app_logs"
		summary = "litellm upstream timeout"
		desc    = "litellm ECONNREFUSED host node-7.example.com service inference-svc err upstream_timeout ip 10.0.7.7"
	)
	sig := triage.FingerprintFinding(flow, summary, desc)
	anchors := []byte(`[{"type":"host","value":"node-7.example.com"},{"type":"svc","value":"inference-svc"}]`)
	rows := []store.ProblemInstance{
		{ID: store.NewID(), Fingerprint: sig, Anchors: anchors},
		{ID: store.NewID(), Fingerprint: "fp-correlated-member-0001", Anchors: anchors},
	}
	return fastPathReplayFixture{signature: sig, rows: rows, group: []int{0, 1}}
}

// fastPathReplayOnce — jedna recidíva známeho problému fast-path cestou,
// synchronne: lookup (memberSignatures + loadActivePatterns) → MatchKnownPattern
// → reg.mark(bornAt) → emit-at-birth (emitNotifyAtBirth) → record TTFA.
//
// Používa výhradne produkčné funkcie (memberSignatures, loadActivePatterns,
// triage.MatchKnownPattern, fastPathRegistry.mark, emitNotifyAtBirth,
// recordFastPathTTFA) — meranie je čestné voči produkčnej ceste; async `go func`
// v fastPathLookup je len concurrency detail (neblokovanie ticku), nie súčasť
// TTFA, preto sa meria synchronná emit-at-birth cesta (ten istý kód).
//
// Vrátia nameranú TTFA (bornAt→emit) a tier rozhodnutie; (0, zero) keď nebol
// match (caller rieši ako chybu setupu).
func fastPathReplayOnce(ctx context.Context, f *funnel, wiring notifyTierWiring,
	reg *fastPathRegistry, metrics *telemetry.Metrics, fx fastPathReplayFixture,
	clusterKey string, logger invLogger) (time.Duration, notify.TierDecision) {
	sigs := memberSignatures(fx.rows, fx.group)
	patterns, err := f.loadActivePatterns(ctx)
	if err != nil {
		return 0, notify.TierDecision{}
	}
	in := triage.FastPathInput{
		CandidateSignatures: sigs,
		ClusterAnchors:      sharedAnchors(fx.rows, fx.group),
	}
	_, ok := triage.MatchKnownPattern(in, patterns)
	if !ok {
		return 0, notify.TierDecision{}
	}
	bornAt := reg.mark(clusterKey) // zrod known-critical kopy (fast-path match)
	decision := emitNotifyAtBirth(ctx, wiring, clusterKey, logger)
	recordFastPathTTFA(ctx, metrics, reg, clusterKey, decision)
	return time.Since(bornAt), decision
}

// benchTTFAHarness — meter + manual reader pre TTFA metriku (gnothective-
// fastpath_ttfa_seconds) + *telemetry.Metrics nad ním. Vrátiť reader umožňuje
// čítať exportovanú hodnotu histogramu (fastPathTTFASeconds).
func benchTTFAHarness(tb testing.TB) (*telemetry.Metrics, *sdkmetric.ManualReader) {
	tb.Helper()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t207-s5-bench")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		tb.Fatalf("telemetry.NewMetrics: %v", err)
	}
	return m, reader
}

// newBenchFastPathFunnel — montáž funnela s aktivovaným fast-pathom a seednutým
// known_patternom (fake KnownPatterns repo), bez *testing.T závislosti (pre
// benchmark). investigateTrigger = nil (vyšetrovanie replay nevyžaduje; TTFA sa
// meria na lookup+emit ceste).
func newBenchFastPathFunnel(patterns ...store.KnownPattern) *funnel {
	kp := &fakeKnownPatterns{patterns: patterns}
	tracker := triage.NewStateTracker(triage.StateTrackerConfig{
		SilenceAfter: 5 * time.Minute,
		Now:          func() time.Time { return nowFixture },
	})
	f := newFunnel(triage.DefaultL1Channels(), tracker, nil,
		store.Repos{Problems: newFakeProblems(), Clusters: newFakeClusters(), KnownPatterns: kp},
		nil, discardLogger())
	f.fastPathEnabled = true
	return f
}

// -- AC1 replay test (in-memory fast-path cesta, beží v bežnom go test) -------

// TestFastPathReplayTTFA — AC1 dôkaz: replay známeho known_pattern scenára cez
// fast-path → bornAt→Tier-1 outbox TTFA < 1 s (sekundová) a metrika
// gnothective_fastpath_ttfa_seconds je naplnená v sekundovom rozsahu (nie minúty).
func TestFastPathReplayTTFA(t *testing.T) {
	fx := newFastPathReplayFixture()
	reg := newFastPathRegistry()
	repo := newFakeTierStateRepo()
	ob := &ct10Outbox{}
	wiring := fastPathEmitWiring(repo, ob, reg, true /* flag ON */, time.Now())
	metrics, reader := benchTTFAHarness(t)
	f := newBenchFastPathFunnel(humanPattern(fx.signature, 0.97))
	logger := invLogger{log: nilLoggerSlog()}

	ttfa, decision := fastPathReplayOnce(t.Context(), f, wiring, reg, metrics, fx, "replay-1", logger)

	if decision.Tier != notify.Tier1 || decision.Result != notify.ResultEmitted {
		t.Fatalf("replay: rozhodnutie = %+v, očakávam tier1 emitted (known_pattern fast-path)", decision)
	}
	if ob.calls != 1 {
		t.Fatalf("replay: outbox InsertOutbox = %d, očakávam 1 (Tier-1 emit pri zrode)", ob.calls)
	}
	// AC1: sekundová TTFA (bornAt → Tier-1 outbox).
	if ttfa >= fastPathTTFAAssertLimit {
		t.Fatalf("TTFA = %v ≥ %v (AC1: sekundová TTFA porušená, bornAt→outbox)", ttfa, fastPathTTFAAssertLimit)
	}
	// AC1 dôkaz metrikou: naplnená v sekundovom rozsahu (0 < s < 120).
	if s := fastPathTTFASeconds(t, reader); s <= 0 || s >= 120 {
		t.Fatalf("metrika fastpath_ttfa_seconds = %v s mimo sekundového rozsahu (AC1)", s)
	}
	t.Logf("AC1 replay: bornAt→outbox TTFA = %v (< %v), metrika = %v s",
		ttfa, fastPathTTFAAssertLimit, fastPathTTFASeconds(t, reader))
}

// -- BenchmarkFastPathTTFA: in-memory fast-path cesta (beží vždy) -------------

// BenchmarkFastPathTTFA — replay známeho known_pattern scenára in-memory fast-path
// cestou, b.N iterácií. Každá iterácia = nová kopa (unikátne clusterID → 1h
// cooldown sa neaplikuje, per-cluster). Meria bornAt→emit TTFA (b.RecordMetric
// ttfa_seconds) aj ns/op emite. TTFA je in-process sub-milisekundová — to JE
// „sekundová TTFA" z AC1 (kontrast k minútovej plnej funnel/investigácii, ktorá
// sa v benchi zámerne NEspúšťa).
func BenchmarkFastPathTTFA(b *testing.B) {
	fx := newFastPathReplayFixture()
	reg := newFastPathRegistry()
	repo := newFakeTierStateRepo()
	ob := &ct10Outbox{}
	wiring := fastPathEmitWiring(repo, ob, reg, true, time.Now())
	metrics, _ := benchTTFAHarness(b)
	f := newBenchFastPathFunnel(humanPattern(fx.signature, 0.97))
	logger := invLogger{log: nilLoggerSlog()}

	// validácia setupu (match + Tier-1 emit) mimo merania
	warmTTFA, decision := fastPathReplayOnce(context.Background(), f, wiring, reg, metrics, fx, "bench-warmup", logger)
	if decision.Tier != notify.Tier1 || decision.Result != notify.ResultEmitted {
		b.Fatalf("benchmark setup: replay nedal tier1 emitted: %+v (ttfa %v)", decision, warmTTFA)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		clusterKey := fmt.Sprintf("bench-cluster-%d", i) // unikátne → žiadny cooldown
		iterTTFA, _ := fastPathReplayOnce(context.Background(), f, wiring, reg, metrics, fx, clusterKey, logger)
		b.ReportMetric(iterTTFA.Seconds(), "seconds")
	}
}

// -- BenchmarkFastPathTTFA_DB: reálna cesta (testcontainers Postgres) ---------

// benchStartSchema — testcontainers Postgres + migrovaná schéma + pool pre DB
// benchmark (testing.TB = funguje pre *testing.B aj *testing.T). DSN sa nikdy
// nevypisuje (AGENTS.md). Vzor startGoldenSchema (funnel_golden_db_test.go).
func benchStartSchema(tb testing.TB) *pgxpool.Pool {
	tb.Helper()
	image := strings.TrimSpace(os.Getenv("GNOT_TEST_POSTGRES_IMAGE"))
	if image == "" {
		image = "postgres:17.10-alpine"
	}
	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()
	ctr, err := postgres.Run(setupCtx, image,
		postgres.WithDatabase("gnothective_funnel_test"),
		postgres.BasicWaitStrategies())
	if ctr != nil {
		tb.Cleanup(func() {
			termCtx, termCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer termCancel()
			_ = ctr.Terminate(termCtx)
		})
	}
	if err != nil {
		tb.Fatalf("postgres container (obraz %s): %v", image, err)
	}
	dsn, err := ctr.ConnectionString(setupCtx, "sslmode=disable", "timezone=UTC")
	if err != nil {
		tb.Fatalf("connection string: %v", err)
	}
	version, err := store.MigrateUp(dsn)
	if err != nil {
		tb.Fatalf("migrate up: %v", err)
	}
	pool, err := store.NewPool(setupCtx, store.Config{
		DatabaseURL:     dsn,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-fastpath-bench",
	})
	if err != nil {
		tb.Fatalf("pool: %v", err)
	}
	tb.Cleanup(pool.Close)
	tb.Logf("postgres %s pripravený, schéma v%d", image, version)
	return pool
}

// benchFastPathDBWiring — reálny notifyTierWiring nad testcontainers DB: tier-
// state + outbox write sú reálne (Tier-1 outbox insert = TTFA koncový bod),
// knownPattern číta ten istý fastPath registrátor ako produkcia, median = high
// (baseline eskalácie; rozhodnutie je Tier-1 cez fast-path vetvu tak či tak).
func benchFastPathDBWiring(repos store.Repos, reg *fastPathRegistry) notifyTierWiring {
	return notifyTierWiring{
		state:        tierStateAdapter{repo: repos.TierState},
		median:       func(context.Context, string) (string, error) { return "high", nil },
		knownPattern: func(_ context.Context, clusterID string) bool { return reg.isKnown(clusterID) },
		fastPath:     true,
		outbox:       outboxInsertAdapter{repo: repos.Outbox},
		now:          time.Now,
	}
}

// BenchmarkFastPathTTFA_DB — replay známeho known_pattern scenára REÁLNOU cestou:
// aktivovaný human_confirmed known_pattern v testcontainers Postgres → List
// aktivovaných vzorov (loadActivePatterns, reálny DB read) → match → bornAt →
// Tier-1 outbox insert + tier-state write (reálny emit-at-birth). Meria bornAt→
// outbox TTFA. SKIP keď Docker/Postgres nedostupný (benchmark sa v bežnom go test
// nespúšťa; guard je skip, nie fatal — vzor goldenDBSkipReason).
func BenchmarkFastPathTTFA_DB(b *testing.B) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		b.Skipf("Docker/Postgres nedostupný — reálna DB cesta vyžaduje schému: %s", reason)
	}
	ctx := context.Background()
	pool := benchStartSchema(b)
	repos := store.NewRepos(pool)

	// seed známeho known_patternu (human_confirmed, confidence 0.97, signature =
	// fingerprint findingu z fixtúry) priamo do migrovanej schémy.
	fx := newFastPathReplayFixture()
	p := store.KnownPattern{
		ID:               store.NewID(),
		PatternSignature: fx.signature,
		Category:         "generic",
		Source:           triage.SourceHumanConfirmed,
		Confidence:       pgtype.Float8{Float64: 0.97, Valid: true},
		Activated:        true,
		ConfirmedBy:      store.Text("ops"),
	}
	if err := repos.KnownPatterns.Create(ctx, p); err != nil {
		b.Fatalf("seed known_pattern do DB: %v", err)
	}

	reg := newFastPathRegistry()
	wiring := benchFastPathDBWiring(repos, reg)
	metrics, _ := benchTTFAHarness(b)
	f := newFunnel(triage.DefaultL1Channels(), triage.NewStateTracker(triage.StateTrackerConfig{}),
		nil, repos, metrics, discardLogger())
	f.fastPathEnabled = true
	logger := invLogger{log: nilLoggerSlog()}

	// validácia jednej recidívy mimo merania (reálny DB lookup + emit)
	warmTTFA, decision := fastPathReplayOnce(ctx, f, wiring, reg, metrics, fx, "db-warmup", logger)
	if decision.Tier != notify.Tier1 || decision.Result != notify.ResultEmitted {
		b.Fatalf("DB setup: replay nedal tier1 emitted: %+v (ttfa %v)", decision, warmTTFA)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clusterKey := fmt.Sprintf("db-cluster-%d", i) // unikátne → žiadny cooldown
		iterTTFA, _ := fastPathReplayOnce(ctx, f, wiring, reg, metrics, fx, clusterKey, logger)
		b.ReportMetric(iterTTFA.Seconds(), "seconds")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
