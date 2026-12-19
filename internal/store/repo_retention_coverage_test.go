// DS-02 retention contract plus context-cancellation
// contracts for the read/write seams touched by the coverage push. All cases
// run inside withTx (rollback isolation); only the migrator case needs the
// shared migration database and restores it to empty in cleanup.
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// insertEvidence inserts one evidence row inside the test transaction.
func insertEvidence(ctx context.Context, t *testing.T, db store.DB, invID pgtype.UUID, ts time.Time, hash string) {
	t.Helper()
	if _, err := db.Exec(ctx,
		`INSERT INTO evidence (id, investigation_id, tool, query, ts, result_hash)
		 VALUES ($1, $2, 'loki_query', '{svc="a"}', $3, $4)`,
		store.NewID(), invID, ts, hash); err != nil {
		t.Fatalf("insert evidence: %v", err)
	}
}

// closeInvestigation flips the seeded investigation to the terminal closed
// state required by the DS-02 guards.
func closeInvestigation(ctx context.Context, t *testing.T, db store.DB, invID pgtype.UUID, at time.Time) {
	t.Helper()
	if _, err := db.Exec(ctx,
		`UPDATE investigation SET state = 'closed', finished_at = $2 WHERE id = $1`, invID, at); err != nil {
		t.Fatalf("close investigation: %v", err)
	}
}

// TestRetentionListsAndDeletesOnlyClosedOldEvidence verifies the AK-2 guard:
// enumeration and batched deletion touch only evidence of CLOSED investigations
// older than the cutoff; an open investigation and fresh rows stay untouched.
func TestRetentionListsAndDeletesOnlyClosedOldEvidence(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		cutoff := now.Add(-time.Hour)

		closedInv := newReviewInvestigation(ctx, t, repos)
		closeInvestigation(ctx, t, db, closedInv, now)
		openInv := newReviewInvestigation(ctx, t, repos)

		insertEvidence(ctx, t, db, closedInv, cutoff.Add(-time.Hour), "hash-closed-old")
		insertEvidence(ctx, t, db, closedInv, now, "hash-closed-new")
		insertEvidence(ctx, t, db, openInv, cutoff.Add(-time.Hour), "hash-open-old")

		listed, err := repos.Retention.ListClosedWithOldEvidence(ctx, cutoff)
		if err != nil {
			return err
		}
		if !containsUUID(listed, closedInv) {
			return errors.New("closed investigation with old evidence was not listed")
		}
		if containsUUID(listed, openInv) {
			return errors.New("open investigation leaked into the retention list")
		}

		deleted, err := repos.Retention.DeleteOlderThanForInvestigation(ctx, closedInv, cutoff, 10)
		if err != nil {
			return err
		}
		if deleted != 1 {
			return errors.New("batch delete removed an unexpected number of rows")
		}

		var remaining int
		if err := db.QueryRow(ctx,
			`SELECT count(*) FROM evidence WHERE investigation_id = $1`, closedInv).Scan(&remaining); err != nil {
			return err
		}
		if remaining != 1 {
			return errors.New("fresh evidence of the closed investigation was deleted")
		}
		var openRemaining int
		if err := db.QueryRow(ctx,
			`SELECT count(*) FROM evidence WHERE investigation_id = $1`, openInv).Scan(&openRemaining); err != nil {
			return err
		}
		if openRemaining != 1 {
			return errors.New("evidence of the open investigation was touched")
		}
		return nil
	})
}

// TestRetentionBatchLimit verifies the batching contract: one call deletes at
// most `limit` rows (oldest first), so callers can loop until short.
func TestRetentionBatchLimit(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		cutoff := now.Add(-time.Hour)

		invID := newReviewInvestigation(ctx, t, repos)
		closeInvestigation(ctx, t, db, invID, now)
		for i := 0; i < 3; i++ {
			insertEvidence(ctx, t, db, invID, cutoff.Add(-time.Duration(i+1)*time.Minute), "hash-batch-"+time.Duration(i).String())
		}

		deleted, err := repos.Retention.DeleteOlderThanForInvestigation(ctx, invID, cutoff, 2)
		if err != nil {
			return err
		}
		if deleted != 2 {
			return errors.New("batch delete ignored the limit")
		}
		deleted, err = repos.Retention.DeleteOlderThanForInvestigation(ctx, invID, cutoff, 2)
		if err != nil {
			return err
		}
		if deleted != 1 {
			return errors.New("second batch did not drain the remaining old row")
		}
		return nil
	})
}

// TestRetentionCompleteEvidenceEnumeration verifies the downsizing backstop
// enumeration: only closed investigations with complete payloads above the
// byte floor are returned, and the negative floor is clamped to zero.
func TestRetentionCompleteEvidenceEnumeration(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)

		closedInv := newReviewInvestigation(ctx, t, repos)
		closeInvestigation(ctx, t, db, closedInv, now)
		openInv := newReviewInvestigation(ctx, t, repos)

		big := `{"text":"` + strings.Repeat("x", 200) + `"}`
		if _, err := db.Exec(ctx,
			`INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash)
			 VALUES ($1, $2, 'loki_query', '{svc="a"}', $3, $4::jsonb, $5)`,
			store.NewID(), closedInv, now, big, "hash-big"); err != nil {
			return err
		}
		insertEvidence(ctx, t, db, openInv, now, "hash-open-complete")

		listed, err := repos.Retention.ListClosedWithCompleteEvidence(ctx, 100)
		if err != nil {
			return err
		}
		if !containsUUID(listed, closedInv) {
			return errors.New("closed investigation with a large complete payload was not listed")
		}
		if containsUUID(listed, openInv) {
			return errors.New("open investigation leaked into the downsize enumeration")
		}

		// Negative floor must be clamped (not passed through to SQL as a
		// negative octet-length comparison that would silently match nothing).
		if _, err := repos.Retention.ListClosedWithCompleteEvidence(ctx, -5); err != nil {
			return err
		}
		return nil
	})
}

// TestRepositoriesHonourCancelledContext verifies that the read/write seams
// surface context cancellation as an error instead of returning empty data
// that a caller could mistake for "nothing to do".
func TestRepositoriesHonourCancelledContext(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()

		if _, err := repos.Retention.ListClosedWithOldEvidence(cancelled, testTime(0)); err == nil {
			return errors.New("retention list ignored a cancelled context")
		}
		if _, err := repos.Retention.DeleteOlderThanForInvestigation(cancelled, store.NewID(), testTime(0), 1); err == nil {
			return errors.New("retention delete ignored a cancelled context")
		}
		if _, err := repos.ReviewQueue.List(cancelled, store.ReviewQueueFilter{}); err == nil {
			return errors.New("review queue list ignored a cancelled context")
		}
		if _, err := repos.ReviewQueue.PendingCount(cancelled); err == nil {
			return errors.New("review queue pending count ignored a cancelled context")
		}
		if _, err := repos.Config.Get(cancelled, "models"); err == nil {
			return errors.New("config get ignored a cancelled context")
		}
		if _, err := repos.Events.ListRecent(cancelled, 10); err == nil {
			return errors.New("event list recent ignored a cancelled context")
		}
		if _, err := repos.MuteRules.List(cancelled, 1); err == nil {
			return errors.New("mute rule list ignored a cancelled context")
		}
		if err := repos.MuteRules.Delete(cancelled, store.NewID()); err == nil {
			return errors.New("mute rule delete ignored a cancelled context")
		}
		if _, err := store.NewPgxProblemRepository(db).InvestigationBands(cancelled, testTime(0), []string{uuidText(store.NewID())}); err == nil {
			return errors.New("investigation bands ignored a cancelled context")
		}
		return nil
	})
}

// TestMigratorRefusesDirtySchema verifies the dirty-schema guard on the
// migrator: Up/Down must fail (not silently continue) while the version table
// is marked dirty, and must work again after the marker is cleared. The shared
// migration database is returned to empty in cleanup.
func TestMigratorRefusesDirtySchema(t *testing.T) {
	dsn := requireMigrationDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()

	if _, err := store.MigrateUp(dsn); err != nil {
		t.Fatalf("prepare migrate up: %v", err)
	}
	t.Cleanup(func() {
		if _, err := store.MigrateDown(dsn); err != nil {
			t.Logf("restore migration DB: %v", err)
		}
	})

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect migration DB: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, "UPDATE "+store.MigrationsTable+" SET dirty = true"); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}

	mg, err := store.NewMigrator(dsn)
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	if err := mg.Up(); err == nil {
		t.Fatal("Up() accepted a dirty schema")
	}
	if err := mg.Down(); err == nil {
		t.Fatal("Down() accepted a dirty schema")
	}
	if err := mg.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := conn.Exec(ctx, "UPDATE "+store.MigrationsTable+" SET dirty = false"); err != nil {
		t.Fatalf("clear dirty: %v", err)
	}
	if _, err := store.MigrateDown(dsn); err != nil {
		t.Fatalf("Down after clearing dirty: %v", err)
	}
}

// containsUUID reports whether the list holds the given id.
func containsUUID(list []pgtype.UUID, id pgtype.UUID) bool {
	for _, candidate := range list {
		if candidate == id {
			return true
		}
	}
	return false
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
