package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// unreachableDSN points at loopback port 1 so pgx fails immediately with a
// connection-refused error. It carries no credentials and no real host.
const unreachableDSN = "postgres://user:bad@127.0.0.1:1/db?sslmode=disable&connect_timeout=1"

func discardLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

// TestParseFlags verifies the CLI contract: the -dsn flag and the positional
// command (default "up"), and that an unknown flag is rejected rather than
// silently ignored (a typo must not start a schema migration).
func TestParseFlags(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		wantDSN     string
		wantCommand string
		wantErr     bool
	}{
		{"default command is up", []string{}, "", "up", false},
		{"dsn flag", []string{"-dsn", "postgres://example/db"}, "postgres://example/db", "up", false},
		{"positional command", []string{"version"}, "", "version", false},
		{"dsn and command", []string{"-dsn", "postgres://example/db", "down"}, "postgres://example/db", "down", false},
		{"unknown flag", []string{"-bogus"}, "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn, command, err := parseFlags(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseFlags(%v) accepted an unknown flag", tc.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseFlags(%v): %v", tc.args, err)
			}
			if dsn != tc.wantDSN || command != tc.wantCommand {
				t.Fatalf("parseFlags(%v) = (%q, %q), want (%q, %q)",
					tc.args, dsn, command, tc.wantDSN, tc.wantCommand)
			}
		})
	}
}

// TestRunLatestNeedsNoDSN proves the "latest" command reports the highest
// embedded migration version without touching the environment or a database -
// it must keep working on a machine with no DSN at all.
func TestRunLatestNeedsNoDSN(t *testing.T) {
	t.Setenv(store.EnvMigrationDatabaseURL, "")
	t.Setenv(store.EnvDatabaseURL, "")

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	if err := run([]string{"latest"}, logger); err != nil {
		t.Fatalf("run(latest): %v", err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("store.LatestMigration: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "highest available migration") {
		t.Fatalf("latest log line missing: %s", out)
	}
	if !strings.Contains(out, `"version":`+strconv.FormatUint(uint64(latest), 10)) {
		t.Fatalf("latest version %d not logged: %s", latest, out)
	}
}

// TestRunUnknownCommand verifies unknown verbs fail loudly with the full list
// of valid commands instead of falling through to a migration.
func TestRunUnknownCommand(t *testing.T) {
	err := run([]string{"-dsn", "postgres://example/db", "bogus"}, discardLogger())
	if err == nil {
		t.Fatal("unknown command accepted")
	}
	for _, want := range []string{"unknown command", "bogus", "up | down | version | latest"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

// TestRunMissingDSNEnv verifies the operator-facing failure when neither DSN
// variable is set: the error must name both variables (no silent empty DSN).
func TestRunMissingDSNEnv(t *testing.T) {
	t.Setenv(store.EnvMigrationDatabaseURL, "")
	t.Setenv(store.EnvDatabaseURL, "")

	err := run([]string{"up"}, discardLogger())
	if err == nil {
		t.Fatal("missing DSN environment accepted")
	}
	for _, name := range []string{store.EnvMigrationDatabaseURL, store.EnvDatabaseURL} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("error %q does not name %s", err, name)
		}
	}
}

// TestRunDSNFallbackLadder verifies the documented ladder
// GNOT_MIGRATION_DATABASE_URL -> GNOT_DATABASE_URL: the primary wins when set,
// the fallback is used when the primary is empty, and the connection error
// proves which port was dialled.
func TestRunDSNFallbackLadder(t *testing.T) {
	t.Run("primary migration DSN wins", func(t *testing.T) {
		t.Setenv(store.EnvMigrationDatabaseURL, "postgres://user@127.0.0.1:1/db?sslmode=disable&connect_timeout=1")
		t.Setenv(store.EnvDatabaseURL, "postgres://user@127.0.0.1:2/db?sslmode=disable&connect_timeout=1")

		err := run([]string{"version"}, discardLogger())
		if err == nil {
			t.Fatal("version against an unreachable DSN returned nil")
		}
		if !strings.Contains(err.Error(), ":1:") {
			t.Fatalf("error does not show the primary DSN port (:1): %v", err)
		}
	})

	t.Run("fallback database DSN used when primary empty", func(t *testing.T) {
		t.Setenv(store.EnvMigrationDatabaseURL, "")
		t.Setenv(store.EnvDatabaseURL, "postgres://user@127.0.0.1:2/db?sslmode=disable&connect_timeout=1")

		err := run([]string{"version"}, discardLogger())
		if err == nil {
			t.Fatal("version against an unreachable fallback DSN returned nil")
		}
		if !strings.Contains(err.Error(), ":2:") {
			t.Fatalf("error does not show the fallback DSN port (:2): %v", err)
		}
	})
}

// TestRunCommandsFailOnUnreachableDSN verifies each DB-touching verb propagates
// the connection error instead of logging success.
func TestRunCommandsFailOnUnreachableDSN(t *testing.T) {
	for _, command := range []string{"up", "down", "version"} {
		t.Run(command, func(t *testing.T) {
			err := run([]string{"-dsn", unreachableDSN, command}, discardLogger())
			if err == nil {
				t.Fatalf("%s against an unreachable DSN returned nil", command)
			}
			if !strings.Contains(err.Error(), "store:") {
				t.Fatalf("%s error does not carry the store context: %v", command, err)
			}
		})
	}
}

// exitSignal captures the code main() would have passed to os.Exit.
type exitSignal struct{ code int }

// TestMainWiring exercises both main() outcomes in-process through the
// documented exitProcess seam: the happy path ("latest") returns without
// exiting, and a failing command logs and requests exit code 1.
func TestMainWiring(t *testing.T) {
	origExit, origArgs := exitProcess, os.Args
	t.Cleanup(func() {
		exitProcess = origExit
		os.Args = origArgs
	})
	exitProcess = func(code int) { panic(exitSignal{code: code}) }

	t.Run("latest succeeds", func(t *testing.T) {
		os.Args = []string{"migrate", "latest"}
		code, panicked := observeExit(func() { main() })
		if panicked {
			t.Fatalf("main(latest) exited with %d, want normal return", code)
		}
	})

	t.Run("unknown command exits 1", func(t *testing.T) {
		os.Args = []string{"migrate", "-dsn", "postgres://example/db", "bogus"}
		code, panicked := observeExit(func() { main() })
		if !panicked || code != 1 {
			t.Fatalf("main(bogus) = (code=%d, panicked=%v), want (1, true)", code, panicked)
		}
	})
}

// observeExit runs fn and reports the exit code requested through the seam.
func observeExit(fn func()) (code int, panicked bool) {
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		sig, ok := rec.(exitSignal)
		if !ok {
			panic(rec)
		}
		code, panicked = sig.code, true
	}()
	fn()
	return 0, false
}

// TestMigrateAgainstPostgres verifies the real contract of reportVersion and
// the up/down verbs against a live Postgres: version 0 on an empty database,
// up to latest (idempotent), down to zero, and the dirty-schema refusal.
//
// Docker is required for this contract; when the daemon is unavailable the
// test skips like the store harness does (pitfall note: a skip is not
// proof, so the run reports the Docker state in its output).
func TestMigrateAgainstPostgres(t *testing.T) {
	dsn := startPostgresContainer(t)

	t.Run("version on empty database", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		if err := run([]string{"-dsn", dsn, "version"}, logger); err != nil {
			t.Fatalf("version on empty DB: %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, "schema state") || !strings.Contains(out, `"dirty":false`) || !strings.Contains(out, `"current":false`) {
			t.Fatalf("empty-DB version report unexpected: %s", out)
		}
	})

	t.Run("up reaches latest then current is true", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		if err := run([]string{"-dsn", dsn, "up"}, logger); err != nil {
			t.Fatalf("up: %v", err)
		}
		if !strings.Contains(buf.String(), "migrate up finished") {
			t.Fatalf("up success not logged: %s", buf.String())
		}

		buf.Reset()
		if err := run([]string{"-dsn", dsn, "version"}, logger); err != nil {
			t.Fatalf("version after up: %v", err)
		}
		if !strings.Contains(buf.String(), `"current":true`) {
			t.Fatalf("version after up not current: %s", buf.String())
		}
	})

	t.Run("up is idempotent", func(t *testing.T) {
		if err := run([]string{"-dsn", dsn, "up"}, discardLogger()); err != nil {
			t.Fatalf("second up (no-op) failed: %v", err)
		}
	})

	t.Run("dirty schema is refused", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect for dirty flag: %v", err)
		}
		if _, err := conn.Exec(ctx, "UPDATE "+store.MigrationsTable+" SET dirty = true"); err != nil {
			_ = conn.Close(ctx)
			t.Fatalf("mark schema dirty: %v", err)
		}
		if err := conn.Close(ctx); err != nil {
			t.Fatalf("close dirty connection: %v", err)
		}

		err = run([]string{"-dsn", dsn, "version"}, discardLogger())
		if err == nil || !strings.Contains(err.Error(), "dirty") {
			t.Fatalf("dirty schema not reported: %v", err)
		}

		// Leave the schema clean so the down subtest sees a supported state.
		conn, err = pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("reconnect for clean flag: %v", err)
		}
		defer func() { _ = conn.Close(ctx) }()
		if _, err := conn.Exec(ctx, "UPDATE "+store.MigrationsTable+" SET dirty = false"); err != nil {
			t.Fatalf("clear dirty flag: %v", err)
		}
	})

	t.Run("down returns to zero", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		if err := run([]string{"-dsn", dsn, "down"}, logger); err != nil {
			t.Fatalf("down: %v", err)
		}
		if !strings.Contains(buf.String(), "migrate down finished") {
			t.Fatalf("down success not logged: %s", buf.String())
		}
	})
}

// startPostgresContainer boots the pinned Postgres image for the migration
// contract test. Skips when Docker is not usable, fatals when Docker is usable
// but the container cannot start (a skip would hide a real defect).
func startPostgresContainer(t *testing.T) string {
	t.Helper()

	// CI bez docker socketu: postgres service + GNOT_TEST_DB_DSN.
	// Externý DSN dostane čerstvú PRÁZDNU scratch DB — presne kontrakt testu.
	if dsn := externalMigrateDSN(); dsn != "" {
		return provisionEmptyExternalDatabase(t, dsn)
	}

	bin, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker CLI not in PATH - migrate DB contract not exercised (a skip is not proof)")
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(probeCtx, bin, "version", "--format", "{{.Server.Version}}").CombinedOutput(); err != nil {
		t.Skipf("docker daemon unavailable (%s): %v - migrate DB contract not exercised", strings.TrimSpace(string(out)), err)
	}

	ctx, cancelCtr := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancelCtr()
	ctr, err := postgres.Run(ctx, "postgres:17.10-alpine",
		postgres.WithDatabase("gnothective_migrate_cli_test"),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		t.Fatalf("start postgres container: %v", err)
	}
	t.Cleanup(func() {
		termCtx, cancelTerm := context.WithTimeout(context.Background(), time.Minute)
		defer cancelTerm()
		if err := ctr.Terminate(termCtx); err != nil {
			t.Logf("terminate postgres container: %v", err)
		}
	})

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable", "timezone=UTC")
	if err != nil {
		t.Fatalf("container connection string: %v", err)
	}
	return dsn
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
