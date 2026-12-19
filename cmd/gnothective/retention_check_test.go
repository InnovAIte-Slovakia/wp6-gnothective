//go:build retention

// Retention exit brána (requirement): jeden TestRetentionExitCheck
// za build tag `retention`. CI job `retention-exit-check` (stage test, blocking)
// volá LEN tento súbor cez tag — rovnaká kultúra ako `-tags m4exit`, takže
// defaultné `go test ./...` ostáva nedotknuté a brána sa nedá obskočiť zabudnutým
// tagom.
//
// DÔKAZY (4 AK, DS-02 ordering nad REÁLNYM Postgresom):
//   - AK-1 happy: uzavretá investigácia so starou evidenciou → po behu report.json
//     obsahuje evidence_excerpts (staré ID), staré evidence riadky PREČ, čerstvé
//     ostávajú, otvorená investigácia B svoju evidenciu NEmazá (AK-2 guard:
//     state='closed' filter), report B absentuje (žiadny merge), staré eventy
//     (>30 d) preč, čerstvé ostávajú.
//   - AK-2 negatívny: otvorená investigácia z rovnakého obdobia ostáva (žiadny
//     delete, žiadny report merge) — overené druhým behom nad AK-1 zásobníkom.
//   - AK-3 idempotencia: ďalší beh: exit ok, deleted_evidence=0 ∧ deleted_events=0,
//     report.json evidence_excerpts identický (idempotentný overwrite).
//   - AK-4 batch/perf: uzavretá investigácia s 10 000 starými evidence riadkami
//     → beh < 30 s, všetky zmazané (batch 500/iterácia), otvorená E si svoju
//     evidenciu podrží.
//
// DB (pitfall note): GNOT_RETENTION_DB_DSN nastavený → externá DB (CI = postgres
// service kontajner, k8s runner NEMÁ docker). Nenastavený + CI → FATÁLNE, nikdy
// skip. Nenastavený + lokál + docker → testcontainers. Bez dockera + lokál →
// SKIP s dôvodom. DSN sa nikde nevypisuje (AGENTS.md) — do logu idú len štítky
// a čísla.
//
// Volá REÁLNE jadro runRetentionOnce (cmd/gnothective/retention.go) priamo, bez
// exec — m4 in-process precedent. Migrácie aplikuje test (store.MigrateUp, parity
// Applied==Latest==up.sql-na-disku). -race čistý (tag vylučuje súbor z default
// suite, ale lokálne sa spúšťa s -race).
package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	// retDSNEnv — DSN externej DB (línia s GNOT_M2/M3/M4_DB_DSN).
	retDSNEnv = "GNOT_RETENTION_DB_DSN"

	// retMigrationsDir — migrácie na disku (CWD je cmd/gnothective).
	retMigrationsDir = "../../internal/store/migrations"

	// retWantMigrations — zmrazený minimálny rozsah (000001..000027). Presnú
	// zhodu DB s embed FS rieši parity asert v retEnsureMigrated.
	retWantMigrations = 27

	// retCategory — pevná kategória klastra (shared FK naprieč AK).
	retCategory = "retention-exit-check"

	// retClusterID — kanonické UUID klastu (reálny bridge vyžaduje UUID).
	retClusterID = "22222222-2222-4222-8222-222222222222"

	// Kanonické UUID investigácií (pevné = idempotentný seed + deterministické
	// asserty naprieč behmi). A/D = closed (mazané), B/E = open (AK-2 guard).
	retInvA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	retInvB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	retInvD = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	retInvE = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"

	// retRetentionDays / retEventDays — DS-02 cutoffy (evidence 90 d, events 30 d).
	retRetentionDays = 90
	retEventDays     = 30
)

// retAnchor — deterministická kotva času. Všetky seed ts aj runRetentionOnce
// cutoffy sa odvodzujú od nej (AddDate), takže hranica old/fresh je presná a
// reprodukovateľná medzi behmi (žiadny time.Now v asserty logike).
var retAnchor = time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC)

// retFixedNow — zdroj času s PEVNOU hodnotou (retAnchor). runRetentionOnce ho
// používa na cutoff; pevná kotva = deterministické delenie old/fresh.
func retFixedNow() func() time.Time { return func() time.Time { return retAnchor } }

// retCutoffEvidence / retCutoffEvents — cutoffy odvodené od kotvy (tie isté
// hodnoty, aké počíta runRetentionOnce: start.AddDate(0,0,-days)).
func retCutoffEvidence() time.Time { return retAnchor.AddDate(0, 0, -retRetentionDays) }
func retCutoffEvents() time.Time   { return retAnchor.AddDate(0, 0, -retEventDays) }

// retOldTs / retFreshTs — seed timestampy relatívne od kotvy. old < cutoff (mazané
// pre closed), fresh > cutoff (chránené).
func retOldTs() time.Time   { return retAnchor.AddDate(0, 0, -100) }
func retFreshTs() time.Time { return retAnchor.AddDate(0, 0, -5) }

func TestRetentionExitCheck(t *testing.T) {
	dsn := retDBGate(t)
	retEnsureMigrated(t, dsn)

	env := &retEnv{root: t, dsn: dsn}
	env.assemble(t)
	retTruncate(t, env.pool)
	env.seedCluster(t)
	env.seedAK1(t) // A (closed, 6 old + 2 fresh + report), B (open, 4 old), 5 old + 2 fresh events

	t.Run("AK-1 happy", env.subAK1Happy)
	t.Run("AK-2 negative", env.subAK2Negative)
	t.Run("AK-3 idempotency", env.subAK3Idempotency)
	t.Run("AK-4 batch-perf", env.subAK4BatchPerf)
}

// -------------------------------------------------------------------- brána --

// retDBGate — DSN zásobne. Vetvy: GNOT_RETENTION_DB_DSN → externá DB (CI); docker
// dostupný → testcontainers (lokál); bez dockera + CI → t.Fatalf (pitfall note)
// bez dockera + lokál → SKIP. Sonda = goldenDBSkipReason (ten istý probe ako
// m2/m3/m4/perf testy).
func retDBGate(t *testing.T) string {
	t.Helper()

	if dsn := strings.TrimSpace(os.Getenv(retDSNEnv)); dsn != "" {
		t.Logf("%s nastavený — externá DB, testcontainers vynechané", retDSNEnv)
		return dsn
	}

	reason := goldenDBSkipReason(context.Background())
	if reason == "" {
		t.Log("docker daemon dostupný — lokálna cesta: testcontainers Postgres")
		return retStartPostgres(t)
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("%s nie je nastavený a docker nie je dostupný — retention exit brána sa nesmie skipnúť (PIT-2026-0076): %s. "+
			"V CI to nastavuje postgres service kontajner (job retention-exit-check v .gitlab-ci.yml).",
			retDSNEnv, reason)
	}
	t.Skipf("lokálny dev bez DB aj bez Dockera — retention exit brána nemá čo merať: %s", reason)
	return ""
}

// retStartPostgres — testcontainers vetva (kópia m4/golden, iné meno DB). Bez
// WithUsername/WithPassword → žiadny kredenčný literal v repozitári.
func retStartPostgres(t *testing.T) string {
	t.Helper()

	image := strings.TrimSpace(os.Getenv("GNOT_TEST_POSTGRES_IMAGE"))
	if image == "" {
		image = "postgres:17.10-alpine"
	}

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	ctr, err := postgres.Run(setupCtx, image,
		postgres.WithDatabase("gnothective_retention_test"),
		postgres.BasicWaitStrategies())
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

// retEnsureMigrated — aplikuj migrácie na DSN (test, nie externý správca DB) a
// over DVA nezávislé pohľady na rozsah: počet up-párov na DISKU a maximum embed
// FS (store.LatestMigration). Zhoda verzie s počtom súborov je parity kritérium.
func retEnsureMigrated(t *testing.T, dsn string) {
	t.Helper()

	upFiles, downFiles, cerr := retCountMigrationFiles()
	if cerr != nil {
		t.Fatalf("počet migračných súborov: %v", cerr)
	}
	if upFiles < retWantMigrations {
		t.Errorf("up.sql súborov = %d, zmrazený rozsah vyžaduje aspoň %d (000001..000026)", upFiles, retWantMigrations)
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

func retCountMigrationFiles() (up, down int, err error) {
	entries, rerr := os.ReadDir(retMigrationsDir)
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

// retEnv — zdieľaný stav brány. pool/repos/tel žijú na rodičovi (LIFO cleanup),
// aby prežili všetky štyri subtesty (postupné behy nad tým istým zásobníkom).
type retEnv struct {
	root  *testing.T
	dsn   string
	pool  *pgxpool.Pool
	repos store.Repos
	tel   *telemetry.Telemetry

	invAOld   []pgtype.UUID // AK-1: staré evidence A (6) — asserty v excerpt
	invAFresh []pgtype.UUID // AK-1: čerstvé evidence A (2)
	invBOld   []pgtype.UUID // AK-1/AK-2: staré evidence B (4, open)
}

// assemble — pool → repos → telemetria (montáž = main.serve vzor, zjednodušená
// pre one-shot job). Pool + tel žijú na rodičovi (LIFO).
func (e *retEnv) assemble(t *testing.T) {
	t.Helper()

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	pool, err := store.NewPool(setupCtx, store.Config{
		DatabaseURL:     e.dsn,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-retention-tests",
	})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	e.root.Cleanup(pool.Close)
	e.pool = pool
	e.repos = store.NewRepos(pool)

	tel, terr := telemetry.Init(context.Background(), testTelConfig(), telemetry.WithoutGlobalRegistration())
	if terr != nil {
		t.Fatalf("telemetry.Init: %v", terr)
	}
	e.tel = tel
	e.root.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	t.Logf("zásobník zostavený (repos nad poolom, application_name gnothective-retention-tests)")
}

// runOnce — zostaví retentionDeps nad spoločným zásobníkom a spustí REÁLNE jadro
// runRetentionOnce (bez exec). now je injektované (test = retAnchor, determinizmus).
func (e *retEnv) runOnce(t *testing.T, batch int32, now func() time.Time) (retentionSummary, int) {
	t.Helper()

	metrics, err := telemetry.NewMetrics(e.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	d := retentionDeps{
		ctx:      context.Background(),
		repos:    e.repos,
		deleted:  metrics.RetentionDeletedTotal,
		errs:     metrics.RetentionErrorsTotal,
		duration: metrics.RetentionDurationSeconds,
		logger:   discardLogger(),
		cfg:      retentionConfig{RetentionDays: retRetentionDays, EventRetentionDays: retEventDays, Batch: batch},
	}
	return runRetentionOnce(d, now)
}

// ------------------------------------------------------------------- sadanie --

// seedCluster — shared klaster (idempotentné Get-before-Create, pevné UUID).
func (e *retEnv) seedCluster(t *testing.T) {
	t.Helper()
	id := store.MustParseUUID(retClusterID)
	if _, err := e.repos.Clusters.Get(context.Background(), id); err == nil {
		return
	}
	if err := e.repos.Clusters.Create(context.Background(), store.ProblemCluster{
		ID:        id,
		Category:  retCategory,
		CreatedAt: retAnchor,
		UpdatedAt: retAnchor,
	}); err != nil {
		t.Fatalf("seed cluster: %v", err)
	}
}

// seedInvestigation — jedna investigácia (closed/open) + voliteľný report (1:1).
// Otvorená investigácia report NEmá (AK-2: žiadny merge pre open).
func (e *retEnv) seedInvestigation(t *testing.T, invID, state string, withReport bool) {
	t.Helper()
	clusterID := store.MustParseUUID(retClusterID)
	inv := store.MustParseUUID(invID)
	if _, err := e.pool.Exec(t.Context(),
		`INSERT INTO investigation (id, problem_cluster_id, state) VALUES ($1, $2, $3)`,
		inv, clusterID, state); err != nil {
		t.Fatalf("seed investigation %s (%s): %v", invID, state, err)
	}
	if !withReport {
		return
	}
	if _, err := e.pool.Exec(t.Context(),
		`INSERT INTO report (id, investigation_id, root_cause_status, confidence, markdown, "json", verifier_verdict, quorum_degraded, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9)`,
		store.NewID(), inv, "PROVEN", nil, "AK root cause markdown", `{}`, nil, false, retAnchor); err != nil {
		t.Fatalf("seed report %s: %v", invID, err)
	}
}

// seedEvidenceRows — N evidence riadkov investigácie (store.NewID UUID, trackované).
func (e *retEnv) seedEvidenceRows(t *testing.T, invID string, n int, ts time.Time) []pgtype.UUID {
	t.Helper()
	inv := store.MustParseUUID(invID)
	ids := make([]pgtype.UUID, 0, n)
	for i := 0; i < n; i++ {
		id := store.NewID()
		ids = append(ids, id)
		if _, err := e.pool.Exec(t.Context(),
			`INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash)
			 VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)`,
			id, inv, "retention_probe", "q", ts, `{"k":"v"}`, "retention-hash"); err != nil {
			t.Fatalf("seed evidence %s: %v", invID, err)
		}
	}
	return ids
}

// seedBulkEvidence — n evidence riadkov hromadným INSERT ... SELECT (generate_series),
// deterministické UUID z série. ID = prvých 20 hex investigácie (replace '-'
// → 32-hex, left 20) + lpad(i,12,'0'): unikátne MEDZI investigáciami aj v rámci
// jednej (AK-4 sadí D aj E naraz, fixný prefix by kolidoval na evidence_pkey),
// deterministické, bez gen_random_uuid.
func (e *retEnv) seedBulkEvidence(t *testing.T, invID string, n int, ts time.Time) {
	t.Helper()
	inv := store.MustParseUUID(invID)
	if _, err := e.pool.Exec(t.Context(),
		`INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash)
		 SELECT (left(replace($4, '-', ''), 20) || lpad(s.i::text, 12, '0'))::uuid, $1, 'bulk', 'q', $2, '{}'::jsonb, 'bulk-hash'
		 FROM generate_series(1, $3) s(i)`,
		inv, ts, n, invID); err != nil {
		t.Fatalf("seed bulk evidence %s (%d): %v", invID, n, err)
	}
}

// seedEvents — n orbit_event riadkov (store.NewID UUID, trackované). dedup_hash
// je NOT NULL + unique index (000021) → unikátny per riadok (vlastné UUID),
// nie fixný literal (inak by druhý riadok spadol na unique-index kolízii).
func (e *retEnv) seedEvents(t *testing.T, n int, ts time.Time) []pgtype.UUID {
	t.Helper()
	ids := make([]pgtype.UUID, 0, n)
	for i := 0; i < n; i++ {
		id := store.NewID()
		ids = append(ids, id)
		if _, err := e.pool.Exec(t.Context(),
			`INSERT INTO orbit_event (id, ts, flow, flow_type, source, raw, fingerprint, severity, dedup_hash, truncated)
			 VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9, $10)`,
			id, ts, "retention_flow", "condition", "src", `{"k":"v"}`, "fp", "low", id.String(), false); err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}
	return ids
}

// seedAK1 — A (closed: 6 old + 2 fresh + report), B (open: 4 old), 5 old + 2 fresh events.
func (e *retEnv) seedAK1(t *testing.T) {
	t.Helper()
	e.seedInvestigation(t, retInvA, "closed", true)
	e.seedInvestigation(t, retInvB, "new", false) // open (state='new' ≠ closed)
	e.invAOld = e.seedEvidenceRows(t, retInvA, 6, retOldTs())
	e.invAFresh = e.seedEvidenceRows(t, retInvA, 2, retFreshTs())
	e.invBOld = e.seedEvidenceRows(t, retInvB, 4, retOldTs())
	e.seedEvents(t, 5, retOldTs())
	e.seedEvents(t, 2, retFreshTs())
}

// ----------------------------------------------------------------- subtesty --

// subAK1Happy — AC1: closed so starou evidenciou → excerpt materializovaný, old
// evidence zmazané, fresh chránené, open B nedotknutá, old events zmazané.
func (e *retEnv) subAK1Happy(t *testing.T) {
	start := time.Now()
	s, code := e.runOnce(t, retDefaultBatch, retFixedNow())
	elapsed := time.Since(start)

	if code != 0 {
		t.Fatalf("exit code = %d, očakávame 0 (ErrCount=%d)", code, s.ErrCount)
	}
	if s.DeletedEvidence != 6 {
		t.Errorf("DeletedEvidence = %d, očakávam 6 (A old, closed)", s.DeletedEvidence)
	}
	if s.DeletedEvents != 5 {
		t.Errorf("DeletedEvents = %d, očakávam 5 (old events > 30 d)", s.DeletedEvents)
	}
	if s.ErrCount != 0 {
		t.Errorf("ErrCount = %d, očakávam 0", s.ErrCount)
	}
	if elapsed >= 30*time.Second {
		t.Errorf("elapsed = %v, očakávam < 30s", elapsed)
	}

	invA := store.MustParseUUID(retInvA)
	invB := store.MustParseUUID(retInvB)
	cutEv := retCutoffEvidence()

	// A: old evidence PREČ (6 zmazaných), fresh OSTÁVA (2).
	if n := retCountEvidenceCmp(t, e.pool, invA, cutEv, true); n != 0 {
		t.Errorf("A old evidence rows = %d, očakávam 0 (zmazané DS-02)", n)
	}
	if n := retCountEvidenceCmp(t, e.pool, invA, cutEv, false); n != 2 {
		t.Errorf("A fresh evidence rows = %d, očakávam 2 (chránené)", n)
	}
	// B: old evidence OSTÁVA (4) — open, AK-2 guard; report B absentuje.
	if n := retCountEvidenceCmp(t, e.pool, invB, cutEv, true); n != 4 {
		t.Errorf("B old evidence rows = %d, očakávam 4 (open → NEmazané, AK-2)", n)
	}
	if n := retReportCount(t, e.pool, invB); n != 0 {
		t.Errorf("B report rows = %d, očakávam 0 (open → žiadny report merge)", n)
	}
	// A report.json evidence_excerpts OBSAHUJE každé staré ID (materialize pred delete).
	for _, id := range e.invAOld {
		if !retExcerptHasEvidence(t, e.pool, invA, id) {
			t.Errorf("A report.json evidence_excerpts NEobsahuje staré evidence_id %s (materialize bežal pred delete)", id)
		}
	}
	// events: old PREČ (5), fresh OSTÁVA (2).
	cutEvt := retCutoffEvents()
	if n := retCountEventsCmp(t, e.pool, cutEvt, true); n != 0 {
		t.Errorf("old events rows = %d, očakávam 0 (zmazané > 30 d)", n)
	}
	if n := retCountEventsCmp(t, e.pool, cutEvt, false); n != 2 {
		t.Errorf("fresh events rows = %d, očakávam 2 (chránené)", n)
	}

	t.Logf("AK-1 happy: deleted_evidence=%d deleted_events=%d investigations=%d elapsed=%v (A old preč, fresh+open B chránené, excerpt materializovaný)",
		s.DeletedEvidence, s.DeletedEvents, s.Investigations, elapsed)
}

// subAK2Negative — AC2: druhý beh nad AK-1 zásobníkom. Otvorená B si podrží
// evidence (4), žiadny report merge; closed A už nemá old evidence → 0 delete;
// exit ok (idempotencia voči už vyčistenej closed množine).
func (e *retEnv) subAK2Negative(t *testing.T) {
	s, code := e.runOnce(t, retDefaultBatch, retFixedNow())
	if code != 0 {
		t.Fatalf("exit code = %d, očakávame 0 (ErrCount=%d)", code, s.ErrCount)
	}
	if s.DeletedEvidence != 0 {
		t.Errorf("druhý beh DeletedEvidence = %d, očakávam 0 (A už nemá old evidence, B je open)", s.DeletedEvidence)
	}
	if s.DeletedEvents != 0 {
		t.Errorf("druhý beh DeletedEvents = %d, očakávam 0 (old events už zmazané)", s.DeletedEvents)
	}

	invB := store.MustParseUUID(retInvB)
	cutEv := retCutoffEvidence()
	// B old evidence stále 4 (open → DS-02 guard: state='closed' filter).
	if n := retCountEvidenceCmp(t, e.pool, invB, cutEv, true); n != 4 {
		t.Errorf("B old evidence po druhom behu = %d, očakávam 4 (open → NEmazané)", n)
	}
	// B report stále absentuje (žiadny merge pre open investigáciu).
	if n := retReportCount(t, e.pool, invB); n != 0 {
		t.Errorf("B report rows po druhom behu = %d, očakávam 0 (open → žiadny merge)", n)
	}

	t.Logf("AK-2 negative: druhý beh deleted_evidence=%d deleted_events=%d; B open podržala 4 old evidence, report absentuje",
		s.DeletedEvidence, s.DeletedEvents)
}

// subAK3Idempotency — AC3: ďalší beh → exit ok, 0 delete, report.json
// evidence_excerpts identický (idempotentný overwrite, nie duplicita).
func (e *retEnv) subAK3Idempotency(t *testing.T) {
	invA := store.MustParseUUID(retInvA)
	before := retExcerptJSON(t, e.pool, invA)

	s, code := e.runOnce(t, retDefaultBatch, retFixedNow())
	if code != 0 {
		t.Fatalf("exit code = %d, očakávame 0 (ErrCount=%d)", code, s.ErrCount)
	}
	if s.DeletedEvidence != 0 || s.DeletedEvents != 0 {
		t.Errorf("tretí beh deleted_evidence=%d deleted_events=%d, očakávam 0/0 (idempotencia)", s.DeletedEvidence, s.DeletedEvents)
	}

	after := retExcerptJSON(t, e.pool, invA)
	if before != after {
		t.Errorf("report.json evidence_excerpts sa zmenil medzi behmi (nie idempotentný overwrite):\n pred=%s\n po =%s", before, after)
	}

	t.Logf("AK-3 idempotency: tretí beh deleted_evidence=%d deleted_events=%d; excerpt identický (%d bytes)",
		s.DeletedEvidence, s.DeletedEvents, len(after))
}

// subAK4BatchPerf — AC4: uzavretá D s 10 000 old evidence → beh < 30 s, všetko
// zmazané (batch 500 = 20 iterácií); open E si podrží 10 old evidence.
func (e *retEnv) subAK4BatchPerf(t *testing.T) {
	e.seedInvestigation(t, retInvD, "closed", true)
	e.seedInvestigation(t, retInvE, "new", false) // open
	invD := store.MustParseUUID(retInvD)
	invE := store.MustParseUUID(retInvE)
	e.seedBulkEvidence(t, retInvD, 10000, retOldTs())
	e.seedBulkEvidence(t, retInvE, 10, retOldTs())

	start := time.Now()
	s, code := e.runOnce(t, retDefaultBatch, retFixedNow())
	elapsed := time.Since(start)

	if code != 0 {
		t.Fatalf("exit code = %d, očakávame 0 (ErrCount=%d)", code, s.ErrCount)
	}
	if s.DeletedEvidence != 10000 {
		t.Errorf("DeletedEvidence = %d, očakávam 10000 (D closed, 10 000 old)", s.DeletedEvidence)
	}
	if elapsed >= 30*time.Second {
		t.Errorf("elapsed = %v, očakávam < 30s (batch=500, ~20 iterácií pre 10 000 riadkov)", elapsed)
	}
	// E open: 10 old evidence OSTÁVA (AK-2 guard).
	if n := retCountEvidenceCmp(t, e.pool, invE, retCutoffEvidence(), true); n != 10 {
		t.Errorf("E old evidence rows = %d, očakávam 10 (open → NEmazané)", n)
	}
	// D closed: všetkých 10 000 old evidence PREČ.
	if n := retCountEvidenceCmp(t, e.pool, invD, retCutoffEvidence(), true); n != 0 {
		t.Errorf("D old evidence rows po behu = %d, očakávam 0 (closed, všetky zmazané)", n)
	}

	t.Logf("AK-4 batch-perf: 10 000 evidence zmazaných za %v (batch=500); open E podržala 10 old evidence", elapsed)
}

// ---------------------------------------------------------- query pomôcky ------
// Všetky dotazy sú konštanty (žiadny fmt do SQL — gosec G201/G202 čistý).

// retCountEvidenceCmp — count evidence investigácie old (ts<cutoff) alebo fresh
// (ts>=cutoff). old=true → "<", old=false → ">=".
func retCountEvidenceCmp(t *testing.T, pool *pgxpool.Pool, inv pgtype.UUID, cutoff time.Time, old bool) int64 {
	t.Helper()
	q := "SELECT count(*) FROM evidence WHERE investigation_id=$1 AND ts < $2"
	if !old {
		q = "SELECT count(*) FROM evidence WHERE investigation_id=$1 AND ts >= $2"
	}
	var n int64
	if err := pool.QueryRow(t.Context(), q, inv, cutoff).Scan(&n); err != nil {
		t.Fatalf("count evidence (%s): %v", inv, err)
	}
	return n
}

// retCountEventsCmp — count orbit_event old (ts<cutoff) alebo fresh (ts>=cutoff).
func retCountEventsCmp(t *testing.T, pool *pgxpool.Pool, cutoff time.Time, old bool) int64 {
	t.Helper()
	q := "SELECT count(*) FROM orbit_event WHERE ts < $1"
	if !old {
		q = "SELECT count(*) FROM orbit_event WHERE ts >= $1"
	}
	var n int64
	if err := pool.QueryRow(t.Context(), q, cutoff).Scan(&n); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}

// retReportCount — počet report riadkov investigácie (1:1; 0 = report absent).
func retReportCount(t *testing.T, pool *pgxpool.Pool, inv pgtype.UUID) int64 {
	t.Helper()
	const q = "SELECT count(*) FROM report WHERE investigation_id=$1"
	var n int64
	if err := pool.QueryRow(t.Context(), q, inv).Scan(&n); err != nil {
		t.Fatalf("count report: %v", err)
	}
	return n
}

// retExcerptHasEvidence — true, ak report.json investigácie obsahuje
// evidence_excerpts položku s daným evidence_id (materialize pred delete dôkaz).
func retExcerptHasEvidence(t *testing.T, pool *pgxpool.Pool, inv pgtype.UUID, evidenceID pgtype.UUID) bool {
	t.Helper()
	const q = `SELECT count(*) FROM report r, jsonb_array_elements(r."json"->'evidence_excerpts') x
		WHERE r.investigation_id=$1 AND x->>'evidence_id'=$2`
	var n int64
	if err := pool.QueryRow(t.Context(), q, inv, evidenceID).Scan(&n); err != nil {
		t.Fatalf("excerpt has evidence: %v", err)
	}
	return n > 0
}

// retExcerptJSON — kanonická JSON forma report.json investigácie (porovnanie
// idempotencie: identická reprezentácia = idempotentný overwrite).
func retExcerptJSON(t *testing.T, pool *pgxpool.Pool, inv pgtype.UUID) string {
	t.Helper()
	const q = `SELECT "json" FROM report WHERE investigation_id=$1`
	var raw []byte
	if err := pool.QueryRow(t.Context(), q, inv).Scan(&raw); err != nil {
		t.Fatalf("read report json: %v", err)
	}
	// kanonizácia: re-marshal (odstráni rozdiely v whitespace/poradí kľúčov).
	var canonical map[string]json.RawMessage
	if err := json.Unmarshal(raw, &canonical); err != nil {
		t.Fatalf("unmarshal report json: %v (%s)", err, string(raw))
	}
	out, err := json.Marshal(canonical)
	if err != nil {
		t.Fatalf("remarshal report json: %v", err)
	}
	return string(out)
}

// retTruncate — čistý zásobník pred sadaním (robustnosť proti lokálnym rerunom
// na tom istom testcontainers DB). RESTART IDENTITY CASCADE rekurzívne vyčistí
// E-03b→E-04→E-05/E-07 + E-01.
func retTruncate(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	const q = "TRUNCATE evidence, report, investigation, problem_cluster_member, problem_cluster, orbit_event RESTART IDENTITY CASCADE"
	if _, err := pool.Exec(context.Background(), q); err != nil {
		t.Fatalf("truncate: %v", err)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
