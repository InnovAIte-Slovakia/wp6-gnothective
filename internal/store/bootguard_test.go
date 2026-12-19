// Boot guard migrácií pri štarte (S-M1, review finding): Version vs
// LatestMigration() — fail-fast pri dirty/behind/ahead, auto-up len s
// GNOT_MIGRATE_ON_BOOT=true. AK-1 (nikdy ticho) + AK-4 simulácia (stará
// schéma + nový guard = prázdna DB, auto-up na latest).
//
// Každý test má vlastnú databázu na tom istom serveri ako migrationTestDatabase
// a pred behom si resetuje schému — opakovateľné aj na perzistentnom CI
// serveri (GNOT_TEST_DB_DSN).
package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	bootguardDBLatest = "gnothective_bootguard_latest"
	bootguardDBBehind = "gnothective_bootguard_behind"
	bootguardDBAuto   = "gnothective_bootguard_auto"
	bootguardDBAhead  = "gnothective_bootguard_ahead"
	bootguardDBDirty  = "gnothective_bootguard_dirty"

	bootguardDBVersionFail = "gnothective_bootguard_version_fail"
)

// bootguardDB — izolovaná prázdna DB (bez verzovacej tabuľky) na serveri
// migračných testov; reset schémy robí test idempotentný.
func bootguardDB(t *testing.T, name string) string {
	t.Helper()
	base := requireMigrationDSN(t)

	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	if err := createDatabaseIfNotExists(ctx, base, name); err != nil {
		t.Fatalf("príprava DB %s: %v", name, err)
	}
	dsn, err := swapDatabase(base, name)
	if err != nil {
		t.Fatalf("DSN pre %s: %v", name, err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect %s: %v", name, err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public"); err != nil {
		t.Fatalf("reset schémy %s: %v", name, err)
	}
	return dsn
}

// bootguardEnv — prostredie pre guard: migračné DSN + prepínač auto-up.
// Runtime DSN sa explicitne vyprázdňuje, aby fallback nemaskoval chybu.
func bootguardEnv(t *testing.T, dsn string, migrateOnBoot bool) {
	t.Helper()
	t.Setenv(store.EnvMigrationDatabaseURL, dsn)
	t.Setenv(store.EnvDatabaseURL, "")
	if migrateOnBoot {
		t.Setenv(store.EnvMigrateOnBoot, "true")
		return
	}
	t.Setenv(store.EnvMigrateOnBoot, "false")
}

// bootguardVersion — verzia + dirty priamo z DB (nezávisle od guardu).
func bootguardVersion(t *testing.T, dsn string) (uint, bool) {
	t.Helper()
	mg, err := store.NewMigrator(dsn)
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer func() { _ = mg.Close() }()
	version, dirty, err := mg.Version()
	if err != nil {
		t.Fatalf("Version: %v", err)
	}
	return version, dirty
}

// bootguardSetVersionRow — simuluje stav schémy vo verzovacej tabuľke
// ("ahead" = verzia mimo embed FS, "dirty" = neukončená migrácia).
func bootguardSetVersionRow(t *testing.T, dsn string, version uint, dirty bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect (version row): %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	table := pgx.Identifier{store.MigrationsTable}.Sanitize()
	tag, err := conn.Exec(ctx, "UPDATE "+table+" SET version = $1, dirty = $2", int64(version), dirty)
	if err != nil {
		t.Fatalf("UPDATE %s: %v", store.MigrationsTable, err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("UPDATE %s zasiahol %d riadkov, očakávaný 1", store.MigrationsTable, tag.RowsAffected())
	}
}

// TestBootMigrateGuardSchemaAtLatest — verzia == latest → nil (zdravý štart).
func TestBootMigrateGuardSchemaAtLatest(t *testing.T) {
	dsn := bootguardDB(t, bootguardDBLatest)
	if _, err := store.MigrateUp(dsn); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	bootguardEnv(t, dsn, false)

	if err := store.BootMigrateGuard(); err != nil {
		t.Fatalf("guard na latest musí prejsť, dostal: %v", err)
	}
}

// TestBootMigrateGuardFailsFastWhenBehind — verzia < latest bez auto-up:
// chyba musí obsahovať OBE verzie aj návod (AK-1: nikdy ticho).
func TestBootMigrateGuardFailsFastWhenBehind(t *testing.T) {
	dsn := bootguardDB(t, bootguardDBBehind) // prázdna DB = verzia 0
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("LatestMigration: %v", err)
	}
	bootguardEnv(t, dsn, false)

	guardErr := store.BootMigrateGuard()
	if guardErr == nil {
		t.Fatal("guard na zastaranej schéme musí zlyhať (fail-fast)")
	}
	msg := guardErr.Error()
	for _, want := range []string{
		"schema version 0",
		fmt.Sprintf("requires %d", latest),
		store.EnvMigrateOnBoot,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("chyba neobsahuje %q: %v", want, msg)
		}
	}
	if version, _ := bootguardVersion(t, dsn); version != 0 {
		t.Errorf("guard bez auto-up zmenil verziu na %d, očakávaná 0", version)
	}
}

// TestBootMigrateGuardAutoUpWhenBehind — AK-4 simulácia: stará (prázdna)
// schéma + nový guard s GNOT_MIGRATE_ON_BOOT=true → migruje na latest, nil.
func TestBootMigrateGuardAutoUpWhenBehind(t *testing.T) {
	dsn := bootguardDB(t, bootguardDBAuto)
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("LatestMigration: %v", err)
	}
	bootguardEnv(t, dsn, true)

	if err := store.BootMigrateGuard(); err != nil {
		t.Fatalf("auto-up musí prejsť, dostal: %v", err)
	}
	version, dirty := bootguardVersion(t, dsn)
	if dirty {
		t.Fatalf("po auto-up je schéma dirty na verzii %d", version)
	}
	if version != latest {
		t.Fatalf("po auto-up verzia = %d, očakávaná %d", version, latest)
	}
}

// TestBootMigrateGuardFailsWhenSchemaAhead — verzia > latest (staršia
// binárka než schéma) → fail-fast s pokynom nasadiť zodpovedajúci build.
func TestBootMigrateGuardFailsWhenSchemaAhead(t *testing.T) {
	dsn := bootguardDB(t, bootguardDBAhead)
	if _, err := store.MigrateUp(dsn); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("LatestMigration: %v", err)
	}
	bootguardSetVersionRow(t, dsn, latest+1, false)
	bootguardEnv(t, dsn, false)

	guardErr := store.BootMigrateGuard()
	if guardErr == nil {
		t.Fatal("guard na schéme pred binárkou musí zlyhať")
	}
	msg := guardErr.Error()
	for _, want := range []string{
		fmt.Sprintf("schema version %d", latest+1),
		fmt.Sprintf("supports %d", latest),
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("chyba neobsahuje %q: %v", want, msg)
		}
	}
}

// TestBootMigrateGuardFailsWhenDirty — dirty schéma → fail-fast (migrácia
// zlyhala v strede, automatika nepomôže).
func TestBootMigrateGuardFailsWhenDirty(t *testing.T) {
	dsn := bootguardDB(t, bootguardDBDirty)
	if _, err := store.MigrateUp(dsn); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("LatestMigration: %v", err)
	}
	bootguardSetVersionRow(t, dsn, latest, true)
	bootguardEnv(t, dsn, true) // aj s auto-up: dirty sa neopravuje sám

	guardErr := store.BootMigrateGuard()
	if guardErr == nil {
		t.Fatal("guard na dirty schéme musí zlyhať")
	}
	if !strings.Contains(guardErr.Error(), "dirty") {
		t.Errorf("chyba nespomína dirty: %v", guardErr)
	}
}

// bootguardExec — spustí SQL na izolovanej bootguard DB (príprava poruchových
// stavov, ktoré guard musí odmietnuť).
func bootguardExec(t *testing.T, dsn, query string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect (exec): %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, query); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// TestBootMigrateGuardWrapsMissingDSN — ani GNOT_MIGRATION_DATABASE_URL ani
// GNOT_DATABASE_URL nie je nastavená: guard musí zlyhať so prefixom
// wrapBootGuardErr ("store: boot guard:"), nie s holou chybou.
func TestBootMigrateGuardWrapsMissingDSN(t *testing.T) {
	t.Setenv(store.EnvMigrationDatabaseURL, "")
	t.Setenv(store.EnvDatabaseURL, "")

	guardErr := store.BootMigrateGuard()
	if guardErr == nil {
		t.Fatal("guard bez migračného DSN musí zlyhať")
	}
	msg := guardErr.Error()
	if !strings.HasPrefix(msg, "store: boot guard: ") {
		t.Errorf("chyba nemá prefix wrapBootGuardErr: %v", msg)
	}
	if !strings.Contains(msg, store.EnvMigrationDatabaseURL) {
		t.Errorf("chyba nespomína %s: %v", store.EnvMigrationDatabaseURL, msg)
	}
}

// TestBootMigrateGuardWrapsPoolerDSN — NewMigrator() musí zlyhať na pooler
// hoste (DDL mimo poolera) a guard túto chybu zabalí svojím prefixom.
func TestBootMigrateGuardWrapsPoolerDSN(t *testing.T) {
	t.Setenv(store.EnvMigrationDatabaseURL, "postgres://gnot:pw@pooler-rw.example:6432/gnothective")
	t.Setenv(store.EnvDatabaseURL, "")
	t.Setenv(store.EnvAllowPoolerMigrations, "")

	guardErr := store.BootMigrateGuard()
	if guardErr == nil {
		t.Fatal("guard na pooler DSN musí zlyhať")
	}
	msg := guardErr.Error()
	if !strings.HasPrefix(msg, "store: boot guard: ") {
		t.Errorf("chyba nemá prefix wrapBootGuardErr: %v", msg)
	}
	if !strings.Contains(msg, "pooler") {
		t.Errorf("chyba nespomína pooler: %v", msg)
	}
}

// TestBootMigrateGuardWrapsVersionError — verzovacia tabuľka s nesprávnym
// tvarom (chýba stĺpec dirty): NewMigrator prejde, ale Version() zlyhá na
// undefined_column — guard musí aj túto chybu zabaliť (fail-fast, AK-1).
func TestBootMigrateGuardWrapsVersionError(t *testing.T) {
	dsn := bootguardDB(t, bootguardDBVersionFail)
	table := pgx.Identifier{store.MigrationsTable}.Sanitize()
	bootguardExec(t, dsn, "CREATE TABLE "+table+" (version bigint not null primary key)")
	bootguardEnv(t, dsn, false)

	guardErr := store.BootMigrateGuard()
	if guardErr == nil {
		t.Fatal("guard musí zlyhať pri chybe Version()")
	}
	msg := guardErr.Error()
	if !strings.HasPrefix(msg, "store: boot guard: ") {
		t.Errorf("chyba nemá prefix wrapBootGuardErr: %v", msg)
	}
	if !strings.Contains(msg, "store: migrate version:") {
		t.Errorf("chyba nepochádza z Version(): %v", msg)
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (review finding: wrap-site error-path testy pre sonar new_coverage)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
