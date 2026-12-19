// Agregované čítacie prístupy pre GET /api/v1/admin/usage (requirement
// F-601 scope item 9, E-04). Zrkadlo StatsReader (repo_stats.go) agregátového
// read seamu: read-model konzumuje api/cmd vrstva, pisári rozhraní sa nesmú
// meniť (§4.5).
//
// Tri granularity (api.UsageReport):
//   - UsageByDay    → suma token_cost po dňoch (deň = finished_at, UTC),
//   - UsageByModel  → suma token_cost po menách modelov (agent_model +
//     verifier_model dohromady, UNION ALL),
//   - UsageRecent   → posledné dokončené investigácie (id, modely, token_cost,
//     finished_at).
//
// Úprimnosť atribúcie (E-04): stĺpec investigation.token_cost je
// JEDNA hodnota (bigint) na investigáciu — nie jsonb a NIE je v ňom uložený
// rozpad na agent/verifier. Model-špecifická atribúcia preto NIE je možná bez
// dvojitého započítania: UsageByModel pripisuje CELÝ token_cost investigácie
// každému modelu (agent_model AJ verifier_model), ktorý investigácia použila,
// takže súčet cez všetky modely MÔŽE prevyšovať skutočný objem (tá istá
// investigácia sa započíta viackrát). Per-role metering nie je z dát
// dostupný — presný prehľad bez prekrývania dáva UsageRecent (každá
// investigácia raz). Toto je dokumentovaná limitácia, nie chyba (frozen-spec
// S7a: "ak jsonb tvar nedovoľuje model-špecifickú atribúciu, použi
// agent_model/verifier_model grouping s total token_cost per inv").
//
// Okno je polootvorené [from, to) — dlaždicová konvencia (repo_stats.go:14);
// deň-truncácia explicitne UTC. Dokončené investigácie bez finished_at sú
// vylúčené (uzavretá účtovka, rovnaký dôvod ako TokenCostByDay).
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// UsageDayRow — spotreba tokenov za jeden kalendárny deň (deň = finished_at).
type UsageDayRow struct {
	Day    time.Time
	Tokens int64
}

// UsageModelRow — spotreba tokenov pripísaná modelu (agent_model +
// verifier_model dohromady; dokumentovaný double-count, hlavička súboru).
type UsageModelRow struct {
	Model  string
	Tokens int64
}

// UsageRecentRow — posledná dokončená investigácia (E-04 riadok). FinishedAt
// nenulový (filter finished_at IS NOT NULL).
type UsageRecentRow struct {
	InvestigationID pgtype.UUID
	AgentModel      pgtype.Text
	VerifierModel   pgtype.Text
	TokenCost       int64
	FinishedAt      pgtype.Timestamptz
}

// UsageReader — agregáty spotreby tokenov E-04 pre admin/usage (requirement
// frozen-spec scope item 9). Vlastný typ (nie rozšírenie StatsReader): read-model
// konzumuje api vrstva, pisári rozhraní sa nesmú meniť (predchodca
// FlowFingerprintStatsRepository → StatsReader).
type UsageReader interface {
	// UsageByDay — suma token_cost po dňoch (finished_at, polootvorené okno).
	UsageByDay(ctx context.Context, from, to time.Time) ([]UsageDayRow, error)
	// UsageByModel — suma token_cost po modeloch (agent_model + verifier_model;
	// celý token_cost investigácie pripísaný každému použitému modelu).
	UsageByModel(ctx context.Context, from, to time.Time) ([]UsageModelRow, error)
	// UsageRecent — posledné dokončené investigácie (finished_at DESC, id).
	UsageRecent(ctx context.Context, from, to time.Time, limit int32) ([]UsageRecentRow, error)
}

var _ UsageReader = (*PgxUsageReader)(nil)

// PgxUsageReader — UsageReader na pgx (pool alebo tx).
type PgxUsageReader struct{ db DB }

// NewPgxUsageReader — DB = pool alebo tx.
func NewPgxUsageReader(db DB) *PgxUsageReader { return &PgxUsageReader{db: db} }

// UsageByDay — SUM(token_cost) per deň dokončení (finished_at NOT NULL).
func (r *PgxUsageReader) UsageByDay(ctx context.Context, from, to time.Time) ([]UsageDayRow, error) {
	if !to.After(from) {
		return nil, nil
	}
	const q = `SELECT date_trunc('day', finished_at AT TIME ZONE 'UTC'),
	                  COALESCE(SUM(token_cost), 0)
			 FROM investigation
			 WHERE finished_at IS NOT NULL AND finished_at >= $1 AND finished_at < $2
			 GROUP BY 1
			 ORDER BY 1`
	rows, err := r.db.Query(ctx, q, from, to)
	if err != nil {
		return nil, fmt.Errorf("store: usage by day: %w", err)
	}
	defer rows.Close()

	var out []UsageDayRow
	for rows.Next() {
		var row UsageDayRow
		if err := rows.Scan(&row.Day, &row.Tokens); err != nil {
			return nil, fmt.Errorf("store: usage by day scan: %w", err)
		}
		row.Day = row.Day.UTC()
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: usage by day iter: %w", err)
	}
	return out, nil
}

// UsageByModel — suma token_cost po modeloch. Celý token_cost investigácie sa
// započíta jej agent_model (ak je neprázdny) AJ verifier_model (ak je neprázdny)
// UNION ALL — dokumentovaný double-count (token_cost je jedna hodnota na
// investigáciu, bez per-role rozpadu; hlavička súboru). Prázdne modely (NULL/
// "") sa vynechávajú (nepriraďujeme "neznámy model").
func (r *PgxUsageReader) UsageByModel(ctx context.Context, from, to time.Time) ([]UsageModelRow, error) {
	if !to.After(from) {
		return nil, nil
	}
	const q = `SELECT model, COALESCE(SUM(token_cost), 0) FROM (
			SELECT agent_model     AS model, token_cost FROM investigation
			 WHERE finished_at IS NOT NULL AND finished_at >= $1 AND finished_at < $2
			   AND agent_model <> ''
			UNION ALL
			SELECT verifier_model  AS model, token_cost FROM investigation
			 WHERE finished_at IS NOT NULL AND finished_at >= $1 AND finished_at < $2
			   AND verifier_model <> ''
		) t GROUP BY model ORDER BY 2 DESC, 1`
	rows, err := r.db.Query(ctx, q, from, to)
	if err != nil {
		return nil, fmt.Errorf("store: usage by model: %w", err)
	}
	defer rows.Close()

	var out []UsageModelRow
	for rows.Next() {
		var row UsageModelRow
		if err := rows.Scan(&row.Model, &row.Tokens); err != nil {
			return nil, fmt.Errorf("store: usage by model scan: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: usage by model iter: %w", err)
	}
	return out, nil
}

// UsageRecent — posledných `limit` dokončených investigácií (finished_at DESC,
// id). Token_cost je celý objem investigácie (agent+verifier dokopy).
func (r *PgxUsageReader) UsageRecent(ctx context.Context, from, to time.Time, limit int32) ([]UsageRecentRow, error) {
	if !to.After(from) {
		return nil, nil
	}
	if limit <= 0 {
		limit = 30
	}
	const q = `SELECT id, agent_model, verifier_model, token_cost, finished_at
			 FROM investigation
			 WHERE finished_at IS NOT NULL AND finished_at >= $1 AND finished_at < $2
			 ORDER BY finished_at DESC, id LIMIT $3`
	rows, err := r.db.Query(ctx, q, from, to, limit)
	if err != nil {
		return nil, fmt.Errorf("store: usage recent: %w", err)
	}
	defer rows.Close()

	var out []UsageRecentRow
	for rows.Next() {
		var row UsageRecentRow
		if err := rows.Scan(&row.InvestigationID, &row.AgentModel, &row.VerifierModel,
			&row.TokenCost, &row.FinishedAt); err != nil {
			return nil, fmt.Errorf("store: usage recent scan: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: usage recent iter: %w", err)
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
