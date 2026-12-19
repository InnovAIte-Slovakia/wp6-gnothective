//go:build m2exit

// M2 exit brána (requirement-verify): jeden test, štyri sub-gáty
// v poradia openapi → migrations → smoke → p95. CI job `m2-exit-check`
// (stage test, blocking) volá LEN tento súbor cez build tag `m2exit` —
// rovnaká kultúra ako `-tags e2e` (functest) a `-tags openapi`
// (ci/openapi-validate), takže defaultné `go test ./...` ostáva nedotknuté
// a brána sa nedá obskocovať zabudnutým tagom (D2).
//
// PORADIE SUBTESTOV NIE JE náhodné (D2): migrácie bežia PRED seedom, takže
// down→up cyklus nikdy nezničí natiahnuté dáta; smoke natiahne fixtúru
// JEDEN raz (seedReadAPIFixture, D5) a p95 sub-gate JEDNAK meria na tom
// istom zásobníku — žiadne opätovné seedovanie (D8). Údržba zdrojov
// (pool + httptest server) je preto registrovaná na RODIČOVSKOM teste,
// inak by cleanup subtestu smoke zatvoril server, z ktorého p95 meria.
//
// ZÁBER A openapi (D7): GET /openapi.json od MONTÁŽNEHO servera (nie z
// konštanty) → kin-openapi roundtrip (tá istá knižnica a verzia ako
// ci/openapi-validate/validate.go, FCT-2026-0055) + 12 M2 GET ops nesie
// x-status: implemented. NIE je duplikát binárkovej sondy
// ci/openapi-validate — tá ostáva plným roundtripom na spustenej binárke,
// tu ide o štruktúrnu kontrolu in-process.
//
// ZÁBER B migrations (sub-gáta B): 21 up-párov na PSQL, verzia ==
// LatestMigration(), páry spočítané (podlievajúci rozsah = ZLYHANIE, nie
// „pass s menej"), down→0, re-up→znova 21. Migrácie aplikuje TEST (nie
// externý správca DB) — politika e2e-smoke/openapi-validate.
//
// ZÁBER C smoke (D8): pre každú z 12 GET operácií (a) výzva BEZ query
// parametrov = default cesta (pitfall note) → 200 + nefalšovanej ETag
// (b) stránkované operácie (6) kľúčový roundtrip next_cursor→ďalšia strana,
// (c) detailné operácie (6) bogus-but-wellformed id → 404 +
// application/problem+json + parseovateľné telo (RFC 9457). /stats NEMÁ
// pagináciu — tam asertujeme platnú defaultu days (14 dlaždíc).
// Auth: žiadny Authorization hlavičky nikde — presne to, čo robí perf test
// (RBAC vynucovanie prináša až requirement, §2.7.2).
//
// ZÁBER D p95 (D6): meriace pomôcky už SU na úrovni balíka
// (perfProbes/warmupPerf/measurePerf, readapi_perf_test.go:539-614), takže
// D6 nevyžaduje žiadny refactor perf testu — voláme ich priamo a práve preto
// je rozba (4/4, threshold, t.Errorf sémantika, formát riadkov) IDENTICKÁ s
// TestReadAPIP95FixturePerf. Nič sa tu nepredefinitionuje.
//
// DB (D1/D4): GNOT_M2_DB_DSN nastavený → externá DB (CI job = postgres
// service kontajner, k8s runner NEMÁ docker — trace 1814). Nenastavený + CI
// → FATÁLNE, nikdy skip (pitfall note: skip by dovolil zelenú bez brány).
// Nenastavený + lokálny dev + docker → testcontainers (rovnaký obraz ako
// startGoldenSchema). Nenastavený + bez dockera → SKIP s dôvodom (lokál).
//
// Kurzorový HMAC kľúč: perfConfig() (readapi_perf_test.go:235) — ten istý
// injekčný bod ako perf test; testovací literal s nízkou entropiou, nikam
// netečie, nie je to kredenciál. Bez neho by kurzorové routy odpovedali 500
// (api.cursorGuard, decision record) a brána by merala fikciu.
//
// DSN sa nikde nevypisuje (AGENTS.md); do logu idí len label (obraz/verzia
// schémy) a merané čísla.
package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	// m2DSNEnv — DSN externej DB. Meno je v línii s precedenciou
	// GNOT_E2E_DB_DSN (e2e-smoke) a GNOT_OPENAPI_DB_DSN (openapi-validate).
	m2DSNEnv = "GNOT_M2_DB_DSN"

	// m2MigrationsDir — migrácie na disku (CWD je cmd/gnothective, teda o
	// dve úrovne nad koreňom; rovnaká úroveň ako goldenEnvTestdataDir).
	// Počítajú sa po DISKU, nie z embed FS — brána tak porovná dva pohľady
	// (disk verzus store.LatestMigration(), ktoré sa musia zhodovať).
	m2MigrationsDir = "../../internal/store/migrations"

	// m2WantMigrations — zmrazený počítateľný rozsah requirement (000001..000021).
	// Pod ním = ZLYHANIE (frozen spec: „fewer than 21 applied" nie je pass);
	// nad ním drží iný asert (verzia == počet up súborov), takže pridanie
	// migrácie si vyžiada zmenu konzistentnú, nie tichý drift.
	m2WantMigrations = 21

	// m2DefaultStatsDays — default okna /stats (readhandlers.go:59
	// statsWindowDefaultDays); brána ho overuje na mieste, kde ho kontrakt
	// deklaruje — default bez parametra (pitfall note).
	m2DefaultStatsDays = 14

	// m2BogusID — kanonické lowercase UUID (readhandlers.go:82
	// isCanonicalUUIDText to vyžaduje; inak by bolo 400 a brána by
	// netestovala 404 vetvu). Nemôže kolidovať s UUIDv7 riadkami fixtúry.
	m2BogusID = "00000000-0000-4000-8000-000000000000"

	// m2BogusFlow — wellformed meno flowu, ktoré inventár ani ack stroj
	// nepozná (flows.go:509 — 404 práve pre tento prípad).
	m2BogusFlow = "m2-exit-nonexistent-flow"

	// m2CursorLimit — limit=1 vynúti ďalšiu stranu všade, kde je záznamov 2+.
	m2CursorLimit = "?limit=1"
)

// m2ReadGetPaths — 12 M2 GET read operácií (vrstva 1, §2.7.1).
// Množina je TO ISTÁ ako ocReadGetPaths (internal/api/openapi_readcontract_test.go:36,
// TestOpenAPIReadContractETagAndNotModifiedOnAllTwelveGetOps); tu je
// zdvojená zámerne — testovací súbor v internal/api nie je z balíka main
// dosažiteľný a brána si musí strážiť vlastný rozsah (sama si ho nad
// servovaným dokumentom overí).
var m2ReadGetPaths = []string{
	"/api/v1/anomalies",
	"/api/v1/anomalies/{id}",
	"/api/v1/problems",
	"/api/v1/problems/{id}",
	"/api/v1/problems/{id}/occurrences",
	"/api/v1/investigations",
	"/api/v1/investigations/{id}",
	"/api/v1/investigations/{id}/report",
	"/api/v1/flows",
	"/api/v1/flows/{name}",
	"/api/v1/acknowledgements",
	"/api/v1/stats",
}

// m2NonReadImplementedGets — implemented GET operácie pod /api/v1, ktoré
// NIE sú súčasťou M2 read vrstvy 1 (requirement infra). Množina je explicitná
// aby pribudnutie ďalšej implemented read routy nezostalo pre bránu neviditeľné.
var m2NonReadImplementedGets = map[string]bool{
	"/api/v1/meta":              true,
	"/api/v1/config/mute-rules": true, // requirement — config vrstva 2 GET (reader registrovaný v runtime).
	// requirement: SSE živý prúd investigácie — implemented GET, nie súčasť M2 read
	// vrstvy 1 (push, nie snapshot s ETag). Otvorený v runtime (readAPIOptions
	// ho montuje, server.go:231) aj v kontrakte (openapi.go:455 x-status
	// implemented), preto v reverse-množine: sub-gáta A ho inak označí za
	// „implemented mimo známy zoznam" a brána by padla.
	"/api/v1/investigations/{id}/stream": true,
	// requirement: audit log mutácií — implemented admin GET (openapi.go x-status
	// implemented, route registrovaná po nasadení audit seamu, server.go). Bez
	// tejto položky by sub-gáta A reverse-kontrola označila cestu za
	// „implemented mimo známy zoznam" a brána by padla (U6 gotcha).
	"/api/v1/admin/audit": true,
	// requirement: editor config GET (openapi.go getTriageConfig/getModelsConfig/
	// getNotificationsConfig x-status implemented) + admin usage GET
	// (getAdminUsage) + admin runtime GET (getRuntimeConfig). Implementované
	// GETy pod /api/v1, nie súčasť M2 read vrstvy 1; bez týchto položiek by
	// sub-gáta A reverse-kontrola označila cestu za „implemented mimo známy
	// zoznam" a brána by padla. PUT/mutácie reverse-gáta nekontroluje (len GET).
	"/api/v1/config/triage":        true,
	"/api/v1/config/models":        true,
	"/api/v1/config/notifications": true,
	"/api/v1/admin/runtime":        true,
	"/api/v1/admin/usage":          true,
	// requirement: DLQ prehľad — implemented admin GET (openapi.go
	// getAdminDeadLetters x-status implemented, route registrovaná v runtime,
	// server.go:525). Bez tejto položky by sub-gáta A reverse-kontrola
	// označila cestu za „implemented mimo známy zoznam" a brána by padla.
	"/api/v1/admin/dead-letters": true,
	// requirement (review finding S4): fronta revízie — implemented view GET
	// (openapi.go listReviewQueue x-status implemented, route registrovaná v
	// runtime po nasadení ReviewQueueControl seamu, server.go). Zámerne
	// vrstva 1 read op, ale mimo 12-člennej M2 množiny (tá je zamrznutá
	// kontraktom M2), preto reverse-množina: bez tejto položky by sub-gáta A
	// označila cestu za „implemented mimo známy zoznam" a brána by padla.
	"/api/v1/review-queue": true,
	// requirement (review finding S4): quality arbitráž — implemented view GET
	// (openapi.go getQualityArbitration x-status implemented, route
	// registrovaná v runtime po nasadení QualityArbitration seamu,
	// server.go). Read op vrstvy kvality mimo 12-člennej M2 množiny (tá je
	// zamrznutá kontraktom M2), preto reverse-množina: bez tejto položky by
	// sub-gáta A označila cestu za „implemented mimo známy zoznam" a brána
	// by padla (U6 gotcha).
	"/api/v1/quality/arbitration": true,
}

// TestM2ExitCheck — M2 exit brána. ŠTYRI subtesty, poradie viazané (D2).
func TestM2ExitCheck(t *testing.T) {
	dsn := m2DBGate(t)
	m2EnsureMigrated(t, dsn)

	env := &m2Env{root: t, dsn: dsn}

	t.Run("openapi", env.subOpenAPI)
	t.Run("migrations", env.subMigrations)
	t.Run("smoke", env.subSmoke)
	t.Run("p95", env.subP95)
}

// -------------------------------------------------------------------- brána --

// m2DBGate — DSN zásobne (D4). Vetvy:
//   - GNOT_M2_DB_DSN → externá DB (CI; e2e-smoke/openapi-validate precedencia),
//   - docker dostupný → testcontainers (lokálny dev),
//   - bez dockera + CI → t.Fatalf (pitfall note — brána sa nesmie tváriť zelená)
//   - bez dockera + lokál → t.Skipf s dôvodom.
//
// Docker sonda sa NEPREVÁDZA nová: volá goldenDBSkipReason
// (funnel_golden_db_test.go:233, balík main — docker CLI + 'docker version',
// 20 s strop), teda ten istý probe ako perf/golden testy. Hodnota DSN sa
// nevypisuje.
func m2DBGate(t *testing.T) string {
	t.Helper()

	if dsn := strings.TrimSpace(os.Getenv(m2DSNEnv)); dsn != "" {
		t.Logf("%s nastavený — externá DB, testcontainers vynechané", m2DSNEnv)
		return dsn
	}

	reason := goldenDBSkipReason(context.Background())
	if reason == "" {
		t.Log("docker daemon dostupný — lokálna cesta: testcontainers Postgres")
		return m2StartPostgres(t)
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("%s nie je nastavený a docker nie je dostupný — M2 exit brána sa nesmie skipnúť (PIT-2026-0076): %s. "+
			"V CI to nastavuje postgres service kontajner (job m2-exit-check v .gitlab-ci.yml).",
			m2DSNEnv, reason)
	}
	t.Skipf("lokálny dev bez DB aj bez Dockera — M2 exit brána nemá čo merať: %s", reason)
	return "" // Fatalf/Skipf ukončujú test (runtime.Goexit); kompilátor to nevie
}

// m2StartPostgres — testcontainers vetva. Kópiu cesty tvorí startGoldenSchema
// (funnel_golden_db_test.go:249) s dvoma rozdielmi: vracia DSN (sub-gát B
// potrebuje DSN, MigrateUp/MigrateDown sú DSN-API) a pool neotvára (ten
// patrí až k montáži, ktorá nastane po migráčnom cykle). Bez
// WithUsername/WithPassword → žiadny kredenčný literal v repozitári.
func m2StartPostgres(t *testing.T) string {
	t.Helper()

	image := strings.TrimSpace(os.Getenv("GNOT_TEST_POSTGRES_IMAGE"))
	if image == "" {
		image = "postgres:17.10-alpine"
	}

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	ctr, err := postgres.Run(setupCtx, image,
		postgres.WithDatabase("gnothective_m2exit_test"),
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

// m2EnsureMigrated — montáž binárky potrebuje migrovanú schému (newFlowAck
// obnovuje ack stav z E-10 ako SYNCHRÓNNY krok a na chýbajúcej tabuli padne;
// zistenie to isté ako u ci/openapi-validate migrateSchema). Migrácie
// aplikuje TEST, nikdy externý správca DB. Sub-gát B potom robí celý
// down→up cyklus (idempotentne, bez dátovej ujmy — sejeme až potom).
func m2EnsureMigrated(t *testing.T, dsn string) {
	t.Helper()

	version, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("store.MigrateUp: %v", err)
	}
	t.Logf("migrácie aplikované testom, schéma v%d", version)
}

// ------------------------------------------------------------------ zásobník --

// m2Stack — zostavený reálny HTTP zásobník (montáž = main.serve / perf test).
type m2Stack struct {
	pool  *pgxpool.Pool
	repos store.Repos
	base  string
	cli   *http.Client
}

// m2Env — zdieľaný stav brány. root slúži na registráciu údržby zdrojov:
// pool a httptest server musím prežiť subtest smoke, lebo p95 z neho meria.
type m2Env struct {
	root  *testing.T
	dsn   string
	pools []*pgxpool.Pool

	smoke  m2Stack
	fx     perfFixture
	seeded bool
}

// m2Assemble — zostaví zásobník poradím, ktoré kopíruje main.serve a perf
// test: pool → (fixtúra) → telemetry → FlowAck (AŽ po perzistencii acks) →
// read adaptéry → HTTP server → httptest.
//
// seed=false (ZÁBER A): inventár je prázdny, DB osadená len na newFlowAck
// Restore — /openapi.json je vrstva 0 bez dát (presne to jej kontrakt hovorí).
// seed=true (ZÁBER C/D): seedReadAPIFixture vráti KŔMENÝ tracker a sondové
// ID; server musí čítať TEN ISTÝ tracker, inak by /flows vracal prázdnu
// množinu (a tváril by sa, že inventár nefunguje).
func (e *m2Env) m2Assemble(t *testing.T, seed bool) (m2Stack, perfFixture) {
	t.Helper()

	var st m2Stack
	var fx perfFixture

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	pool, err := store.NewPool(setupCtx, store.Config{
		DatabaseURL:     e.dsn,
		MaxConns:        4, // hodnota golden harnessu — konzervatívnejšie ako produkcia
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-m2exit-tests",
	})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	e.root.Cleanup(pool.Close) // LIFO na rodičovi — pool nesmie žiť kratšie ako meranie
	e.pools = append(e.pools, pool)

	st.pool = pool
	st.repos = store.NewRepos(pool)

	appCfg := perfConfig() // cursor HMAC key = testovací literal (tá istá injekcia)
	tracker := newFlowInventory(appCfg)

	if seed {
		seedT0 := time.Now()
		tracker, fx = seedReadAPIFixture(t.Context(), t, st.repos)
		t.Logf("fixtúra natiahnutá za %s (E-01 %d, E-02 ~%d, E-04 %d, E-07 %d, E-10 %d) — seed BEŽAL PRÁVE RAZ",
			time.Since(seedT0).Round(time.Millisecond),
			perfWindowDays*perfAnomPerDay+perfCondHist+perfCondDense,
			perfFPVariants, perfInvTotal, perfInvReported, perfAcksActive+perfAcksExpired)
	}

	transport, err := newMetricTransport()
	if err != nil {
		t.Fatalf("newMetricTransport: %v", err)
	}
	tel, err := telemetry.Init(t.Context(), testTelConfig(),
		telemetry.WithMetricReader(transport.reader),
		telemetry.WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	e.root.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	metrics, err := telemetry.NewMetrics(tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	flowAck, err := newFlowAck(t.Context(), appCfg, pool, metrics, discardLogger())
	if err != nil {
		t.Fatalf("newFlowAck (Restore z E-10): %v", err)
	}

	readOpts, err := readAPIOptions(st.repos, appCfg.Runtime(), appCfg.TriageAvgInvestigationHours)
	if err != nil {
		t.Fatalf("readAPIOptions: %v", err)
	}
	srv := newHTTPServer(tel,
		domain.Config{Version: domain.ServiceVersion, IngestInterval: appCfg.IngestInterval,
			MaxConcurrent: appCfg.MaxConcurrent},
		transport.handler, tracker, flowAck, flowAck,
		append(serverExtras(appCfg, discardLogger(), true, st.repos.Idempotency, st.repos.Audit), readOpts...)...)

	// Reálny handler chain, len bez kernel listenera (zdokumentované v
	// readapi_perf_test.go hlavičke — počúvanie socketu by k p95 prirátalo
	// len loopback round-trip, nie meranú logiku).
	tsrv := httptest.NewUnstartedServer(srv.Handler)
	tsrv.Start()
	e.root.Cleanup(tsrv.Close) // rodicovský cleanup — server žije aj do p95 subtestu

	st.base = tsrv.URL
	st.cli = tsrv.Client()
	return st, fx
}

// ------------------------------------------------------------- ZÁBER A -------

// subOpenAPI — servovaný /openapi.json: kin-openapi roundtrip + 12 M2 GET ops
// s x-status: implemented (D7). Validátorské idiómy sú PREBRATÉ z
// ci/openapi-validate/validate.go (LoadFromData + Validate +
// EnableMultiError); táto vetva je build-tagnutá `openapi` a funkcie sú
// neexportnuté, preto sa tu opakujú 4 riadky — nie nová závislosť
// (kin-openapi je pinned v go.mod, FCT-2026-0055).
func (e *m2Env) subOpenAPI(t *testing.T) {
	st, _ := e.m2Assemble(t, false)

	code, hdr, body := m2GET(t, st.cli, st.base, "/openapi.json", "")
	if code != http.StatusOK {
		t.Fatalf("GET /openapi.json = %d (telo: %.200s), očakávame 200", code, body)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type /openapi.json = %q, očakávame application/json", ct)
	}

	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(body)
	if err != nil {
		t.Fatalf("kin-openapi LoadFromData: %v", err)
	}
	if err := doc.Validate(t.Context(), openapi3.EnableMultiError()); err != nil {
		t.Fatalf("validácia servovaného OpenAPI dokumentu zlyhala: %v", err)
	}
	if doc.Paths == nil {
		t.Fatal("validovaný dokument nemá paths — 12 M2 ops nemá kde byť")
	}
	paths := doc.Paths.Map()

	// (a) všetkých 12 M2 GET ops existuje ako GET a je implemented
	for _, path := range m2ReadGetPaths {
		item, ok := paths[path]
		if !ok {
			t.Errorf("cesta %q nie je v servovanom dokumente", path)
			continue
		}
		if item.Get == nil {
			t.Errorf("%s: chýba operácia GET", path)
			continue
		}
		status, _ := item.Get.Extensions["x-status"].(string)
		if status != "implemented" {
			t.Errorf("%s: x-status = %q, očakávame \"implemented\" (M2 exit znamená registrované v runtime)",
				path, status)
		}
	}

	// (b) spätná kontrola množiny: každá implemented GET pod /api/v1 je buď
	//     jedna z 12 read ops (m2ReadGetPaths), alebo explicitne známa ne-read
	//     infra operácia z m2NonReadImplementedGets (api/v1/meta a requirement SSE
	//     stream — implementovaný, x-status implemented, single-use ticket
	//     viazaný subject+investigation). Operácie so x-status „planned" (ešte
	//     nezaregistrované routou) spätná kontrola nevyčísluje — M2 overuje len
	//     runtime registrované implemented GETy.
	var unexpected []string
	implementedCount := 0
	for path, item := range paths {
		if item == nil || item.Get == nil || !strings.HasPrefix(path, "/api/v1/") {
			continue
		}
		status, _ := item.Get.Extensions["x-status"].(string)
		if status != "implemented" {
			continue
		}
		if m2IsReadGetPath(path) || m2NonReadImplementedGets[path] {
			implementedCount++
			continue
		}
		unexpected = append(unexpected, path)
	}
	if unexpected != nil {
		t.Errorf("implemented GET operácia mimo 12 M2 read ops + známy infra zoznam: %v "+
			"(brána musí poznať každú read routu vrstvy 1)", unexpected)
	}
	if implementedCount != len(m2ReadGetPaths)+len(m2NonReadImplementedGets) {
		t.Errorf("implemented GET pod /api/v1 = %d, očakávame %d (12 read + %d infra)",
			implementedCount, len(m2ReadGetPaths)+len(m2NonReadImplementedGets),
			len(m2NonReadImplementedGets))
	}

	// Dôkaz pre job log (evidence): počet ciest dokumentu + M2 operácie.
	t.Logf("ZÁBER A openapi: dokument má %d ciest, %d M2 GET ops implemented (z toho %d opäť overených z tabuľky), kin-openapi roundtrip bez chyby",
		len(paths), len(m2ReadGetPaths), len(m2ReadGetPaths))
}

func m2IsReadGetPath(path string) bool {
	for _, p := range m2ReadGetPaths {
		if p == path {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------- ZÁBER B -------

// subMigrations — 21 up-párov, verzia == LatestMigration(), down→0, re-up→21.
// Migrácie aplikuje test (m2EnsureMigrated); MigrateDown/MigrateUp sú
// idempotentné (migrate.go:102-134 — ErrNoChange/ErrNilVersion → nil,
// verzia 0 = žiadne aplikované migrácie).
func (e *m2Env) subMigrations(t *testing.T) {
	upFiles, downFiles, err := m2CountMigrationFiles()
	if err != nil {
		t.Fatalf("počet migračných súborov: %v", err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("store.LatestMigration: %v", err)
	}

	// Počítateľný rozsah: POD 21 = zlyhanie (nie „pass s menej"). Nad 21
	// drží nižšie aserty (verzia == počet súborov), takže pridanie migrácie
	// si vyžiada konzistentnú zmenu, nie tichý drift.
	if upFiles < m2WantMigrations {
		t.Errorf("up.sql súborov = %d, zmrazený rozsah T-602 vyžaduje aspoň %d (000001..000021)",
			upFiles, m2WantMigrations)
	}
	// Pár must exist: bez down_by by MigrateDown nevratil nulu (nedokoncit
	// par je defekt, nie detail).
	if downFiles != upFiles {
		t.Errorf("down.sql súborov = %d, up.sql = %d — migrácie musia byť v pároch (idempotencia down→up to vyžaduje)",
			downFiles, upFiles)
	}

	applied, err := store.MigrateUp(e.dsn)
	if err != nil {
		t.Fatalf("store.MigrateUp: %v", err)
	}
	if applied != latest {
		t.Errorf("verzia po up = %d, LatestMigration() = %d — DB nedosiahla maximum embed FS",
			applied, latest)
	}
	if uint(upFiles) != applied {
		t.Errorf("verzia po up = %d, up.sql súborov na disku = %d — embed FS a disk sa nezhodujú",
			applied, upFiles)
	}

	// Kompletný revert na nulu (vrátane E-01..E-14 tabúľ) a späť.
	reverted, err := store.MigrateDown(e.dsn)
	if err != nil {
		t.Fatalf("store.MigrateDown: %v", err)
	}
	if reverted != 0 {
		t.Errorf("verzia po down = %d, očakávame 0 (Migrator.Version → 0 pri ErrNilVersion, migrate.go:127)",
			reverted)
	}

	reUp, err := store.MigrateUp(e.dsn)
	if err != nil {
		t.Fatalf("store.MigrateUp po reverte: %v", err)
	}
	if reUp != applied {
		t.Errorf("verzia po re-up = %d, očakávame %d (down→up idempotencia)", reUp, applied)
	}

	// Staré spojenia mohli niesť prepared statements nad zrušenými reláciami
	// (DDL cyklus beží aj po montáži ZÁBERU A). Reset = nové spojenia bez
	// cachovaných plánov; nie nový pool (zdvojil by zdroje) a nie Close
	// (pool musí prežiť až do konca testu — LIFO cleanup na rodičovi).
	pingCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for i, p := range e.pools {
		p.Reset()
		if perr := p.Ping(pingCtx); perr != nil {
			t.Fatalf("pool #%d nie je po down→up použiteľný: %v", i, perr)
		}
	}

	t.Logf("ZÁBER B migrations: up.sql=%d down.sql=%d, up→v%d (latest=%d), down→v%d, re-up→v%d — idempotné",
		upFiles, downFiles, applied, latest, reverted, reUp)
}

// m2CountMigrationFiles — spočíta up/down SQL na disku (CWD cmd/gnothective).
// embed FS pohľad porovnáva sub-gát s store.LatestMigration().
func m2CountMigrationFiles() (up, down int, err error) {
	entries, err := os.ReadDir(m2MigrationsDir)
	if err != nil {
		return 0, 0, err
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

// ------------------------------------------------------------- ZÁBER C -------

// m2Endpoint — jedna M2 GET operácia v smoke tabuľke. real = konkrétna cesta
// bez query parametrov (default cesta, pitfall note); bogus = cesta pre
// 404 vetvu detailných operácií.
type m2Endpoint struct {
	name   string
	real   string
	bogus  string // "" = nie je detailná operácia (žiadna 404 vetva)
	cursor bool   // stránkovaná operácia → okruh kurzora
	accept string // voliteľný Accept (report: application/json — perf-test vzor)
}

// m2Endpoints — 12 riadkov odvodených z m2ReadGetPaths + sondové ID fixtúry.
// Dĺžka tabuľky je asert (počítateľný rozsah 12), nie dekorácia.
func m2Endpoints(fx perfFixture) []m2Endpoint {
	return []m2Endpoint{
		{name: "anomalies/list", real: "/api/v1/anomalies", cursor: true},
		{name: "anomalies/detail", real: "/api/v1/anomalies/" + fx.anomalyID,
			bogus: "/api/v1/anomalies/" + m2BogusID},
		{name: "problems/list", real: "/api/v1/problems", cursor: true},
		{name: "problems/detail", real: "/api/v1/problems/" + fx.problemID,
			bogus: "/api/v1/problems/" + m2BogusID},
		{name: "problems/occurrences", real: "/api/v1/problems/" + fx.problemID + "/occurrences",
			bogus: "/api/v1/problems/" + m2BogusID + "/occurrences", cursor: true},
		{name: "investigations/list", real: "/api/v1/investigations", cursor: true},
		{name: "investigations/detail", real: "/api/v1/investigations/" + fx.investReportID,
			bogus: "/api/v1/investigations/" + m2BogusID},
		{name: "investigations/report", real: "/api/v1/investigations/" + fx.investReportID + "/report",
			bogus: "/api/v1/investigations/" + m2BogusID + "/report", accept: "application/json"},
		{name: "flows/list", real: "/api/v1/flows", cursor: true},
		{name: "flows/detail", real: "/api/v1/flows/" + fx.flowName,
			bogus: "/api/v1/flows/" + m2BogusFlow},
		{name: "acks/list", real: "/api/v1/acknowledgements", cursor: true},
		{name: "stats/days-default", real: "/api/v1/stats"},
	}
}

// subSmoke — 12 M2 GET operácií: default cesta (200 + ETag), kľúčový
// roundtrip stránkovaných operácií, RFC 9457 404 detailných operácií.
//
// ŽIADNE zanoorené t.Run — brána má EXAKTNE štyri subtesty (D2); matica sa
// robí slučkou so štítkami v asertoch.
func (e *m2Env) subSmoke(t *testing.T) {
	st, fx := e.m2Assemble(t, true)
	e.smoke, e.fx, e.seeded = st, fx, true

	endpoints := m2Endpoints(fx)
	if len(endpoints) != 12 {
		t.Fatalf("tabuľka má %d operácií, očakávame 12 (počítateľný rozsah M2)", len(endpoints))
	}
	// Tvar tabuľky je tiež počítateľný rozsah (research matrix): 6 stránkovaných
	// operácií (okruh kurzora) + 6 detailných (RFC 9457 404) — /stats nemá
	// pagináciu ani path parameter, teda nie je v nijakej z oboch dávok.
	cursorOps, detailOps := 0, 0
	for _, ep := range endpoints {
		if ep.cursor {
			cursorOps++
		}
		if ep.bogus != "" {
			detailOps++
		}
	}
	if cursorOps != 6 || detailOps != 6 {
		t.Errorf("tabuľka má %d stránkovaných a %d detailných operácií, matica M2 udáva 6 a 6 — okruh kurzora alebo 404 vetva by bola ticho bez pokrytia",
			cursorOps, detailOps)
	}

	defaults, roundtrips, notFounds := 0, 0, 0
	for _, ep := range endpoints {
		// (a) default cesta BEZ query parametrov → 200 + nefalšovanej ETag
		code, hdr, body := m2GET(t, st.cli, st.base, ep.real, ep.accept)
		if code != http.StatusOK {
			t.Errorf("%s: default GET %s = %d (telo: %.400s), očakávame 200", ep.name, ep.real, code, body)
		} else {
			defaults++
			if hdr.Get("ETag") == "" {
				t.Errorf("%s: 200 odpoveď bez ETag hlavičky (kontrakt: strong ETag na všetkých 12, ADR-2026-0004 R2)", ep.name)
			}
			// 200 bez dát by bránu neobstál — smoke musí vidieť fixtúru, nie
			// prázdny feed (prázdna množina je legitímny výsledok len vtedy,
			// keď ju nezavinil read model; tu je fixtúra always neprázdna).
			switch {
			case strings.HasSuffix(ep.real, "/stats"):
				m2AssertStatsDefault(t, ep.name, body)
			case ep.cursor:
				if n := len(itemsOf(m2Envelope(t, body))); n == 0 {
					t.Errorf("%s: default strana vrátila prázdny zoznam (telo: %.200s) — fixtúra dáta má", ep.name, body)
				}
			default:
				var obj map[string]any
				if err := json.Unmarshal(body, &obj); err != nil || len(obj) == 0 {
					t.Errorf("%s: detail 200 bez objektového tela (%v): %.200s", ep.name, err, body)
				}
			}
		}

		// (b) okruh kurzora — len stránkované operácie (/stats pagináciu NEMÁ)
		if ep.cursor {
			roundtrips++
			m2AssertCursorRoundtrip(t, st, ep)
		}

		// (c) detailná operácia s bogus-but-wellformed id → 404 RFC 9457
		if ep.bogus != "" {
			notFounds++
			m2AssertProblem404(t, st, ep)
		}

		t.Logf("ZÁBER C smoke: %-24s default %-40s → %d etag=%v", ep.name, ep.real, code, hdr.Get("ETag") != "")
	}

	if defaults != 12 {
		t.Errorf("default cesta: %d/12 operácií odpovedalo 200 — brána musí pokryť všetkých 12", defaults)
	}
	t.Logf("ZÁBER C smoke: 12/12 GET operácií, %d× okruh kurzora, %d× RFC 9457 404 (auth žiadna — T-604 ešte nevynucuje RBAC)",
		roundtrips, notFounds)
}

// m2AssertCursorRoundtrip — next_cursor z prvej strany MUSÍ byť použiteľný
// na druhej (200 + ETag) a strana sa MUSÍ posunúť. Prázdny koniec je
// pravdivý: ak total_estimate ≤ limit, next_cursor má byť null (žiadny
// nekonečný cyklus) — obe vetvy sú asertované, teda ani jedna strana sa dá
// ticho zničiť.
func m2AssertCursorRoundtrip(t *testing.T, st m2Stack, ep m2Endpoint) {
	t.Helper()

	code1, hdr1, body1 := m2GET(t, st.cli, st.base, ep.real+m2CursorLimit, ep.accept)
	if code1 != http.StatusOK {
		t.Errorf("%s: strana 1 (%s%s) = %d (telo: %.400s)", ep.name, ep.real, m2CursorLimit, code1, body1)
		return
	}
	if hdr1.Get("ETag") == "" {
		t.Errorf("%s: strana 1 bez ETag", ep.name)
	}

	env1 := m2Envelope(t, body1)
	total := m2TotalEstimate(t, ep.name, env1)
	next, hasNext := env1["next_cursor"].(string)

	if total <= m2CursorLimitN {
		if hasNext && next != "" {
			t.Errorf("%s: total_estimate=%d ≤ limit, ale next_cursor = %q — pravdivý koniec má byť null",
				ep.name, total, next)
		}
		t.Logf("%s: okruh kurzora neplatí — total_estimate=%d ≤ limit=1 (feed nemá ďalšiu stranu)", ep.name, total)
		return
	}

	if !hasNext || next == "" {
		t.Errorf("%s: total_estimate=%d > limit=1, ale next_cursor chýba — stránkovanie sa nedá dokončiť",
			ep.name, total)
		return
	}

	page2 := ep.real + m2CursorLimit + "&cursor=" + url.QueryEscape(next)
	code2, hdr2, body2 := m2GET(t, st.cli, st.base, page2, ep.accept)
	if code2 != http.StatusOK {
		t.Errorf("%s: strana 2 s vráteným kurzorom = %d (telo: %.400s) — kurzor musí byť použiteľný",
			ep.name, code2, body2)
		return
	}
	if hdr2.Get("ETag") == "" {
		t.Errorf("%s: strana 2 bez ETag", ep.name)
	}

	env2 := m2Envelope(t, body2)
	first1, first2 := m2FirstItemKey(t, env1), m2FirstItemKey(t, env2)
	if first1 == "" || first2 == "" {
		t.Errorf("%s: prázdna strana pri stránkovaní (strana1 %d, strana2 %d z total %d)",
			ep.name, len(itemsOf(env1)), len(itemsOf(env2)), total)
		return
	}
	if first1 == first2 {
		t.Errorf("%s: strana 2 začína TOU ISTOŤ položkou ako strana 1 — kurzor nespôsobil posun", ep.name)
	}
	t.Logf("%s: okruh kurzora OK (total=%d, strana 1→2 posunutá)", ep.name, total)
}

// m2AssertProblem404 — bogus id → 404 + application/problem+json +
// parseovateľné RFC 9457 telo (status/title sedia).
func m2AssertProblem404(t *testing.T, st m2Stack, ep m2Endpoint) {
	t.Helper()

	code, hdr, body := m2GET(t, st.cli, st.base, ep.bogus, ep.accept)
	if code != http.StatusNotFound {
		t.Errorf("%s: GET %s = %d (telo: %.400s), očakávame 404", ep.name, ep.bogus, code, body)
		return
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("%s: 404 Content-Type = %q, očakávame application/problem+json (RFC 9457, docs/02 §2.7.2)",
			ep.name, ct)
	}

	var pr m2ProblemBody
	if err := json.Unmarshal(body, &pr); err != nil {
		t.Errorf("%s: 404 telo nie je parseovateľné RFC 9457 (%v): %.400s", ep.name, err, body)
		return
	}
	if pr.Status != http.StatusNotFound {
		t.Errorf("%s: RFC 9457 status = %d, očakávame 404", ep.name, pr.Status)
	}
	if strings.TrimSpace(pr.Title) == "" {
		t.Errorf("%s: RFC 9457 telo bez title (konzument nemá čo povedať operátorovi): %.200s", ep.name, body)
	}
}

// m2AssertStatsDefault — /stats bez parametra: default okno 14 dní
// (readhandlers.go:59), dlaždice chronologicky a bez dier, okno ohraničené.
func m2AssertStatsDefault(t *testing.T, name string, body []byte) {
	t.Helper()

	var doc struct {
		WindowFrom string            `json:"window_from"`
		WindowTo   string            `json:"window_to"`
		Days       []json.RawMessage `json:"days"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Errorf("%s: /stats odpoveď nie je JSON: %v", name, err)
		return
	}
	if len(doc.Days) != m2DefaultStatsDays {
		t.Errorf("%s: /stats bez parametra vrátil %d dlaždíc, default okna je %d dní (kontrakt: deklarácia default 14)",
			name, len(doc.Days), m2DefaultStatsDays)
	}
	if doc.WindowFrom == "" || doc.WindowTo == "" {
		t.Errorf("%s: /stats bez okna (window_from=%q window_to=%q)", name, doc.WindowFrom, doc.WindowTo)
	}
}

// ------------------------------------------------------------- ZÁBER D -------

// subP95 — meranie na ZDIEĽANOM zásobníku zo smoke (D6/D8: p95 nesmie
// seedovať znova). Meriace pomôcky sú extrahované už v perf teste
// (perfProbes/warmupPerf/measurePerf, readapi_perf_test.go:539-614),
// preto sa tu len volajú: rozba (p95 < 500 ms celkovo AJ na najhoršej
// sonde), t.Errorf sémantika aj formát dôkazných riadkov sú tak
// IDENTICKÉ s TestReadAPIP95FixturePerf — job log ostáva greppateľný
// tým istým vzorom a žiadna logika sa tu nepredefinitionuje.
func (e *m2Env) subP95(t *testing.T) {
	if !e.seeded {
		t.Fatal("p95 potrebuje natiahnutý store zo subtestu smoke (poradie D2) — smoke sa nedokončil, meranie by bolo o prázdnej DB")
	}

	probes := perfProbes(e.fx)
	t.Logf("ZÁBER D p95: %d sond / %d vzoriek na sondu (+%d zahrievacích kôl), rozpočet %s — store ZDIEĽANÝ zo smoke (žiadne opätovné seedovanie)",
		len(probes), perfSamples, perfWarmupRounds, perfP95Budget)

	warmupPerf(t, e.smoke.cli, e.smoke.base, probes)
	measurePerf(t, e.smoke.cli, e.smoke.base, probes)
}

// ------------------------------------------------------------------ pomôcky --

// m2GET — jeden GET bez Authorization hlavičky (presne to, čo robí perfGET:
// RBAC vynucovanie prináša až requirement). Telo sa číta celé, aj pri 200 —
// pri chybe nesie RFC 9457 detail a bez neho by bola 500 diagnosticky
// bezmocná (rovnaká dôvoda ako perfGET).
func m2GET(t *testing.T, c *http.Client, base, path, accept string) (int, http.Header, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatalf("request %s: %v", path, err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("čítanie tela %s: %v", path, err)
	}
	return resp.StatusCode, resp.Header, body
}

// m2Envelope — obálka stránkovania {items[], next_cursor, total_estimate}
// (§2.7.2). Povinné kľúče sú kontraktove required (openapi.go:1367)
// ich absentcia je defekt — fatal, nie tichá nil cesta.
func m2Envelope(t *testing.T, body []byte) map[string]any {
	t.Helper()

	var env map[string]any
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("stránková obálka nie je JSON (%v): %.400s", err, body)
	}
	for _, k := range []string{"items", "next_cursor", "total_estimate"} {
		if _, ok := env[k]; !ok {
			t.Fatalf("obálka postráda povinný kľúč %q: %.400s", k, body)
		}
	}
	return env
}

// m2TotalEstimate — total_estimate z obálky (JSON číslo → float64).
func m2TotalEstimate(t *testing.T, name string, env map[string]any) int {
	t.Helper()

	n, ok := env["total_estimate"].(float64)
	if !ok {
		t.Fatalf("%s: total_estimate = %T, očakávame číslo", name, env["total_estimate"])
	}
	return int(n)
}

// m2CursorLimitN — číselná hodnota m2CursorLimit (limit=1), aby porovnanie
// s total_estimate nebolo reťazcom (magické číslo na jednom mieste).
const m2CursorLimitN = 1

func itemsOf(env map[string]any) []any {
	items, _ := env["items"].([]any)
	return items
}

// m2FirstItemKey — serializovaná prvá položka strany ako kľúč totožnosti
// (generickej naprieč 6 stránkovanými operáciami — Each má iný tvar položky,
// zhoda bajtov je jediný spoločný dôkaz „tou istou položkou").
func m2FirstItemKey(t *testing.T, env map[string]any) string {
	t.Helper()

	items := itemsOf(env)
	if len(items) == 0 {
		return ""
	}
	raw, err := json.Marshal(items[0])
	if err != nil {
		t.Fatalf("serializácia prvej položky: %v", err)
	}
	return string(raw)
}

// m2ProblemBody — RFC 9457 problem document (komponent Problem,
// openapi.go:components.schemas.Problem).
type m2ProblemBody struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (#46 requirement S3: m2NonReadImplementedGets +/api/v1/admin/audit (reverse-gáta A: inak „implemented mimo známy zoznam") + serverExtras(st.repos.Audit) audit-seam montáž pre m2Assemble)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S5: m2NonReadImplementedGets +/api/v1/admin/dead-letters GET — reverse-gáta A inak „implemented mimo známy zoznam"; m2-exit-check červený v push pipeline 2938)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S6: m2NonReadImplementedGets +/api/v1/review-queue GET (requirement listReviewQueue, x-status implemented, route v runtime) — reverse-gáta A inak „implemented mimo známy zoznam"; 12-členná M2 read množina a infra-zoznam sémantika nezmenené)
// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
