package store

import (
	"context"
	"fmt"
	"time"
)

// arbitration — DB stopa behu slepej arbitráže (migrácia 000037
// review finding S-M2 item 4). Riadok = JEDEN BEH (run), nie entry: entries ostávajú
// v korpuse (`arbitration.json`), tabuľka drží aggregate + provenance
// (kedy/kým/akým modelom), aby ďalší cyklus porovnal beh proti behu.
//
// Model je lokálny pri repozitári: tabuľka je research-born mimo E-xx
// (rovnaký precedens ako review_queue/mute_rule), nie E-entita

// arbitrationCols — poradie stĺpcov pre select aj scan (jediný zdroj pravdy;
// žiadne "SELECT *"). Poradie = DDL 000037 arbitration + entries z 000042.
const arbitrationCols = "id, created_at, corpus_digest, scope, model, schema_version, " +
	"m1a, m1b, m8, false_proven_ids, missed_proven_ids, counts, parse_errors, " +
	"blindness_note, spot_check, entries, actor, note"

// arbitrationOrder — najnovší beh prvý; id ako rozluka pri rovnakej pečiatke
// (BIGSERIAL je monotonický v rámci jednej DB).
const arbitrationOrder = "ORDER BY created_at DESC, id DESC"

// ArbitrationRow — jeden beh arbitráže (S-M2 item 4).
//
// Counts, SpotCheck a Entries sú jsonb bajty, ktoré store NEDECODUJE
// (konvencia models.go): Counts = ArbitrationCounts snapshot, SpotCheck =
// zoznam ID deterministickej vzorky + prípadné ľudské verdikty, Entries =
// per-investigation arbitration entries (000042, review finding) — store
// nesmie importovať internal/qualityreplay, pole sa neinterpretuje.
// Prázdne pole sa neposiela ako NULL — stĺpce sú NOT NULL s defaultom
// '{}' / '[]'.
type ArbitrationRow struct {
	ID              int64
	CreatedAt       time.Time
	CorpusDigest    string
	Scope           string
	Model           string
	SchemaVersion   int32
	M1a             float64
	M1b             float64
	M8              float64
	FalseProvenIDs  []string
	MissedProvenIDs []string
	Counts          []byte // jsonb verbatim
	ParseErrors     int32
	BlindnessNote   string
	SpotCheck       []byte // jsonb verbatim
	Entries         []byte // jsonb verbatim (000042)
	Actor           string
	Note            string
}

// ArbitrationRepository — arbitration (000037, review finding S-M2 item 4)
// štruktúrovaný výstup arbitráže do DB (issue žiada „arbitration záznam, nie
// do reportu"). Samostatné rozhranie, NIE súčasť ReportRepository (D1: report
// je verdikt jednej investigácie, arbitration je meranie kvality nad CELÝM
// korpusom; väzba je corpus_digest, nie investigation_id).
type ArbitrationRepository interface {
	// SaveArbitration — UPSERT behu na (corpus_digest, scope, model); vracia
	// id riadku. Re-run nad tým istým korpusom vyrobí JEDEN riadok.
	SaveArbitration(ctx context.Context, row ArbitrationRow) (int64, error)
	// GetLatestArbitration — najnovší beh; prázdny corpusDigest = bez filtra.
	GetLatestArbitration(ctx context.Context, corpusDigest string) (ArbitrationRow, error)
	// RecordSpotCheckVerdicts — doplnenie ľudských verdiktov do spot_check
	// (celý zoznam posiela volajúci; store ho neinterpretuje).
	RecordSpotCheckVerdicts(ctx context.Context, id int64, verdicts []byte) error
}

// PgxArbitrationRepository — ArbitrationRepository na pgx.
type PgxArbitrationRepository struct{ db DB }

// NewPgxArbitrationRepository — DB = pool alebo tx (kontrakt store.DB).
func NewPgxArbitrationRepository(db DB) *PgxArbitrationRepository {
	return &PgxArbitrationRepository{db: db}
}

// scanArbitrationRow — jedna pomôcka pre GetLatest (rowScanner = pgx.Row).
func scanArbitrationRow(s rowScanner) (ArbitrationRow, error) {
	var row ArbitrationRow
	err := s.Scan(&row.ID, &row.CreatedAt, &row.CorpusDigest, &row.Scope, &row.Model,
		&row.SchemaVersion, &row.M1a, &row.M1b, &row.M8, &row.FalseProvenIDs,
		&row.MissedProvenIDs, &row.Counts, &row.ParseErrors, &row.BlindnessNote,
		&row.SpotCheck, &row.Entries, &row.Actor, &row.Note)
	return row, wrapNoRows(err)
}

// SaveArbitration — UPSERT behu (S-M2 item 4).
// ON CONFLICT uq_arbitration_run: re-run nad tým istým korpusom NESMIE vyrobiť
// druhý riadok — inak by „najnovší beh" závisel od poradia insertov, nie od
// merania. Metriky, počty, vzorka a entries (000042) sa prepíšu; created_at
// ostáva pečiatkou PRVÉHO zápisu (kedy sa meranie objavilo), actor/note nesú
// posledného zapisovateľa.
func (r *PgxArbitrationRepository) SaveArbitration(ctx context.Context, row ArbitrationRow) (int64, error) {
	const q = `INSERT INTO arbitration
			(corpus_digest, scope, model, schema_version, m1a, m1b, m8,
			 false_proven_ids, missed_proven_ids, counts, parse_errors,
			 blindness_note, spot_check, entries, actor, note)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT ON CONSTRAINT uq_arbitration_run DO UPDATE SET
			schema_version = EXCLUDED.schema_version,
			m1a = EXCLUDED.m1a,
			m1b = EXCLUDED.m1b,
			m8 = EXCLUDED.m8,
			false_proven_ids = EXCLUDED.false_proven_ids,
			missed_proven_ids = EXCLUDED.missed_proven_ids,
			counts = EXCLUDED.counts,
			parse_errors = EXCLUDED.parse_errors,
			blindness_note = EXCLUDED.blindness_note,
			spot_check = EXCLUDED.spot_check,
			entries = EXCLUDED.entries,
			actor = EXCLUDED.actor,
			note = EXCLUDED.note
		RETURNING id`
	var id int64
	err := r.db.QueryRow(ctx, q, row.CorpusDigest, row.Scope, row.Model,
		row.SchemaVersion, row.M1a, row.M1b, row.M8,
		textArrayParam(row.FalseProvenIDs), textArrayParam(row.MissedProvenIDs),
		jsonbParam(row.Counts), row.ParseErrors, row.BlindnessNote,
		jsonbArrayParam(row.SpotCheck), jsonbArrayParam(row.Entries),
		row.Actor, row.Note).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("store: arbitration save: %w", err)
	}
	return id, nil
}

// GetLatestArbitration — najnovší beh (S-M2 item 4: ďalší cyklus
// číta posledné meranie). Prázdny corpusDigest = najnovší beh bez ohľadu na
// korpus; neexistujúci korpus alebo prázdna tabuľka = ErrNotFound.
func (r *PgxArbitrationRepository) GetLatestArbitration(ctx context.Context, corpusDigest string) (ArbitrationRow, error) {
	q := selectPrefix + arbitrationCols + " FROM arbitration" +
		" WHERE ($1 = '' OR corpus_digest = $1) " + arbitrationOrder + " LIMIT 1"
	return scanArbitrationRow(r.db.QueryRow(ctx, q, corpusDigest))
}

// RecordSpotCheckVerdicts — ľudské verdikty k vzorke (S-M2 item 4
// spot-check musí mať trvalú stopu, markdown je efemérny — EU AI Act Art. 14).
// Beh vzniká bez verdiktov (stroj zapíše vzorku, človek doplní neskôr), preto
// je to samostatná operácia a nie parameter SaveArbitration.
// Store jsonb neinterpretuje: volajúci posiela CELÝ zoznam tak, ako ho chce mať
// v ďalšom cykle (vzorka + verdikty). Neexistujúce id = ErrNotFound.
func (r *PgxArbitrationRepository) RecordSpotCheckVerdicts(ctx context.Context, id int64, verdicts []byte) error {
	const q = `UPDATE arbitration SET spot_check = $2 WHERE id = $1`
	tag, err := r.db.Exec(ctx, q, id, jsonbArrayParam(verdicts))
	if err != nil {
		return fmt.Errorf("store: arbitration spot-check: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
