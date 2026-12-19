//go:build e2e

// Boot e2e smoke (requirement, exit test M1) — REÁLNY binárny proces
// nad testcontainers Postgresom, replay Lokom a zlatými dátami.
//
// Dokazuje, čo faky a in-process testy nedokážu: že kompletná montáž
// (serve z main.go) po nabehnutej migrácii reálne perzistuje zlatý vstup
// do E-02, exponuje funnel počítadlá na /metrics, plní GET /api/v1/flows
// a zomiera graciálne s nulovým ERRORom v JSON logu.
//
// Kľúčové viazanosti (research Phase 2, spec v2):
//   - binárka viaže konštantný listen ":8080" (main.go:50) → test je
//     SERIÁLOVÝ a beží len na stroku, kde je 8080 voľná (obsadený port
//     = červená, nie skip — zámer);
//   - funnel tee ide až po tx.Commit (pattern); ingest tick je
//     okamžitý, recompute L3/L4 má 5-min ticker (funnel_l4.go:152-177)
//     → bandy pribúdajú až na ticku PO ingeste, preto poll s 7-min rozpočtom;
//   - priority_band NIE JE stĺpec DB (spec 2a) → bandy sa merajú jediným
//     možným spôsobom, zo série gnothective_funnel_l4_bands_total{band=…},
//     a DB assert ide cez priority_score IS NOT NULL (migrácia 000019);
//   - negatívna kontrola (LRN-2026-0082): počítadlá aj riadky musia
//     pochádzať z reálneho priechodu dát — nemontovaný funnel dá 0/0
//     a test červená.
//
// Docker: bez neho je stav v CI FATÁLNY (pitfall note — job sa nesmie
// tváriť zelený bez vykonaného e2e); lokálny dev bez Dockera sa SKIPNE
// s dôvodom (bránou je CI job).
//
// DSN ani iné tajomstvá sa nikde nevypisujú (AGENTS.md).
package functest

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Viazané stropy periódy (žiadne čísla "z hlavy"):
//   - health 60 s: K8s probe rozpočet (§4.4)
//   - DB/flows/routed 120 s: ingest tick je okamžitý, 120 s = 4× rezerva
//     k 30-s DefaultPullInterval
//   - bandy 7 min: recompute perióda IngestInterval=5 min (config.go:171,
//     normou viazaná, neprepínateľná env premennou — spec 2c) + 2 min rezerva
//   - SIGTERM 15 s: graceful ladder + shutdownTimeout 10 s + rezerva
const (
	e2eHealthTimeout   = 60 * time.Second
	e2eDBTimeout       = 120 * time.Second
	e2eFlowsTimeout    = 120 * time.Second
	e2eRoutedTimeout   = 120 * time.Second
	e2eBandsTimeout    = 7 * time.Minute
	e2eShutdownTimeout = 15 * time.Second
	e2ePollEvery       = 2 * time.Second
)

// TestBootE2ESmoke — jeden zelený beh = M1 exit. Poradie fáz kopíruje
// plán Step 1 bod 7 (zdravie → DB → flows → počítadlá → bandy →
// negatívna kontrola → graciálne ukončenie).
func TestBootE2ESmoke(t *testing.T) {
	started := time.Now()
	defer func() {
		t.Logf("e2e celková runtime: %v", time.Since(started).Round(time.Second))
	}()

	dockerGate(t)
	ctx := t.Context()

	pool, dsn := startReplayPostgres(t)
	lines := goldenReplayLines(t)
	base := startReplay(t, lines)

	bin := buildServiceBinary(t)
	svc := startService(t, bin, dsn, base)

	awaitHealthy(t, ctx, svc)
	rows := awaitProblemRows(t, ctx, pool)
	awaitFlowsNonEmpty(t, ctx)
	counters := awaitFunnelRouted(t, ctx)
	bands := awaitScoredBands(t, ctx, pool)

	assertNegativeControl(t, rows, counters)
	assertBandEvidence(t, bands)
	assertGracefulShutdown(t, svc)

	t.Logf("golden riadkov=%d; problem_instance=%d; scored=%d; routed=%v; blacklist=%v; bands=%v",
		len(lines), rows, bands.scored, counters.routed, counters.blacklisted, bands.byBand)
}

// -- fáza a: /healthz ---------------------------------------------------------

func awaitHealthy(t *testing.T, ctx context.Context, svc *service) {
	t.Helper()
	pollUntil(t, ctx, e2eHealthTimeout, e2ePollEvery,
		"GET /healthz = 200",
		func(ctx context.Context) (bool, bool, error) {
			return attemptHealthz(ctx, svc)
		})
}

// -- fáza b: E-02 naplnená zlatým vstupom -------------------------------------

func awaitProblemRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int64 {
	t.Helper()
	return pollUntil(t, ctx, e2eDBTimeout, e2ePollEvery,
		"problem_instance > 0 (ingest+funnel nestihli naplniť E-02)",
		func(ctx context.Context) (int64, bool, error) {
			n, err := countRows(ctx, pool, `SELECT count(*) FROM problem_instance`)
			return n, n > 0, err
		})
}

// -- fáza c: GET /api/v1/flows je reálny (zdieľaný StateTracker) ---------------

func awaitFlowsNonEmpty(t *testing.T, ctx context.Context) {
	t.Helper()
	pollUntil(t, ctx, e2eFlowsTimeout, e2ePollEvery,
		"GET /api/v1/flows nevrátil neprázdny inventár",
		attemptFlowsNonEmpty)
}

// -- fáza d: funnel počítadlá na /metrics (requirement, decision record) ---------------

func awaitFunnelRouted(t *testing.T, ctx context.Context) funnelCounters {
	t.Helper()
	return pollUntil(t, ctx, e2eRoutedTimeout, e2ePollEvery,
		"gnothective_funnel_l1_routed_total > 0 na /metrics",
		attemptFunnelCounters)
}

// -- fáza e: priority_score v DB + bandy P1..P4 v počítadle --------------------

func awaitScoredBands(t *testing.T, ctx context.Context, pool *pgxpool.Pool) bandEvidence {
	t.Helper()
	return pollUntil(t, ctx, e2eBandsTimeout, e2ePollEvery,
		"aspoň 1 active row s priority_score AND súčet bandov > 0 (L4 tick)",
		func(ctx context.Context) (bandEvidence, bool, error) {
			scored, err := countRows(ctx, pool, `SELECT count(*) FROM problem_instance
				WHERE state = 'active' AND priority_score IS NOT NULL`)
			if err != nil {
				return bandEvidence{}, false, err
			}
			b, err := attemptBandScrape(ctx)
			if err != nil {
				return bandEvidence{}, false, err
			}
			b.scored = scored
			ok := scored >= 1 && b.total > 0 && b.hasStandardBand()
			return b, ok, nil
		})
}

// -- fáza f: negatívna kontrola (test musí mať zuby) ----------------------------

// assertNegativeControl: nemontovaný/mŕtvy funnel = routed 0 a DB 0 → obe
// tvrdenia červenajú naraz. Počítadlá nepochádzajú z fixtúry, merajú sa
// z /metrics procesu; DB počet z E-02 (invariant LRN-2026-0082: zuby testu
// overené lokálnym breaknutím wiringu pri checkpointe).
func assertNegativeControl(t *testing.T, rows int64, c funnelCounters) {
	t.Helper()
	if c.routed-c.blacklisted < 1 {
		t.Errorf("negatívna kontrola: routed(%v) - blacklist(%v) < 1 — funnel neprevezmal žiadny reálny event",
			c.routed, c.blacklisted)
	}
	if rows < 1 {
		t.Errorf("negatívna kontrola: E-02 prázdny — počítadlá bez perzistencie = klamlivý green")
	}
}

// assertBandEvidence: aspoň jedna séria s bandom z množiny {P1,P2,P3,P4}
// (jediný kanonický záznam bandu, spec 2a) a kladný súčet.
func assertBandEvidence(t *testing.T, b bandEvidence) {
	t.Helper()
	if !b.hasStandardBand() {
		t.Errorf("žiadny band P1..P4, scrape vrátil len %v", b.byBand)
	}
	if b.total <= 0 {
		t.Errorf("súčet gnothective_funnel_l4_bands_total = %v, očakávam > 0", b.total)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
