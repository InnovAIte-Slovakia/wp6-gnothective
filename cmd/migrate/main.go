// cmd/migrate — migrácie schémy gnothective (E-01..E-17 + E-03b, §2).
//
// SQL páry sú embednuté v internal/store/migrations → binárka je samostatná.
// DSN rebríček: -dsn flag > GNOT_MIGRATION_DATABASE_URL > GNOT_DATABASE_URL.
//
// DDL patrí na primary (postgresql-rw), NIE cez PgBouncer pooler
// (§4.2, §10.3) — store.NewMigrátor to odmieta, kým
// GNOT_MIGRATE_ALLOW_POOLER nie je explicitne true.
//
// Príkazy: up | down | version | latest.
//
// make migrate-up / make migrate-down volajú tento tool; idempotentnosť
// je vlastnosť golang-migrate verzií (up na latest = no-op, down na nule = no-op).
package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// exitProcess is a package-level seam so the CLI entry point is testable
// in-process: os.Exit would kill the test run. Production default is unchanged.
var exitProcess = os.Exit

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("component", "migrate")
	if err := run(os.Args[1:], logger); err != nil {
		logger.Error("migration failed", "err", err)
		exitProcess(1)
	}
}

// parseFlags — flagset + pozíčný príkaz migrate CLI (prázdny príkaz = "up").
func parseFlags(args []string) (dsn string, command string, err error) {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	dsnFlag := fs.String("dsn", "",
		"DSN; default: $"+store.EnvMigrationDatabaseURL+" → $"+store.EnvDatabaseURL)
	if err := fs.Parse(args); err != nil {
		return "", "", err
	}
	command = "up"
	if fs.NArg() > 0 {
		command = fs.Arg(0)
	}
	return *dsnFlag, command, nil
}

func run(args []string, logger *slog.Logger) error {
	dsn, command, err := parseFlags(args)
	if err != nil {
		return err
	}

	if command == "latest" {
		latest, err := store.LatestMigration()
		if err != nil {
			return err
		}
		logger.Info("highest available migration", "version", latest)
		return nil
	}

	if dsn == "" {
		dsn, err = store.MigrationDSNFromEnv()
		if err != nil {
			return err
		}
	}
	// DSN ide do logu redagované (bez hesla) — D11, AGENTS.md §Git/Issues.
	logged := slog.String("dsn", store.RedactDSN(dsn))

	switch command {
	case "up":
		version, err := store.MigrateUp(dsn)
		if err != nil {
			return err
		}
		logger.Info("migrate up finished", logged, "version", version)
		return nil
	case "down":
		version, err := store.MigrateDown(dsn)
		if err != nil {
			return err
		}
		logger.Info("migrate down finished", logged, "version", version)
		return nil
	case "version":
		return reportVersion(dsn, logger, logged)
	default:
		return fmt.Errorf("unknown command %q (valid: up | down | version | latest)", command)
	}
}

func reportVersion(dsn string, logger *slog.Logger, dsnAttr slog.Attr) error {
	mg, err := store.NewMigrator(dsn)
	if err != nil {
		return err
	}
	defer func() { _ = mg.Close() }()

	version, dirty, err := mg.Version()
	if err != nil {
		return err
	}
	latest, err := store.LatestMigration()
	if err != nil {
		return err
	}
	logger.Info("schema state", dsnAttr, "version", version, "latest", latest,
		"dirty", dirty, "current", version == latest && !dirty)
	if dirty {
		return errors.New("schema is dirty (unfinished migration) — manual correction required")
	}
	return nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
