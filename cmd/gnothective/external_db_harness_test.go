// externalTestDB — externý Postgres pre cmd DB testy (GNOT_TEST_DB_DSN).
//
// PREČO: CI runner nemá docker socket, takže testcontainers vetva sa v CI
// skipne a cmd DB testy (review-queue/readapi/main…) by v CI nemali žiadne
// pokrytie — práve preto bol CI aggregate pod lokálnym. Test job v CI ale
// štartuje postgres service a exportuje GNOT_TEST_DB_DSN (rovnaký mechanizmus
// ako internal/store harness, #106). Tento helper ho využije
// pre každý test vytvorí ČERSTVÚ scratch databázu na servise, zmaže ju po
// teste, takže testy ostávajú izolované a sekvenčné rovnako ako pri
// testcontainers. DSN sa nikdy nevypisuje (AGENTS.md).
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
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// externalDBEnv — DSN externej testovacej DB (CI postgres service).
const externalDBEnv = "GNOT_TEST_DB_DSN"

// externalTestDBDSN — nastavený DSN alebo prázdny reťazec.
func externalTestDBDSN() string {
	return strings.TrimSpace(os.Getenv(externalDBEnv))
}

// provisionExternalDatabase vytvorí scratch databázu na externom serveri a
// vráti jej DSN. migrate=true spustí aj schému (store.MigrateUp). Cleanup
// databázu zmaže (WITH FORCE — spojenia sú už zatvorené, toto je poistka).
func provisionExternalDatabase(t *testing.T, adminDSN string, migrate bool) string {
	t.Helper()
	if adminDSN == "" {
		t.Fatalf("%s je prázdny", externalDBEnv)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("externý test DB connect: %v", err)
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("scratch DB meno: %v", err)
	}
	name := "gnot_cov349_" + hex.EncodeToString(suffix[:])
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("create scratch DB %s: %v", name, err)
	}
	if err := conn.Close(ctx); err != nil {
		t.Fatalf("close admin connection: %v", err)
	}

	parsed, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse %s: %v", externalDBEnv, err)
	}
	parsed.Path = "/" + name
	scratch := parsed.String()

	if migrate {
		version, err := store.MigrateUp(scratch)
		if err != nil {
			t.Fatalf("migrate scratch DB: %v", err)
		}
		t.Logf("externý postgres pripravený, schéma v%d", version)
	}

	t.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), time.Minute)
		defer dropCancel()
		admin, derr := pgx.Connect(dropCtx, adminDSN)
		if derr != nil {
			t.Logf("cleanup: connect pre DROP %s: %v", name, derr)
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

// provisionExternalGoldenPool — migrovaná scratch DB + pool pre testy, ktoré
// očakávajú hotovú schému a pgxpool (rovnaký kontrakt ako startGoldenSchema).
func provisionExternalGoldenPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	dsn := provisionExternalDatabase(t, externalTestDBDSN(), true)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	pool, err := store.NewPool(ctx, store.Config{
		DatabaseURL:     dsn,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-cmd-external-tests",
	})
	if err != nil {
		t.Fatalf("externý pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
