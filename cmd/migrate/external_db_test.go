// External test DB mode for the migrate CLI contract (GNOT_TEST_DB_DSN).
//
// The CI runner has no docker socket, so the testcontainers branch is skipped
// there and the CLI verbs with a live schema would not be exercised. The test
// job exports GNOT_TEST_DB_DSN for its postgres service (same mechanism as the
// store harness); this helper provisions a fresh EMPTY scratch database per
// test and drops it afterwards, keeping isolation identical to a container.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// externalMigrateDBEnv — DSN of the external test server (CI service).
const externalMigrateDBEnv = "GNOT_TEST_DB_DSN"

// provisionEmptyExternalDatabase creates an empty scratch database on the
// external server and returns its DSN. The migrate CLI test expects version 0,
// so the database must stay un-migrated (the test itself runs "up").
func provisionEmptyExternalDatabase(t *testing.T, adminDSN string) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("external test DB connect: %v", err)
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("scratch DB name: %v", err)
	}
	name := "gnot_cov349_mig_" + hex.EncodeToString(suffix[:])
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("create scratch DB %s: %v", name, err)
	}
	if err := conn.Close(ctx); err != nil {
		t.Fatalf("close admin connection: %v", err)
	}

	parsed, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse %s: %v", externalMigrateDBEnv, err)
	}
	parsed.Path = "/" + name
	scratch := parsed.String()

	t.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), time.Minute)
		defer dropCancel()
		admin, derr := pgx.Connect(dropCtx, adminDSN)
		if derr != nil {
			t.Logf("cleanup: connect for DROP %s: %v", name, derr)
			return
		}
		defer func() { _ = admin.Close(dropCtx) }()
		if _, derr := admin.Exec(dropCtx,
			"DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); derr != nil {
			t.Logf("cleanup: drop scratch DB %s: %v", name, derr)
		}
	})
	return scratch
}

// externalMigrateDSN — the configured external DSN ("" when unset).
func externalMigrateDSN() string {
	return strings.TrimSpace(os.Getenv(externalMigrateDBEnv))
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
