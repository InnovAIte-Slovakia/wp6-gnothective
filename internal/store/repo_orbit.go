package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

const orbitEnvSnapshotCols = "source, state, trend, last_finding, max_severity_recent, synced_at"

// orbitEnvStates — povolené hodnoty state (overujú sa pred SQL, rovnaký
// vzor ako validProblemState). Zrkadlo CHECK v migrácii 000020 a stavov
// Orbit environment-summary; store nesmie importovať core
// (§4.5), preto sú tu duplicované — meniť spolu s obojím.
var orbitEnvStates = []string{"NOISY", "TROUBLED", "SILENT"}

func validOrbitEnvState(state string) bool {
	for _, s := range orbitEnvStates {
		if s == state {
			return true
		}
	}
	return false
}

// OrbitEnvRepository — orbit_env_snapshot (000020): snapshot prostredia
// z Orbit environment-summary, každý 5-min tick prepíše ten predchádzajúci.
type OrbitEnvRepository interface {
	// UpsertEnvSnapshot — snapshot overwrite (INSERT ... ON CONFLICT (source)
	// DO UPDATE): posledný úspešný tick vyhráva, riadok vždy odráža súčasný
	// stav zdroja. State validovaný pred SQL — neplatná hodnota je chyba
	// volajúceho so zrozumiteľným textom, nie CHECK zrušenie transakcie.
	UpsertEnvSnapshot(ctx context.Context, s OrbitEnvSnapshot) error
	// ListEnvSnapshots — všetky snapshoty, alebo filtrované podľa stavov
	// (bez argumentov = všetky). Volajúci filtruje TROUBLED pre
	// prioritizáciu (AC requirement); store len vyberá, prioritizačnú logiku
	// nedrží (§4.5). Neznámy stav v zozname = chyba pred SQL.
	ListEnvSnapshots(ctx context.Context, states ...string) ([]OrbitEnvSnapshot, error)
}

// PgxOrbitEnvRepository — OrbitEnvRepository na pgx.
type PgxOrbitEnvRepository struct{ db DB }

// NewPgxOrbitEnvRepository — DB = pool alebo tx (kontrakt store.DB).
func NewPgxOrbitEnvRepository(db DB) *PgxOrbitEnvRepository {
	return &PgxOrbitEnvRepository{db: db}
}

func scanOrbitEnvSnapshot(s rowScanner) (OrbitEnvSnapshot, error) {
	var snap OrbitEnvSnapshot
	err := s.Scan(&snap.Source, &snap.State, &snap.Trend, &snap.LastFinding,
		&snap.MaxSeverityRecent, &snap.SyncedAt)
	return snap, wrapNoRows(err)
}

// trendParam — prázdny trend posiela '[]', nie '{}' (jsonbParam je pre
// objektové dokumenty; tu je schéma pole a NOT NULL stĺpec bez NULL cesty).
func trendParam(b []byte) []byte {
	if len(b) == 0 {
		return []byte("[]")
	}
	return b
}

// findingParam — prázdny last_finding = NULL (zdroj bez nedávneho nálezu je
// legitímny stav, nie chýbajúci údaj — NULL sa líše od {} dokumentu).
func findingParam(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func (r *PgxOrbitEnvRepository) UpsertEnvSnapshot(ctx context.Context, s OrbitEnvSnapshot) error {
	if !validOrbitEnvState(s.State) {
		return fmt.Errorf("store: orbit_env_snapshot upsert: invalid state %q (want NOISY|TROUBLED|SILENT)", s.State)
	}
	if s.Source == "" {
		return fmt.Errorf("store: orbit_env_snapshot upsert: source je prázdny (PK)")
	}
	const q = `INSERT INTO orbit_env_snapshot
			(source, state, trend, last_finding, max_severity_recent, synced_at)
		VALUES ($1, $2, $3::jsonb, $4::jsonb, $5, $6)
		ON CONFLICT (source) DO UPDATE SET
			state               = EXCLUDED.state,
			trend               = EXCLUDED.trend,
			last_finding        = EXCLUDED.last_finding,
			max_severity_recent = EXCLUDED.max_severity_recent,
			synced_at           = EXCLUDED.synced_at`
	_, err := r.db.Exec(ctx, q, s.Source, s.State, trendParam(s.Trend),
		findingParam(s.LastFinding), s.MaxSeverityRecent, s.SyncedAt)
	if err != nil {
		return fmt.Errorf("store: orbit_env_snapshot upsert: %w", err)
	}
	return nil
}

func (r *PgxOrbitEnvRepository) ListEnvSnapshots(ctx context.Context, states ...string) ([]OrbitEnvSnapshot, error) {
	q := selectPrefix + orbitEnvSnapshotCols + " FROM orbit_env_snapshot"
	args := make([]any, 0, len(states))
	if len(states) > 0 {
		var sb strings.Builder
		for i, st := range states {
			if !validOrbitEnvState(st) {
				return nil, fmt.Errorf("store: orbit_env_snapshot list: invalid state %q (want NOISY|TROUBLED|SILENT)", st)
			}
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("$")
			sb.WriteString(strconv.Itoa(i + 1))
			args = append(args, st)
		}
		q += " WHERE state IN (" + sb.String() + ")"
	}
	// PK poradie = deterministický výstup (testy aj UI bez ORDER BY lotérie).
	q += " ORDER BY source"

	rows, err := r.db.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: orbit_env_snapshot list: %w", err)
	}
	defer rows.Close()

	var out []OrbitEnvSnapshot
	for rows.Next() {
		snap, err := scanOrbitEnvSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, snap)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: orbit_env_snapshot list iter: %w", err)
	}
	return out, nil
}

// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
