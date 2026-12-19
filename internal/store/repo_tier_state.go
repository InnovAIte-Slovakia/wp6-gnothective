package store

import (
	"context"
	"fmt"
)

// notificationTierStateCols — poradie stĺpcov pre select aj scan (jediný
// zdroj pravdy; žiadne "SELECT *").
const notificationTierStateCols = "cluster_id, tier, last_sent_at, last_verdict, " +
	"last_severity_median, last_stall_reason, last_digest_day"

// TierStateRepository — notification_tier_state (000022, requirement; decision record
// D2). Stav tier enginu je JEDEN riadok na kopu; globálny digest riadok má
// ClusterID = "" (prázdny reťazec — digest je jeden za deň pre celý systém).
//
// Tabuľka je mimo E-xx číslovania §2 (research-born, precedens 000020)
// E-13 nemá tier discriminator ani globálny riadok a je viazaná na pravidlo,
// preto sa per-kopa cooldown nedá držať v nej (ADR D2).
type TierStateRepository interface {
	// GetTierState — stav kopy; NENÁJDENÉ = zero hodnota + nil error (rovnaká
	// sémantika ako LastSentForRuleCluster / SentProvider: chýbajúca história
	// nie je chyba, je to "cooldown sa neuplatní").
	GetTierState(ctx context.Context, clusterID string) (NotificationTierState, error)
	// UpsertTierState — atomický zápis (ON CONFLICT (cluster_id) DO UPDATE):
	// jeden riadok na kopu sa prepisuje, nie hromadí. Volá sa PRI ÚSPEŠNOM
	// rozhodnutí (ADR D8: "sent" = rozhodnutie emitted; doručenie je requirement
	// outbox — táto tabuľka NIE JE outbox).
	UpsertTierState(ctx context.Context, state NotificationTierState) error
}

// PgxTierStateRepository — TierStateRepository na pgx.
type PgxTierStateRepository struct{ db DB }

// NewPgxTierStateRepository — DB = pool alebo tx.
func NewPgxTierStateRepository(db DB) *PgxTierStateRepository {
	return &PgxTierStateRepository{db: db}
}

// scanTierState — jeden riadok → model. wrapNoRows prevádza pgx.ErrNoRows na
// store.ErrNotFound (jednotná chybová sémantika balíka).
func scanTierState(s rowScanner) (NotificationTierState, error) {
	var st NotificationTierState
	err := s.Scan(&st.ClusterID, &st.Tier, &st.LastSentAt, &st.LastVerdict,
		&st.LastSeverityMedian, &st.LastStallReason, &st.LastDigestDay)
	return st, wrapNoRows(err)
}

// GetTierState — pozri komentár v rozhraní. Nenájdené → ErrNotFound (volajúci
// v cmd ho mapuje na zero TierState, rovnako ako SentProvider adaptér).
func (r *PgxTierStateRepository) GetTierState(ctx context.Context, clusterID string) (NotificationTierState, error) {
	q := selectPrefix + notificationTierStateCols +
		" FROM notification_tier_state WHERE cluster_id = $1"
	return scanTierState(r.db.QueryRow(ctx, q, clusterID))
}

// UpsertTierState — INSERT … ON CONFLICT (cluster_id) DO UPDATE. `last_sent_at`
// je NOT NULL (migrácia 000022): nulový čas by do timestamptz vložil rok 1,
// preto sa nulová hodnota zachytí tu (fail-fast na vstupe, nie tichý zápis
// nezmyselnej kotvy času — rovnaká úvaha ako TstzOr v helpers.go).
func (r *PgxTierStateRepository) UpsertTierState(ctx context.Context, state NotificationTierState) error {
	if state.LastSentAt.IsZero() {
		return fmt.Errorf("store: notification_tier_state upsert: last_sent_at musí byť nenulový čas (kopa %q)", state.ClusterID)
	}
	const q = `INSERT INTO notification_tier_state
			(cluster_id, tier, last_sent_at, last_verdict, last_severity_median,
			 last_stall_reason, last_digest_day)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (cluster_id) DO UPDATE SET
			tier                 = EXCLUDED.tier,
			last_sent_at         = EXCLUDED.last_sent_at,
			last_verdict         = EXCLUDED.last_verdict,
			last_severity_median = EXCLUDED.last_severity_median,
			last_stall_reason    = EXCLUDED.last_stall_reason,
			last_digest_day      = EXCLUDED.last_digest_day`
	if _, err := r.db.Exec(ctx, q, state.ClusterID, state.Tier, state.LastSentAt,
		state.LastVerdict, state.LastSeverityMedian, state.LastStallReason,
		state.LastDigestDay); err != nil {
		return fmt.Errorf("store: notification_tier_state upsert: %w", err)
	}
	return nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement remediation-1 D-5: odstránená nepoužitá pomôcka tierStateTime — unparam/unused advisory; nulový čas sa aj tak zachytáva fail-fast v UpsertTierState)
