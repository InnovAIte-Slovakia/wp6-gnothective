package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
)

// "match" je rezervované kľúčové slovo PG → double-quoted (rovnako ako v DDL 000013).
const (
	notificationRuleCols = `id, "match", channel, target, template, mute_window, min_interval`
	notificationSentCols = "id, rule_id, report_id, sent_at, status"
)

// NotificationRepository — E-12 notification_rule + E-13 notification_sent
// (pravidlo + outbox v jednom aggregate, ERD NOTIFICATION_RULE → NOTIFICATION_SENT).
type NotificationRepository interface {
	CreateRule(ctx context.Context, rule NotificationRule) error
	GetRule(ctx context.Context, id pgtype.UUID) (NotificationRule, error)
	// UpdateRule — mutabilné polia pravidla; "match" sa mení (dimenzie §2.6).
	UpdateRule(ctx context.Context, rule NotificationRule) error
	DeleteRule(ctx context.Context, id pgtype.UUID) error
	ListRules(ctx context.Context, limit int32) ([]NotificationRule, error)

	CreateSent(ctx context.Context, sent NotificationSent) error
	GetSent(ctx context.Context, id pgtype.UUID) (NotificationSent, error)
	// UpdateSentStatus — outbox stavový prechod pending|retry|sent|failed;
	// sentAt = NULL pri pokusoch bez odoslania.
	UpdateSentStatus(ctx context.Context, id pgtype.UUID, status string, sentAt pgtype.Timestamptz) error
	ListSentByRule(ctx context.Context, ruleID pgtype.UUID, limit int32) ([]NotificationSent, error)
	// LastSentForRuleCluster — posledná E-13 aktivita (sent alebo retry) pre
	// dvojicu pravidlo + KOPA, pre enforcement mute_window/min_interval
	// (requirement, AK-501-3). E-13 nemá cluster_id (schéma zamrznutá, žiadne DDL)
	// kopa sa odvodí cez report → investigation → problem_cluster. Nenájdené
	// = zero čas + nil error.
	LastSentForRuleCluster(ctx context.Context, ruleID, clusterID pgtype.UUID) (lastSent, lastRetry pgtype.Timestamptz, err error)
}

// PgxNotificationRepository — NotificationRepository na pgx.
type PgxNotificationRepository struct{ db DB }

// NewPgxNotificationRepository — DB = pool alebo tx.
func NewPgxNotificationRepository(db DB) *PgxNotificationRepository {
	return &PgxNotificationRepository{db: db}
}

func scanNotificationRule(s rowScanner) (NotificationRule, error) {
	var rule NotificationRule
	err := s.Scan(&rule.ID, &rule.Match, &rule.Channel, &rule.Target, &rule.Template,
		&rule.MuteWindow, &rule.MinInterval)
	return rule, wrapNoRows(err)
}

func scanNotificationSent(s rowScanner) (NotificationSent, error) {
	var sent NotificationSent
	err := s.Scan(&sent.ID, &sent.RuleID, &sent.ReportID, &sent.SentAt, &sent.Status)
	return sent, wrapNoRows(err)
}

func (r *PgxNotificationRepository) CreateRule(ctx context.Context, rule NotificationRule) error {
	const q = `INSERT INTO notification_rule
			(id, "match", channel, target, template, mute_window, min_interval)
		VALUES ($1, $2::jsonb, $3, $4, $5, $6, $7)`
	_, err := r.db.Exec(ctx, q, rule.ID, jsonbParam(rule.Match), rule.Channel, rule.Target,
		rule.Template, rule.MuteWindow, rule.MinInterval)
	if err != nil {
		return fmt.Errorf("store: notification_rule insert: %w", err)
	}
	return nil
}

func (r *PgxNotificationRepository) GetRule(ctx context.Context, id pgtype.UUID) (NotificationRule, error) {
	q := selectPrefix + notificationRuleCols + " FROM notification_rule WHERE id = $1"
	return scanNotificationRule(r.db.QueryRow(ctx, q, id))
}

func (r *PgxNotificationRepository) UpdateRule(ctx context.Context, rule NotificationRule) error {
	const q = `UPDATE notification_rule
		SET "match" = $2::jsonb, channel = $3, target = $4, template = $5,
		    mute_window = $6, min_interval = $7
		WHERE id = $1`
	tag, err := r.db.Exec(ctx, q, rule.ID, jsonbParam(rule.Match), rule.Channel, rule.Target,
		rule.Template, rule.MuteWindow, rule.MinInterval)
	if err != nil {
		return fmt.Errorf("store: notification_rule update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxNotificationRepository) DeleteRule(ctx context.Context, id pgtype.UUID) error {
	// notification_sent má FK RESTRICT → pravidlo s históriou sa nedá zmazať
	// (história vlákna je viazaná, §2.6).
	const q = "DELETE FROM notification_rule WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: notification_rule delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxNotificationRepository) ListRules(ctx context.Context, limit int32) ([]NotificationRule, error) {
	q := selectPrefix + notificationRuleCols + " FROM notification_rule ORDER BY channel, target, id LIMIT $1"
	rows, err := r.db.Query(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("store: notification_rule list: %w", err)
	}
	defer rows.Close()

	var out []NotificationRule
	for rows.Next() {
		rule, err := scanNotificationRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: notification_rule list iter: %w", err)
	}
	return out, nil
}

func (r *PgxNotificationRepository) CreateSent(ctx context.Context, sent NotificationSent) error {
	const q = `INSERT INTO notification_sent (id, rule_id, report_id, sent_at, status)
		VALUES ($1, $2, $3, $4, $5)`
	_, err := r.db.Exec(ctx, q, sent.ID, sent.RuleID, sent.ReportID, sent.SentAt, sent.Status)
	if err != nil {
		return fmt.Errorf("store: notification_sent insert: %w", err)
	}
	return nil
}

func (r *PgxNotificationRepository) GetSent(ctx context.Context, id pgtype.UUID) (NotificationSent, error) {
	q := selectPrefix + notificationSentCols + " FROM notification_sent WHERE id = $1"
	return scanNotificationSent(r.db.QueryRow(ctx, q, id))
}

func (r *PgxNotificationRepository) UpdateSentStatus(ctx context.Context, id pgtype.UUID, status string, sentAt pgtype.Timestamptz) error {
	const q = "UPDATE notification_sent SET status = $2, sent_at = $3 WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id, status, sentAt)
	if err != nil {
		return fmt.Errorf("store: notification_sent update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxNotificationRepository) ListSentByRule(ctx context.Context, ruleID pgtype.UUID, limit int32) ([]NotificationSent, error) {
	q := selectPrefix + notificationSentCols + " FROM notification_sent WHERE rule_id = $1 ORDER BY sent_at NULLS FIRST, id LIMIT $2"
	rows, err := r.db.Query(ctx, q, ruleID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: notification_sent list: %w", err)
	}
	defer rows.Close()

	var out []NotificationSent
	for rows.Next() {
		sent, err := scanNotificationSent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: notification_sent list iter: %w", err)
	}
	return out, nil
}

// LastSentForRuleCluster — pozri komentár v rozhraní (requirement, AK-501-3).
// E-13 nemá cluster_id (schéma zamrznutá): poslednú aktivitu pravidlo+kopa
// odvodíme cez report → investigation → problem_cluster. sent_at NULL
// (pending/retry bez odoslania) → retry referencia (pitfall note lekcia
// nezahodiť riadok bez ID pri prvom zápise).
func (r *PgxNotificationRepository) LastSentForRuleCluster(ctx context.Context, ruleID, clusterID pgtype.UUID) (pgtype.Timestamptz, pgtype.Timestamptz, error) {
	const q = `
		SELECT
			max(CASE WHEN ns.sent_at IS NOT NULL THEN ns.sent_at END),
			max(CASE WHEN ns.status = 'retry' THEN COALESCE(ns.sent_at, now()) END)
		FROM notification_sent ns
		JOIN report rp ON rp.id = ns.report_id
		JOIN investigation inv ON inv.id = rp.investigation_id
		WHERE ns.rule_id = $1 AND inv.problem_cluster_id = $2`
	var lastSent, lastRetry pgtype.Timestamptz
	if err := r.db.QueryRow(ctx, q, ruleID, clusterID).Scan(&lastSent, &lastRetry); err != nil {
		return pgtype.Timestamptz{}, pgtype.Timestamptz{},
			fmt.Errorf("store: notification_sent last for rule+cluster: %w", err)
	}
	return lastSent, lastRetry, nil
}

// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
