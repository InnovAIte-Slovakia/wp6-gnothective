// Testovací harness perzistentnej vrstvy (requirement).
//
// Jeden testcontainers postgres beží pre celý balík testov balíka store_test,
// v ňom dve databázové objekty:
//
//	gnothective_test     — migrovaná schéma, CRUD round-tripy (repo_crud_test.go)
//	gnothective_mig_test — prázdna DB, cyklus up/down/up (migrate_test.go)
//
// Migrácie MUSIA bežať na vlastnej DB, lebo migrate down schému zničí —
// inak by sa migračné a CRUD testy v jednom balíku navzájom zrážali.
//
// Docker nie je tvrdá závislosť: ak CLI/daemon nie je k dispozícii (CI
// apko image bez docker socku), TestMain všetky DB testy preskočí (t.Skip),
// niežeby ich pokazil. Dôvod skipu ide na stderr, aby bol viditeľný v logu CI.
//
// DSN sa NIKDY nevypisuje (AGENTS.md §Git/Issues — DSN nikdy do logu);
// do logu idú iba mená databáz a verzie schémy.
package store_test

import (
	"context"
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

const (
	// EnvTestPostgresImage — prepínač obrazu Postgresu pre testy (default:
	// overená verzia lokálneho deva; air-gapped runner si nastaví zrkadlo).
	EnvTestPostgresImage = "GNOT_TEST_POSTGRES_IMAGE"

	// EnvTestDBDSN — externý Postgres pre testy: ak je nastavený, harness sa
	// pripojí priamo na daný DSN a obíde docker-probe aj testcontainers (CI
	// service so superuserom, lokálny dev vlastný container). Nenastavený =
	// pôvodné správanie (docker → testcontainers → dokumentovaný skip). DSN sa
	// do logu NIKDY nevypisuje (AGENTS.md §Git/Issues).
	EnvTestDBDSN = "GNOT_TEST_DB_DSN"

	// defaultTestPostgresImage — presne tá verzia, na ktorej bola schéma
	// overená. Testy nesmú závisieť od "latest".
	defaultTestPostgresImage = "postgres:17.10-alpine"

	// testDatabase — DB s migrovanou schémou pre CRUD testy.
	testDatabase = "gnothective_test"
	// migrationTestDatabase — prázdna DB pre cyklus migrácií.
	migrationTestDatabase = "gnothective_mig_test"

	// dockerProbeTimeout — strop na zistenie, či je docker daemon nažive.
	dockerProbeTimeout = 20 * time.Second
	// setupTimeout — strop na stiahnutie obrazu + naštartovanie + migrácie.
	setupTimeout = 8 * time.Minute
	// testTxTimeout — strop na jeden zásah testu (ladí zavesenie na DDL zámku).
	testTxTimeout = 30 * time.Second
)

var (
	// dbUnavailable — neprázdne = dôvod, prečo nie je DB k dispozícii;
	// všetky DB testy naň reagujú t.Skip, nie t.Fail.
	dbUnavailable string

	// testDSN — DSN na testDatabase (plná migrovaná schéma).
	testDSN string
	// migrationDSN — DSN na migrationTestDatabase (na začiatku prázdna).
	migrationDSN string

	testPool    *pgxpool.Pool
	pgContainer *postgres.PostgresContainer
)

// TestMain — postaví DB (ak sa dá), spustí testy, vždy uprace. Exit code sa
// vracia cez runTests, aby defer cancel() behal aj pred samotným exitom
// (gocritic exitAfterDefer).
func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests — telo TestMain; vracia exit code, ktorý TestMain predá os.Exit.
func runTests(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	// Externý DSN (GNOT_TEST_DB_DSN) má prednosť pred docker-probe: ak je
	// nastavený, pripojí sa priamo naň a testcontainers sa vôbec nespustí.
	// Chyba pripojenia/objavu je fatálna (návrat 1), nie skip — integračná
	// brána MUSÍ zlyhať, nie ticho prejsť (pitfall note).
	if dsn := strings.TrimSpace(os.Getenv(EnvTestDBDSN)); dsn != "" {
		if err := setupExternalDatabase(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "store_test: externý DSN zlyhal: %v\n", err)
			teardownDatabase(context.Background())
			return 1
		}
	} else if reason := dockerUnavailableReason(ctx); reason != "" {
		dbUnavailable = reason
		fmt.Fprintf(os.Stderr, "store_test: DB testy preskočené — %s\n", reason)
	} else if err := setupDatabase(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "store_test: nastavenie DB zlyhalo: %v\n", err)
		teardownDatabase(context.Background())
		return 1
	}

	code := m.Run()
	teardownDatabase(context.Background())
	return code
}

// dockerUnavailableReason — "" = docker je použiteľný, inak dôvod na skip.
// Sonduje sa docker CLI (nie priamo sock): testcontainers by bez CLI mohol
// fungovať tiež, ale laditeľný dôvod skipu v CI je dôležitejší.
func dockerUnavailableReason(ctx context.Context) string {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return "docker CLI nie je v PATH"
	}
	probeCtx, cancel := context.WithTimeout(ctx, dockerProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, bin, "version", "--format", "{{.Server.Version}}").CombinedOutput()
	if err != nil {
		return fmt.Sprintf("docker daemon neodpovedal (%s): %v", strings.TrimSpace(string(out)), err)
	}
	return ""
}

// setupDatabase — container + dve DB + schéma pre CRUD testy.
func setupDatabase(ctx context.Context) error {
	image := strings.TrimSpace(os.Getenv(EnvTestPostgresImage))
	if image == "" {
		image = defaultTestPostgresImage
	}

	// Bez WithUsername/WithPassword → modul použije svoje (testcontainers)
	// defaultné kredentály, takže v repozitári nie je žiadny hardcoded
	// heslový literal (gitleaks, §7).
	ctr, err := postgres.Run(ctx, image,
		postgres.WithDatabase(testDatabase),
		postgres.BasicWaitStrategies(),
	)
	if ctr != nil {
		pgContainer = ctr
	}
	if err != nil {
		return fmt.Errorf("spusti postgres container (obraz %s): %w", image, err)
	}

	baseDSN, err := ctr.ConnectionString(ctx, "sslmode=disable", "timezone=UTC")
	if err != nil {
		return fmt.Errorf("connection string: %w", err)
	}
	testDSN = baseDSN

	if err := createDatabase(ctx, baseDSN, migrationTestDatabase); err != nil {
		return err
	}
	migrationDSN, err = swapDatabase(baseDSN, migrationTestDatabase)
	if err != nil {
		return err
	}

	// Schému pre CRUD testy nahraj tou istou cestou ako produkčný migrate
	// (store.MigrateUp), nie ručným SQL.
	version, err := store.MigrateUp(baseDSN)
	if err != nil {
		return fmt.Errorf("migrate up %s: %w", testDatabase, err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		return fmt.Errorf("latest migrácia: %w", err)
	}
	if version != latest {
		return fmt.Errorf("migrate up skončil na verzii %d, očakávaná %d", version, latest)
	}

	pool, err := store.NewPool(ctx, store.Config{
		DatabaseURL:     baseDSN,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-tests",
	})
	if err != nil {
		return fmt.Errorf("pool: %w", err)
	}
	testPool = pool
	fmt.Fprintf(os.Stderr, "store_test: postgres %s pripravený (DB %s + %s, schéma v%d)\n",
		image, testDatabase, migrationTestDatabase, version)
	return nil
}

// setupExternalDatabase — externý Postgres cez GNOT_TEST_DB_DSN; obíde
// docker-probe aj testcontainers (CI service so superuserom, lokálny dev
// vlastný container). Dve DB ako setupDatabase: primárna (DSN ako daný) sa
// migruje na CRUD/outbox testy, druhá (migrationTestDatabase) vznikne cez
// CREATE DATABASE pre migračný cyklus a ostane prázdna — rovnaký invariant
// ako testcontainers cesta (L117-179).
func setupExternalDatabase(ctx context.Context) error {
	dsn := strings.TrimSpace(os.Getenv(EnvTestDBDSN))
	if dsn == "" {
		return fmt.Errorf("%s je prázdny", EnvTestDBDSN)
	}

	// Primárna DB = DSN ako daný; schéma pre CRUD/outbox testy (testPool).
	testDSN = dsn

	// Druhá DB pre migračný cyklus: CREATE DATABASE, idempotné — na
	// perzistentnom CI serveri už môže existovať z predchádzajúceho behu
	// (setupDatabase to nerieši, lebo testcontainers je vždy čerstvý).
	if err := createDatabaseIfNotExists(ctx, dsn, migrationTestDatabase); err != nil {
		return err
	}

	var err error
	migrationDSN, err = swapDatabase(dsn, migrationTestDatabase)
	if err != nil {
		return err
	}

	// Schému pre CRUD testy nahraj tou istou cestou ako produkčný migrate
	// (store.MigrateUp), nie ručným SQL — rovnako ako setupDatabase.
	version, err := store.MigrateUp(testDSN)
	if err != nil {
		return fmt.Errorf("migrate up (externý DSN): %w", err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		return fmt.Errorf("latest migrácia: %w", err)
	}
	if version != latest {
		return fmt.Errorf("migrate up skončil na verzii %d, očakávaná %d", version, latest)
	}

	pool, err := store.NewPool(ctx, store.Config{
		DatabaseURL:     testDSN,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-tests",
	})
	if err != nil {
		return fmt.Errorf("pool: %w", err)
	}
	testPool = pool
	fmt.Fprintf(os.Stderr, "store_test: externý postgres pripravený (DB %s + %s, schéma v%d)\n",
		testDatabase, migrationTestDatabase, version)
	return nil
}

// createDatabase — vytvorí databázu mimo transakcie (CREATE DATABASE je
// top-level príkaz). Meno je konštanta tohto súboru, nikdy vstup z prostredia.
func createDatabase(ctx context.Context, adminDSN, name string) error {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return fmt.Errorf("connect na vytvorenie %s: %w", name, err)
	}
	defer func() { _ = conn.Close(ctx) }()

	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		return fmt.Errorf("create database %s: %w", name, err)
	}
	return nil
}

// createDatabaseIfNotExists — CREATE DATABASE s idempotenciou (connect-if-exists):
// na rozdiel od createDatabase (čistý CREATE DATABASE pre čerstvý testcontainers)
// tá znesie, že DB na perzistentnom CI serveri už existuje z predchádzajúceho behu.
func createDatabaseIfNotExists(ctx context.Context, adminDSN, name string) error {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return fmt.Errorf("connect na vytvorenie %s: %w", name, err)
	}
	defer func() { _ = conn.Close(ctx) }()

	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return fmt.Errorf("check existencia %s: %w", name, err)
	}
	if !exists {
		if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
			return fmt.Errorf("create database %s: %w", name, err)
		}
	}
	return nil
}

// swapDatabase — vymení databázu v DSN (host/port/kredentály ostávajú).
func swapDatabase(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse DSN: %w", err)
	}
	u.Path = "/" + name
	return u.String(), nil
}

// teardownDatabase — uvoľní pool aj container (aj po neúspešnom sete).
func teardownDatabase(ctx context.Context) {
	if testPool != nil {
		testPool.Close()
		testPool = nil
	}
	if pgContainer != nil {
		termCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if err := pgContainer.Terminate(termCtx); err != nil {
			fmt.Fprintf(os.Stderr, "store_test: terminate container zlyhal: %v\n", err)
		}
		pgContainer = nil
	}
}

// requirePool — DB test: skip bez Dockera, inak zdieľaný pool.
func requirePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if dbUnavailable != "" {
		t.Skipf("Docker/Postgres nedostupný: %s", dbUnavailable)
	}
	if testPool == nil {
		t.Fatal("pool nie je inicializovaný (TestMain nedokončil setup)")
	}
	return testPool
}

// requireMigrationDSN — migračný test: skip bez Dockera, inak DSN na prázdnu DB.
func requireMigrationDSN(t *testing.T) string {
	t.Helper()
	if dbUnavailable != "" {
		t.Skipf("Docker/Postgres nedostupný: %s", dbUnavailable)
	}
	if migrationDSN == "" {
		t.Fatal("migrationDSN nie je inicializovaný (TestMain nedokončil setup)")
	}
	return migrationDSN
}

// withTx — spustí fn vo vlastnej transakcii a tú na konci VRATÍ (rollback).
// Izolácia per test: CRUD testy sa navzájom nevidia, ich poradie je
// ľubovoľné a zdieľaný pool ostáva čistý. Navyše to overuje, že repository
// fungujú aj nad pgx.Tx, nie iba nad poolom (kontrakt store.DB).
func withTx(t *testing.T, fn func(ctx context.Context, db store.DB) error) {
	t.Helper()
	pool := requirePool(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			t.Errorf("rollback: %v", rbErr)
		}
	}()

	if err := fn(ctx, tx); err != nil {
		t.Fatalf("testované operácie zlyhali: %v", err)
	}
}

// withTxWantErr — cesta, kde od DB OČAKÁVAME chybu (CHECK, FK, jedinečnosť).
// Chyba v PG zruší celú transakciu, preto musí mať vlastnú tx a tá sa zahodí
// — nikdy sa nesmie ďalej použiť. wantSub je podreťazec hlášky, ktorý
// zmysluplne odlíši očakávané porušenie obmedzenia od náhody.
func withTxWantErr(t *testing.T, wantSub string, fn func(ctx context.Context, db store.DB) error) {
	t.Helper()
	pool := requirePool(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	err = fn(ctx, tx)
	if err == nil {
		t.Fatalf("očakávaná chyba obsahujúca %q, nameraná: nil", wantSub)
	}
	if !strings.Contains(err.Error(), wantSub) {
		t.Fatalf("chyba neobsahuje %q: %v", wantSub, err)
	}
	t.Logf("očakávané narušenie obmedzenia: %v", err)
}

// withCommittedTx — COMMIT-persistencia namiesto rollbacku: write vo vlastnej
// transakcii, po úspechu COMMIT, potom verify prečítaním priamo z poolu. Na
// rozdiel od withTx (tá vždy vracia späť) tým dokazuje skutočnú perzistenciu —
// commitnuté riadky sú viditeľné aj mimo pôvodnej transakcie, nielen v nej.
// Používa sa na Write→Commit→re-read páry (perzistencia po commite, nie len
// v rámci tx); write aj verify dostávajú vlastný kontext s testTxTimeout.
func withCommittedTx(t *testing.T,
	write func(ctx context.Context, db store.DB) error,
	verify func(ctx context.Context, db store.DB) error,
) {
	t.Helper()
	pool := requirePool(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := write(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("write v committed tx zlyhal: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if err := verify(ctx, pool); err != nil {
		t.Fatalf("overenie perzistencie z poolu zlyhalo: %v", err)
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
