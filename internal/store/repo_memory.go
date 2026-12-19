package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	knownPatternCols               = "id, pattern_signature, category, resolution, confidence, source, created_at, updated_at, activated, confirmed_by"
	acknowledgementCols            = "id, kind, target, ttl_hours, note, created_by, expires_at"
	correctionMemoryCols           = "id, investigation_id, pattern_signature, category, original_verdict, corrected_verdict, correction_text, evidence, created_by, created_at"
	correctionMemoryOrderByCreated = "ORDER BY created_at DESC, id"
)

// KnownPatternRepository — E-09 known_pattern (pamäť + fast-path gate S-07).
type KnownPatternRepository interface {
	Create(ctx context.Context, p KnownPattern) error
	Get(ctx context.Context, id pgtype.UUID) (KnownPattern, error)
	GetBySignature(ctx context.Context, signature string) (KnownPattern, error)
	// Update — mutabilné polia (resolution, category, confidence, updated_at);
	// signature/activated/confirmed_by idú cestou Activate/Deactivate.
	Update(ctx context.Context, p KnownPattern) error
	// Activate — jediná povolená cesta k fast-path (§2 E-09): vyžaduje
	// identitu potvrdzujúceho editora; DB CHECK viaže activated ⇒ confirmed_by.
	// S-07: source='llm_candidate' NEMÔŽE aktivovať (žiadna self-confirmation
	// slučka) → vracia ErrPatternSourceGate skôr než DB constraint.
	Activate(ctx context.Context, id pgtype.UUID, confirmedBy string) error
	// Deactivate — stiahnutie fast-path vzoru (llm_candidate nikdy neaktivuje sám).
	Deactivate(ctx context.Context, id pgtype.UUID) error
	Delete(ctx context.Context, id pgtype.UUID) error
	// List — activatedOnly = fast-path populácia (partial index).
	List(ctx context.Context, activatedOnly bool, limit int32) ([]KnownPattern, error)
}

// PgxKnownPatternRepository — KnownPatternRepository na pgx.
type PgxKnownPatternRepository struct{ db DB }

// NewPgxKnownPatternRepository — DB = pool alebo tx.
func NewPgxKnownPatternRepository(db DB) *PgxKnownPatternRepository {
	return &PgxKnownPatternRepository{db: db}
}

func scanKnownPattern(s rowScanner) (KnownPattern, error) {
	var p KnownPattern
	err := s.Scan(&p.ID, &p.PatternSignature, &p.Category, &p.Resolution, &p.Confidence,
		&p.Source, &p.CreatedAt, &p.UpdatedAt, &p.Activated, &p.ConfirmedBy)
	return p, wrapNoRows(err)
}

func (r *PgxKnownPatternRepository) Create(ctx context.Context, p KnownPattern) error {
	const q = `INSERT INTO known_pattern
			(id, pattern_signature, category, resolution, confidence, source,
			 created_at, updated_at, activated, confirmed_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`
	_, err := r.db.Exec(ctx, q, p.ID, p.PatternSignature, p.Category, p.Resolution, p.Confidence,
		p.Source, p.CreatedAt, p.UpdatedAt, p.Activated, p.ConfirmedBy)
	if err != nil {
		return fmt.Errorf("store: known_pattern insert: %w", err)
	}
	return nil
}

func (r *PgxKnownPatternRepository) Get(ctx context.Context, id pgtype.UUID) (KnownPattern, error) {
	q := selectPrefix + knownPatternCols + " FROM known_pattern WHERE id = $1"
	return scanKnownPattern(r.db.QueryRow(ctx, q, id))
}

func (r *PgxKnownPatternRepository) GetBySignature(ctx context.Context, signature string) (KnownPattern, error) {
	q := selectPrefix + knownPatternCols + " FROM known_pattern WHERE pattern_signature = $1"
	return scanKnownPattern(r.db.QueryRow(ctx, q, signature))
}

func (r *PgxKnownPatternRepository) Update(ctx context.Context, p KnownPattern) error {
	const q = `UPDATE known_pattern
		SET category = $2, resolution = $3, confidence = $4, updated_at = $5
		WHERE id = $1`
	tag, err := r.db.Exec(ctx, q, p.ID, p.Category, p.Resolution, p.Confidence, p.UpdatedAt)
	if err != nil {
		return fmt.Errorf("store: known_pattern update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxKnownPatternRepository) Activate(ctx context.Context, id pgtype.UUID, confirmedBy string) error {
	// S-07/E-09 gate už na úrovni UPDATE: fast-path aktivuje iba
	// source='human_confirmed'. 0 riadkov = buď neznáme id, alebo source
	// gate — rozlíšenie druhým dotazom (ErrNotFound vs ErrPatternSourceGate),
	// aby volajúci dostal doménovú chybu namiesto DB constraintu.
	const q = `UPDATE known_pattern
		SET activated = true, confirmed_by = $2, updated_at = now()
		WHERE id = $1 AND source = 'human_confirmed'`
	tag, err := r.db.Exec(ctx, q, id, confirmedBy)
	if err != nil {
		return fmt.Errorf("store: known_pattern activate: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return r.activateNoRowReason(ctx, id)
	}
	return nil
}

// activateNoRowReason — prečo UPDATE nenašiel riadok: neznáme id (ErrNotFound)
// alebo source!='human_confirmed' (ErrPatternSourceGate). Exist-check je len
// na chybovej ceste (úspešná human_confirmed aktivácia sa ho vyhne).
func (r *PgxKnownPatternRepository) activateNoRowReason(ctx context.Context, id pgtype.UUID) error {
	var exists bool
	err := r.db.QueryRow(ctx,
		"SELECT EXISTS(SELECT 1 FROM known_pattern WHERE id = $1)", id).Scan(&exists)
	if err != nil {
		return fmt.Errorf("store: known_pattern activate exists-check: %w", wrapNoRows(err))
	}
	if !exists {
		return ErrNotFound
	}
	return ErrPatternSourceGate
}

func (r *PgxKnownPatternRepository) Deactivate(ctx context.Context, id pgtype.UUID) error {
	const q = "UPDATE known_pattern SET activated = false, updated_at = now() WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: known_pattern deactivate: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxKnownPatternRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM known_pattern WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: known_pattern delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxKnownPatternRepository) List(ctx context.Context, activatedOnly bool, limit int32) ([]KnownPattern, error) {
	q := selectPrefix + knownPatternCols + `
		FROM known_pattern
		WHERE NOT $1::boolean OR activated
		ORDER BY confidence DESC NULLS LAST, created_at DESC
		LIMIT $2`
	rows, err := r.db.Query(ctx, q, activatedOnly, limit)
	if err != nil {
		return nil, fmt.Errorf("store: known_pattern list: %w", err)
	}
	defer rows.Close()

	var out []KnownPattern
	for rows.Next() {
		p, err := scanKnownPattern(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: known_pattern list iter: %w", err)
	}
	return out, nil
}

// CorrectionMemoryRepository — correction_memory (000029, requirement)
// korekčná pamäť z "incorrect" feedbacku. Create = zápis korekcie; read cesty
// slúžia na injection do LLM kontextu nových vyšetrovaní rovnakého typu:
// ListForSignatures (exaktná pattern_signature = ANY, requirement semantika) a
// ListForCategory (fallback). Get/ListByInvestigation na e2e asercie.
type CorrectionMemoryRepository interface {
	Create(ctx context.Context, c CorrectionMemory) error
	Get(ctx context.Context, id pgtype.UUID) (CorrectionMemory, error)
	// ListForSignatures — exaktná membership `pattern_signature = ANY($1)`
	// (recent-first). Prázdny slice → nil, nil BEZ zásahu do DB: ANY(prázdny)
	// by vrátil všetko a zbytočne loadlo celú tabuľku.
	ListForSignatures(ctx context.Context, sigs []string) ([]CorrectionMemory, error)
	// ListForCategory — fallback matching `category = $1` (recent-first).
	ListForCategory(ctx context.Context, category string) ([]CorrectionMemory, error)
	// ListByInvestigation — všetky korekcie k investigácii (e2e asercie).
	ListByInvestigation(ctx context.Context, investigationID pgtype.UUID) ([]CorrectionMemory, error)
}

// PgxCorrectionMemoryRepository — CorrectionMemoryRepository na pgx.
type PgxCorrectionMemoryRepository struct{ db DB }

// NewPgxCorrectionMemoryRepository — DB = pool alebo tx.
func NewPgxCorrectionMemoryRepository(db DB) *PgxCorrectionMemoryRepository {
	return &PgxCorrectionMemoryRepository{db: db}
}

func scanCorrectionMemory(s rowScanner) (CorrectionMemory, error) {
	var c CorrectionMemory
	err := s.Scan(&c.ID, &c.InvestigationID, &c.PatternSignature, &c.Category,
		&c.OriginalVerdict, &c.CorrectedVerdict, &c.CorrectionText, &c.Evidence,
		&c.CreatedBy, &c.CreatedAt)
	return c, wrapNoRows(err)
}

func (r *PgxCorrectionMemoryRepository) Create(ctx context.Context, c CorrectionMemory) error {
	const q = `INSERT INTO correction_memory
			(id, investigation_id, pattern_signature, category, original_verdict,
			 corrected_verdict, correction_text, evidence, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10)`
	_, err := r.db.Exec(ctx, q, c.ID, c.InvestigationID, c.PatternSignature, c.Category,
		c.OriginalVerdict, c.CorrectedVerdict, c.CorrectionText, jsonbParam(c.Evidence),
		c.CreatedBy, c.CreatedAt)
	if err != nil {
		return fmt.Errorf("store: correction_memory insert: %w", err)
	}
	return nil
}

func (r *PgxCorrectionMemoryRepository) Get(ctx context.Context, id pgtype.UUID) (CorrectionMemory, error) {
	q := selectPrefix + correctionMemoryCols + " FROM correction_memory WHERE id = $1"
	return scanCorrectionMemory(r.db.QueryRow(ctx, q, id))
}

func (r *PgxCorrectionMemoryRepository) ListForSignatures(ctx context.Context, sigs []string) ([]CorrectionMemory, error) {
	if len(sigs) == 0 {
		return nil, nil // guard: ANY(prázdny) by vrátil všetko; bez DB zásahu
	}
	q := selectPrefix + correctionMemoryCols +
		" FROM correction_memory WHERE pattern_signature = ANY($1) " + correctionMemoryOrderByCreated
	rows, err := r.db.Query(ctx, q, sigs)
	if err != nil {
		return nil, fmt.Errorf("store: correction_memory list for signatures: %w", err)
	}
	defer rows.Close()

	var out []CorrectionMemory
	for rows.Next() {
		c, err := scanCorrectionMemory(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: correction_memory list for signatures iter: %w", err)
	}
	return out, nil
}

func (r *PgxCorrectionMemoryRepository) ListForCategory(ctx context.Context, category string) ([]CorrectionMemory, error) {
	q := selectPrefix + correctionMemoryCols +
		" FROM correction_memory WHERE category = $1 " + correctionMemoryOrderByCreated
	rows, err := r.db.Query(ctx, q, category)
	if err != nil {
		return nil, fmt.Errorf("store: correction_memory list for category: %w", err)
	}
	defer rows.Close()

	var out []CorrectionMemory
	for rows.Next() {
		c, err := scanCorrectionMemory(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: correction_memory list for category iter: %w", err)
	}
	return out, nil
}

func (r *PgxCorrectionMemoryRepository) ListByInvestigation(ctx context.Context, investigationID pgtype.UUID) ([]CorrectionMemory, error) {
	q := selectPrefix + correctionMemoryCols +
		" FROM correction_memory WHERE investigation_id = $1 " + correctionMemoryOrderByCreated
	rows, err := r.db.Query(ctx, q, investigationID)
	if err != nil {
		return nil, fmt.Errorf("store: correction_memory list by investigation: %w", err)
	}
	defer rows.Close()

	var out []CorrectionMemory
	for rows.Next() {
		c, err := scanCorrectionMemory(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: correction_memory list by investigation iter: %w", err)
	}
	return out, nil
}

// AcknowledgementRepository — E-10 acknowledgement (flow-ack aj problem-ack).
type AcknowledgementRepository interface {
	Create(ctx context.Context, ack Acknowledgement) error
	Get(ctx context.Context, id pgtype.UUID) (Acknowledgement, error)
	// ListActive — platné ack pre mute decision (expires_at > now).
	ListActive(ctx context.Context, now time.Time, limit int32) ([]Acknowledgement, error)
	Delete(ctx context.Context, id pgtype.UUID) error
	// DeleteExpired — cleanup expirovaných ack (§3 muted → active po expiry).
	DeleteExpired(ctx context.Context, now time.Time) (int64, error)
}

// PgxAcknowledgementRepository — AcknowledgementRepository na pgx.
type PgxAcknowledgementRepository struct{ db DB }

// NewPgxAcknowledgementRepository — DB = pool alebo tx.
func NewPgxAcknowledgementRepository(db DB) *PgxAcknowledgementRepository {
	return &PgxAcknowledgementRepository{db: db}
}

func scanAcknowledgement(s rowScanner) (Acknowledgement, error) {
	var ack Acknowledgement
	err := s.Scan(&ack.ID, &ack.Kind, &ack.Target, &ack.TTLHours, &ack.Note, &ack.CreatedBy, &ack.ExpiresAt)
	return ack, wrapNoRows(err)
}

func (r *PgxAcknowledgementRepository) Create(ctx context.Context, ack Acknowledgement) error {
	const q = `INSERT INTO acknowledgement (id, kind, target, ttl_hours, note, created_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`
	_, err := r.db.Exec(ctx, q, ack.ID, ack.Kind, ack.Target, ack.TTLHours, ack.Note,
		ack.CreatedBy, ack.ExpiresAt)
	if err != nil {
		return fmt.Errorf("store: acknowledgement insert: %w", err)
	}
	return nil
}

func (r *PgxAcknowledgementRepository) Get(ctx context.Context, id pgtype.UUID) (Acknowledgement, error) {
	q := selectPrefix + acknowledgementCols + " FROM acknowledgement WHERE id = $1"
	return scanAcknowledgement(r.db.QueryRow(ctx, q, id))
}

func (r *PgxAcknowledgementRepository) ListActive(ctx context.Context, now time.Time, limit int32) ([]Acknowledgement, error) {
	q := selectPrefix + acknowledgementCols + " FROM acknowledgement WHERE expires_at > $1 ORDER BY expires_at, id LIMIT $2"
	rows, err := r.db.Query(ctx, q, now, limit)
	if err != nil {
		return nil, fmt.Errorf("store: acknowledgement list: %w", err)
	}
	defer rows.Close()

	var out []Acknowledgement
	for rows.Next() {
		ack, err := scanAcknowledgement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ack)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: acknowledgement list iter: %w", err)
	}
	return out, nil
}

func (r *PgxAcknowledgementRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM acknowledgement WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: acknowledgement delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxAcknowledgementRepository) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	const q = "DELETE FROM acknowledgement WHERE expires_at <= $1"
	tag, err := r.db.Exec(ctx, q, now)
	if err != nil {
		return 0, fmt.Errorf("store: acknowledgement expire cleanup: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
