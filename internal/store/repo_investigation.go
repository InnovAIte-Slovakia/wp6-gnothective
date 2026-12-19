package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

const (
	investigationCols      = "id, problem_cluster_id, state, attempt, started_at, finished_at, agent_model, verifier_model, fallback_used, stall_reason, budget, budget_used, token_cost, priority"
	investigationEventCols = "id, investigation_id, seq, type, payload, ts"
)

// InvestigationRepository — E-04 investigation (stavový stroj §3).
type InvestigationRepository interface {
	Create(ctx context.Context, inv Investigation) error
	Get(ctx context.Context, id pgtype.UUID) (Investigation, error)
	// Update — mutabilné polia (state, attempt, časy, modely, budget, ...);
	// problem_cluster_id (identita/unit of investigation) sa nemení. priority
	// sa tu zámerne NEMENÍ (sticky medzi pokusmi/claimmi —
	// „Zavrzané/odkladné": retry nedostane novú prioritu).
	Update(ctx context.Context, inv Investigation) error
	Delete(ctx context.Context, id pgtype.UUID) error
	ListByCluster(ctx context.Context, clusterID pgtype.UUID, limit int32) ([]Investigation, error)
	// ListByState — resumable fronta po reštarte služby (§3). Poradie je
	// claim kontrakt (requirement): priority ASC (P1=1 najprv), started_at
	// NULLS FIRST, id (FIFO tiebreak v rámci priority) — processDue claimuje
	// presne v tomto poradí; bez nového indexu (mimo AK, vedome odložené).
	ListByState(ctx context.Context, state string, limit int32) ([]Investigation, error)
}

// PgxInvestigationRepository — InvestigationRepository na pgx.
type PgxInvestigationRepository struct{ db DB }

// NewPgxInvestigationRepository — DB = pool alebo tx.
func NewPgxInvestigationRepository(db DB) *PgxInvestigationRepository {
	return &PgxInvestigationRepository{db: db}
}

func scanInvestigation(s rowScanner) (Investigation, error) {
	var inv Investigation
	err := s.Scan(&inv.ID, &inv.ProblemClusterID, &inv.State, &inv.Attempt, &inv.StartedAt,
		&inv.FinishedAt, &inv.AgentModel, &inv.VerifierModel, &inv.FallbackUsed, &inv.StallReason,
		&inv.Budget, &inv.BudgetUsed, &inv.TokenCost, &inv.Priority)
	return inv, wrapNoRows(err)
}

// priorityOrDefault — normalizácia na rozsah CHECK 000030 (1..4) pred INSERT:
// zero-value (core bez WithPriority / priame store riadky) aj hodnota mimo 1..4
// → 4 (P4 default, D3). Zrkadlo čítacej normalizácie v bridge (toCoreRow →
// NormalizePriority); UPDATE/Claim priority nikdy nemenia (sticky).
func priorityOrDefault(p int16) int16 {
	if p < 1 || p > 4 {
		return 4
	}
	return p
}

func (r *PgxInvestigationRepository) Create(ctx context.Context, inv Investigation) error {
	const q = `INSERT INTO investigation
			(id, problem_cluster_id, state, attempt, started_at, finished_at, agent_model,
			 verifier_model, fallback_used, stall_reason, budget, budget_used, token_cost, priority)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11::jsonb, $12::jsonb, $13, $14)`
	_, err := r.db.Exec(ctx, q, inv.ID, inv.ProblemClusterID, inv.State, inv.Attempt, inv.StartedAt,
		inv.FinishedAt, inv.AgentModel, inv.VerifierModel, jsonbParam(inv.FallbackUsed), inv.StallReason,
		jsonbParam(inv.Budget), jsonbParam(inv.BudgetUsed), inv.TokenCost, priorityOrDefault(inv.Priority))
	if err != nil {
		return fmt.Errorf("store: investigation insert: %w", err)
	}
	return nil
}

func (r *PgxInvestigationRepository) Get(ctx context.Context, id pgtype.UUID) (Investigation, error) {
	q := selectPrefix + investigationCols + " FROM investigation WHERE id = $1"
	return scanInvestigation(r.db.QueryRow(ctx, q, id))
}

func (r *PgxInvestigationRepository) Update(ctx context.Context, inv Investigation) error {
	const q = `UPDATE investigation
		SET state = $2, attempt = $3, started_at = $4, finished_at = $5,
		    agent_model = $6, verifier_model = $7, fallback_used = $8::jsonb,
		    stall_reason = $9, budget = $10::jsonb, budget_used = $11::jsonb, token_cost = $12
		WHERE id = $1`
	tag, err := r.db.Exec(ctx, q, inv.ID, inv.State, inv.Attempt, inv.StartedAt, inv.FinishedAt,
		inv.AgentModel, inv.VerifierModel, jsonbParam(inv.FallbackUsed), inv.StallReason,
		jsonbParam(inv.Budget), jsonbParam(inv.BudgetUsed), inv.TokenCost)
	if err != nil {
		return fmt.Errorf("store: investigation update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxInvestigationRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	// deti (evidence/hypothesis/report/feedback/events) idú ON DELETE CASCADE.
	const q = "DELETE FROM investigation WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: investigation delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxInvestigationRepository) ListByCluster(ctx context.Context, clusterID pgtype.UUID, limit int32) ([]Investigation, error) {
	q := selectPrefix + investigationCols + " FROM investigation WHERE problem_cluster_id = $1 ORDER BY started_at NULLS FIRST, id LIMIT $2"
	rows, err := r.db.Query(ctx, q, clusterID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: investigation list by cluster: %w", err)
	}
	defer rows.Close()
	return collectInvestigations(rows)
}

func (r *PgxInvestigationRepository) ListByState(ctx context.Context, state string, limit int32) ([]Investigation, error) {
	q := selectPrefix + investigationCols + " FROM investigation WHERE state = $1 ORDER BY priority ASC, started_at NULLS FIRST, id LIMIT $2"
	rows, err := r.db.Query(ctx, q, state, limit)
	if err != nil {
		return nil, fmt.Errorf("store: investigation list by state: %w", err)
	}
	defer rows.Close()
	return collectInvestigations(rows)
}

func collectInvestigations(rows rowIterator) ([]Investigation, error) {
	defer rows.Close()

	var out []Investigation
	for rows.Next() {
		inv, err := scanInvestigation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: investigation list iter: %w", err)
	}
	return out, nil
}

// InvestigationEventRepository — E-16 investigation_event (SSE replay, F-603).
// Append-only: Update zámerne nie je (event log, ?after_event=<seq>).
type InvestigationEventRepository interface {
	// Append — vloží event; duplicitná sekvencia (investigation_id, seq) = chyba
	// (monotónna sekvencia je kontrakt, nie default).
	Append(ctx context.Context, ev InvestigationEvent) error
	Get(ctx context.Context, investigationID pgtype.UUID, seq int64) (InvestigationEvent, error)
	// ListAfter — replay od <afterEvent> (F-603); afterSeq = -1 vracia všetko.
	ListAfter(ctx context.Context, investigationID pgtype.UUID, afterSeq int64, limit int32) ([]InvestigationEvent, error)
	// LastSeq — najvyššia seq pre investigáciu (-1 = žiadne eventy);
	// voliteľný reštartovací bod workeru.
	LastSeq(ctx context.Context, investigationID pgtype.UUID) (int64, error)
	DeleteByInvestigation(ctx context.Context, investigationID pgtype.UUID) (int64, error)
}

// PgxInvestigationEventRepository — InvestigationEventRepository na pgx.
type PgxInvestigationEventRepository struct{ db DB }

// NewPgxInvestigationEventRepository — DB = pool alebo tx.
func NewPgxInvestigationEventRepository(db DB) *PgxInvestigationEventRepository {
	return &PgxInvestigationEventRepository{db: db}
}

func scanInvestigationEvent(s rowScanner) (InvestigationEvent, error) {
	var ev InvestigationEvent
	err := s.Scan(&ev.ID, &ev.InvestigationID, &ev.Seq, &ev.Type, &ev.Payload, &ev.Ts)
	return ev, wrapNoRows(err)
}

func (r *PgxInvestigationEventRepository) Append(ctx context.Context, ev InvestigationEvent) error {
	const q = `INSERT INTO investigation_event (id, investigation_id, seq, "type", payload, ts)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6)`
	_, err := r.db.Exec(ctx, q, ev.ID, ev.InvestigationID, ev.Seq, ev.Type,
		jsonbParam(ev.Payload), ev.Ts)
	if err != nil {
		return fmt.Errorf("store: investigation_event append: %w", mapEventAppendErr(err))
	}
	return nil
}

// eventSeqConflictConstraint — UNIQUE (investigation_id, seq) index z migrácie
// 000017: jediný append konflikt, ktorý core rieši re-alokáciou seq (#278).
const eventSeqConflictConstraint = "investigation_event_investigation_seq_key"

// mapEventAppendErr — SQLSTATE 23505 na unique (investigation_id, seq) mapuje
// na investigate.ErrEventSeqConflict: core applyTransition aj
// appendEvent naň reagujú bounded re-alokáciou seq (LastSeq → Append retry),
// takže exhaust prechod nezlyhá po commite riadku a DLQ zápis sa nezablokuje.
// Iné chyby (vrátane inej 23505) ostávajú nezmenené.
func mapEventAppendErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == eventSeqConflictConstraint {
		return fmt.Errorf("%w: %v", investigate.ErrEventSeqConflict, err)
	}
	return err
}

func (r *PgxInvestigationEventRepository) Get(ctx context.Context, investigationID pgtype.UUID, seq int64) (InvestigationEvent, error) {
	q := selectPrefix + investigationEventCols + " FROM investigation_event WHERE investigation_id = $1 AND seq = $2"
	return scanInvestigationEvent(r.db.QueryRow(ctx, q, investigationID, seq))
}

func (r *PgxInvestigationEventRepository) ListAfter(ctx context.Context, investigationID pgtype.UUID, afterSeq int64, limit int32) ([]InvestigationEvent, error) {
	q := selectPrefix + investigationEventCols + `
		FROM investigation_event
		WHERE investigation_id = $1 AND seq > $2
		ORDER BY seq LIMIT $3`
	rows, err := r.db.Query(ctx, q, investigationID, afterSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("store: investigation_event list: %w", err)
	}
	defer rows.Close()

	var out []InvestigationEvent
	for rows.Next() {
		ev, err := scanInvestigationEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: investigation_event list iter: %w", err)
	}
	return out, nil
}

func (r *PgxInvestigationEventRepository) LastSeq(ctx context.Context, investigationID pgtype.UUID) (int64, error) {
	const q = "SELECT COALESCE(MAX(seq), -1) FROM investigation_event WHERE investigation_id = $1"
	var seq int64
	if err := r.db.QueryRow(ctx, q, investigationID).Scan(&seq); err != nil {
		return -1, fmt.Errorf("store: investigation_event last seq: %w", err)
	}
	return seq, nil
}

func (r *PgxInvestigationEventRepository) DeleteByInvestigation(ctx context.Context, investigationID pgtype.UUID) (int64, error) {
	const q = "DELETE FROM investigation_event WHERE investigation_id = $1"
	tag, err := r.db.Exec(ctx, q, investigationID)
	if err != nil {
		return 0, fmt.Errorf("store: investigation_event delete: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (requirement fáza 1: investigationCols + scan + INSERT priority stĺpca (mig. 000030); priorityOrDefault normalizácia pri INSERT (zero/mimo 1..4 → 4); Update priority zámerne nemení — sticky)

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (requirement fáza 1: ListByState ORDER BY priority ASC, started_at NULLS FIRST, id — claim poradie P1 pred staršími P4; doc kontrakt na rozhraní)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (M2: Append mapuje SQLSTATE 23505 na unique investigation_event_investigation_seq_key → investigate.ErrEventSeqConflict; core bounded re-alokácia seq pri súbežnom zápise eventov — exhaust už nezlyhá po commite riadku bez DLQ)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
