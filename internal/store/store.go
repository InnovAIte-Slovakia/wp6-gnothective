// Package store — PERZISTENTIČNÁ vrstva (§4.5): pgx + pgxpool
// golang-migrate migrácie a repository pattern nad dátovým modelom
// §2 (E-01..E-17 + E-03b).
//
// Vrstvenie (§4.5): závislosti smerujú dovnútra, api → core → store.
// Store preto NESMÍ importovať core ani api — typy v tomto balíku sú
// perzistenčné modely (row mapping nad stĺpcami §2); domain typy si
// drží core a mapping na ne robí core/api wiring.
//
// DSN (§10.3 + §11, §4.2)
//
//	GNOT_DATABASE_URL            runtime — pooler-rw (PgBouncer SESSION mode)
//	GNOT_MIGRATION_DATABASE_URL  migrácie — postgresql-rw (primary; DDL nikdy cez pooler)
//
// Heslo sa nikdy nevkladá do logu ani do súborov — DSN čítame z env,
// do logu idú len redagované hodnoty (RedactDSN).
package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound — žiadny záznam pre daný kľúč. Jednotný kontrakt naprieč
// všetkými repository (volajúci testuje errors.Is(err, store.ErrNotFound)).
var ErrNotFound = errors.New("store: record not found")

// ErrPatternSourceGate — fast-path aktivácia je povolená VÝHRADNE pre
// source='human_confirmed' (S-07/E-09: žiadna self-confirmation slučka,
// llm_candidate nemôže aktivovať fast-path bez editor/admin potvrdenia).
// Activate ju vracia skôr, než dojde k DB CHECK
// known_pattern_activation_source_gate, aby volajúci dostal zmysluplnú
// doménovú chybu namiesto holého constraint porušenia.
var ErrPatternSourceGate = errors.New("store: llm_candidate cannot activate fast-path without human confirmation")

// ErrReviewAlreadyResolved — review_queue riadok už je terminálny (resolved
// alebo expired). Rozhodnutie je jednorazové (S-R3: audit kto/kedy/
// prečo nesmie mať dva záznamy na ten istý bod), preto Resolve vracia
// doménovú chybu skôr, než by ticho prepísal pôvodné rozhodnutie.
var ErrReviewAlreadyResolved = errors.New("store: review queue item is already resolved")

// selectPrefix — prefix SELECT dotazov, ktoré sa skladajú z const zoznamov
// stĺpcov (evidenceCols, problemInstanceCols, …). Query v repo_*.go vzniká
// ako `selectPrefix + cols + " FROM …"`; vyčlenené ako konštanta (sonar
// S1192, #89), aby sa literál "SELECT " needuplikoval naprieč repository.
// Hodnota je byte-identická s pôvodným literálom — vrátane koncovej medzery.
const selectPrefix = "SELECT "

// Premenné prostredia (mená, nikdy hodnoty).
const (
	// EnvDatabaseURL — runtime DSN (pooler-rw). §11 GNOT_DATABASE_URL.
	EnvDatabaseURL = "GNOT_DATABASE_URL"
	// EnvMigrationDatabaseURL — DSN pre migrácie (postgresql-rw).
	// menuje len runtime DATABASE_URL; meno migračného DSN je
	// implementačné rozhodnutie (decision record), GNOT_ prefix = house convention.
	EnvMigrationDatabaseURL = "GNOT_MIGRATION_DATABASE_URL"
	// EnvPoolMaxConns —Voliteľný strop poola (PgBouncer je pred nami, malé pooly).
	EnvPoolMaxConns = "GNOT_DB_MAX_CONNS"
	// EnvAllowPoolerMigrations — vedomé odblokovanie DDL cez pooler (default vypnuté).
	EnvAllowPoolerMigrations = "GNOT_MIGRATE_ALLOW_POOLER"
	// EnvMigrateOnBoot — S-M1 (review finding): true = boot guard smie sám
	// aplikovať chýbajúce migrácie pri štarte (cez migračné/direct DSN).
	// Default false = fail-fast, keď schéma nezodpovedá binárke.
	EnvMigrateOnBoot = "GNOT_MIGRATE_ON_BOOT"
)

// DefaultDatabaseURL — lokálny dev default. BEZ hesla (gitleaks by flagoval
// inline credential; v klastrí sa DSN dodáva cez SealedSecret, D11).
const DefaultDatabaseURL = "postgres://gnothective@localhost:5432/gnothective?sslmode=disable"

// Config — konfigurácia perzistenčnej vrstvy (§4.5 "store (DSN, migrácie)").
type Config struct {
	DatabaseURL       string
	MaxConns          int32
	MinConns          int32
	MaxConnLifetime   time.Duration
	MaxConnIdleTime   time.Duration
	HealthCheckPeriod time.Duration
	ConnectTimeout    time.Duration
	ApplicationName   string
}

// DefaultConfig — hodnoty pre in-cluster chod (1 replica, GNOT_MAX_CONCURRENT=2
// → malé pooly pred PgBouncerom, §4.2 resources v1).
func DefaultConfig() Config {
	return Config{
		DatabaseURL:       DefaultDatabaseURL,
		MaxConns:          4,
		MinConns:          1,
		MaxConnLifetime:   30 * time.Minute,
		MaxConnIdleTime:   5 * time.Minute,
		HealthCheckPeriod: time.Minute,
		ConnectTimeout:    10 * time.Second,
		ApplicationName:   "gnothective",
	}
}

// ConfigFromEnv — default config prekrytý env premennými. Chybná hodnota
// GNOT_DB_MAX_CONNS = chyba (žiadne tiché ignorovanie preklepu).
func ConfigFromEnv() (Config, error) {
	cfg := DefaultConfig()
	if v := os.Getenv(EnvDatabaseURL); v != "" {
		cfg.DatabaseURL = v
	}
	if v := os.Getenv(EnvPoolMaxConns); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil {
			return cfg, fmt.Errorf("store: %s: neplatné číslo: %w", EnvPoolMaxConns, err)
		}
		if n <= 0 {
			return cfg, fmt.Errorf("store: %s: musí byť > 0", EnvPoolMaxConns)
		}
		cfg.MaxConns = int32(n)
		cfg.MinConns = 1
		if cfg.MinConns > cfg.MaxConns {
			cfg.MinConns = cfg.MaxConns
		}
	}
	return cfg, nil
}

// NewPool — pgxpool (pgx v5) nad cfg.DatabaseURL. Pooling nastavený pre
// pooler-rw (PgBouncer SESSION mode — rev. 3, §10.3: priame prepared
// statements sú povolené, žiadne statement cache obmedzenia).
func NewPool(ctx context.Context, cfg Config) (*pgxpool.Pool, error) {
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return nil, errors.New("store: Config.DatabaseURL je prázdny")
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("store: parse DSN: %w", err)
	}
	if cfg.MaxConns > 0 {
		poolCfg.MaxConns = cfg.MaxConns
	}
	if cfg.MinConns > 0 {
		poolCfg.MinConns = cfg.MinConns
	}
	if cfg.MaxConnLifetime > 0 {
		poolCfg.MaxConnLifetime = cfg.MaxConnLifetime
	}
	if cfg.MaxConnIdleTime > 0 {
		poolCfg.MaxConnIdleTime = cfg.MaxConnIdleTime
	}
	if cfg.HealthCheckPeriod > 0 {
		poolCfg.HealthCheckPeriod = cfg.HealthCheckPeriod
	}
	if cfg.ConnectTimeout > 0 {
		poolCfg.ConnConfig.ConnectTimeout = cfg.ConnectTimeout
	}
	if cfg.ApplicationName != "" {
		if poolCfg.ConnConfig.RuntimeParams == nil {
			poolCfg.ConnConfig.RuntimeParams = map[string]string{}
		}
		poolCfg.ConnConfig.RuntimeParams["application_name"] = cfg.ApplicationName
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("store: create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	return pool, nil
}

// DB — minimum, ktoré repository potrebuje. *pgxpool.Pool aj pgx.Tx ho
// spĺňajú, takže repository je použiteľné aj vnútri transakcie
// (§DS-05: watermark + insert eventov v tej istej tx).
type DB interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// wrapNoRows — pgx.ErrNoRows → ErrNotFound (jediný not-found jazyk navonok).
func wrapNoRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// RedactDSN — DSN bez hesla, na ladenie/logy (nikdy nie plné DSN).
func RedactDSN(dsn string) string {
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return "<neplatný DSN>"
	}
	out := fmt.Sprintf("host=%s port=%d dbname=%s user=%s", cfg.Host, cfg.Port, cfg.Database, cfg.User)
	if cfg.Password != "" {
		out += " password=***"
	}
	return out
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
