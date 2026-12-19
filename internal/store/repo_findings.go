package store

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	// evidenceCols — poradie = poradie stĺpcov v 000006 + additive stavy
	// complete/full_loaded_at z 000044 (review finding).
	evidenceCols = "id, investigation_id, tool, query, ts, raw_result, result_hash, complete, full_loaded_at"
	// "text" je kľúčové slovo PG → double-quoted (rovnako ako v DDL 000007).
	hypothesisCols        = `id, investigation_id, ord, "text", status, evidence_ids, eliminated_by, quoted_evidence, reason`
	reportCols            = `id, investigation_id, root_cause_status, confidence, markdown, "json", verifier_verdict, quorum_degraded, data_limited, data_limited_sources, created_at`
	feedbackCols          = "id, investigation_id, rating, corrected_root_cause, note, evidence, created_by, created_at"
	reportOrderByCreated  = "ORDER BY created_at DESC, id"
	evidenceOrderByTs     = "ORDER BY ts, id"
	hypothesisOrderByOrd  = "ORDER BY ord"
	feedbackOrderByCreate = "ORDER BY created_at, id"
)

// EvidenceRepository — E-05 evidence (verbatim, 256 KB strop DS-08).
type EvidenceRepository interface {
	Create(ctx context.Context, ev Evidence) error
	Get(ctx context.Context, id pgtype.UUID) (Evidence, error)
	ListByInvestigation(ctx context.Context, investigationID pgtype.UUID) ([]Evidence, error)
	Delete(ctx context.Context, id pgtype.UUID) error
	// DeleteOlderThan — globálne dávkové mazanie podľa ts (§DS-02).
	// DS-02 ordering (report closed A excerpt materializovaný pred mazaním)
	// vykonáva denný retention job requirement cez store.RetentionRepository
	// (enumerácia closed investigácií + per-investigation dávkové delete);
	// táto global metóda closed stav NIE je filtered — mazanie podľa ts bez
	// ohľadu na investigáciu. Zostáva k dispozícii, ale NIE JE cesta, ktorú
	// volá retention job (AK-2 negative test viaže open investigáciu).
	DeleteOlderThan(ctx context.Context, cutoff time.Time, limit int32) (int64, error)
	// MaterializeExcerpts — requirement F-401: skopíruj excerpty dôkazov investigácie
	// do report.json (self-contained po expirácii evidence). Volané
	// pred retention mazaním (DS-02 ordering) aj pri housekeeping close.
	MaterializeExcerpts(ctx context.Context, investigationID pgtype.UUID) (reportFound bool, err error)
}

// EvidenceStatusRepository — P3 stavy dôkazu a retenčný downsizing (000044,
// review finding). SAMOSTATNÉ rozhranie, NIE rozšírenie EvidenceRepository
// (1) EvidenceRepository majú implementované aj testovacie dvojníky v cmd
// (mapEvidenceRepo/fakeEvidenceRepo), ktoré by museli rásť o štyri metódy, ktoré
// nikdy nepoužijú — rozšírenie by bolo zmenou mimo tejto vrstvy; (2) rovnaký
// precedens ako RetentionRepository nižšie a FlowFingerprintStatsRepository:
// iný životný cyklus (stav/downsizing pri close) = vlastný kontrakt.
// Implementuje ho tá istá inštancia PgxEvidenceRepository.
type EvidenceStatusRepository interface {
	// MarkFullLoaded — model dostal PLNÚ uloženú formu (render v doRefetch alebo
	// supplementation) → full_loaded_at = now(). Zostáva nastavený aj po
	// downsizingu — audit faktu „model videl plné dáta", nie stav úložiska.
	MarkFullLoaded(ctx context.Context, id pgtype.UUID) error
	// MarkIncomplete — ingest/render detegoval orezanie (part A flag prefix) →
	// complete=false. Plný payload sa NEMENÍ; príznak hovorí, že uložená forma
	// nie je úplná.
	MarkIncomplete(ctx context.Context, id pgtype.UUID) error
	// GetEvidenceFull — plná uložená forma + príznak úplnosti (read pre P3
	// predikát a supplementation; žiadny render, bajty idú volajúcemu).
	GetEvidenceFull(ctx context.Context, id pgtype.UUID) (raw []byte, complete bool, err error)
	// ListDownsizeCandidates — kandidáti na downsizing pri close: riadky
	// investigácie s complete=true, MIMO keep-set, ktorých uložená forma je
	// VÄČŠIA ako minBytes (menšie riadky sa neprepisujú — bounded render by
	// ich zväčšil, nie zmenšil). Vráti surovú uloženú formu + jej bajtovú
	// veľkosť (octet_length); bounded render robí volajúci (cmd), lebo store
	// NESMIE importovať core (D5 layering — rovnaká úvaha ako
	// safeUTF8PrefixExcerpt v repo_evidence_materialize.go). keepIDs prázdny →
	// kandidáti sú všetky eligible riadky investigácie (ANY(prázdny) je false,
	// NOT(false) = true). Idempotentné: po downsizingu je complete=false →
	// riadok už nie je kandidát, druhý beh vráti prázdny zoznam.
	ListDownsizeCandidates(ctx context.Context, investigationID pgtype.UUID,
		keepIDs []pgtype.UUID, minBytes int) ([]EvidenceDownsizeCandidate, error)
	// DownsizeEvidenceBatch — per-row bounded zápis: raw_result = bounded a
	// complete=false, len pre riadky TEJTO investigácie, ktoré sú EŠTE
	// complete (súbežný druhý beh nezapíše dvakrát). full_loaded_at sa ZÁMERNE
	// nemení (audit „model videl plné dáta" — S1 handoff). Vracia počet
	// skutočne prepísaných riadkov a PRESNÝ úbytok bajtov
	// sum(octet_length(pôvodná) - octet_length(bounded)) v jednom SQL príkaze
	// (S6 metrika gnothective_evidence_downsized_bytes_total).
	DownsizeEvidenceBatch(ctx context.Context, investigationID pgtype.UUID,
		rows []EvidenceDownsizeRow) (downsizedCount int64, bytesRemoved int64, err error)
}

// EvidenceExcerptBinding — výsledok item-bound lookupu dôkazu
// UI-11). Tri stavy, ktoré MUSIA zostať rozlíšené (inak by UI nevedelo, kedy
// ísť 404 a kedy len úprimne prázdny excerpt):
//   - EvidenceExcerptBound — dôkaz patrí danej investigácii (excerpt sa vydá);
//   - EvidenceExcerptForeign — dôkaz EXISTUJE, ale patrí INEJ investigácii
//     (404 — nikdy sa nenahrádza iným excerptom);
//   - EvidenceExcerptMissing — dôkaz v tabuľke VÔBEC nie je (retention ho už
//     zmazal): 200 + „dôkaz nedostupný" a prázdny excerpt, nie 404 — položka
//     je v poriadku, len jej dôkaz už neexistuje.
type EvidenceExcerptBinding int

const (
	EvidenceExcerptBound EvidenceExcerptBinding = iota
	EvidenceExcerptForeign
	EvidenceExcerptMissing
)

// EvidenceExcerpt — bounded excerpt dôkazu + identita fragmentu (tool/ts/id),
// ktorú UI-11 nesie do popovera. Text je normalizovaný a orezaný V SQL (K-11),
// takže volajúci nikdy nedostane 256 KB surového payloadu (DS-08).
type EvidenceExcerpt struct {
	ID              pgtype.UUID
	InvestigationID pgtype.UUID
	Tool            string
	Ts              time.Time
	Text            string
}

// EvidenceExcerptRepository — item-bound excerpt dôkazu (UI-11).
// SAMOSTATNÉ rozhranie, NIE rozšírenie EvidenceRepository: rovnaký precedens
// ako EvidenceStatusRepository/RetentionRepository — testovacie dvojníky
// EvidenceRepository v cmd by museli rásť o metódu, ktorú nikdy nepoužijú,
// a životný cyklus je iný (čítanie popovera, nie zápis/retention). Implementuje
// ho tá istá inštancia PgxEvidenceRepository.
type EvidenceExcerptRepository interface {
	// EvidenceExcerptBound — dôkaz podľa id VÝHRADNE v rámci investigácie
	// (väzba `evidence.investigation_id` sa vyhodnocuje V SQL, nikdy v Go).
	// Cudzí dôkaz = EvidenceExcerptForeign (volajúci → 404), neexistujúci =
	// EvidenceExcerptMissing (volajúci → 200 prázdny excerpt).
	EvidenceExcerptBound(ctx context.Context, investigationID, evidenceID pgtype.UUID) (EvidenceExcerpt, EvidenceExcerptBinding, error)
}

// EvidenceDownsizeCandidate — jeden kandidát na downsizing (review finding
// S5): ID + surová uložená forma pre per-row render + jej bajtová veľkosť
// (octet_length uloženého jsonb textu).
type EvidenceDownsizeCandidate struct {
	ID        pgtype.UUID
	RawResult []byte
	RawBytes  int64
}

// EvidenceDownsizeRow — per-row bounded náhrada; render bounded formy robí
// volajúci (cmd, textutil.RenderBoundedHeadFlagBytesJSON).
type EvidenceDownsizeRow struct {
	ID         pgtype.UUID
	BoundedRaw []byte
}

// PgxEvidenceRepository — EvidenceRepository na pgx.
type PgxEvidenceRepository struct{ db DB }

// NewPgxEvidenceRepository — DB = pool alebo tx.
func NewPgxEvidenceRepository(db DB) *PgxEvidenceRepository { return &PgxEvidenceRepository{db: db} }

func scanEvidence(s rowScanner) (Evidence, error) {
	var ev Evidence
	err := s.Scan(&ev.ID, &ev.InvestigationID, &ev.Tool, &ev.Query, &ev.Ts, &ev.RawResult,
		&ev.ResultHash, &ev.Complete, &ev.FullLoadedAt)
	return ev, wrapNoRows(err)
}

func (r *PgxEvidenceRepository) Create(ctx context.Context, ev Evidence) error {
	const q = `INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)`
	_, err := r.db.Exec(ctx, q, ev.ID, ev.InvestigationID, ev.Tool, ev.Query, ev.Ts,
		jsonbParam(ev.RawResult), ev.ResultHash)
	if err != nil {
		return fmt.Errorf("store: evidence insert: %w", err)
	}
	return nil
}

func (r *PgxEvidenceRepository) Get(ctx context.Context, id pgtype.UUID) (Evidence, error) {
	q := selectPrefix + evidenceCols + " FROM evidence WHERE id = $1"
	return scanEvidence(r.db.QueryRow(ctx, q, id))
}

func (r *PgxEvidenceRepository) ListByInvestigation(ctx context.Context, investigationID pgtype.UUID) ([]Evidence, error) {
	q := selectPrefix + evidenceCols + " FROM evidence WHERE investigation_id = $1 " + evidenceOrderByTs
	rows, err := r.db.Query(ctx, q, investigationID)
	if err != nil {
		return nil, fmt.Errorf("store: evidence list: %w", err)
	}
	defer rows.Close()

	var out []Evidence
	for rows.Next() {
		ev, err := scanEvidence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: evidence list iter: %w", err)
	}
	return out, nil
}

func (r *PgxEvidenceRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM evidence WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: evidence delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxEvidenceRepository) DeleteOlderThan(ctx context.Context, cutoff time.Time, limit int32) (int64, error) {
	const q = `DELETE FROM evidence WHERE id IN (
		SELECT id FROM evidence WHERE ts < $1 ORDER BY ts LIMIT $2)`
	tag, err := r.db.Exec(ctx, q, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("store: evidence retention: %w", err)
	}
	return tag.RowsAffected(), nil
}

// MarkFullLoaded — P3 audit: model videl plnú uloženú formu (review finding).
func (r *PgxEvidenceRepository) MarkFullLoaded(ctx context.Context, id pgtype.UUID) error {
	const q = "UPDATE evidence SET full_loaded_at = now() WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: evidence mark full loaded: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkIncomplete — uložená forma nie je úplná (review finding).
// full_loaded_at sa zámerne nemení (audit histórie ostáva).
func (r *PgxEvidenceRepository) MarkIncomplete(ctx context.Context, id pgtype.UUID) error {
	const q = "UPDATE evidence SET complete = false WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: evidence mark incomplete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// GetEvidenceFull — surová uložená forma + complete (review finding).
func (r *PgxEvidenceRepository) GetEvidenceFull(ctx context.Context, id pgtype.UUID) ([]byte, bool, error) {
	const q = "SELECT raw_result, complete FROM evidence WHERE id = $1"
	var raw []byte
	var complete bool
	if err := r.db.QueryRow(ctx, q, id).Scan(&raw, &complete); err != nil {
		return nil, false, fmt.Errorf("store: evidence get full: %w", wrapNoRows(err))
	}
	return raw, complete, nil
}

// evidenceExcerptSQL — item-bound excerpt (UI-11, K-11): normalizácia
// `[[:space:]]+` → jedna medzera a trim na 2000 znakov sa robí V SQL, takže do
// aplikácie nikdy netečie plný 256 KB payload (DS-08). NIKDY `E'\s+'` —
// v Pg E-stringu požiera písmená ("a\t\nsb" musí dať "a sb", nie "a b";
// regresná AK #11). Väzba investigation_id je súčasť WHERE (SQL-side check).
const evidenceExcerptSQL = `SELECT id, investigation_id, tool, ts,
	left(regexp_replace(COALESCE(raw_result->>'text', raw_result::text), '[[:space:]]+', ' ', 'g'), 2000)
	FROM evidence WHERE id = $1 AND investigation_id = $2`

// EvidenceExcerptBound — dôkaz podľa id VÝHRADNE v rámci investigácie
// (UI-11). Prvý dotaz nesie väzbu v WHERE; keď nič nevráti, druhý
// dotaz rozlíši CUDZÍ dôkaz (riadok existuje, patrí inej investigácii → 404)
// od NEZNÁMEHO (riadok neexistuje — retention → 200 „dôkaz nedostupný").
// Bez druhého dotazu by UI nemohlo vydať čestne odlišnú odpoveď a 404 by
// klamal pri dôkaze, ktorý len medzitým zmizol.
func (r *PgxEvidenceRepository) EvidenceExcerptBound(ctx context.Context,
	investigationID, evidenceID pgtype.UUID,
) (EvidenceExcerpt, EvidenceExcerptBinding, error) {
	var ex EvidenceExcerpt
	err := r.db.QueryRow(ctx, evidenceExcerptSQL, evidenceID, investigationID).
		Scan(&ex.ID, &ex.InvestigationID, &ex.Tool, &ex.Ts, &ex.Text)
	if err == nil {
		return ex, EvidenceExcerptBound, nil
	}
	if wrapNoRows(err) != ErrNotFound {
		return EvidenceExcerpt{}, EvidenceExcerptBound, fmt.Errorf("store: evidence excerpt: %w", err)
	}
	var exists bool
	if xerr := r.db.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM evidence WHERE id = $1)", evidenceID).Scan(&exists); xerr != nil {
		return EvidenceExcerpt{}, EvidenceExcerptBound, fmt.Errorf("store: evidence excerpt existence: %w", xerr)
	}
	if exists {
		return EvidenceExcerpt{}, EvidenceExcerptForeign, nil
	}
	return EvidenceExcerpt{}, EvidenceExcerptMissing, nil
}

func (r *PgxEvidenceRepository) ListDownsizeCandidates(ctx context.Context,
	investigationID pgtype.UUID, keepIDs []pgtype.UUID, minBytes int,
) ([]EvidenceDownsizeCandidate, error) {
	if minBytes < 0 {
		minBytes = 0
	}
	// NOT (id = ANY(keepIDs)) = De Morgan tvar (QF1001: žiadne zložené negácie).
	const q = `SELECT id, raw_result, octet_length(raw_result::text)
		FROM evidence
		WHERE investigation_id = $1 AND complete AND NOT (id = ANY($2))
		  AND octet_length(raw_result::text) > $3
		ORDER BY ts, id`
	rows, err := r.db.Query(ctx, q, investigationID, uuidArrayParam(keepIDs), minBytes)
	if err != nil {
		return nil, fmt.Errorf("store: evidence downsize candidates: %w", err)
	}
	defer rows.Close()

	var out []EvidenceDownsizeCandidate
	for rows.Next() {
		var c EvidenceDownsizeCandidate
		if serr := rows.Scan(&c.ID, &c.RawResult, &c.RawBytes); serr != nil {
			return nil, fmt.Errorf("store: evidence downsize candidates scan: %w", serr)
		}
		out = append(out, c)
	}
	if serr := rows.Err(); serr != nil {
		return nil, fmt.Errorf("store: evidence downsize candidates iter: %w", serr)
	}
	return out, nil
}

// DownsizeEvidenceBatch — per-row bounded zápis + presné účtovníctvo bajtov
// (review finding S5). Jeden UPDATE pre celú dávku (unnest párových polí).
// CTE targets číta PÔVODNÉ octet_length zo snapshotu pred UPDATE, affected
// vracia nové — obe strany sú jsonb::text, takže jednotky sedia (jsonb
// normalizácia medzier je na oboch stranách rovnaká). Riadky, ktoré medzitým
// prestali byť complete (súbežný beh), sa nezapočítajú ani neprepíšu.
func (r *PgxEvidenceRepository) DownsizeEvidenceBatch(ctx context.Context,
	investigationID pgtype.UUID, rows []EvidenceDownsizeRow,
) (int64, int64, error) {
	if len(rows) == 0 {
		return 0, 0, nil
	}
	ids := make([]pgtype.UUID, len(rows))
	bounded := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
		bounded[i] = string(rows[i].BoundedRaw)
	}
	const q = `WITH targets AS (
			SELECT id, octet_length(raw_result::text) AS old_bytes
			FROM evidence
			WHERE investigation_id = $1 AND id = ANY($2)
		), affected AS (
			UPDATE evidence e
			SET raw_result = v.bounded::jsonb, complete = false
			FROM unnest($2::uuid[], $3::text[]) AS v(id, bounded)
			WHERE e.id = v.id AND e.investigation_id = $1 AND e.complete
			RETURNING e.id, octet_length(e.raw_result::text) AS new_bytes
		)
		SELECT count(*), COALESCE(sum(t.old_bytes - a.new_bytes), 0)
		FROM affected a JOIN targets t ON t.id = a.id`
	var count, removed int64
	if err := r.db.QueryRow(ctx, q, investigationID, ids, bounded).Scan(&count, &removed); err != nil {
		return 0, 0, fmt.Errorf("store: evidence downsize batch: %w", err)
	}
	return count, removed, nil
}

// HypothesisRepository — E-06 hypothesis (H1..Hn).
type HypothesisRepository interface {
	Create(ctx context.Context, h Hypothesis) error
	Get(ctx context.Context, id pgtype.UUID) (Hypothesis, error)
	// Update — mutabilné polia (text, status, evidence_ids, eliminated_by,
	// reason); ord je pozícia v H1..Hn, nemení sa (jedinečný index
	// (investigation_id, ord)).
	Update(ctx context.Context, h Hypothesis) error
	Delete(ctx context.Context, id pgtype.UUID) error
	ListByInvestigation(ctx context.Context, investigationID pgtype.UUID) ([]Hypothesis, error)
	// UpsertAll — idempotentný hromadný zápis H1..Hn: INSERT …
	// ON CONFLICT (investigation_id, ord) DO UPDATE + reconcile DELETE
	// (ord > len(hyps)), takže tabuľka presne zrkadlí posledný zoznam.
	// Transakciu si nezačína — db môže byť pool aj pgx.Tx (DS-05),
	// atomickosť drží volajúci obalením do tx.
	UpsertAll(ctx context.Context, investigationID pgtype.UUID, hyps []Hypothesis) error
}

// PgxHypothesisRepository — HypothesisRepository na pgx.
type PgxHypothesisRepository struct{ db DB }

// NewPgxHypothesisRepository — DB = pool alebo tx.
func NewPgxHypothesisRepository(db DB) *PgxHypothesisRepository {
	return &PgxHypothesisRepository{db: db}
}

func scanHypothesis(s rowScanner) (Hypothesis, error) {
	var h Hypothesis
	err := s.Scan(&h.ID, &h.InvestigationID, &h.Ord, &h.Text, &h.Status, &h.EvidenceIDs, &h.EliminatedBy, &h.QuotedEvidence, &h.Reason)
	return h, wrapNoRows(err)
}

func (r *PgxHypothesisRepository) Create(ctx context.Context, h Hypothesis) error {
	const q = `INSERT INTO hypothesis (id, investigation_id, ord, "text", status, evidence_ids, eliminated_by, quoted_evidence, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`
	_, err := r.db.Exec(ctx, q, h.ID, h.InvestigationID, h.Ord, h.Text, h.Status,
		uuidArrayParam(h.EvidenceIDs), uuidArrayParam(h.EliminatedBy), jsonbArrayParam(h.QuotedEvidence), h.Reason)
	if err != nil {
		return fmt.Errorf("store: hypothesis insert: %w", err)
	}
	return nil
}

func (r *PgxHypothesisRepository) Get(ctx context.Context, id pgtype.UUID) (Hypothesis, error) {
	q := selectPrefix + hypothesisCols + " FROM hypothesis WHERE id = $1"
	return scanHypothesis(r.db.QueryRow(ctx, q, id))
}

func (r *PgxHypothesisRepository) Update(ctx context.Context, h Hypothesis) error {
	const q = `UPDATE hypothesis
		SET "text" = $2, status = $3, evidence_ids = $4, eliminated_by = $5, quoted_evidence = $6, reason = $7
		WHERE id = $1`
	tag, err := r.db.Exec(ctx, q, h.ID, h.Text, h.Status, uuidArrayParam(h.EvidenceIDs),
		uuidArrayParam(h.EliminatedBy), jsonbArrayParam(h.QuotedEvidence), h.Reason)
	if err != nil {
		return fmt.Errorf("store: hypothesis update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxHypothesisRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM hypothesis WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: hypothesis delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxHypothesisRepository) ListByInvestigation(ctx context.Context, investigationID pgtype.UUID) ([]Hypothesis, error) {
	q := selectPrefix + hypothesisCols + " FROM hypothesis WHERE investigation_id = $1 " + hypothesisOrderByOrd
	rows, err := r.db.Query(ctx, q, investigationID)
	if err != nil {
		return nil, fmt.Errorf("store: hypothesis list: %w", err)
	}
	defer rows.Close()

	var out []Hypothesis
	for rows.Next() {
		h, err := scanHypothesis(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: hypothesis list iter: %w", err)
	}
	return out, nil
}

// UpsertAll — idempotentný zápis H1..Hn (AK-2/AK-4): INSERT …
// ON CONFLICT (investigation_id, ord) DO UPDATE (text, status, evidence_ids,
// eliminated_by, reason) + reconcile DELETE riadkov nad rámec slice. Poradie v
// slice je zdroj
// pravdy — ord sa odvodzuje ako index+1 a pole Ord vstupu sa ignoruje;
// investigationID parameter je autoritatívny (h.InvestigationID sa ignoruje).
// Nové riadky potrebujú vyplnené ID (PK nemá default), id existujúcich riadkov
// sa nemení; skrátený zoznam zmaže zvyšné riadky (ord > len(hyps)), prázdny
// slice teda vyčistí všetky hypotézy investigácie. Transakciu nezačína.
func (r *PgxHypothesisRepository) UpsertAll(ctx context.Context, investigationID pgtype.UUID, hyps []Hypothesis) error {
	const q = `INSERT INTO hypothesis (id, investigation_id, ord, "text", status, evidence_ids, eliminated_by, quoted_evidence, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (investigation_id, ord) DO UPDATE SET
			"text"            = EXCLUDED."text",
			status            = EXCLUDED.status,
			evidence_ids      = EXCLUDED.evidence_ids,
			eliminated_by     = EXCLUDED.eliminated_by,
			quoted_evidence   = EXCLUDED.quoted_evidence,
			reason            = EXCLUDED.reason`
	for i := range hyps {
		ord := int32(i + 1)
		if _, err := r.db.Exec(ctx, q, hyps[i].ID, investigationID, ord, hyps[i].Text,
			hyps[i].Status, uuidArrayParam(hyps[i].EvidenceIDs),
			uuidArrayParam(hyps[i].EliminatedBy),
			jsonbArrayParam(hyps[i].QuotedEvidence), hyps[i].Reason); err != nil {
			return fmt.Errorf("store: hypothesis upsert ord %d: %w", ord, err)
		}
	}
	const del = "DELETE FROM hypothesis WHERE investigation_id = $1 AND ord > $2"
	// gosec G115 (CWE-190): kontrola rozsahu pred konverziou int → int32
	// (lokálna premenná — gosec range analysis páruje hodnotu guardu s castom).
	n := len(hyps)
	if n > math.MaxInt32 {
		return fmt.Errorf("store: hypothesis reconcile delete: hypothesis count %d exceeds ord int32 range", n)
	}
	if _, err := r.db.Exec(ctx, del, investigationID, int32(n)); err != nil {
		return fmt.Errorf("store: hypothesis reconcile delete: %w", err)
	}
	return nil
}

// ReportRepository — E-07 report (1:1 k investigácii).
type ReportRepository interface {
	Create(ctx context.Context, rep Report) error
	Get(ctx context.Context, id pgtype.UUID) (Report, error)
	GetByInvestigation(ctx context.Context, investigationID pgtype.UUID) (Report, error)
	// Update — materializácia excerptov do report.json pri uzavretí
	// (§2 E-07: report je self-contained po expirácii evidence).
	Update(ctx context.Context, rep Report) error
	Delete(ctx context.Context, id pgtype.UUID) error
	List(ctx context.Context, limit int32) ([]Report, error)
}

// PgxReportRepository — ReportRepository na pgx.
type PgxReportRepository struct{ db DB }

// NewPgxReportRepository — DB = pool alebo tx.
func NewPgxReportRepository(db DB) *PgxReportRepository { return &PgxReportRepository{db: db} }

func scanReport(s rowScanner) (Report, error) {
	var rep Report
	err := s.Scan(&rep.ID, &rep.InvestigationID, &rep.RootCauseStatus, &rep.Confidence,
		&rep.Markdown, &rep.JSON, &rep.VerifierVerdict, &rep.QuorumDegraded,
		&rep.DataLimited, &rep.DataLimitedSources, &rep.CreatedAt)
	return rep, wrapNoRows(err)
}

func (r *PgxReportRepository) Create(ctx context.Context, rep Report) error {
	const q = `INSERT INTO report
			(id, investigation_id, root_cause_status, confidence, markdown, "json",
			 verifier_verdict, quorum_degraded, data_limited, data_limited_sources,
			 created_at)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9, $10::jsonb, $11)`
	_, err := r.db.Exec(ctx, q, rep.ID, rep.InvestigationID, rep.RootCauseStatus, rep.Confidence,
		rep.Markdown, jsonbParam(rep.JSON), rep.VerifierVerdict, rep.QuorumDegraded,
		rep.DataLimited, jsonbArrayParam(rep.DataLimitedSources), rep.CreatedAt)
	if err != nil {
		return fmt.Errorf("store: report insert: %w", err)
	}
	return nil
}

func (r *PgxReportRepository) Get(ctx context.Context, id pgtype.UUID) (Report, error) {
	q := selectPrefix + reportCols + " FROM report WHERE id = $1"
	return scanReport(r.db.QueryRow(ctx, q, id))
}

func (r *PgxReportRepository) GetByInvestigation(ctx context.Context, investigationID pgtype.UUID) (Report, error) {
	q := selectPrefix + reportCols + " FROM report WHERE investigation_id = $1"
	return scanReport(r.db.QueryRow(ctx, q, investigationID))
}

func (r *PgxReportRepository) Update(ctx context.Context, rep Report) error {
	const q = `UPDATE report
		SET root_cause_status = $2, confidence = $3, markdown = $4, "json" = $5::jsonb,
		    verifier_verdict = $6, quorum_degraded = $7, data_limited = $8,
		    data_limited_sources = $9::jsonb
		WHERE id = $1`
	tag, err := r.db.Exec(ctx, q, rep.ID, rep.RootCauseStatus, rep.Confidence, rep.Markdown,
		jsonbParam(rep.JSON), rep.VerifierVerdict, rep.QuorumDegraded,
		rep.DataLimited, jsonbArrayParam(rep.DataLimitedSources))
	if err != nil {
		return fmt.Errorf("store: report update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxReportRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM report WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: report delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxReportRepository) List(ctx context.Context, limit int32) ([]Report, error) {
	q := selectPrefix + reportCols + " FROM report " + reportOrderByCreated + " LIMIT $1"
	rows, err := r.db.Query(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("store: report list: %w", err)
	}
	defer rows.Close()

	var out []Report
	for rows.Next() {
		rep, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rep)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: report list iter: %w", err)
	}
	return out, nil
}

// FeedbackRepository — E-08 investigation_feedback.
type FeedbackRepository interface {
	Create(ctx context.Context, fb InvestigationFeedback) error
	Get(ctx context.Context, id pgtype.UUID) (InvestigationFeedback, error)
	Update(ctx context.Context, fb InvestigationFeedback) error
	Delete(ctx context.Context, id pgtype.UUID) error
	ListByInvestigation(ctx context.Context, investigationID pgtype.UUID) ([]InvestigationFeedback, error)
}

// PgxFeedbackRepository — FeedbackRepository na pgx.
type PgxFeedbackRepository struct{ db DB }

// NewPgxFeedbackRepository — DB = pool alebo tx.
func NewPgxFeedbackRepository(db DB) *PgxFeedbackRepository { return &PgxFeedbackRepository{db: db} }

func scanFeedback(s rowScanner) (InvestigationFeedback, error) {
	var fb InvestigationFeedback
	err := s.Scan(&fb.ID, &fb.InvestigationID, &fb.Rating, &fb.CorrectedRootCause, &fb.Note,
		&fb.Evidence, &fb.CreatedBy, &fb.CreatedAt)
	return fb, wrapNoRows(err)
}

func (r *PgxFeedbackRepository) Create(ctx context.Context, fb InvestigationFeedback) error {
	const q = `INSERT INTO investigation_feedback
			(id, investigation_id, rating, corrected_root_cause, note, evidence, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8)`
	_, err := r.db.Exec(ctx, q, fb.ID, fb.InvestigationID, fb.Rating, fb.CorrectedRootCause,
		fb.Note, jsonbParam(fb.Evidence), fb.CreatedBy, fb.CreatedAt)
	if err != nil {
		return fmt.Errorf("store: investigation_feedback insert: %w", err)
	}
	return nil
}

func (r *PgxFeedbackRepository) Get(ctx context.Context, id pgtype.UUID) (InvestigationFeedback, error) {
	q := selectPrefix + feedbackCols + " FROM investigation_feedback WHERE id = $1"
	return scanFeedback(r.db.QueryRow(ctx, q, id))
}

func (r *PgxFeedbackRepository) Update(ctx context.Context, fb InvestigationFeedback) error {
	const q = `UPDATE investigation_feedback
		SET rating = $2, corrected_root_cause = $3, note = $4, evidence = $5::jsonb
		WHERE id = $1`
	tag, err := r.db.Exec(ctx, q, fb.ID, fb.Rating, fb.CorrectedRootCause, fb.Note, jsonbParam(fb.Evidence))
	if err != nil {
		return fmt.Errorf("store: investigation_feedback update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxFeedbackRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM investigation_feedback WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: investigation_feedback delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxFeedbackRepository) ListByInvestigation(ctx context.Context, investigationID pgtype.UUID) ([]InvestigationFeedback, error) {
	q := selectPrefix + feedbackCols + " FROM investigation_feedback WHERE investigation_id = $1 " + feedbackOrderByCreate
	rows, err := r.db.Query(ctx, q, investigationID)
	if err != nil {
		return nil, fmt.Errorf("store: investigation_feedback list: %w", err)
	}
	defer rows.Close()

	var out []InvestigationFeedback
	for rows.Next() {
		fb, err := scanFeedback(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, fb)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: investigation_feedback list iter: %w", err)
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
