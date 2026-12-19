// CHECK-obmedzenia schémy: každá ENUM-množina aj numerická poistka je
// vynútená v DDL (migrations/*.up.sql), nie v Go. Tieto testy dokazujú, že
// neznáma hodnota padne už na vpise s presným menom obmedzenia (fail-loud),
// nie sa ticho zahodí alebo prepíše — a že hraničné prípustné hodnoty
// (mute_window/min_interval = 0, ttl > 0, activation gate s confirmed_by,
// veľkosť raw_result tesne pod stropom) prejdú. Jeden subtest na reálne
// existujúci CHECK (U4); notification_rule NEMÁ enum-CHECK na channel/target
// (§2 E-12: wildcard/unknown-enum je doména core vrstvy, nie DB).
package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// seedProblemClusterID — FK rodič investigácie (problem_cluster, 000003).
// Vracia id ako reťazec, aby sa dal priamo viazať do cudzieho kľúča dieťaťa.
func seedProblemClusterID(ctx context.Context, t *testing.T, db store.DB) string {
	t.Helper()
	id := store.NewID()
	if _, err := db.Exec(ctx, "INSERT INTO problem_cluster (id, category) VALUES ($1, 'network')", id); err != nil {
		t.Fatalf("seed problem_cluster: %v", err)
	}
	return id.String()
}

// seedInvestigationID — FK rodič evidence/hypothesis/feedback (000005).
// Viaže sa na čerstvo vytvorený cluster (problem_cluster FK, ON DELETE RESTRICT).
func seedInvestigationID(ctx context.Context, t *testing.T, db store.DB) string {
	t.Helper()
	clusterID := seedProblemClusterID(ctx, t, db)
	id := store.NewID()
	if _, err := db.Exec(ctx,
		"INSERT INTO investigation (id, problem_cluster_id, state) VALUES ($1, $2, 'new')", id, clusterID); err != nil {
		t.Fatalf("seed investigation: %v", err)
	}
	return id.String()
}

// seedNotificationRuleID — FK rodič notification_sent (000014, rule_id NOT NULL).
func seedNotificationRuleID(ctx context.Context, t *testing.T, db store.DB) string {
	t.Helper()
	id := store.NewID()
	if _, err := db.Exec(ctx,
		"INSERT INTO notification_rule (id, channel, target) VALUES ($1, 'email', 'oncall')", id); err != nil {
		t.Fatalf("seed notification_rule: %v", err)
	}
	return id.String()
}

// TestStoreCHECKRejectsInvalidEnum — každá ENUM-množina v schéme (IN (...)) je
// vynútená v DB: neznámy literál padne na vpise s presným menom obmedzenia.
// Subtest pokrýva všetkých 12 enum-CHECK klauzúl z U4 (fail-loud, withTxWantErr).
func TestStoreCHECKRejectsInvalidEnum(t *testing.T) {
	// notification_outbox.tier IN (tier1|tier2|digest) — 000023:48.
	t.Run("outbox_tier", func(t *testing.T) {
		withTxWantErr(t, "notification_outbox_tier_check", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO notification_outbox (tier, priority, next_attempt_at) VALUES ('tier9', 0, now())")
			return err
		})
	})

	// notification_outbox.state IN (pending|delivered|failed) — 000023:50.
	t.Run("outbox_state", func(t *testing.T) {
		withTxWantErr(t, "notification_outbox_state_check", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO notification_outbox (tier, priority, next_attempt_at, state) VALUES ('tier1', 0, now(), 'bogus')")
			return err
		})
	})

	// notification_tier_state.tier IN (tier1|tier2|digest) — 000022:34.
	t.Run("tier_state_tier", func(t *testing.T) {
		withTxWantErr(t, "notification_tier_state_tier_check", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO notification_tier_state (cluster_id, tier, last_sent_at) VALUES ('c-1', 'tier9', now())")
			return err
		})
	})

	// orbit_env_snapshot.state IN (NOISY|TROUBLED|SILENT) — 000020:24.
	t.Run("orbit_env_state", func(t *testing.T) {
		withTxWantErr(t, "orbit_env_snapshot_state_check", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO orbit_env_snapshot (source, state, synced_at) VALUES ('src-1', 'WEIRD', now())")
			return err
		})
	})

	// notification_sent.status IN (pending|retry|sent|failed) — 000014:12.
	t.Run("notification_sent_status", func(t *testing.T) {
		withTxWantErr(t, "notification_sent_status_check", func(ctx context.Context, db store.DB) error {
			ruleID := seedNotificationRuleID(ctx, t, db)
			_, err := db.Exec(ctx,
				"INSERT INTO notification_sent (id, rule_id, status) VALUES ($1, $2, 'bogus')", store.NewID(), ruleID)
			return err
		})
	})

	// acknowledgement.kind IN (flow|problem) — 000011:15.
	t.Run("acknowledgement_kind", func(t *testing.T) {
		withTxWantErr(t, "acknowledgement_kind_check", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO acknowledgement (id, kind, target, ttl_hours, created_by, expires_at) VALUES ($1, 'bogus', 'x', 24, 'op', now())",
				store.NewID())
			return err
		})
	})

	// known_pattern.source IN (human_confirmed|llm_candidate) — 000010:18.
	t.Run("known_pattern_source", func(t *testing.T) {
		withTxWantErr(t, "known_pattern_source_check", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO known_pattern (id, pattern_signature, category, resolution, source) VALUES ($1, 'sig', 'c', 'r', 'rogue')",
				store.NewID())
			return err
		})
	})

	// investigation_feedback.rating IN (confirmed|incorrect|partial) — 000009:15.
	t.Run("investigation_feedback_rating", func(t *testing.T) {
		withTxWantErr(t, "investigation_feedback_rating_check", func(ctx context.Context, db store.DB) error {
			invID := seedInvestigationID(ctx, t, db)
			_, err := db.Exec(ctx,
				"INSERT INTO investigation_feedback (id, investigation_id, rating, created_by) VALUES ($1, $2, 'bogus', 'op')",
				store.NewID(), invID)
			return err
		})
	})

	// hypothesis.status IN (PROVEN|ELIMINATED|UNRESOLVED) — 000007:16.
	t.Run("hypothesis_status", func(t *testing.T) {
		withTxWantErr(t, "hypothesis_status_check", func(ctx context.Context, db store.DB) error {
			invID := seedInvestigationID(ctx, t, db)
			_, err := db.Exec(ctx,
				"INSERT INTO hypothesis (id, investigation_id, ord, \"text\", status) VALUES ($1, $2, 1, 'H1', 'BOGUS')",
				store.NewID(), invID)
			return err
		})
	})

	// investigation.state IN (new|queued|...|canceled) — 000005:23.
	t.Run("investigation_state", func(t *testing.T) {
		withTxWantErr(t, "investigation_state_check", func(ctx context.Context, db store.DB) error {
			clusterID := seedProblemClusterID(ctx, t, db)
			_, err := db.Exec(ctx,
				"INSERT INTO investigation (id, problem_cluster_id, state) VALUES ($1, $2, 'bogus')", store.NewID(), clusterID)
			return err
		})
	})

	// investigation.stall_reason IS NULL OR IN (...) — 000005:25 (state platný).
	t.Run("investigation_stall_reason", func(t *testing.T) {
		withTxWantErr(t, "investigation_stall_reason_check", func(ctx context.Context, db store.DB) error {
			clusterID := seedProblemClusterID(ctx, t, db)
			_, err := db.Exec(ctx,
				"INSERT INTO investigation (id, problem_cluster_id, state, stall_reason) VALUES ($1, $2, 'new', 'bogus')",
				store.NewID(), clusterID)
			return err
		})
	})

	// problem_instance.state IN (active|stale|muted|resolved) — 000002:16.
	t.Run("problem_instance_state", func(t *testing.T) {
		withTxWantErr(t, "problem_instance_state_check", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, state, last_change) VALUES ($1, 'fp', now(), now(), 'bogus', now())",
				store.NewID())
			return err
		})
	})
}

// TestStoreCHECKNonNegativeIntegers — celočíselné poistky >= 0 / > 0: záporná
// hodnota padne (fail-loud), hraničná prípustná hodnota (0 pre mute_window a
// min_interval; kladné pre ttl) prejde a po commite sa prečíta z poolu.
func TestStoreCHECKNonNegativeIntegers(t *testing.T) {
	// mute_window < 0 zamietnuté — 000013:14.
	t.Run("rule_mute_window_negative", func(t *testing.T) {
		withTxWantErr(t, "notification_rule_mute_window_nonnegative", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO notification_rule (id, channel, target, mute_window) VALUES ($1, 'email', 'x', -1)", store.NewID())
			return err
		})
	})

	// min_interval < 0 zamietnuté — 000013:15.
	t.Run("rule_min_interval_negative", func(t *testing.T) {
		withTxWantErr(t, "notification_rule_min_interval_nonnegative", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO notification_rule (id, channel, target, min_interval) VALUES ($1, 'email', 'x', -1)", store.NewID())
			return err
		})
	})

	// mute_window = 0 prejde — dolná hraničná hodnota je prípustná (perzistencia).
	t.Run("rule_mute_window_zero_ok", func(t *testing.T) {
		id := store.NewID()
		withCommittedTx(t,
			func(ctx context.Context, db store.DB) error {
				_, err := db.Exec(ctx,
					"INSERT INTO notification_rule (id, channel, target, mute_window) VALUES ($1, 'email', 'x', 0)", id)
				return err
			},
			func(ctx context.Context, db store.DB) error {
				var got int
				return db.QueryRow(ctx, "SELECT mute_window FROM notification_rule WHERE id = $1", id).Scan(&got)
			},
		)
	})

	// min_interval = 0 prejde — dolná hraničná hodnota je prípustná.
	t.Run("rule_min_interval_zero_ok", func(t *testing.T) {
		id := store.NewID()
		withCommittedTx(t,
			func(ctx context.Context, db store.DB) error {
				_, err := db.Exec(ctx,
					"INSERT INTO notification_rule (id, channel, target, min_interval) VALUES ($1, 'email', 'x', 0)", id)
				return err
			},
			func(ctx context.Context, db store.DB) error {
				var got int
				return db.QueryRow(ctx, "SELECT min_interval FROM notification_rule WHERE id = $1", id).Scan(&got)
			},
		)
	})

	// ttl_hours = 0 zamietnuté — acknowledgement_ttl_positive vyžaduje > 0 (000011:16).
	t.Run("ack_ttl_zero", func(t *testing.T) {
		withTxWantErr(t, "acknowledgement_ttl_positive", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO acknowledgement (id, kind, target, ttl_hours, created_by, expires_at) VALUES ($1, 'flow', 'x', 0, 'op', now())",
				store.NewID())
			return err
		})
	})

	// ttl_hours = 1 prejde — kladné ttl je prípustné.
	t.Run("ack_ttl_positive_ok", func(t *testing.T) {
		id := store.NewID()
		withCommittedTx(t,
			func(ctx context.Context, db store.DB) error {
				_, err := db.Exec(ctx,
					"INSERT INTO acknowledgement (id, kind, target, ttl_hours, created_by, expires_at) VALUES ($1, 'flow', 'x', 1, 'op', now())", id)
				return err
			},
			func(ctx context.Context, db store.DB) error {
				var got int
				return db.QueryRow(ctx, "SELECT ttl_hours FROM acknowledgement WHERE id = $1", id).Scan(&got)
			},
		)
	})
}

// TestStoreCHECKKnownPatternActivationGate — activation gate (000010:20):
// activated = true si vyžaduje confirmed_by NOT NULL (fast-path iba pre
// human_confirmed, žiadna self-confirmation slučka). aktivovaný riadok bez
// potvrdzovateľa padne; s potvrdzovateľom prejde.
func TestStoreCHECKKnownPatternActivationGate(t *testing.T) {
	// activated = true BEZ confirmed_by je zamietnuté.
	t.Run("activated_without_confirmer", func(t *testing.T) {
		withTxWantErr(t, "known_pattern_activation_gate", func(ctx context.Context, db store.DB) error {
			_, err := db.Exec(ctx,
				"INSERT INTO known_pattern (id, pattern_signature, category, resolution, source, activated) VALUES ($1, 'sig', 'c', 'r', 'human_confirmed', true)",
				store.NewID())
			return err
		})
	})

	// activated = true S confirmed_by prejde — gate je splnený.
	t.Run("activated_with_confirmer_ok", func(t *testing.T) {
		id := store.NewID()
		withCommittedTx(t,
			func(ctx context.Context, db store.DB) error {
				_, err := db.Exec(ctx,
					"INSERT INTO known_pattern (id, pattern_signature, category, resolution, source, activated, confirmed_by) VALUES ($1, 'sig', 'c', 'r', 'human_confirmed', true, 'op-1')", id)
				return err
			},
			func(ctx context.Context, db store.DB) error {
				var got bool
				return db.QueryRow(ctx, "SELECT activated FROM known_pattern WHERE id = $1", id).Scan(&got)
			},
		)
	})
}

// TestStoreCHECKEvidenceSizeLimit — evidence.raw_result strop po migrácii
// 000043 (review finding D1, decision record-001): 16777216 bajtov (16 MiB).
// Tesne nad novým stropom padne; starý 256 KiB strop (000006) je historická
// hranica — 262145 bajtov už prejde, lebo plný payload sa ukladá.
func TestStoreCHECKEvidenceSizeLimit(t *testing.T) {
	// raw_result > 16777216 bajtov zamietnuté (jsonb text = obsah + 9 bajtov).
	t.Run("over_16mib_limit", func(t *testing.T) {
		withTxWantErr(t, "evidence_raw_result_limit", func(ctx context.Context, db store.DB) error {
			invID := seedInvestigationID(ctx, t, db)
			big := fmt.Sprintf(`{"r":"%s"}`, strings.Repeat("x", 16*1024*1024+1))
			_, err := db.Exec(ctx,
				"INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash) VALUES ($1, $2, 't', 'q', now(), $3::jsonb, 'h')",
				store.NewID(), invID, big)
			return err
		})
	})

	// Starý 256 KiB strop je prekonaný: 262145 bajtov sa uloží CELÉ.
	t.Run("old_256k_boundary_now_ok", func(t *testing.T) {
		id := store.NewID()
		withCommittedTx(t,
			func(ctx context.Context, db store.DB) error {
				invID := seedInvestigationID(ctx, t, db)
				_, err := db.Exec(ctx,
					"INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash) VALUES ($1, $2, 't', 'q', now(), $3::jsonb, 'h')",
					id, invID, fmt.Sprintf(`{"r":"%s"}`, strings.Repeat("x", 262145)))
				return err
			},
			func(ctx context.Context, db store.DB) error {
				var n int64
				if err := db.QueryRow(ctx,
					"SELECT octet_length(raw_result::text) FROM evidence WHERE id = $1", id).Scan(&n); err != nil {
					return err
				}
				if n <= 262144 {
					return fmt.Errorf("octet_length = %d, očakávam > 262144 (starý 000006 strop už neplatí)", n)
				}
				return nil
			},
		)
	})

	// raw_result v rámci limitu prejde (malý jsonb objekt).
	t.Run("within_limit_ok", func(t *testing.T) {
		id := store.NewID()
		withCommittedTx(t,
			func(ctx context.Context, db store.DB) error {
				invID := seedInvestigationID(ctx, t, db)
				_, err := db.Exec(ctx,
					"INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash) VALUES ($1, $2, 't', 'q', now(), $3::jsonb, 'h')",
					id, invID, `{"r":"ok"}`)
				return err
			},
			func(ctx context.Context, db store.DB) error {
				var n int64
				return db.QueryRow(ctx, "SELECT octet_length(raw_result::text) FROM evidence WHERE id = $1", id).Scan(&n)
			},
		)
	})
}

// Generated/modified by AI Kilo Agent, used model litellm/glm-5.3-flash
