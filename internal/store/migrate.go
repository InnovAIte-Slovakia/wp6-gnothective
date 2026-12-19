package store

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	pgxmigrate "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgconn"

	// register("pgx") pre database/sql — migrate driver potrebuje *sql.DB.
	_ "github.com/jackc/pgx/v5/stdlib"
)

// Migrácie sú go:embed vnútri balíka store → binárka (aj cmd/migrate, aj
// budúca služba) je samostatná, žiadny súborový systém na diskoch.
//
//go:embed migrations/*.sql
var migrationFS embed.FS

const (
	// MigrationsDir — koreň migrácií v embed FS (iofs zdroj).
	MigrationsDir = "migrations"
	// MigrationsTable — tabuľka verzií. Vlastné meno (nie default
	// "schema_migrations"): v clusteri postgres-vanilla je gnothective len
	// jedna z DB (§4.2), vlastné meno zabraňuje kolízii nástrojov.
	MigrationsTable = "gnothective_schema_migrations"
	// MigrationsSchema — schéma, v ktorej žijú migrácie + verzie.
	MigrationsSchema = "public"
	// sourceName — meno v golang-migrate registry zdrojov.
	sourceName = "iofs"
)

// Migrátor — golang-migrate nad embednutými SQL + pgx/v5 driverom.
type Migrator struct {
	m  *migrate.Migrate
	db *sql.DB
}

// NewMigrator — otvorí migrátor na dsn (musí to byť primary, nie pooler —
// pozri ensureDirectDSN). Používateľ MUSÍ volať Close.
func NewMigrator(dsn string) (*Migrator, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("store: prázdne migračné DSN")
	}
	if err := ensureDirectDSN(dsn); err != nil {
		return nil, err
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open migrácie: %w", err)
	}
	// DDL = jedna séria; jeden konektor = deterministické poradie a
	// žiadny cross-session deadlock na DDL zámku.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping migrácie: %w", err)
	}

	driver, err := pgxmigrate.WithInstance(db, &pgxmigrate.Config{
		MigrationsTable: MigrationsTable,
		SchemaName:      MigrationsSchema,
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: migrate driver: %w", err)
	}

	src, err := iofs.New(migrationFS, MigrationsDir)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: iofs zdroj: %w", err)
	}

	m, err := migrate.NewWithInstance(sourceName, src, "pgx5", driver)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: migrate init: %w", err)
	}
	return &Migrator{m: m, db: db}, nil
}

// Close — zatvorí migrate aj database/sql konektory.
func (mg *Migrator) Close() error {
	err := mg.db.Close()
	if mg.m != nil {
		if srcErr, dbErr := mg.m.Close(); srcErr != nil || dbErr != nil {
			err = errors.Join(err, srcErr, dbErr)
		}
	}
	return err
}

// Up — aplikuje všetky doteraz neaplikované migrácie.
// Idempotentné: už na latest = migrate.ErrNoChange → nil (AK "migrate-up dvakrát").
func (mg *Migrator) Up() error {
	if err := mg.m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("store: migrate up: %w", err)
	}
	return nil
}

// Down — vráti schému na nulu (revert všetkých párov).
// Idempotentné: už na nule = ErrNoChange / ErrNilVersion → nil.
func (mg *Migrator) Down() error {
	err := mg.m.Down()
	switch {
	case err == nil,
		errors.Is(err, migrate.ErrNoChange),
		errors.Is(err, migrate.ErrNilVersion):
		return nil
	default:
		return fmt.Errorf("store: migrate down: %w", err)
	}
}

// Version — aktuálna verzia schémy + dirty príznak (migrate up zlyhalo v strede).
func (mg *Migrator) Version() (uint, bool, error) {
	version, dirty, err := mg.m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return 0, false, nil // žiadne aplikované migrácie = verzia 0
	}
	if err != nil {
		return 0, false, fmt.Errorf("store: migrate version: %w", err)
	}
	return version, dirty, nil
}

// MigrateUp — helper: otvor, aplikuj, zatvor. Vráti verziu po aplikovaní.
func MigrateUp(dsn string) (uint, error) {
	mg, err := NewMigrator(dsn)
	if err != nil {
		return 0, err
	}
	defer func() { _ = mg.Close() }()

	if err := mg.Up(); err != nil {
		return 0, err
	}
	version, dirty, err := mg.Version()
	if err != nil {
		return version, err
	}
	if dirty {
		return version, fmt.Errorf("store: schéma je dirty na verzii %d (manuálna korekcia migrate force)", version)
	}
	return version, nil
}

// MigrateDown — helper: otvor, revertuj na nulu, zatvor. Vráti verziu po reverci (0).
func MigrateDown(dsn string) (uint, error) {
	mg, err := NewMigrator(dsn)
	if err != nil {
		return 0, err
	}
	defer func() { _ = mg.Close() }()

	if err := mg.Down(); err != nil {
		return 0, err
	}
	version, dirty, err := mg.Version()
	if err != nil {
		return version, err
	}
	if dirty {
		return version, fmt.Errorf("store: schéma je dirty na verzii %d (manuálna korekcia migrate force)", version)
	}
	return version, nil
}

// LatestMigration — najvyššia verzia dostupná v embed FS (kontrola, že DB
// dosiahla maximum; 0 pri prázdnom FS).
func LatestMigration() (uint, error) {
	mg, err := openVersionOnlyReader()
	if err != nil {
		return 0, err
	}
	return mg, nil
}

// openVersionOnlyReader — najvyššia verzia zo zdroja bez DB (iofs driver
// expose len cez migrate? nie — čítame mená súborov priamo z embed FS).
func openVersionOnlyReader() (uint, error) {
	entries, err := migrationFS.ReadDir(MigrationsDir)
	if err != nil {
		return 0, fmt.Errorf("store: čítanie migrácií: %w", err)
	}
	var latest uint
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		i := strings.Index(name, "_")
		if i < 0 {
			// Očakávaný formát „<verzia>_<popis>.up.sql" — bez podtržítka by
			// menu nedalo parsovať (migrácie v embed FS prefix majú vždy).
			return 0, fmt.Errorf("store: neplatné meno migrácie %s: chýba oddeľovač verzie '_'", name)
		}
		prefix := name[:i]
		var v uint
		if _, err := fmt.Sscanf(prefix, "%d", &v); err != nil {
			return 0, fmt.Errorf("store: neplatné meno migrácie %s: %w", name, err)
		}
		if v > latest {
			latest = v
		}
	}
	return latest, nil
}

// MigrationDSNFromEnv — DSN pre migrácie: GNOT_MIGRATION_DATABASE_URL,
// fallback GNOT_DATABASE_URL (lokálny dev, kde niet poolera).
func MigrationDSNFromEnv() (string, error) {
	if v := os.Getenv(EnvMigrationDatabaseURL); v != "" {
		return v, nil
	}
	if v := os.Getenv(EnvDatabaseURL); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("store: %s ani %s nie je nastavená", EnvMigrationDatabaseURL, EnvDatabaseURL)
}

// ensureDirectDSN — DDL nikdy cez PgBouncer (§4.2, §10.3)
// session-level DDL zámky cez pooler držia iné session. Kontrola je heuristika
// podľa hostu (pooler-rw...), prepínač GNOT_MIGRATE_ALLOW_POOLER=true ju
// vypne LEN po vedomom zdôvodnení.
func ensureDirectDSN(dsn string) error {
	if strings.EqualFold(os.Getenv(EnvAllowPoolerMigrations), "true") {
		return nil
	}
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		// formát DSN vyhodnotí až driver — sem neskáť s duplicitnou chybovou hláškou
		return nil
	}
	if strings.Contains(strings.ToLower(cfg.Host), "pooler") {
		return fmt.Errorf(
			"store: migrácie cez pooler (%s) sú zakázané — DDL patrí na postgresql-rw (docs/02 §4.2); "+
				"nastav %s alebo explicitne %s=true",
			cfg.Host, EnvMigrationDatabaseURL, EnvAllowPoolerMigrations)
	}
	return nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
