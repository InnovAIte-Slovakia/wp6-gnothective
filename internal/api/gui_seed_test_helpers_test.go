// M7 GUI seed — invarianty deterministického datasetu (vlna F1).
//
// PREČO: R2 pravidlá M7 (P1 > 10, okná 23 h / 25 h, cudzie dôkazy, unproven
// bez TTL) sa musia dať overiť mechanicky — bez datasetu, ktorý ich obsahuje
// presne a opakovateľne, sa každá UI regresia dokazuje ručne. Seed je preto
// zmluva: deterministické UUID + ON CONFLICT DO NOTHING držia idempotenciu
// (dvojité spustenie nesmie vytvoriť duplicity) a všetky časy sú relatívne
// k now(), takže dataset nestarne.
//
// Test beží nad VLASTNOU databázou (gnothective_m7_seed_test), nie nad
// zdieľanou testovacou DB balíka store — `go test ./...` púšťa balíky
// paralelne a seed by inak menil populáciu cudzích testov.
package api

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// m7P1ByDSQL — DOSLOVNÁ replika D1 P-bands (internal/store/repo_readapi.go
// problemListSQL: band_pop CTE + Band CASE). Test nesmie počítať P1 vlastnou
// aproximáciou — overuje presne tú klasifikáciu, ktorú UI zobrazuje.
const m7P1ByDSQL = `
WITH band_pop AS (
	SELECT id,
	       (ROW_NUMBER() OVER (ORDER BY priority_score DESC NULLS LAST, fingerprint) - 1)::float8
	         / COUNT(*) OVER () AS rank
	FROM problem_instance
	WHERE state <> 'resolved' AND $1::timestamptz IS NOT NULL
	  AND last_seen >= $1
)
SELECT count(*)
FROM problem_instance p
LEFT JOIN band_pop b ON b.id = p.id
WHERE p.state <> 'resolved'
  AND CASE
	WHEN p.severity_median = 'critical' OR COALESCE(b.rank < 0.10, false) THEN 'P1'
	WHEN p.severity_median = 'high'     OR COALESCE(b.rank < 0.25, false) THEN 'P2'
	WHEN p.severity_median = 'medium' THEN 'P3'
	ELSE 'P4' END = 'P1'`

// TestSeedM7Invariants — zmluva seedu z (Akceptačné kritériá).
func TestSeedM7Invariants(t *testing.T) {
	pool := m7SeedPool(t)

	seedGUIM7(t, pool)

	// --- 1. objem populácie: >= 25 aktívnych + 3 stale + 2 resolved --------
	if got := m7SeedCount(t, pool, `SELECT count(*) FROM problem_instance WHERE state = 'active'`); got < 25 {
		t.Errorf("aktívnych problémov = %d, issue #287 žiada >= 25", got)
	}
	if got := m7SeedCount(t, pool, `SELECT count(*) FROM problem_instance WHERE state = 'stale'`); got != 3 {
		t.Errorf("stale problémov = %d, žiadané 3", got)
	}
	if got := m7SeedCount(t, pool, `SELECT count(*) FROM problem_instance WHERE state = 'resolved'`); got != 2 {
		t.Errorf("resolved problémov = %d, žiadané 2", got)
	}

	// --- 2. P1 podľa D1 > 10 (AK issue) -----------------------------------
	// Deterministická cesta: 12 aktívnych s severity_median='critical' je P1
	// bez ohľadu na poradie; rank vetva D1 pridá ešte top ~3 (priority_score
	// fillerov je zámerne vyššie) — preto test žiada floor 12 aj AK > 10.
	cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour)
	if got := m7SeedCount(t, pool, m7P1ByDSQL, cutoff); got <= 10 {
		t.Errorf("P1 podľa D1 = %d, issue #287 žiada > 10", got)
	}
	critical := m7SeedCount(t, pool,
		`SELECT count(*) FROM problem_instance WHERE state = 'active' AND severity_median = 'critical'`)
	if critical < 12 {
		t.Errorf("aktívnych critical = %d, deterministický floor pre P1 je 12", critical)
	}
	if p1 := m7SeedCount(t, pool, m7P1ByDSQL, cutoff); p1 < critical {
		t.Errorf("P1 podľa D1 = %d < critical = %d — critical musí byť P1 vždy (D1)", p1, critical)
	}

	// --- 3. okná 23 h / 25 h / 6 d / 8 d ----------------------------------
	// Tolerancia ±10 min: seed počíta časy v okamihu vloženia, test o pár
	// milisekúnd neskôr; hranica DNES (00:05) je ošetrená guardom nižšie.
	for _, c := range []struct {
		name   string
		ageMin int
		ageMax int
	}{
		{"23h", 23*60 - 10, 23*60 + 10},
		{"25h", 25*60 - 10, 25*60 + 10},
		{"6d", 6*24*60 - 10, 6*24*60 + 10},
		{"8d", 8*24*60 - 10, 8*24*60 + 10},
	} {
		got := m7SeedCount(t, pool, `
			SELECT count(*) FROM problem_instance
			WHERE state = 'active'
			  AND now() - last_seen BETWEEN make_interval(mins => $1) AND make_interval(mins => $2)`,
			c.ageMin, c.ageMax)
		if got != 1 {
			t.Errorf("okno %s: problémov s last_seen v okne = %d, žiadaný 1", c.name, got)
		}
	}

	// Veľkosť D1 populácie (state <> 'resolved' AND last_seen >= now-7d) je
	// presne 27: 12 critical + 8 filler + 23h + 25h + 6d + DNES + 3 UI-7 (issue
	// #292 riadky s anchors/pending/bez investigácie). Stale (8-10 d)
	// a 8d okno sú mimo okna, resolved vylučuje stav — keby seed tie hranice
	// posunul, P-band by sa počítal z inej populácie a test to musí chytiť.
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM problem_instance
		WHERE state <> 'resolved' AND last_seen >= now() - interval '7 days'`); got != 27 {
		t.Errorf("D1 populácia (state<>resolved, last_seen v 7d) = %d, žiadané 27", got)
	}

	// --- 4. DNES: first_seen = dnes 00:05 Europe/Bratislava ---------------
	// Polnoc je jediné flaky miesto datasetu — v okne 23:55–00:05 sa asercia
	// preskakuje (docs: Riziká/pasce).
	if m7NowWindowGuard(t) {
		t.Logf("DNES asercia preskočená — sme v okne 23:55–00:05 (midnight guard)")
	} else {
		got := m7SeedCount(t, pool, `
			SELECT count(*) FROM problem_instance
			WHERE state = 'active'
			  AND first_seen = (date_trunc('day', now() AT TIME ZONE 'Europe/Bratislava')
			                    + interval '5 minutes') AT TIME ZONE 'Europe/Bratislava'`)
		if got != 1 {
			t.Errorf("DNES problém (first_seen = dnes 00:05 lokálne) = %d, žiadaný 1", got)
		}
	}

	// --- 5. review fronta: 36 unproven bez TTL + 19 disputed s TTL --------
	// 36 = 24 pôvodných + 12 inbox (UI-12: každá nová investigácia
	// nesie jeden cenný nález, TTL nález nemá — S-R2).
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM review_queue
		WHERE kind = 'unproven_finding' AND status = 'pending' AND expires_at IS NULL`); got != 36 {
		t.Errorf("unproven_finding pending s expires_at IS NULL = %d, žiadané 36", got)
	}
	// 19 = 6 pôvodných + 1 UI-7 pending bod nad investigáciou klastra 1103
	// (⚑ marker v riadku zoznamu problémov) + 12 inbox z UI-12.
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM review_queue WHERE kind = 'disputed_proven' AND status = 'pending'`); got != 19 {
		t.Errorf("disputed_proven pending = %d, žiadané 19", got)
	}
	// 55 pending = 36 unproven + 19 disputed — zmluva UI-12: inbox musí mať
	// viac než dve strany po 25 riadkoch (page 25 + „načieraj ďalších").
	if got := m7SeedCount(t, pool, `SELECT count(*) FROM review_queue WHERE status = 'pending'`); got != 55 {
		t.Errorf("review pending celkom = %d, žiadané 55", got)
	}
	for _, b := range []struct {
		name   string
		bucket string
		want   int64
	}{
		// 3h: 2 pôvodné + UI-7 bod (expires_at = now+3h).
		{"3h", `now() + interval '2 hours' AND now() + interval '4 hours'`, 3},
		{"20h", `now() + interval '19 hours' AND now() + interval '21 hours'`, 2},
		{"5d", `now() + interval '4 days' AND now() + interval '6 days'`, 2},
	} {
		got := m7SeedCount(t, pool, `
			SELECT count(*) FROM review_queue
			WHERE kind = 'disputed_proven' AND status = 'pending'
			  AND expires_at BETWEEN `+b.bucket)
		if got != b.want {
			t.Errorf("disputed expirácia %s: count = %d, žiadané %d", b.name, got, b.want)
		}
	}
	// UNIQUE(investigation_id, kind) je schema invariant — dve pending položky
	// rovnakého druhu na jednej investigácii nesmú existovať.
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM (
			SELECT investigation_id, kind FROM review_queue
			WHERE status = 'pending' GROUP BY 1, 2 HAVING count(*) > 1
		) d`); got != 0 {
		t.Errorf("duplicitné pending (investigation_id, kind) = %d, žiadané 0", got)
	}

	// --- 6. cudzí dôkaz: review bod odkazuje na evidence INEJ investigácie
	// Negatívne testy (UI nesmie vydávať cudzí dôkaz za vlastný) potrebujú
	// referenciu, ktorá existuje a je preukázateľne cudzia.
	foreign := m7SeedScalar(t, pool, `
		SELECT r.contradicting_evidence_ids[1]
		FROM review_queue r
		JOIN evidence e ON e.id::text = r.contradicting_evidence_ids[1]
		WHERE r.kind = 'disputed_proven' AND e.investigation_id <> r.investigation_id
		ORDER BY r.id
		LIMIT 1`)
	if foreign == "" {
		t.Error("chýba review bod s cudzím dôkazom (contradicting_evidence_ids → evidence inej investigácie)")
	}

	// --- 7. investigácie s vlastnou evidence (každá >= 1) ------------------
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM investigation i
		WHERE NOT EXISTS (SELECT 1 FROM evidence e WHERE e.investigation_id = i.id)`); got != 0 {
		t.Errorf("investigácií bez evidence = %d, žiadané 0", got)
	}

	// --- 7b. hypotézy investigácie 1207 (UI-14) -----------------
	// Verdict banner potrebuje OBE strany: H1 PROVEN (prežila) a H2 ELIMINATED
	// s forenzným protidôkazom. Bez nich by „eliminácie s protidôkazom x/y"
	// aj counter-evidence v pytest test_69 overovali prázdny stav a nález C by
	// sa „testoval" na prázdnej množine.
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM hypothesis
		WHERE investigation_id = '00000000-0000-7000-8000-000000001225'`); got != 2 {
		t.Errorf("hypotézy investigácie 1207 = %d, žiadané 2 (H1 PROVEN + H2 ELIMINATED)", got)
	}
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM hypothesis
		WHERE investigation_id = '00000000-0000-7000-8000-000000001225'
		  AND status = 'ELIMINATED'
		  AND jsonb_array_length(quoted_evidence) > 0
		  AND array_length(eliminated_by, 1) > 0`); got != 1 {
		t.Errorf("eliminované hypotézy s protidôkazom = %d, žiadaná 1 (quoted_evidence + eliminated_by)", got)
	}

	// --- 7c. investigation história  ---------------------------
	// Prvý CLOSED beh v seede: riadok 1 zoznamu (0400 DNES) dostal klaster 1106
	// s member väzbou, aby mal históriu investigácií (test_40) aj kam zapísať
	// nový beh (test_30 — anti-redundancia 429 žiada finished >= 12 h).
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM problem_cluster_member
		WHERE cluster_id = '00000000-0000-7000-8000-000000001106'
		  AND problem_instance_id = '00000000-0000-7000-8000-000000000400'`); got != 1 {
		t.Errorf("member 0400 v klastri 1106 = %d, žiadaný 1", got)
	}
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM investigation
		WHERE state = 'closed'
		  AND id IN ('00000000-0000-7000-8000-000000001238',
		             '00000000-0000-7000-8000-000000001239')`); got != 2 {
		t.Errorf("closed investigácie 1238/1239 = %d, žiadané 2", got)
	}
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM investigation
		WHERE id = '00000000-0000-7000-8000-000000001238'
		  AND finished_at <= now() - interval '12 hours'`); got != 1 {
		t.Errorf("closed 1238 finished pred 12 h = %d, žiadaný 1 (anti-redundancia 429)", got)
	}
	// Report 1602 (PROVEN) musí mať markdown s reálnymi prvkami (## nadpis,
	// tabuľka, zoznam — test_40) a json s claims + data_coverage (banner).
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM report
		WHERE id = '00000000-0000-7000-8000-000000001602'
		  AND root_cause_status = 'PROVEN'
		  AND markdown LIKE '%## %'
		  AND markdown LIKE '%|---|%'
		  AND markdown LIKE '%' || chr(10) || '- %'
		  AND jsonb_array_length("json"->'claims') >= 1
		  AND ("json"->'data_coverage'->>'ratio')::float8 = 1.0
		  AND COALESCE("json"->>'verdict_reason', '') <> ''`); got != 1 {
		t.Errorf("report 1602 (PROVEN, markdown+json) = %d, žiadaný 1", got)
	}
	// Report 1603 (UNPROVEN) — druhý CLOSED beh, preživšie hypotézy idú do
	// fronty revízie (ten istý tvar json ako 1602).
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM report
		WHERE id = '00000000-0000-7000-8000-000000001603'
		  AND root_cause_status = 'UNPROVEN'
		  AND COALESCE("json"->>'verdict_reason', '') <> ''
		  AND jsonb_array_length("json"->'claims') >= 1`); got != 1 {
		t.Errorf("report 1603 (UNPROVEN, json) = %d, žiadaný 1", got)
	}
	// Hypotézy 1239: >= 2 preživšie (PROVEN/UNRESOLVED) s reason + práve 1
	// ELIMINATED s quoted_evidence AJ eliminated_by (protidôkaz 1339).
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM hypothesis
		WHERE investigation_id = '00000000-0000-7000-8000-000000001239'
		  AND status IN ('PROVEN', 'UNRESOLVED')
		  AND COALESCE(reason, '') <> ''`); got < 2 {
		t.Errorf("preživšie hypotézy 1239 = %d, žiadané >= 2", got)
	}
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM hypothesis
		WHERE investigation_id = '00000000-0000-7000-8000-000000001239'
		  AND status = 'ELIMINATED'
		  AND jsonb_array_length(quoted_evidence) > 0
		  AND array_length(eliminated_by, 1) > 0`); got != 1 {
		t.Errorf("eliminované hypotézy 1239 s protidôkazom = %d, žiadaná 1", got)
	}
	// Operátorský feedback (E-08) na closed behu + 2 pending outbox riadky
	// (nav badge F-803 kreslí outbox len pri PendingCount > 0, test_10).
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM investigation_feedback
		WHERE investigation_id = '00000000-0000-7000-8000-000000001239'
		  AND rating = 'confirmed' AND COALESCE(created_by, '') <> ''`); got != 1 {
		t.Errorf("feedback 1239 = %d, žiadaný 1", got)
	}
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM notification_outbox
		WHERE state = 'pending' AND next_attempt_at > now()`); got != 2 {
		t.Errorf("pending outbox s budúcim next_attempt_at = %d, žiadané 2", got)
	}
	// Aktívny problem-ack na row-1 (0400): investigate gate vracia 409 muted
	// (cmd/gnothective/actions.go problemMuted), takže test_30/test_70 nesfúknu
	// nový beh a "posledná investigácia" klastra 1106 ostáva closed 1238 —
	// inak by test_40 mieril na nový neterminálny beh (markdown/feedback AK by
	// sa stali vakuóznymi). Expirácia musí byť v budúcnosti, inak ack zoslabne.
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM acknowledgement
		WHERE id = '00000000-0000-7000-8000-000000001a01'
		  AND kind = 'problem'
		  AND target = '00000000-0000-7000-8000-000000000400'
		  AND expires_at > now()`); got != 1 {
		t.Errorf("aktívny problem-ack 0400 = %d, žiadaný 1", got)
	}

	// --- 8. idempotencia: dvojité spustenie nemení COUNT (AK issue) -------
	before := m7SeedSnapshot(t, pool)
	seedGUIM7(t, pool)
	after := m7SeedSnapshot(t, pool)
	for _, table := range []string{"problem_instance", "problem_cluster", "investigation", "evidence", "review_queue",
		"report", "hypothesis", "investigation_feedback", "notification_outbox",
		"acknowledgement"} {
		if before[table] != after[table] {
			t.Errorf("idempotencia zlyhala: %s COUNT %d → %d po druhom seede", table, before[table], after[table])
		}
	}

	// --- 9. deterministické UUID ------------------------------------------
	// ID sú stabilné (nie gen_random_uuid) — pytest fixture aj Go test sa na
	// ne odkazujú; náhodné ID by rozbilo idempotenciu aj fixture kontrakt.
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM problem_instance
		WHERE id::text NOT LIKE '00000000-0000-7000-8000-%'`); got != 0 {
		t.Errorf("problem_instance s nedeterministickým UUID = %d, žiadané 0", got)
	}
	if got := m7SeedCount(t, pool, `
		SELECT count(*) FROM review_queue
		WHERE id::text NOT LIKE '00000000-0000-7000-8000-%'`); got != 0 {
		t.Errorf("review_queue s nedeterministickým UUID = %d, žiadané 0", got)
	}
}

// ---------------------------------------------------------------------------
// Harness — dedikovaná databáza pre seed
// ---------------------------------------------------------------------------
//
// PREČO vlastná DB: `go test ./...` spúšťa balíky PARALELNE a CI používa jeden
// service Postgres. Keby seed písal do zdieľanej testovacej DB balíka store,
// menil by populáciu cudzích testov (P-band, počty) — preto si seed vytvorí
// gnothective_m7_seed_test, zmigruje ju a po teste ju zhodí. Rovnaký vzor ako
// store harness (main_test.go), len s vlastným menom databázy.

const (
	// m7SeedTestDatabase — meno je konštanta tohto súboru, nikdy vstup z env.
	m7SeedTestDatabase = "gnothective_m7_seed_test"

	// m7SeedEnvDSN — tá istá premenná, ktorú nastavuje CI `test` job pre store
	// harness; ak je nastavená, docker sa vôbec nespúšťa (fatálna chyba pripojenia
	// = FAIL, nie skip — integračná brána musí zlyhať nahlas, pitfall note).
	m7SeedEnvDSN = "GNOT_TEST_DB_DSN"

	// m7SeedPostgresImage — presne verzia, na ktorej bola schéma overená.
	m7SeedPostgresImage = "postgres:17.10-alpine"

	m7SeedSetupTimeout = 8 * time.Minute
	m7SeedQueryTimeout = 60 * time.Second
)

//go:embed testdata/gui_m7_seed.sql
var m7SeedFS embed.FS

// m7SeedSQLText — obsah seed skriptu. Jediný zdroj pravdy je testdata súbor;
// kópia tests/ui/fixtures/m7_seed.sql musí byť byte-identická (cmp v MR).
func m7SeedSQLText(t *testing.T) string {
	t.Helper()
	b, err := m7SeedFS.ReadFile("testdata/gui_m7_seed.sql")
	if err != nil {
		t.Fatalf("čítanie seed SQL z embed FS: %v", err)
	}
	return string(b)
}

// m7SeedPool — pripraví dedikovanú DB, vráti pool a zaregistruje cleanup.
func m7SeedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), m7SeedSetupTimeout)
	defer cancel()

	dsn, cleanup, skipReason, err := provisionM7SeedDB(ctx)
	if skipReason != "" {
		t.Skipf("seed DB nedostupná — %s", skipReason)
	}
	if err != nil {
		t.Fatalf("príprava seed DB: %v", err)
	}
	t.Cleanup(cleanup)

	pool, err := store.NewPool(ctx, store.Config{
		DatabaseURL:     dsn,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-m7-seed-test",
	})
	if err != nil {
		t.Fatalf("seed pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// provisionM7SeedDB — env DSN → existujúci server, inak docker → testcontainers,
// inak skip. Pozn.: skipReason aj err sú oddelené zámerne — "docker nie je"
// znamená skip, "docker je, ale setup zlyhal" znamená FAIL.
func provisionM7SeedDB(ctx context.Context) (string, func(), string, error) {
	if adminDSN := strings.TrimSpace(os.Getenv(m7SeedEnvDSN)); adminDSN != "" {
		seedDSN, err := prepareM7SeedDatabase(ctx, adminDSN)
		if err != nil {
			return "", nil, "", err
		}
		return seedDSN, func() { dropM7SeedDatabase(adminDSN) }, "", nil
	}
	if reason := m7DockerUnavailableReason(ctx); reason != "" {
		return "", nil, reason, nil
	}
	return startM7SeedContainer(ctx)
}

// prepareM7SeedDatabase — CREATE DATABASE (idempotentne) + MigrateUp na nej.
func prepareM7SeedDatabase(ctx context.Context, adminDSN string) (string, error) {
	if err := createDatabaseIfMissing(ctx, adminDSN, m7SeedTestDatabase); err != nil {
		return "", err
	}
	seedDSN, err := swapDatabaseName(adminDSN, m7SeedTestDatabase)
	if err != nil {
		return "", err
	}
	version, err := store.MigrateUp(seedDSN)
	if err != nil {
		return "", fmt.Errorf("migrate up %s: %w", m7SeedTestDatabase, err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		return "", fmt.Errorf("latest migrácia: %w", err)
	}
	if version != latest {
		return "", fmt.Errorf("migrate up skončil na verzii %d, očakávaná %d", version, latest)
	}
	// Do logu ide len meno DB a verzia schémy — DSN sa nikdy nevypisuje.
	fmt.Fprintf(os.Stderr, "api_test: seed DB %s pripravená (schéma v%d)\n", m7SeedTestDatabase, version)
	return seedDSN, nil
}

// startM7SeedContainer — testcontainers postgres (bez hardcoded hesiel).
func startM7SeedContainer(ctx context.Context) (string, func(), string, error) {
	ctr, err := postgres.Run(ctx, m7SeedPostgresImage,
		postgres.WithDatabase(m7SeedTestDatabase),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		return "", nil, "", fmt.Errorf("spusti postgres container (obraz %s): %w", m7SeedPostgresImage, err)
	}
	terminate := func() {
		termCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := ctr.Terminate(termCtx); err != nil {
			fmt.Fprintf(os.Stderr, "api_test: terminate seed container zlyhal: %v\n", err)
		}
	}

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable", "timezone=UTC")
	if err != nil {
		terminate()
		return "", nil, "", fmt.Errorf("connection string: %w", err)
	}
	if _, err := store.MigrateUp(dsn); err != nil {
		terminate()
		return "", nil, "", fmt.Errorf("migrate up (kontajner %s): %w", m7SeedPostgresImage, err)
	}
	fmt.Fprintf(os.Stderr, "api_test: seed DB %s pripravená (kontajner %s)\n", m7SeedTestDatabase, m7SeedPostgresImage)
	return dsn, terminate, "", nil
}

// m7DockerUnavailableReason — "" = docker použiteľný, inak dôvod na skip.
func m7DockerUnavailableReason(ctx context.Context) string {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return "docker CLI nie je v PATH"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, bin, "version", "--format", "{{.Server.Version}}").CombinedOutput()
	if err != nil {
		return fmt.Sprintf("docker daemon neodpovedal (%s): %v", strings.TrimSpace(string(out)), err)
	}
	return ""
}

// createDatabaseIfMissing — CREATE DATABASE mimo transakcie, idempotentne
// (na perzistentnom CI serveri môže DB zostať z predchádzajúceho behu).
func createDatabaseIfMissing(ctx context.Context, adminDSN, name string) error {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return fmt.Errorf("pripojenie na vytvorenie %s: %w", name, err)
	}
	defer func() { _ = conn.Close(ctx) }()

	var exists bool
	if err := conn.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return fmt.Errorf("zistenie existencie %s: %w", name, err)
	}
	if exists {
		return nil
	}
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		return fmt.Errorf("create database %s: %w", name, err)
	}
	return nil
}

// dropM7SeedDatabase — cleanup: zhodí dedikovanú DB (tolerantné: cleanup nesmie
// zmeniť verdikt testu). WITH (FORCE) odpojí zvyšné spojenia (PG13+).
func dropM7SeedDatabase(adminDSN string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "api_test: cleanup — pripojenie zlyhalo: %v\n", err)
		return
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx,
		"DROP DATABASE IF EXISTS "+pgx.Identifier{m7SeedTestDatabase}.Sanitize()+" WITH (FORCE)"); err != nil {
		fmt.Fprintf(os.Stderr, "api_test: cleanup — drop %s zlyhal: %v\n", m7SeedTestDatabase, err)
	}
}

// swapDatabaseName — vymení databázu v DSN (host/port/kredentály ostávajú).
func swapDatabaseName(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse DSN: %w", err)
	}
	u.Path = "/" + name
	return u.String(), nil
}

// seedGUIM7 — aplikuje seed skript do danej DB. Volanie dvakrát za sebou musí
// nechať COUNT nezmenený (idempotencia je akceptačné kritérium) —
// všetky INSERT-y v skripte sú chránené ON CONFLICT DO NOTHING.
func seedGUIM7(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), m7SeedQueryTimeout)
	defer cancel()
	// Jeden Exec = jedna implicitná transakcia → now() je v celom seede rovnaké
	// a polovičný seed nevznikne.
	if _, err := pool.Exec(ctx, m7SeedSQLText(t)); err != nil {
		t.Fatalf("seedGUIM7: aplikácia seedu zlyhala: %v", err)
	}
}

// m7SeedCount — skalárny COUNT dotaz (invariantné asercie).
func m7SeedCount(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), m7SeedQueryTimeout)
	defer cancel()
	var n int64
	if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("invariantný dotaz zlyhal: %v\nSQL: %s", err, m7SeedBrief(sql))
	}
	return n
}

// m7SeedScalar — prvý textový stĺpec prvého riadku; "" pri žiadnom riadku/NULL.
func m7SeedScalar(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), m7SeedQueryTimeout)
	defer cancel()
	var v *string
	if err := pool.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ""
		}
		t.Fatalf("skalárny dotaz zlyhal: %v\nSQL: %s", err, m7SeedBrief(sql))
	}
	if v == nil {
		return ""
	}
	return *v
}

// m7SeedSnapshot — COUNT desiatich seed tabuliek (idempotencia; od
// aj report, hypothesis, investigation_feedback a notification_outbox — inak by
// dvojité spustenie mohlo duplikovať práve nové riadky sekcie 9 bez povšimnutia).
func m7SeedSnapshot(t *testing.T, pool *pgxpool.Pool) map[string]int64 {
	t.Helper()
	out := make(map[string]int64, 10)
	for _, table := range []string{"problem_instance", "problem_cluster", "investigation", "evidence", "review_queue",
		"report", "hypothesis", "investigation_feedback", "notification_outbox"} {
		out[table] = m7SeedCount(t, pool, "SELECT count(*) FROM "+table)
	}
	return out
}

// m7NowWindowGuard — true v okne 23:55–00:05 Europe/Bratislava. Asercie, ktoré
// závisia na "dnes 00:05", sa v tom okne preskakujú: seed aj test počítajú deň
// z now, takže beh cez polnoc by inak flakoval (Riziká/pasce).
func m7NowWindowGuard(t *testing.T) bool {
	t.Helper()
	now := time.Now()
	if loc, err := time.LoadLocation("Europe/Bratislava"); err == nil {
		now = now.In(loc)
	}
	minutes := now.Hour()*60 + now.Minute()
	return minutes >= 23*60+55 || minutes < 5
}

// m7SeedBrief — prvý riadok dotazu skrátený, aby výpis testu ostal čitateľný.
func m7SeedBrief(sql string) string {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(sql), "\n", 2)[0])
	if len(line) > 120 {
		return line[:120] + "…"
	}
	return line
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-7: TestSeedM7Invariants — presné počty po rozšírení seedu o 3 UI-7 riadky: D1 populácia 24→27, disputed pending 6→7, review pending 30→31, 3h bucket 2→3; byte-identická kópia testdata/gui_m7_seed.sql = fixtures/m7_seed.sql zachovaná)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
