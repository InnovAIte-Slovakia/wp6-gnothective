// notification_tier_state (000022) — round-trip testy repository (requirement
// decision record D2). Rovnaký vzor ako repo_crud_test.go: každý test beží vo
// vlastnej transakcii s rollbackom (withTx), takže testy sa navzájom nevidia
// a ich poradie je ľubovoľné. Overuje sa:
//   - GetTierState nenájdené → ErrNotFound smeruje na zero hodnotu u volajúceho
//     (SentProvider sémantika: chýbajúca história nie je chyba),
//   - UpsertTierState je IDEMPOTENTNÝ upsert (druhý zápis prepíše, nevznikne
//     druhý riadok),
//   - globálny digest riadok cluster_id = ” funguje ako každý iný (D2),
//   - nulový last_sent_at sa odmietne (fail-fast, nie rok 1 do timestamptz).
package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// tierStateFor — stav kopy s explicitnými hodnotami (testTime drží
// mikrosekundovú presnosť, aby round-trip nesedel na nižších rádoch).
func tierStateFor(clusterID, tier string, sentAt time.Time) store.NotificationTierState {
	return store.NotificationTierState{
		ClusterID:          clusterID,
		Tier:               tier,
		LastSentAt:         sentAt,
		LastVerdict:        "PROVEN",
		LastSeverityMedian: "high",
		LastStallReason:    "",
		LastDigestDay:      "2026-09-13",
	}
}

// TestTierStateGetMissingIsNotFound — nenájdená kopa → ErrNotFound (a NIE
// nil-riadok): volajúci (cmd adaptér) z toho robí zero TierState + nil error.
func TestTierStateGetMissingIsNotFound(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxTierStateRepository(db)
		_, err := repo.GetTierState(ctx, "00000000-0000-0000-0000-0000000000ff")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("chýbajúca kopa: got %v, want store.ErrNotFound", err)
		}
		return nil
	})
}

// TestTierStateUpsertRoundTrip — insert → get vráti uložené hodnoty; druhý
// upsert s inými hodnotami ich PREPÍŠE (ON CONFLICT DO UPDATE, jeden riadok
// na kopu — žiadne hromadenie histórie, na to je E-13/audit).
func TestTierStateUpsertRoundTrip(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxTierStateRepository(db)
		cluster := "00000000-0000-0000-0000-0000000000a1"
		first := tierStateFor(cluster, "tier1", testTime(-2*time.Hour))
		if err := repo.UpsertTierState(ctx, first); err != nil {
			return err
		}
		got, err := repo.GetTierState(ctx, cluster)
		if err != nil {
			return err
		}
		eq(t, "cluster_id", got.ClusterID, cluster)
		eq(t, "tier", got.Tier, "tier1")
		eq(t, "last_verdict", got.LastVerdict, "PROVEN")
		eq(t, "last_severity_median", got.LastSeverityMedian, "high")
		eq(t, "last_digest_day", got.LastDigestDay, "2026-09-13")
		timeEq(t, "last_sent_at", got.LastSentAt, first.LastSentAt)

		second := tierStateFor(cluster, "tier2", testTime(-time.Minute))
		second.LastVerdict = "UNRESOLVED"
		second.LastSeverityMedian = "critical"
		if err := repo.UpsertTierState(ctx, second); err != nil {
			return err
		}
		got, err = repo.GetTierState(ctx, cluster)
		if err != nil {
			return err
		}
		eq(t, "tier (prepis)", got.Tier, "tier2")
		eq(t, "last_verdict (prepis)", got.LastVerdict, "UNRESOLVED")
		eq(t, "last_severity_median (prepis)", got.LastSeverityMedian, "critical")
		timeEq(t, "last_sent_at (prepis)", got.LastSentAt, second.LastSentAt)
		return nil
	})
}

// TestTierStateGlobalDigestRow — globálny digest riadok cluster_id = ” je
// platný riadok (D2: digest je jeden za deň pre celý systém, nie per kopa) a
// nesmie kolidovať s per-kopa riadkom.
func TestTierStateGlobalDigestRow(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxTierStateRepository(db)
		global := tierStateFor("", "digest", testTime(-time.Hour))
		if err := repo.UpsertTierState(ctx, global); err != nil {
			return err
		}
		got, err := repo.GetTierState(ctx, "")
		if err != nil {
			return err
		}
		eq(t, "cluster_id (global)", got.ClusterID, "")
		eq(t, "tier (global)", got.Tier, "digest")
		eq(t, "last_digest_day (global)", got.LastDigestDay, "2026-09-13")
		return nil
	})
}

// TestTierStateRejectsZeroSentAt — nulový last_sent_at = chyba na vstupe
// (NOT NULL stĺpec; nulový time.Time by zapísal rok 1 a falošne "zmladil"
// cooldown kotvu — rovnaká úvaha ako TstzOr v helpers.go).
func TestTierStateRejectsZeroSentAt(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxTierStateRepository(db)
		state := store.NotificationTierState{ClusterID: "00000000-0000-0000-0000-0000000000b2", Tier: "tier1"}
		if err := repo.UpsertTierState(ctx, state); err == nil {
			return errors.New("nulový last_sent_at sa očakával ako chyba, prešel bez chyby")
		}
		return nil
	})
}

// TestTierStateTierCheckRejectsUnknown — CHECK obmedzenie na tier enum
// (tier1|tier2|digest) je vynútené v DB: neznáma hodnota musí padnúť na
// vpise (fail-fast), nie sa ticho hromadiť.
func TestTierStateTierCheckRejectsUnknown(t *testing.T) {
	withTxWantErr(t, "notification_tier_state_tier_check", func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxTierStateRepository(db)
		state := tierStateFor("00000000-0000-0000-0000-0000000000c3", "tier9", testTime(0))
		return repo.UpsertTierState(ctx, state)
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
