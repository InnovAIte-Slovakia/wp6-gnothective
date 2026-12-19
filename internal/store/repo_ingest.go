package store

import (
	"context"
	"fmt"
	"time"
)

const ingestSourceCols = "name, enabled, loki_label_filter, watermark, last_poll_at"

// IngestSourceRepository — E-11 ingest_source (whitelist + per-source watermark).
type IngestSourceRepository interface {
	Create(ctx context.Context, src IngestSource) error
	Get(ctx context.Context, name string) (IngestSource, error)
	// Update — konfiguračné polia (enabled, loki_label_filter); watermark ide
	// výhradne cestou AdvanceWatermark (DS-05 atomicita).
	Update(ctx context.Context, src IngestSource) error
	// AdvanceWatermark — posun watermarku + last_poll_at; volať v ROVNAKEJ
	// transakcii ako insert eventov (§DS-05 → exactly-once efekt).
	AdvanceWatermark(ctx context.Context, name string, watermark time.Time, polledAt time.Time) error
	Delete(ctx context.Context, name string) error
	List(ctx context.Context) ([]IngestSource, error)
}

// PgxIngestSourceRepository — IngestSourceRepository na pgx.
type PgxIngestSourceRepository struct{ db DB }

// NewPgxIngestSourceRepository — DB = pool alebo tx (tx pre DS-05 watermark).
func NewPgxIngestSourceRepository(db DB) *PgxIngestSourceRepository {
	return &PgxIngestSourceRepository{db: db}
}

func scanIngestSource(s rowScanner) (IngestSource, error) {
	var src IngestSource
	err := s.Scan(&src.Name, &src.Enabled, &src.LokiLabelFilter, &src.Watermark, &src.LastPollAt)
	return src, wrapNoRows(err)
}

func (r *PgxIngestSourceRepository) Create(ctx context.Context, src IngestSource) error {
	const q = `INSERT INTO ingest_source (name, enabled, loki_label_filter, watermark, last_poll_at)
		VALUES ($1, $2, $3, $4, $5)`
	_, err := r.db.Exec(ctx, q, src.Name, src.Enabled, src.LokiLabelFilter, src.Watermark, src.LastPollAt)
	if err != nil {
		return fmt.Errorf("store: ingest_source insert: %w", err)
	}
	return nil
}

func (r *PgxIngestSourceRepository) Get(ctx context.Context, name string) (IngestSource, error) {
	q := selectPrefix + ingestSourceCols + " FROM ingest_source WHERE name = $1"
	return scanIngestSource(r.db.QueryRow(ctx, q, name))
}

func (r *PgxIngestSourceRepository) Update(ctx context.Context, src IngestSource) error {
	const q = "UPDATE ingest_source SET enabled = $2, loki_label_filter = $3 WHERE name = $1"
	tag, err := r.db.Exec(ctx, q, src.Name, src.Enabled, src.LokiLabelFilter)
	if err != nil {
		return fmt.Errorf("store: ingest_source update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxIngestSourceRepository) AdvanceWatermark(ctx context.Context, name string, watermark time.Time, polledAt time.Time) error {
	// WHERE (watermark IS NULL OR watermark <= $2) — watermark sa pohybuje len
	// dopredu; pokles by znamenal falsifikáciu recurrence (§5).
	const q = `UPDATE ingest_source
		SET watermark = $2, last_poll_at = $3
		WHERE name = $1 AND (watermark IS NULL OR watermark <= $2)`
	tag, err := r.db.Exec(ctx, q, name, watermark, polledAt)
	if err != nil {
		return fmt.Errorf("store: ingest_source watermark: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxIngestSourceRepository) Delete(ctx context.Context, name string) error {
	const q = "DELETE FROM ingest_source WHERE name = $1"
	tag, err := r.db.Exec(ctx, q, name)
	if err != nil {
		return fmt.Errorf("store: ingest_source delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxIngestSourceRepository) List(ctx context.Context) ([]IngestSource, error) {
	q := selectPrefix + ingestSourceCols + " FROM ingest_source ORDER BY name"
	rows, err := r.db.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: ingest_source list: %w", err)
	}
	defer rows.Close()

	var out []IngestSource
	for rows.Next() {
		src, err := scanIngestSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: ingest_source list iter: %w", err)
	}
	return out, nil
}

// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
