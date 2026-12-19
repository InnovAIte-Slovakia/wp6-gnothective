package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
)

// muteRuleCols — poradie stĺpcov pre select aj scan (jediný zdroj pravdy;
// žiadne "SELECT *"). Poradie = DDL 000024 (id, created_at, service, flow,
// severity, starts_at, ends_at, ttl_hours, permanent, created_by, expires_at).
const muteRuleCols = "id, created_at, service, flow, severity, starts_at, ends_at, " +
	"ttl_hours, permanent, created_by, expires_at"

// MuteRuleRepository — mute_rule (000024, requirement, decision record)
// CRUD pre config-layer objekt utíšenia (— GET/POST/DELETE, žiadne
// PUT, prerušenie mute = DELETE, paralela k re-arm). NIE je súčasť
// NotificationRepository (D1: mute rule a notification_rule sú dva objekty).
type MuteRuleRepository interface {
	Create(ctx context.Context, rule MuteRule) error
	Get(ctx context.Context, id pgtype.UUID) (MuteRule, error)
	// List — všetky pravidlá (limit = strop zoznamu, default veľký).
	List(ctx context.Context, limit int32) ([]MuteRule, error)
	Delete(ctx context.Context, id pgtype.UUID) error
}

// PgxMuteRuleRepository — MuteRuleRepository na pgx.
type PgxMuteRuleRepository struct{ db DB }

// NewPgxMuteRuleRepository — DB = pool alebo tx.
func NewPgxMuteRuleRepository(db DB) *PgxMuteRuleRepository {
	return &PgxMuteRuleRepository{db: db}
}

func scanMuteRule(s rowScanner) (MuteRule, error) {
	var r MuteRule
	err := s.Scan(&r.ID, &r.CreatedAt, &r.Service, &r.Flow, &r.Severity, &r.StartsAt,
		&r.EndsAt, &r.TTLHours, &r.Permanent, &r.CreatedBy, &r.ExpiresAt)
	return r, wrapNoRows(err)
}

func (r *PgxMuteRuleRepository) Create(ctx context.Context, rule MuteRule) error {
	const q = `INSERT INTO mute_rule
			(id, created_at, service, flow, severity, starts_at, ends_at,
			 ttl_hours, permanent, created_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`
	_, err := r.db.Exec(ctx, q, rule.ID, rule.CreatedAt, rule.Service, rule.Flow,
		rule.Severity, rule.StartsAt, rule.EndsAt, rule.TTLHours, rule.Permanent,
		rule.CreatedBy, rule.ExpiresAt)
	if err != nil {
		return fmt.Errorf("store: mute_rule insert: %w", err)
	}
	return nil
}

func (r *PgxMuteRuleRepository) Get(ctx context.Context, id pgtype.UUID) (MuteRule, error) {
	q := selectPrefix + muteRuleCols + " FROM mute_rule WHERE id = $1"
	return scanMuteRule(r.db.QueryRow(ctx, q, id))
}

func (r *PgxMuteRuleRepository) List(ctx context.Context, limit int32) ([]MuteRule, error) {
	q := selectPrefix + muteRuleCols +
		" FROM mute_rule ORDER BY permanent DESC, ttl_hours ASC, id LIMIT $1"
	rows, err := r.db.Query(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("store: mute_rule list: %w", err)
	}
	defer rows.Close()

	var out []MuteRule
	for rows.Next() {
		rule, err := scanMuteRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: mute_rule list iter: %w", err)
	}
	return out, nil
}

func (r *PgxMuteRuleRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM mute_rule WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: mute_rule delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 remediation-1 L4a: IsMuted metóda + rozhranie odstránené — enforcement List+Go-match; time import odstránený)
