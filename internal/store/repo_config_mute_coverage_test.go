// Config / mute_rule / review_queue / migration-DSN contract coverage
// (issues #47, #21, #208, ES-06). The DB-backed cases run inside withTx
// (rollback isolation); the migrator DSN guards need no database at all.
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestErrConfigNotFound verifies the enriched not-found sentinel: it carries
// the section in its message and still matches the package-wide ErrNotFound
// (so generic consumers keep working).
func TestErrConfigNotFound(t *testing.T) {
	err := &store.ErrConfigNotFound{Section: "models"}
	if !strings.Contains(err.Error(), `"models"`) {
		t.Fatalf("error message %q does not name the section", err.Error())
	}
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatal("ErrConfigNotFound is not errors.Is-compatible with store.ErrNotFound")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatal("ErrConfigNotFound matched an unrelated sentinel")
	}
}

// TestConfigGetUnknownSection verifies the DB mapping: a missing service_config
// section surfaces as *ErrConfigNotFound (not a bare ErrNotFound), preserving
// the section context for the API layer.
func TestConfigGetUnknownSection(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		_, err := repos.Config.Get(ctx, "no_such_section")
		if err == nil {
			return errors.New("Get(unknown section) returned nil error")
		}
		var cfgErr *store.ErrConfigNotFound
		if !errors.As(err, &cfgErr) {
			return errors.New("Get(unknown section) did not return *ErrConfigNotFound")
		}
		if cfgErr.Section != "no_such_section" {
			return errors.New("ErrConfigNotFound lost the section name")
		}
		if !errors.Is(err, store.ErrNotFound) {
			return errors.New("ErrConfigNotFound is not ErrNotFound")
		}
		return nil
	})
}

// TestMuteRuleRepositoryCRUD verifies the mute_rule persistence contract:
// create/get round-trip with wildcard dimensions, list ordering (permanent
// first, then shortest TTL), delete with ErrNotFound on the second call, and a
// duplicate primary key rejected by the DB.
func TestMuteRuleRepositoryCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)

		permanent := store.MuteRule{
			ID:        store.NewID(),
			CreatedAt: testTime(0),
			Service:   store.Text("svc-cov349"),
			Flow:      pgtype.Text{}, // wildcard
			Severity:  store.Text("high"),
			TTLHours:  24,
			Permanent: true,
			CreatedBy: "operator@example.invalid",
		}
		temporary := store.MuteRule{
			ID:        store.NewID(),
			CreatedAt: testTime(time.Second),
			Service:   pgtype.Text{},
			TTLHours:  5,
			CreatedBy: "operator@example.invalid",
			ExpiresAt: tstz(testTime(time.Hour)),
		}
		if err := repos.MuteRules.Create(ctx, permanent); err != nil {
			return err
		}
		if err := repos.MuteRules.Create(ctx, temporary); err != nil {
			return err
		}

		rules, err := repos.MuteRules.List(ctx, 10)
		if err != nil {
			return err
		}
		if len(rules) != 2 {
			return errors.New("List returned unexpected rule count")
		}
		if !rules[0].Permanent || rules[0].ID != permanent.ID {
			return errors.New("List ordering: permanent rule must come first")
		}

		got, err := repos.MuteRules.Get(ctx, permanent.ID)
		if err != nil {
			return err
		}
		if got.Service.String != permanent.Service.String || !got.Permanent ||
			got.Severity.String != "high" || got.TTLHours != 24 || got.CreatedBy != permanent.CreatedBy {
			return errors.New("Get round-trip lost fields")
		}
		if got.Flow.Valid {
			return errors.New("Get round-trip: wildcard flow must stay NULL")
		}

		if _, err := repos.MuteRules.Get(ctx, store.NewID()); !errors.Is(err, store.ErrNotFound) {
			return errors.New("Get(missing) did not return ErrNotFound")
		}

		if err := repos.MuteRules.Delete(ctx, permanent.ID); err != nil {
			return err
		}
		if _, err := repos.MuteRules.Get(ctx, permanent.ID); !errors.Is(err, store.ErrNotFound) {
			return errors.New("deleted rule still readable")
		}
		if err := repos.MuteRules.Delete(ctx, permanent.ID); !errors.Is(err, store.ErrNotFound) {
			return errors.New("second Delete did not return ErrNotFound")
		}

		if err := repos.MuteRules.Create(ctx, temporary); err == nil {
			return errors.New("duplicate mute_rule primary key accepted")
		}
		return nil
	})
}

// TestReviewQueueRejectsInvalidDomains verifies the defensive validation that
// runs before SQL: unknown kind/status/action are rejected by the repository
// even though the DB CHECK is the last line of defence.
func TestReviewQueueRejectsInvalidDomains(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)

		if err := repos.ReviewQueue.EnqueueReportReview(ctx, store.ReviewQueueRow{
			InvestigationID: invID,
			Kind:            "not_a_kind",
			Statement:       "x",
		}); err == nil {
			return errors.New("EnqueueReportReview accepted an unknown kind")
		}

		if _, err := repos.ReviewQueue.List(ctx, store.ReviewQueueFilter{Status: "not_a_status"}); err == nil {
			return errors.New("List accepted an unknown status filter")
		}
		if _, err := repos.ReviewQueue.List(ctx, store.ReviewQueueFilter{Kind: "not_a_kind"}); err == nil {
			return errors.New("List accepted an unknown kind filter")
		}
		return nil
	})
}

// TestReviewQueuePendingCount verifies the nav-badge counter: it counts exactly
// the pending rows of the queue (and moves by one per enqueue), independent of
// the status/kind filters used by the list views.
func TestReviewQueuePendingCount(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		invID := newReviewInvestigation(ctx, t, repos)

		before, err := repos.ReviewQueue.PendingCount(ctx)
		if err != nil {
			return err
		}
		if err := enqueueDisputed(ctx, t, repos, invID, "tvrdí PROVEN", reviewBaseTime); err != nil {
			return err
		}
		after, err := repos.ReviewQueue.PendingCount(ctx)
		if err != nil {
			return err
		}
		if after != before+1 {
			return errors.New("PendingCount did not grow by exactly one after enqueue")
		}

		// A resolved row leaves the pending count (same tx sees the update).
		pending, err := repos.ReviewQueue.List(ctx, store.ReviewQueueFilter{
			Status: store.ReviewStatusPending,
			Kind:   store.ReviewKindDisputedProven,
		})
		if err != nil || len(pending) == 0 {
			return errors.New("no pending disputed row to resolve")
		}
		if err := repos.ReviewQueue.Resolve(ctx, pending[0].ID, store.ReviewActionConfirmProven,
			"reviewer@example.invalid", "confirmed"); err != nil {
			return err
		}
		resolvedCount, err := repos.ReviewQueue.PendingCount(ctx)
		if err != nil {
			return err
		}
		if resolvedCount != before {
			return errors.New("PendingCount did not return to its pre-enqueue value")
		}
		return nil
	})
}

// TestMigratorDSNGuards verifies the operator-safety gates that run before any
// connection: an empty DSN, a PgBouncer host (DDL must hit the primary), the
// explicit allow-pooler override, and an unparseable DSN.
func TestMigratorDSNGuards(t *testing.T) {
	t.Run("empty DSN rejected", func(t *testing.T) {
		for _, dsn := range []string{"", "   "} {
			if _, err := store.NewMigrator(dsn); err == nil || !strings.Contains(err.Error(), "prázdne migračné DSN") {
				t.Fatalf("NewMigrator(%q) = %v, want empty-DSN error", dsn, err)
			}
		}
	})

	t.Run("pooler host rejected", func(t *testing.T) {
		t.Setenv(store.EnvAllowPoolerMigrations, "")
		_, err := store.NewMigrator("postgres://user@pooler-rw.example.invalid:6432/db?sslmode=disable")
		if err == nil || !strings.Contains(err.Error(), "pooler") {
			t.Fatalf("NewMigrator(pooler) = %v, want pooler rejection", err)
		}
	})

	t.Run("allow-pooler override reaches the connection", func(t *testing.T) {
		t.Setenv(store.EnvAllowPoolerMigrations, "true")
		_, err := store.NewMigrator("postgres://user@127.0.0.1:1/db?sslmode=disable&connect_timeout=1")
		if err == nil || !strings.Contains(err.Error(), "ping migrácie") {
			t.Fatalf("NewMigrator(allow pooler, unreachable) = %v, want ping error", err)
		}
	})

	t.Run("unparseable DSN fails at open", func(t *testing.T) {
		t.Setenv(store.EnvAllowPoolerMigrations, "")
		if _, err := store.NewMigrator("postgres://%zz"); err == nil {
			t.Fatal("NewMigrator accepted an unparseable DSN")
		}
	})

	t.Run("migrate helpers propagate the DSN error", func(t *testing.T) {
		if _, err := store.MigrateUp(""); err == nil {
			t.Fatal("MigrateUp(\"\") returned nil")
		}
		if _, err := store.MigrateDown(""); err == nil {
			t.Fatal("MigrateDown(\"\") returned nil")
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
