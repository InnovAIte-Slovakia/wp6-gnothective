package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// RetentionRepository — DS-02 retention cleanup (§DS-02): zoznam
// uzavretých investigácií so starou evidenciou + dávkové mazanie evidence
// per investigáciu. Rozhranie je SAMOSTATNÉ (nie rozšírenie EvidenceRepository):
// mazanie evidence je viazané invarianciou poradia (report closed + excerpt
// materializovaný), ktorú garantuje externý CronJob gnot-retention, nie táto
// vrstva — rovnaká úvaha ako FlowFingerprintStatsRepository.
type RetentionRepository interface {
	// ListClosedWithOldEvidence — DISTINCT investigation_id, ktoré majú aspoň
	// jeden evidence riadok starší ako cutoff A ich investigation je v stave
	// 'closed'. To je AK-2 guard: mazanie evidence smie bežať len pre uzavreté
	// investigácie (DS-02 ordering — report už je self-contained).
	ListClosedWithOldEvidence(ctx context.Context, cutoff time.Time) ([]pgtype.UUID, error)
	// DeleteOlderThanForInvestigation — dávkovo zmaže starú evidence konkrétnej
	// investigácie (max `limit` riadkov podľa ts). Volajúci MUSÍ predvolávať
	// dokým sa nevráti menej ako `limit` (dočítané). Stav 'closed' je opäť
	// guard: ak by investigácia medzitým prestala byť closed, batch sa preskočí.
	DeleteOlderThanForInvestigation(ctx context.Context, investigationID pgtype.UUID, cutoff time.Time, limit int32) (int64, error)
	// ListClosedWithCompleteEvidence — DISTINCT investigation_id, ktoré sú v
	// stave 'closed' a majú aspoň jeden evidence riadok s complete=true a
	// uloženou formou väčšou ako minBytes (review finding S5 backstop
	// downsizingu). Guard state='closed' je ZÁMERNE rovnaký ako pri mazaní —
	// failed/stalled/canceled investigácie si plné payloady ponechávajú
	// (simplifikácia D-S5: terminálny neúspech = forenzný záznam, downsize je
	// len pre úspešne uzavreté). Investigácie bez kandidátov sa nevracajú, takže
	// opakovaný beh je prirodzene idempotentný.
	ListClosedWithCompleteEvidence(ctx context.Context, minBytes int) ([]pgtype.UUID, error)
}

// PgxRetentionRepository — RetentionRepository na pgx. Zdieľa ten istý DB pool
// ako EvidenceRepository (NewRepos ho viaže na tú istú inštanciu).
type PgxRetentionRepository struct{ db DB }

// NewPgxRetentionRepository — DB = pool alebo tx.
func NewPgxRetentionRepository(db DB) *PgxRetentionRepository { return &PgxRetentionRepository{db: db} }

func (r *PgxRetentionRepository) ListClosedWithOldEvidence(ctx context.Context, cutoff time.Time) ([]pgtype.UUID, error) {
	// DS-02 enumerácia: uzavreté investigácie so starou evidenciou. JOIN na
	// investigation (000005) kvôli state guardu; DISTINCT lebo jedna investigácia
	// má viac starých evidence riadkov.
	const q = `SELECT DISTINCT e.investigation_id FROM evidence e JOIN investigation i ON i.id = e.investigation_id WHERE e.ts < $1 AND i.state = 'closed' ORDER BY e.investigation_id`
	rows, err := r.db.Query(ctx, q, cutoff)
	if err != nil {
		return nil, fmt.Errorf("store: retention list: %w", err)
	}
	defer rows.Close()

	var out []pgtype.UUID
	for rows.Next() {
		var id pgtype.UUID
		if serr := rows.Scan(&id); serr != nil {
			return nil, fmt.Errorf("store: retention list scan: %w", serr)
		}
		out = append(out, id)
	}
	if serr := rows.Err(); serr != nil {
		return nil, fmt.Errorf("store: retention list iter: %w", serr)
	}
	return out, nil
}

func (r *PgxRetentionRepository) DeleteOlderThanForInvestigation(ctx context.Context, investigationID pgtype.UUID, cutoff time.Time, limit int32) (int64, error) {
	// DS-02 per-investigácia batch: id IN (SELECT ... ORDER BY ts LIMIT n).
	// ORDER BY ts pred LIMIT = materialize-before-delete (oldest first); state
	// guard opäť chráni otvorené investigácie (AK-2).
	const q = `DELETE FROM evidence WHERE id IN (SELECT e.id FROM evidence e JOIN investigation i ON i.id = e.investigation_id WHERE e.investigation_id = $1 AND e.ts < $2 AND i.state = 'closed' ORDER BY e.ts LIMIT $3)`
	tag, err := r.db.Exec(ctx, q, investigationID, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("store: retention delete: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Compile-time kontrola (repos.go kultúra): pgx implementácia splňa kontrakt.
var _ RetentionRepository = (*PgxRetentionRepository)(nil)

// ListClosedWithCompleteEvidence — enumerácia backstopu downsizingu (issue
// review finding S5): uzavreté investigácie s ešte plnými (complete=true)
// payloadmi nad bajtovým stropom. JOIN na investigation = rovnaký state guard
// ako mazanie (AK-2); minBytes vylučuje riadky, ktoré by bounded render
// nezmenšil (žiadny zbytočný prepis pri každom behu).
func (r *PgxRetentionRepository) ListClosedWithCompleteEvidence(ctx context.Context, minBytes int) ([]pgtype.UUID, error) {
	if minBytes < 0 {
		minBytes = 0
	}
	const q = `SELECT DISTINCT e.investigation_id FROM evidence e JOIN investigation i ON i.id = e.investigation_id WHERE i.state = 'closed' AND e.complete AND octet_length(e.raw_result::text) > $1 ORDER BY e.investigation_id`
	rows, err := r.db.Query(ctx, q, minBytes)
	if err != nil {
		return nil, fmt.Errorf("store: retention downsize list: %w", err)
	}
	defer rows.Close()

	var out []pgtype.UUID
	for rows.Next() {
		var id pgtype.UUID
		if serr := rows.Scan(&id); serr != nil {
			return nil, fmt.Errorf("store: retention downsize list scan: %w", serr)
		}
		out = append(out, id)
	}
	if serr := rows.Err(); serr != nil {
		return nil, fmt.Errorf("store: retention downsize list iter: %w", serr)
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
