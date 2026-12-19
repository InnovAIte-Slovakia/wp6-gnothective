package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// orbitEventCols — stĺpce E-01 v kanonickom poradí (INSERT aj SELECT).
// dedup_hash + truncated pribudli migráciou 000021 (requirements).
const orbitEventCols = "id, ts, flow, flow_type, source, raw, fingerprint, severity, dedup_hash, truncated"

// EventRepository — E-01 orbit_event. Append-only: Update zámerne nie je
// (dedup + retencia 30 dní, §2 E-01 / §DS-02 — event je nemenný fakt).
type EventRepository interface {
	// Create — vloží event. Dedup kľúč = orbit_event.dedup_hash
	// (sha256(loki_ts + raw_line), F-102, plan D1 — počítá ho core
	// pomôcka ingest.DedupHash); pri kolízii vráti (false, nil), NIE chybu
	// (§DS-05 ON CONFLICT DO NOTHING). DedupHash musí byť neprázdny —
	// prázdny reťazec by bol samostatná "hodnota" a zrážal by sa s každým
	// ďalším prázdnym eventom = tichá strata dát.
	Create(ctx context.Context, ev OrbitEvent) (inserted bool, err error)
	Get(ctx context.Context, id pgtype.UUID) (OrbitEvent, error)
	// LatestByFingerprint — najnovší event daného fingerprintu (seed kontextu
	// kopy, requirement, CR-187-1): ts DESC, id DESC, LIMIT 1 — tá istá
	// deterministická dvojica kľúčenov ako ListAnomalies (pitfall note).
	// Neznámy fingerprint → ErrNotFound (wrapNoRows), nie chyba.
	LatestByFingerprint(ctx context.Context, fingerprint string) (OrbitEvent, error)
	// ListRecent — najnovšie eventy podľa ts (ladiaci/audit výstup, limit povinný).
	ListRecent(ctx context.Context, limit int32) ([]OrbitEvent, error)
	// DeleteOlderThan — dávkove mazanie retention cleanupu (§DS-02).
	DeleteOlderThan(ctx context.Context, cutoff time.Time, limit int32) (int64, error)
	Delete(ctx context.Context, id pgtype.UUID) error
}

// PgxEventRepository — EventRepository na pgx.
type PgxEventRepository struct{ db DB }

// NewPgxEventRepository — *pgxpool.Pool aj pgx.Tx splňajú DB (transaction-ready).
func NewPgxEventRepository(db DB) *PgxEventRepository { return &PgxEventRepository{db: db} }

func scanOrbitEvent(s rowScanner) (OrbitEvent, error) {
	var ev OrbitEvent
	err := s.Scan(&ev.ID, &ev.Ts, &ev.Flow, &ev.FlowType, &ev.Source, &ev.Raw,
		&ev.Fingerprint, &ev.Severity, &ev.DedupHash, &ev.Truncated)
	return ev, wrapNoRows(err)
}

func (r *PgxEventRepository) Create(ctx context.Context, ev OrbitEvent) (bool, error) {
	// Prázdny dedup kľúč = chyba volajúceho, nie dátový stav: stĺpec je
	// NOT NULL a UNIQUE, takže dva eventy bez kľúča by sa ZLÍČILI (druhý by
	// ON CONFLICT ticho zahodil). Radšej hlasná chyba než tichá strata.
	if ev.DedupHash == "" {
		return false, fmt.Errorf("store: orbit_event %s: prázdny dedup_hash (počítaj ingest.DedupHash)", ev.ID)
	}
	const q = `INSERT INTO orbit_event (id, ts, flow, flow_type, source, raw, fingerprint, severity, dedup_hash, truncated)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9, $10)
		ON CONFLICT (dedup_hash) DO NOTHING`
	tag, err := r.db.Exec(ctx, q, ev.ID, ev.Ts, ev.Flow, ev.FlowType, ev.Source,
		jsonbParam(ev.Raw), ev.Fingerprint, ev.Severity, ev.DedupHash, ev.Truncated)
	if err != nil {
		return false, fmt.Errorf("store: orbit_event insert: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func (r *PgxEventRepository) Get(ctx context.Context, id pgtype.UUID) (OrbitEvent, error) {
	q := selectPrefix + orbitEventCols + " FROM orbit_event WHERE id = $1"
	return scanOrbitEvent(r.db.QueryRow(ctx, q, id))
}

func (r *PgxEventRepository) LatestByFingerprint(ctx context.Context, fingerprint string) (OrbitEvent, error) {
	q := selectPrefix + orbitEventCols + " FROM orbit_event WHERE fingerprint = $1 ORDER BY ts DESC, id DESC LIMIT 1"
	return scanOrbitEvent(r.db.QueryRow(ctx, q, fingerprint))
}

func (r *PgxEventRepository) ListRecent(ctx context.Context, limit int32) ([]OrbitEvent, error) {
	q := selectPrefix + orbitEventCols + " FROM orbit_event ORDER BY ts DESC, id LIMIT $1"
	rows, err := r.db.Query(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("store: orbit_event list: %w", err)
	}
	defer rows.Close()

	var out []OrbitEvent
	for rows.Next() {
		ev, err := scanOrbitEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: orbit_event list iter: %w", err)
	}
	return out, nil
}

func (r *PgxEventRepository) DeleteOlderThan(ctx context.Context, cutoff time.Time, limit int32) (int64, error) {
	// dávkove mazanie (§DS-02: DELETE... WHERE ts < cutoff LIMIT n v slučke)
	const q = `DELETE FROM orbit_event WHERE id IN (
		SELECT id FROM orbit_event WHERE ts < $1 ORDER BY ts LIMIT $2)`
	tag, err := r.db.Exec(ctx, q, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("store: orbit_event retention: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (r *PgxEventRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM orbit_event WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: orbit_event delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// FlowFingerprintRow — jeden riadok per-flow distribúcie fingerprintov
// (agregácia E-01 pre FlowAcknowledgement, requirement).
//
// GROUP BY je nad (fingerprint, severity) a NIE nad max(severity): max() na
// texte triedi lexikograficky a „low" > „high" by bolo klamstvo. Rebríček
// severít pozná domain (Weight), store ho nesmie importovať (§4.5) —
// preto sa páry vracajú neagregované a váži ich volajúci (cmd adapter).
//
// Severity je NULL-able (orbit_event.severity, migrácia 000001: NULL = event
// bez nálezu) → prázdny reťazec.
type FlowFingerprintRow struct {
	Fingerprint string
	Severity    string
	Events      int64
}

// FlowFingerprintStatsRepository — agregácia fingerprintov jedného flowu v
// okne. Vlastné rozhranie NIE je náhoda: EventRepository rozšíriť by znamenalo
// prerobiť každého jeho konzumenta (ingest loop), zatiaľ čo agregáciu
// spotrebúva výhradne requirement („distribúcia fingerprintov cez
// všetky muted eventy od posledného rechecku").
type FlowFingerprintStatsRepository interface {
	// FingerprintStats — distribúcia flowu v okne <since, until>. Nulový
	// `since`/`until` = otvorená hranica (baseline sa pýta „všetko pred ack").
	FingerprintStats(ctx context.Context, flow string, since, until time.Time) ([]FlowFingerprintRow, error)
}

// FingerprintStats — per-flow distribúcia fingerprintov nad E-01.
//
// Flow sa porovnáva cez lower(flow): inventár ukazuje meno ako prišiel
// (statetracker.go), kľúč ack je normalizovaný (lowercase, l1.go) — lower()
// na oboch stranách je jediná cesta, ktorá nezávisí na tom, ktorú formu
// zapísal parser.
//
// Cenový profil: orbit_event nemá index na flow (000001 má len dedup kľúč a
// fingerprint index), takže ide o seq scan filtrowaný na okno. Pri 30-dennej
// retencii (§DS-02) a revalidácii raz za 24 h per utlmený flow je to
// znesiteľné; rastový objem rieši index (flow, ts) — PREDČASNE pridaný nie je:
// každá migrácia je trvalý záväzok schema (§D-2) a dodávka ho nevyžadovala.
func (r *PgxEventRepository) FingerprintStats(ctx context.Context, flow string, since, until time.Time) ([]FlowFingerprintRow, error) {
	const q = `SELECT fingerprint, severity, COUNT(*) AS events
		FROM orbit_event
		WHERE lower(flow) = lower($1)
		  AND ($2::timestamptz IS NULL OR ts >= $2)
		  AND ($3::timestamptz IS NULL OR ts <  $3)
		GROUP BY fingerprint, severity
		ORDER BY COUNT(*) DESC, fingerprint`
	// Nulový čas → SQL NULL (otvorená hranica): pgx by z time.Time{} urobil
	// rok 1, čo je síce funkčne to isté, ale klame zámer — NULL je „bez
	// hranice", rok 1 je „od počiatku nášho letopočtu".
	lowerBound, upperBound := nullableTs(since), nullableTs(until)

	rows, err := r.db.Query(ctx, q, flow, lowerBound, upperBound)
	if err != nil {
		return nil, fmt.Errorf("store: orbit_event fingerprint stats: %w", err)
	}
	defer rows.Close()

	var out []FlowFingerprintRow
	for rows.Next() {
		var (
			row      FlowFingerprintRow
			severity pgtype.Text
		)
		if err := rows.Scan(&row.Fingerprint, &severity, &row.Events); err != nil {
			return nil, fmt.Errorf("store: orbit_event fingerprint stats scan: %w", err)
		}
		row.Severity = severity.String // NULL → "" (event bez nálezu)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: orbit_event fingerprint stats iter: %w", err)
	}
	return out, nil
}

// nullableTs — time.Time → pgtype.Timestamptz, nulový čas → SQL NULL.
func nullableTs(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{Valid: false}
	}
	return pgtype.Timestamptz{Time: t.UTC(), Valid: true}
}

// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
