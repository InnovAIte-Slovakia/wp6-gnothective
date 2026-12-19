package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	investigationMemoryCols        = "id, investigation_id, turn, fact, evidence_ids, created_at"
	investigationMemoryOrderByTurn = "ORDER BY turn, created_at, id"
)

// ErrInvestigationMemoryNoEvidence — Create odmietol fakt bez dôkazu (P3
// kontrakt „fakt bez dôkazu nie je fakt"). Primárna validácia je v agentloop
// (tool memory_write); tento guard je defense-in-depth pred DB CHECK
// investigation_memory_evidence_ids_nonempty, aby volajúci dostal doménovú
// chybu skôr než holé porušenie constraintu.
var ErrInvestigationMemoryNoEvidence = errors.New("store: investigation_memory requires at least one evidence id")

// InvestigationMemoryRepository — investigation_memory (000044, review finding)
// modelom riadená pamäť behu. NIE JE CorrectionMemoryRepository (000029):
// correction_memory je ĽUDSKÁ korekcia pre nové vyšetrovania, investigation_memory
// je fakt zapísaný modelom počas behu (tool memory_write) a vkladaný do per-turn
// kontextu. Rovnaký precedens ako FlowFingerprintStatsRepository — dva rôzne
// životné cykly, dve samostatné rozhrania; nikdy ich nealiasovať.
type InvestigationMemoryRepository interface {
	// Create — append-only zápis jedného faktu; evidence_ids musí mať ≥1 prvok.
	Create(ctx context.Context, m InvestigationMemory) error
	// ListByInvestigation — chronologické poradie behu (turn ASC, potom
	// created_at, id) — poradie, v ktorom model fakty zapisoval.
	ListByInvestigation(ctx context.Context, investigationID pgtype.UUID) ([]InvestigationMemory, error)
	// CountByInvestigation — počet faktov investigácie (metriky, memory_summary).
	CountByInvestigation(ctx context.Context, investigationID pgtype.UUID) (int64, error)
}

// PgxInvestigationMemoryRepository — InvestigationMemoryRepository na pgx.
type PgxInvestigationMemoryRepository struct{ db DB }

// NewPgxInvestigationMemoryRepository — DB = pool alebo tx.
func NewPgxInvestigationMemoryRepository(db DB) *PgxInvestigationMemoryRepository {
	return &PgxInvestigationMemoryRepository{db: db}
}

func scanInvestigationMemory(s rowScanner) (InvestigationMemory, error) {
	var m InvestigationMemory
	err := s.Scan(&m.ID, &m.InvestigationID, &m.Turn, &m.Fact, &m.EvidenceIDs, &m.CreatedAt)
	return m, wrapNoRows(err)
}

func (r *PgxInvestigationMemoryRepository) Create(ctx context.Context, m InvestigationMemory) error {
	if len(m.EvidenceIDs) == 0 {
		return ErrInvestigationMemoryNoEvidence
	}
	const q = `INSERT INTO investigation_memory
			(id, investigation_id, turn, fact, evidence_ids, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`
	_, err := r.db.Exec(ctx, q, m.ID, m.InvestigationID, m.Turn, m.Fact,
		uuidArrayParam(m.EvidenceIDs), m.CreatedAt)
	if err != nil {
		return fmt.Errorf("store: investigation_memory insert: %w", err)
	}
	return nil
}

func (r *PgxInvestigationMemoryRepository) ListByInvestigation(
	ctx context.Context, investigationID pgtype.UUID,
) ([]InvestigationMemory, error) {
	q := selectPrefix + investigationMemoryCols +
		" FROM investigation_memory WHERE investigation_id = $1 " + investigationMemoryOrderByTurn
	rows, err := r.db.Query(ctx, q, investigationID)
	if err != nil {
		return nil, fmt.Errorf("store: investigation_memory list by investigation: %w", err)
	}
	defer rows.Close()

	var out []InvestigationMemory
	for rows.Next() {
		m, err := scanInvestigationMemory(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: investigation_memory list by investigation iter: %w", err)
	}
	return out, nil
}

func (r *PgxInvestigationMemoryRepository) CountByInvestigation(
	ctx context.Context, investigationID pgtype.UUID,
) (int64, error) {
	const q = "SELECT count(*) FROM investigation_memory WHERE investigation_id = $1"
	var n int64
	if err := r.db.QueryRow(ctx, q, investigationID).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: investigation_memory count: %w", wrapNoRows(err))
	}
	return n, nil
}

// Generated/modified by AI Kilo, used model ornith-1.5
