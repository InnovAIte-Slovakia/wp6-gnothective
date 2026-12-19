// Agregované čítacie prístupy pre GET /api/v1/stats (requirement D12, + C1).
//
// Kompozícia s existujúcimi počítadlami (žiadne duplicovanie):
//   - nové problémy/deň → ProblemRepository.CountCreatedBetween (existuje, requirement)
//   - queue depth → ProblemRepository.CountQueue (existuje, requirement)
//   - verdicty/deň + verifier pass-rate → VerdictStatsByDay (tento súbor, E-07)
//   - token cost/deň       → TokenCostByDay (tento súbor, E-04)
//   - concurrency slider / backlog ETA / throughput → core/L5 (žiadny DB dopyt)
//
// Dva malé agregáty, nie jeden tučný: líšia sa riadiacou tabuľkou (report vs
// investigation) aj deň-ukotvením (created_at vs finished_at). Zlúčený dopyt
// by bol premature fat query, ktorý krok S1 zakazuje.
//
// Okno je polootvorené [from, to) — dlaždicová konvencia FingerprintStats
// (repo_events.go): sumy po dňoch sú bez strát a bez prekrytia.
// Day-truncation je explicitne 'UTC' ("Časy RFC 3339, vždy UTC")
// AT TIME ZONE 'UTC' → deň = kalendárny deň v UTC nezávisle od session tz.
package store

import (
	"context"
	"fmt"
	"time"
)

// VerdictDayRow — počet reportov za deň per (root_cause_status, verifier_verdict).
// VerifierVerdict "" = NULL (report bez verdiktu overovača); pass-rate si
// odvodí volajúci (podiel pass-hodnoty / celok) — store nepozná doménu
// (§4.5).
type VerdictDayRow struct {
	Day             time.Time
	RootCauseStatus string
	VerifierVerdict string
	Reports         int64
}

// TokenCostDayRow — spotreba tokenov za deň (deň = finished_at; investigácie
// bez finished_at — bežiace/zlyhané pred dokončením — nemajú uzavretú účtovku,
// vylúčené vedome: denná suma musí byť konečná a stabilná, nie pohybujúci sa
// zvyšok nedokončenej investigácie).
type TokenCostDayRow struct {
	Day            time.Time
	Investigations int64
	TokenCost      int64
}

// StatsReader — agregáty E-07/E-04 pre D12. Vlastný typ (nie rozšírenie
// ReportRepository/InvestigationRepository): read-model konzumuje api vrstva,
// pisári rozhraní sa nesmú meniť (predchodca: FlowFingerprintStatsRepository).
type StatsReader interface {
	// VerdictStatsByDay — verdicty/deň + podklady pre verifier pass-rate (E-07).
	VerdictStatsByDay(ctx context.Context, from, to time.Time) ([]VerdictDayRow, error)
	// TokenCostByDay — token cost/deň (E-04, sčítaný token_cost).
	TokenCostByDay(ctx context.Context, from, to time.Time) ([]TokenCostDayRow, error)
}

var _ StatsReader = (*PgxStatsReader)(nil)

// PgxStatsReader — StatsReader na pgx (pool alebo tx).
type PgxStatsReader struct{ db DB }

// NewPgxStatsReader — DB = pool alebo tx.
func NewPgxStatsReader(db DB) *PgxStatsReader { return &PgxStatsReader{db: db} }

// VerdictStatsByDay — group by deň × root_cause_status × verifier_verdict
// (kardinálity enumov sú viazané, nie voľný text — bounded GROUP BY).
// Kardinálnosť: root_cause_status (F-402 3 hodnoty) × verifier_verdict
// (NULL + bounded) × dni (≤ dotknuté okno) — žiadna high-cardinality explozia.
func (r *PgxStatsReader) VerdictStatsByDay(ctx context.Context, from, to time.Time) ([]VerdictDayRow, error) {
	if !to.After(from) {
		return nil, nil
	}
	const q = `SELECT date_trunc('day', created_at AT TIME ZONE 'UTC'),
	                  root_cause_status,
	                  COALESCE(verifier_verdict, ''),
	                  COUNT(*)
		 FROM report
		 WHERE created_at >= $1 AND created_at < $2
		 GROUP BY 1, 2, 3
		 ORDER BY 1, 2, 3`
	rows, err := r.db.Query(ctx, q, from, to)
	if err != nil {
		return nil, fmt.Errorf("store: report verdict stats: %w", err)
	}
	defer rows.Close()

	var out []VerdictDayRow
	for rows.Next() {
		var (
			row VerdictDayRow
			ras string
		)
		if err := rows.Scan(&row.Day, &ras, &row.VerifierVerdict, &row.Reports); err != nil {
			return nil, fmt.Errorf("store: report verdict stats scan: %w", err)
		}
		row.RootCauseStatus = ras
		row.Day = row.Day.UTC()
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: report verdict stats iter: %w", err)
	}
	return out, nil
}

// TokenCostByDay — SUM(token_cost) per deň dokončení (finished_at NOT NULL).
// Investigácie bez finished_at vylúčené (hlavička typu).
func (r *PgxStatsReader) TokenCostByDay(ctx context.Context, from, to time.Time) ([]TokenCostDayRow, error) {
	if !to.After(from) {
		return nil, nil
	}
	const q = `SELECT date_trunc('day', finished_at AT TIME ZONE 'UTC'),
	                  COUNT(*),
	                  COALESCE(SUM(token_cost), 0)
		 FROM investigation
		 WHERE finished_at IS NOT NULL AND finished_at >= $1 AND finished_at < $2
		 GROUP BY 1
		 ORDER BY 1`
	rows, err := r.db.Query(ctx, q, from, to)
	if err != nil {
		return nil, fmt.Errorf("store: investigation token cost stats: %w", err)
	}
	defer rows.Close()

	var out []TokenCostDayRow
	for rows.Next() {
		var row TokenCostDayRow
		if err := rows.Scan(&row.Day, &row.Investigations, &row.TokenCost); err != nil {
			return nil, fmt.Errorf("store: investigation token cost stats scan: %w", err)
		}
		row.Day = row.Day.UTC()
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: investigation token cost stats iter: %w", err)
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
