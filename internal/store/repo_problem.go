package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	problemInstanceCols = "id, fingerprint, first_seen, last_seen, recurrence_count, severity_median, state, anchors, priority_score, last_change"
	problemClusterCols  = "id, category, shared_anchors, created_at, updated_at"
	clusterMemberCols   = "cluster_id, problem_instance_id, merged_at, merged_by"
)

// problemStates — povolené hodnoty state (overujú sa v UpdateState; v schéme
// je rovnaký zoznam ako CHECK v migrácii 000002). Zrkadlo doménových konštánt
// domain.ProblemState: store nesmie importovať core (§4.5), preto je
// duplicovaný — meniť sa musí spolu s ním (testy hraníc v repo_lifecycle_test).
var problemStates = []string{"active", "stale", "muted", "resolved"}

func validProblemState(state string) bool {
	for _, s := range problemStates {
		if s == state {
			return true
		}
	}
	return false
}

// lifecycleStaleAfter — active → stale okno (§2.4b, §4.1).
// Je zrkadlom triage.StaleAfter (72 h) — store nesmie importovať core, preto
// je hodnota tu duplicovaná; obe strany drží na rovnakej hodnote
// TestLifecycleConstants (core). Hraničná inkluzivita (<=) je zdieľaná s
// triage.NextStateWithin, aby sa čistá logika a DB výber na hranici
// nerozchádzali. Resolve okno (stale → resolved) už NIE je viazané tu — je
// parameter ListLifecycleSweepCandidates, aby ho wiring vedel nastaviť z
// GNOT_TRIAGE_RESOLVE_AFTER (CR-135-1); default zostáva 7 dní
// (config.DefaultTriageResolveAfter, zrkadlo triage.ResolveAfter).
const lifecycleStaleAfter = 72 * time.Hour

// ProblemRepository — E-02 problem_instance.
type ProblemRepository interface {
	Create(ctx context.Context, p ProblemInstance) error
	Get(ctx context.Context, id pgtype.UUID) (ProblemInstance, error)
	// GetByFingerprint — dedup cesta (fingerprint = identita problému).
	GetByFingerprint(ctx context.Context, fingerprint string) (ProblemInstance, error)
	// Update — mutabilné polia (last_seen, recurrence_count, severity_median,
	// state, anchors, priority_score, last_change); fingerprint je identita,
	// nemení sa. Nulový LastChange = "kotva sa neposúvala" (COALESCE ponechá
	// hodnotu v DB), nie zápis roku 1.
	Update(ctx context.Context, p ProblemInstance) error
	Delete(ctx context.Context, id pgtype.UUID) error
	// ListByState — fronty/digest podľa stavu stroja (§3).
	ListByState(ctx context.Context, state string, limit int32) ([]ProblemInstance, error)
	// ListByStates — viacstavový výber (requirement S6, digest agregát): kopy, ktoré
	// sú OTVORENÉ/NEVYRIEŠENÉ, sú v stavoch active|stale|muted. `resolved` je
	// z digestu VYLÚČENÝ (E3), preto sa do zoznamu stavov nesmie
	// dostať — volajúci (cmd digest adaptér) ho tam neposiela. READ-ONLY,
	// žiadny nový DDL (S6 nesmie meniť migrácie).
	ListByStates(ctx context.Context, states []string, limit int32) ([]ProblemInstance, error)
	// UpdateState — prepíše IBA state (sweep, mute/ack, reopen). Validácia
	// domény prebieha pred SQL; neplatný reťazec = chyba volajúceho, nie
	// ErrNotFound. Stĺpec last_change nemeň — zmena stavu nie je "zmena
	// severity/anchorov" (kotva F-206 patrí na cestu, ktorá mení obsah).
	UpdateState(ctx context.Context, id pgtype.UUID, state string) error
	// UpdateStateGuarded — chránená (CAS) varianta UpdateState pre lifecycle
	// sweep (TOCTOU): UPDATE... WHERE id = $1 AND state = expected.
	// RowsAffected == 0 → (false, nil): neznáme ID aj state-mismatch znamenajú
	// "prechod sa nekonal" (volajúci sweep oboje skipuje bez auditu). Validácia
	// domény (validProblemState) pre expected aj state prebieha pred SQL;
	// last_change sa NEPOSÚVA (rovnako ako UpdateState). Existujúca UpdateState
	// ostáva netýkaná (mute/ack, reopen, fault-injection).
	UpdateStateGuarded(ctx context.Context, id pgtype.UUID, expected, state string) (bool, error)
	// ListLifecycleSweepCandidates — kandidáti na časom riadený prechod
	// (requirement, §2.4b): active s last_seen starším ako 72 h (→ stale)
	// alebo stale s last_seen starším ako resolveAfter (→ resolved). Resolve
	// okno je PARAMETER (CR-135-1): wiring podá
	// config.DefaultTriageResolveAfter (default 7 dní) z GNOT_TRIAGE_RESOLVE_AFTER,
	// aby DB filter zodpovedal triage.NextStateWithin rozhodnutiu (inak by store
	// pre cfg < 7 dní kandidátov nevrátil a okno by bolo neúčinné). Volajúci
	// kompozuje triage.NextStateWithin + UpdateState; pozri
	// PgxProblemRepository.ListLifecycleSweepCandidates. Percentilová populácia
	// (requirement) toto nepoužíva — resolved je z percentilov vylúčený už svojím
	// stavom, nie filtrom tu.
	ListLifecycleSweepCandidates(ctx context.Context, now time.Time, resolveAfter time.Duration) ([]ProblemInstance, error)
	// ListPercentileBase — percentilová populácia L4 priorizácie (requirement
	// F-206, §2.2 E3): state ∈ {active, stale, muted} AND
	// last_seen ≥ since. Volajúci drží výšku okna (triage.PercentileWindow
	// = 7 dní), store okno nepozná — je to doménové rozhodnutie
	// §4.5). Dopyt je LEN výber kandidátov: percentile, skóre a P-bandy
	// počíta volajúci (triage.Score + triage.AssignBands). Hranica je
	// INKLUZÍVNA, pozri PgxProblemRepository.ListPercentileBase.
	ListPercentileBase(ctx context.Context, since time.Time) ([]ProblemInstance, error)
	// UpdatePriorityScore — prepíše IBA priority_score (L4 skóre normalizované
	// na 0–1, F-206). Perzistencia skóre je samostatný zápis, nie súčasť
	// výpočtu: L4 kompozíciu (ListPercentileBase → Score → AssignBands →
	// UpdatePriorityScore) drží volajúci. Kotvu last_change zápis neposúva
	// (skóre nie je zmena severity/anchorov, F-206).
	UpdatePriorityScore(ctx context.Context, id pgtype.UUID, score float64) error
	// CountQueue — hĺbka fronty na vyšetrovanie pre L5 dohľad a gauge
	// gnothective_queue_depth (requirement, F-209). Tá istá definícia
	// fronty ako ListQueueOldest — pozri PgxProblemRepository.CountQueue.
	CountQueue(ctx context.Context) (int64, error)
	// CountQueueSplit — hĺbka fronty rozdelená na clusterovateľné vs ghost
	// inštancie (CR-135-2, dashboard split). Clusterable = ≥1 typed
	// host/ip/k8s/proc kotva; Ghost = bez typovanej kotvy. Súčet = CountQueue, ten
	// istý stavový filter (active|stale). Pozri PgxProblemRepository.CountQueueSplit.
	CountQueueSplit(ctx context.Context) (QueueSplit, error)
	// ListQueueOldest — najstaršie nespracované položky fronty (F-209
	// „top-3 najstaršie" v kapacitnom alerte), first_seen ASC.
	ListQueueOldest(ctx context.Context, limit int32) ([]ProblemInstance, error)
	// CountCreatedBetween — príchody do fronty za polootvorené okno
	// (from, to] — vstup EWMA arrival rate (requirement, F-209).
	CountCreatedBetween(ctx context.Context, from, to time.Time) (int64, error)
}

// PgxProblemRepository — ProblemRepository na pgx.
type PgxProblemRepository struct {
	db DB
	// dayZone — IANA zóna hranice kalendárneho dňa pre okno "dnes" (issue
	// #386, D2). Do SQL ide ako bind parameter, takže nie je zapečená v dotaze;
	// prázdna hodnota padá na DefaultDayZone (UTC).
	dayZone string
}

// NewPgxProblemRepository — DB = pool alebo tx; voliteľná IANA zóna dňa
// (D2). Bez argumentu DefaultDayZone (UTC); testy si zónu pinujú
// explicitne, aby držali paritu s pôvodným správaním.
func NewPgxProblemRepository(db DB, dayZone ...string) *PgxProblemRepository {
	zone := DefaultDayZone
	if len(dayZone) > 0 {
		zone = dayZone[0]
	}
	return &PgxProblemRepository{db: db, dayZone: normalizeDayZone(zone)}
}

// newPgxProblemRepository — interný konstruktor s explicitnou zónou dňa
// (D2); Repos ju nastaví z konfigurácie (GNOT_TIMEZONE).
func newPgxProblemRepository(db DB, dayZone string) *PgxProblemRepository {
	return &PgxProblemRepository{db: db, dayZone: normalizeDayZone(dayZone)}
}

func scanProblemInstance(s rowScanner) (ProblemInstance, error) {
	var p ProblemInstance
	var score pgtype.Float8
	err := s.Scan(&p.ID, &p.Fingerprint, &p.FirstSeen, &p.LastSeen, &p.RecurrenceCount,
		&p.SeverityMedian, &p.State, &p.Anchors, &score, &p.LastChange)
	if score.Valid {
		v := score.Float64
		p.PriorityScore = &v
	}
	return p, wrapNoRows(err)
}

func (r *PgxProblemRepository) Create(ctx context.Context, p ProblemInstance) error {
	// COALESCE($10, $3): last_change bez záznamu o zmene = first_seen, tedy
	// tou istou konzervatívnou sémantikou ako backfill migrácie 000019
	// (v DDL sa na first_seen odkázať nedá — Postgres zakazuje column-ref
	// v DEFAULT, overené na postgres:17.10-alpine).
	const q = `INSERT INTO problem_instance
			(id, fingerprint, first_seen, last_seen, recurrence_count, severity_median, state, anchors,
			 priority_score, last_change)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9::float8, COALESCE($10::timestamptz, $3))`
	_, err := r.db.Exec(ctx, q, p.ID, p.Fingerprint, p.FirstSeen, p.LastSeen, p.RecurrenceCount,
		p.SeverityMedian, p.State, jsonbParam(p.Anchors), OptF8(p.PriorityScore), TstzOr(p.LastChange))
	if err != nil {
		return fmt.Errorf("store: problem_instance insert: %w", err)
	}
	return nil
}

func (r *PgxProblemRepository) Get(ctx context.Context, id pgtype.UUID) (ProblemInstance, error) {
	q := selectPrefix + problemInstanceCols + " FROM problem_instance WHERE id = $1"
	return scanProblemInstance(r.db.QueryRow(ctx, q, id))
}

func (r *PgxProblemRepository) GetByFingerprint(ctx context.Context, fingerprint string) (ProblemInstance, error) {
	q := selectPrefix + problemInstanceCols + " FROM problem_instance WHERE fingerprint = $1"
	return scanProblemInstance(r.db.QueryRow(ctx, q, fingerprint))
}

func (r *PgxProblemRepository) Update(ctx context.Context, p ProblemInstance) error {
	// priority_score sa prepíše hodnotou modelu (NULL = NULL, rovnaká
	// sémantika ako severity_median). last_change ide cez COALESCE: volajúci
	// bez záznamu o zmene (nulová pečiatka) nesmie kotvu zmazať ani zmladiť
	// na rok 1 — F-206 penalita by sa od toho odvíjala.
	const q = `UPDATE problem_instance
		SET last_seen = $2, recurrence_count = $3, severity_median = $4, state = $5, anchors = $6::jsonb,
		    priority_score = $7::float8, last_change = COALESCE($8::timestamptz, last_change)
		WHERE id = $1`
	tag, err := r.db.Exec(ctx, q, p.ID, p.LastSeen, p.RecurrenceCount, p.SeverityMedian, p.State,
		jsonbParam(p.Anchors), OptF8(p.PriorityScore), TstzOr(p.LastChange))
	if err != nil {
		return fmt.Errorf("store: problem_instance update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxProblemRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	// ON DELETE CASCADE z E-03b uvoľní členstvo kôp (§2 E-03b).
	const q = "DELETE FROM problem_instance WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: problem_instance delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxProblemRepository) ListByState(ctx context.Context, state string, limit int32) ([]ProblemInstance, error) {
	q := selectPrefix + problemInstanceCols + " FROM problem_instance WHERE state = $1 ORDER BY last_seen DESC LIMIT $2"
	rows, err := r.db.Query(ctx, q, state, limit)
	if err != nil {
		return nil, fmt.Errorf("store: problem_instance list: %w", err)
	}
	defer rows.Close()

	var out []ProblemInstance
	for rows.Next() {
		p, err := scanProblemInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: problem_instance list iter: %w", err)
	}
	return out, nil
}

// ListByStates — viacstavový výber (requirement S6). Jeden dopyt namiesto N dopytov
// ListByState: denný digest potrebuje active|stale|muted naraz a N sekvenčných
// dopytov by otvorilo okno, v ktorom sa kopa medzi dopytmi presunie medzi
// stavmi (tá istá kopa by sa v digeste objavila dvakrát alebo nikdy).
//
// Stavy sa validujú tu (fail-loud pred SQL — rovnaká sémantika ako
// UpdateState): neznámy stav je chyba volajúceho, nie prázdny výsledok.
// Prázdny zoznam stavov = prázdny výsledok (legitímny volajúci bez filtru;
// žiadny `state = ANY('{}')` nezmysel).
func (r *PgxProblemRepository) ListByStates(ctx context.Context, states []string, limit int32) ([]ProblemInstance, error) {
	if len(states) == 0 {
		return nil, nil
	}
	for _, s := range states {
		if !validProblemState(s) {
			return nil, fmt.Errorf("store: problem_instance list by states: invalid state %q", s)
		}
	}
	q := selectPrefix + problemInstanceCols +
		" FROM problem_instance WHERE state = ANY($1) ORDER BY last_seen DESC, id LIMIT $2"
	rows, err := r.db.Query(ctx, q, states, limit)
	if err != nil {
		return nil, fmt.Errorf("store: problem_instance list by states: %w", err)
	}
	defer rows.Close()

	var out []ProblemInstance
	for rows.Next() {
		p, err := scanProblemInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: problem_instance list by states iter: %w", err)
	}
	return out, nil
}

// UpdateState — mutácia iba state (sweep active→stale→resolved, mute/ack,
// reopen). Doména sa overuje tu, nie cez CHECK chybu: volajúci dostane
// zrozumiteľnú chybu pred SQL a DB sa nezruší (tx zostáva použiteľná).
//
// last_change sa NEPOSÚVA: prechod stavom nie je "zmena severity/anchorov"
// (F-206); kotvu menuje len cesta, ktorá mení obsah problému.
func (r *PgxProblemRepository) UpdateState(ctx context.Context, id pgtype.UUID, state string) error {
	if !validProblemState(state) {
		return fmt.Errorf("store: problem_instance update state: invalid state %q (want active|stale|muted|resolved)", state)
	}
	const q = "UPDATE problem_instance SET state = $2 WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id, state)
	if err != nil {
		return fmt.Errorf("store: problem_instance update state: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateStateGuarded — chránený (CAS) zápis iba state pre lifecycle sweep
// (TOCTOU). Medzi výberom kandidátov (ListLifecycleSweepCandidates)
// a zápisom môže funnel OnRecurrence inštanciu reaktivovať (resolved/stale →
// active); nechránený UpdateState by ju prepísal naspäť a sweep by zapísal
// audit pre prechod, ktorý sa nekonal. WHERE state = expected preto podmieňuje
// zápis tým istým stavom, nad akým sa rozhodovalo (triage.NextStateWithin).
//
// RowsAffected == 0 vracia (false, nil) — NIE ErrNotFound: neznáme ID aj
// state-mismatch majú pre volajúceho ten istý význam ("prechod sa nekonal").
// Doména sa overuje pred SQL (rovnaká sémantika ako UpdateState), last_change
// sa NEPOSÚVA (prechod stavom nie je zmena severity/anchorov, F-206).
func (r *PgxProblemRepository) UpdateStateGuarded(ctx context.Context, id pgtype.UUID, expected, state string) (bool, error) {
	if !validProblemState(expected) {
		return false, fmt.Errorf("store: problem_instance update state guarded: invalid expected state %q (want active|stale|muted|resolved)", expected)
	}
	if !validProblemState(state) {
		return false, fmt.Errorf("store: problem_instance update state guarded: invalid state %q (want active|stale|muted|resolved)", state)
	}
	const q = "UPDATE problem_instance SET state = $3 WHERE id = $1 AND state = $2"
	tag, err := r.db.Exec(ctx, q, id, expected, state)
	if err != nil {
		return false, fmt.Errorf("store: problem_instance update state guarded: %w", err)
	}
	// 0 riadkov = ID neexistuje alebo stav sa medzitým zmenil (recidíva) —
	// oboje je "prechod sa nekonal", nie chyba (preto žiadny ErrNotFound).
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	return true, nil
}

// ListLifecycleSweepCandidates — inštancie, ktorým vypršalo časové okno
// (requirement, §2.4b): active + last_seen <= now−72 h (→ stale) alebo
// stale + last_seen <= now−resolveAfter (→ resolved). Hranice sú INKLUZÍVNE
// (<=) — tá istá konektivita ako triage.NextStateWithin, aby sa čistá logika
// a DB výber na hranici nerozchádzali.
//
// Toto JE len výber kandidátov. Zmena stavu nie je súčasť dopytu: kompozíciu
// candidates → triage.NextStateWithin → UpdateState (+ audit_log.mutation) a
// jej tikanie pridáva wiring (5-min pattern, requirement S4; CR-135-1).
// resolveAfter prichádza z configu (GNOT_TRIAGE_RESOLVE_AFTER) — wiring ho
// podáva rovnaký pre DB filter aj pre triage.NextStateWithin, takže sa hranice
// nerozchádzajú. Index problem_instance_state_last_seen_idx (state, last_seen)
// z 000002 pokryje obe vetvy OR.
func (r *PgxProblemRepository) ListLifecycleSweepCandidates(ctx context.Context, now time.Time, resolveAfter time.Duration) ([]ProblemInstance, error) {
	const q = selectPrefix + problemInstanceCols + `
		FROM problem_instance
		WHERE (state = 'active' AND last_seen <= $1)
		   OR (state = 'stale' AND last_seen <= $2)
		ORDER BY last_seen, id`
	rows, err := r.db.Query(ctx, q, now.Add(-lifecycleStaleAfter), now.Add(-resolveAfter))
	if err != nil {
		return nil, fmt.Errorf("store: problem_instance lifecycle sweep: %w", err)
	}
	defer rows.Close()

	var out []ProblemInstance
	for rows.Next() {
		p, err := scanProblemInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: problem_instance lifecycle sweep iter: %w", err)
	}
	return out, nil
}

// ListPercentileBase — percentilová populácia L4 (requirement, F-206
// §2.2 E3): state ∈ {active, stale, muted} AND last_seen ≥ since.
//
// resolved je vylúčený svojím STAVOM (nie časom) — AK requirement
// "percentily čisté": uzavretá minulosť nezvyšuje prah pre top-10 % /
// top-25 % ostatných (§2.4b). Muted OSTÁVA v populácii: utíšenie je
// operátorské rozhodnutie (F-211), nie dôvod vyhodiť problém z porovnania.
//
// Hranica je INKLUZÍVNA (>=) — tá istá konektivita ako triage.AssignBands
// (last_seen ≥ now−7 d), aby sa čistá logika a DB výber na hranici
// nerozchádzali. Výška okna nedrží tu: volajúci posiela `since`
// (triage.PercentileWindow), store je dumb.
//
// LEN výber: PercentileRank, bandy a skóre počíta triage nad BandInput;
// poradie (last_seen, id) je deterministické pre reprodukovateľné testy,
// poradie podľa skóre si robí triage. Index
// problem_instance_state_last_seen_idx (state, last_seen) z 000002 pokryje
// filter stavov aj last_seen.
func (r *PgxProblemRepository) ListPercentileBase(ctx context.Context, since time.Time) ([]ProblemInstance, error) {
	const q = selectPrefix + problemInstanceCols + `
		FROM problem_instance
		WHERE state IN ('active', 'stale', 'muted') AND last_seen >= $1
		ORDER BY last_seen, id`
	rows, err := r.db.Query(ctx, q, since)
	if err != nil {
		return nil, fmt.Errorf("store: problem_instance percentile base: %w", err)
	}
	defer rows.Close()

	var out []ProblemInstance
	for rows.Next() {
		p, err := scanProblemInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: problem_instance percentile base iter: %w", err)
	}
	return out, nil
}

// UpdatePriorityScore — zápis L4 skóre (requirement). IBA stĺpec priority_score
// last_change sa neposúva (skóre nie je zmena severity/anchorov — kotva
// patrí na cestu, ktorá mení obsah, F-206), state sa nemeň (skóre rozhodovalo
// nad súčasným stavom). Rozsah 0–1 zabezpečuje triage.Score (clamp01);
// store ho nepreveruje — doména je core, store je dumb (§4.5) a
// žiadny CHECK v 000019 na stĺpci nie je.
func (r *PgxProblemRepository) UpdatePriorityScore(ctx context.Context, id pgtype.UUID, score float64) error {
	const q = "UPDATE problem_instance SET priority_score = $2 WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id, score)
	if err != nil {
		return fmt.Errorf("store: problem_instance update priority_score: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Queue — fronta na vyšetrovanie (L5, requirement F-209): state ∈
// {active, stale}. Muted JE VYLÚČENÝ — utíšenie je operátorské rozhodnutie
// (F-211), utíšený problém nečaká na investigáciu, takže nezvyšuje hĺbku
// ani nebrzdí ETA. Resolved je terminálny (§2.4b). Duplicovaný
// výber stavov je vedome tu (store nesmie importovať core, §4.5) a
// je TO ISTÁ voľba ako v ListPercentileBase — líši sa len časové okno,
// ktoré L5 nepotrebuje (fronta je rolling, žiadny kvótový reset, F-209).
// Index problem_instance_state_last_seen_idx (state, last_seen) z 000002
// pokryje filter stavov; count(*) je pre veľkosť fronty v rozsahu
// dennej záťaže (~desiatky až stovky) bez ďalšieho indexu v poriadku.
const queueStateFilter = "state IN ('active', 'stale')"

// CountQueue — hĺbka fronty (§2.2 L5 „queue depth" v kapacitnom
// alerte + gauge gnothective_queue_depth, §2.8).
func (r *PgxProblemRepository) CountQueue(ctx context.Context) (int64, error) {
	const q = "SELECT count(*) FROM problem_instance WHERE " + queueStateFilter
	var n int64
	if err := r.db.QueryRow(ctx, q).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: problem_instance queue count: %w", err)
	}
	return n, nil
}

// typedAnchorTypes — zrkadlo kanonickej definície "typovaných" kotiev
// (host/ip/k8s/proc; proc pribudol v requirement — B-135-2 amendment), ktoré
// L3 korelácia spája do kôp (correlation.go:187-205;
// cmd/gnothective/funnel_l4.go hasTypedAnchor). Store nesmie importovať core
// (§4.5), preto je zoznam tu duplicovaný — presne ten istý precedens
// ako problemStates (riadok 18): mení sa spolu s kanonom, sync drží test
// TestQueueSplitTypedAnchorMirror (proc je v teste viazaný na konštantu
// anchorextract.ProcAnchorType — drift zrkadla padne nahlas). IN klauzula sa
// stavia z tejto množiny (typedAnchorINClause), takže SQL porovnáva proti tým
// istým reťazcom ako Go hasTypedAnchor — žiadna divergentná kópia
// type-stringov v dopyte.
var typedAnchorTypes = []string{"host", "ip", "k8s", "proc"}

// typedAnchorINClause — "$1, $2, $3" placeholdery + args odvodené z
// typedAnchorTypes (poradie aj dĺžka viazané na množinu). Stavba z tej istej
// konštanty garantuje, že SQL filter používa identické typy kotiev ako Go.
func typedAnchorINClause() (string, []any) {
	placeholders := make([]string, len(typedAnchorTypes))
	args := make([]any, len(typedAnchorTypes))
	for i, t := range typedAnchorTypes {
		placeholder := fmt.Sprintf("$%d", i+1)
		placeholders[i] = placeholder
		args[i] = t
	}
	return strings.Join(placeholders, ", "), args
}

// QueueSplit — hĺbka fronty rozdelená na clusterovateľné a ghost inštancie
// (CR-135-2). Clusterable = inštancia s ≥1 typovanou host/ip/k8s/proc
// kotvou (L3 korelovateľná); Ghost = bez typovanej kotvy (anchors=[] alebo
// len svc/err). Platí Clusterable+Ghost = CountQueue (ten istý stavový filter).
type QueueSplit struct {
	Clusterable int64
	Ghost       int64
}

// CountQueueSplit — split hĺbky fronty (state ∈ {active, stale}, ten istý
// filter ako CountQueue) na clusterovateľné vs ghost podľa prítomnosti
// typovanej kotvy v anchors jsonb.
//
// Prečo SQL a nie Go filter nad riadkami (rozhnutie): počítadlo sa
// nedá urobiť nad už načítanými riadkami bez ich načítania — to by rozbilo
// CountQueue precedens (count patrí do SQL, nie do memory scanu). Typed-anchor
// filter je preto jsonb existencia priamo v dopyte: COALESCE(anchors,'[]')
// ošetrí prázdne pole (→ ghost, stĺpec je NOT NULL DEFAULT '[]'), EXISTS nad
// jsonb_array_elements hľadá typ host/ip/k8s/proc. Store ostáva dumb — žiadny domain
// import, žiadna nová schéma; typy kotiev sú zrkadlený zoznam (typedAnchorTypes),
// nie doménová znalosť.
func (r *PgxProblemRepository) CountQueueSplit(ctx context.Context) (QueueSplit, error) {
	in, args := typedAnchorINClause()
	q := "SELECT count(*) FILTER (WHERE typed), count(*) FILTER (WHERE NOT typed) FROM (" +
		"SELECT EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE(anchors, '[]'::jsonb)) a WHERE a->>'type' IN (" + in + ")) AS typed " +
		"FROM problem_instance WHERE " + queueStateFilter +
		") s"
	var sp QueueSplit
	if err := r.db.QueryRow(ctx, q, args...).Scan(&sp.Clusterable, &sp.Ghost); err != nil {
		return sp, fmt.Errorf("store: problem_instance queue split count: %w", err)
	}
	return sp, nil
}

// ListQueueOldest — najstaršie nespracované položky fronty (F-209
// „top-3 najstaršie nespracované" — kapacný alert má ukázať, čo čaká
// najdlhšie, nie čo je najhlasnejšie).
//
// Poradie first_seen ASC (vek položky od prvého výskytu), deterministický
// tie-break id (rovnaká konvencia ako ListPercentileBase — bez neho by
// rovní first_seen dali v teste nestabilné poradie, pitfall note).
// limit <= 0 = žiadne riadky (volajúci bez požiadavky, nie „všetko").
func (r *PgxProblemRepository) ListQueueOldest(ctx context.Context, limit int32) ([]ProblemInstance, error) {
	if limit <= 0 {
		return nil, nil
	}
	const q = selectPrefix + problemInstanceCols + `
		FROM problem_instance
		WHERE ` + queueStateFilter + `
		ORDER BY first_seen, id LIMIT $1`
	rows, err := r.db.Query(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("store: problem_instance queue oldest: %w", err)
	}
	defer rows.Close()

	var out []ProblemInstance
	for rows.Next() {
		p, err := scanProblemInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: problem_instance queue oldest iter: %w", err)
	}
	return out, nil
}

// CountCreatedBetween — príchody do fronty za polootvorené okno (from, to]
// — vstup EWMA arrival rate (requirement, F-209: „EWMA arrival rate
// príchodov do fronty").
//
// Polootvorené okno nie je detail: L5 tiká periodicky a okná sa musia
// dlaždiť bez medzery aj bez prekrytia (inak by sa príchody počítali
// dvakrát alebo vôbec — kurzor drží volajúci, tu je len dopyt). Hranica
// from je VYLÚČENÁ (= už započítané v predchádzajúcom okne), to je
// INKLUZÍVNE.
//
// POZOR na význam: počítame podľa first_seen, NIE podľa aktuálneho stavu.
// Príchod je udalosť vzniku problému; neskorší prechod do muted/resolved
// z neho nesmie uberať (rýchlosť príchodov je veličina F-209, nie zmena
// hĺbky). To je aj dôvod, prečo sa to nedá odvodiť z CountQueue delta.
//
// to <= from ⇒ (0, nil): prázdne okno nie je chyba (prvý tik dohľadu
// merá okno (now, now]).
func (r *PgxProblemRepository) CountCreatedBetween(ctx context.Context, from, to time.Time) (int64, error) {
	if !to.After(from) {
		return 0, nil
	}
	const q = "SELECT count(*) FROM problem_instance WHERE first_seen > $1 AND first_seen <= $2"
	var n int64
	if err := r.db.QueryRow(ctx, q, from, to).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: problem_instance created between: %w", err)
	}
	return n, nil
}

// ClusterRepository — E-03 problem_cluster + E-03b členstvo (jeden aggregate).
type ClusterRepository interface {
	Create(ctx context.Context, c ProblemCluster) error
	Get(ctx context.Context, id pgtype.UUID) (ProblemCluster, error)
	Update(ctx context.Context, c ProblemCluster) error
	Delete(ctx context.Context, id pgtype.UUID) error
	List(ctx context.Context, limit int32) ([]ProblemCluster, error)

	// AddMember — idempotentný merge krok (ON CONFLICT DO NOTHING; atomický
	// merge/split cez FK, §2 E-03b).
	AddMember(ctx context.Context, m ClusterMember) error
	// RemoveMember — split cesta (UC-17, operátor).
	RemoveMember(ctx context.Context, clusterID, problemInstanceID pgtype.UUID) error
	ListMembers(ctx context.Context, clusterID pgtype.UUID) ([]ClusterMember, error)
	// ListClustersForInstance — reverzný lookup (index problem_instance_id).
	ListClustersForInstance(ctx context.Context, problemInstanceID pgtype.UUID, limit int32) ([]ProblemCluster, error)
	MemberCount(ctx context.Context, clusterID pgtype.UUID) (int64, error)
}

// PgxClusterRepository — ClusterRepository na pgx.
type PgxClusterRepository struct{ db DB }

// NewPgxClusterRepository — DB = pool alebo tx.
func NewPgxClusterRepository(db DB) *PgxClusterRepository { return &PgxClusterRepository{db: db} }

func scanProblemCluster(s rowScanner) (ProblemCluster, error) {
	var c ProblemCluster
	err := s.Scan(&c.ID, &c.Category, &c.SharedAnchors, &c.CreatedAt, &c.UpdatedAt)
	return c, wrapNoRows(err)
}

func scanClusterMember(s rowScanner) (ClusterMember, error) {
	var m ClusterMember
	err := s.Scan(&m.ClusterID, &m.ProblemInstanceID, &m.MergedAt, &m.MergedBy)
	return m, wrapNoRows(err)
}

func (r *PgxClusterRepository) Create(ctx context.Context, c ProblemCluster) error {
	const q = `INSERT INTO problem_cluster (id, category, shared_anchors, created_at, updated_at)
		VALUES ($1, $2, $3::jsonb, $4, $5)`
	_, err := r.db.Exec(ctx, q, c.ID, c.Category, jsonbParam(c.SharedAnchors), c.CreatedAt, c.UpdatedAt)
	if err != nil {
		return fmt.Errorf("store: problem_cluster insert: %w", err)
	}
	return nil
}

func (r *PgxClusterRepository) Get(ctx context.Context, id pgtype.UUID) (ProblemCluster, error) {
	q := selectPrefix + problemClusterCols + " FROM problem_cluster WHERE id = $1"
	return scanProblemCluster(r.db.QueryRow(ctx, q, id))
}

func (r *PgxClusterRepository) Update(ctx context.Context, c ProblemCluster) error {
	const q = `UPDATE problem_cluster SET category = $2, shared_anchors = $3::jsonb, updated_at = $4
		WHERE id = $1`
	tag, err := r.db.Exec(ctx, q, c.ID, c.Category, jsonbParam(c.SharedAnchors), c.UpdatedAt)
	if err != nil {
		return fmt.Errorf("store: problem_cluster update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxClusterRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM problem_cluster WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: problem_cluster delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxClusterRepository) List(ctx context.Context, limit int32) ([]ProblemCluster, error) {
	q := selectPrefix + problemClusterCols + " FROM problem_cluster ORDER BY created_at DESC, id LIMIT $1"
	rows, err := r.db.Query(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("store: problem_cluster list: %w", err)
	}
	defer rows.Close()

	var out []ProblemCluster
	for rows.Next() {
		c, err := scanProblemCluster(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: problem_cluster list iter: %w", err)
	}
	return out, nil
}

func (r *PgxClusterRepository) AddMember(ctx context.Context, m ClusterMember) error {
	const q = `INSERT INTO problem_cluster_member (cluster_id, problem_instance_id, merged_at, merged_by)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (cluster_id, problem_instance_id) DO NOTHING`
	_, err := r.db.Exec(ctx, q, m.ClusterID, m.ProblemInstanceID, m.MergedAt, m.MergedBy)
	if err != nil {
		return fmt.Errorf("store: problem_cluster_member insert: %w", err)
	}
	return nil
}

func (r *PgxClusterRepository) RemoveMember(ctx context.Context, clusterID, problemInstanceID pgtype.UUID) error {
	const q = "DELETE FROM problem_cluster_member WHERE cluster_id = $1 AND problem_instance_id = $2"
	tag, err := r.db.Exec(ctx, q, clusterID, problemInstanceID)
	if err != nil {
		return fmt.Errorf("store: problem_cluster_member delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxClusterRepository) ListMembers(ctx context.Context, clusterID pgtype.UUID) ([]ClusterMember, error) {
	q := selectPrefix + clusterMemberCols + " FROM problem_cluster_member WHERE cluster_id = $1 ORDER BY merged_at, problem_instance_id"
	rows, err := r.db.Query(ctx, q, clusterID)
	if err != nil {
		return nil, fmt.Errorf("store: problem_cluster_member list: %w", err)
	}
	defer rows.Close()

	var out []ClusterMember
	for rows.Next() {
		m, err := scanClusterMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: problem_cluster_member list iter: %w", err)
	}
	return out, nil
}

func (r *PgxClusterRepository) ListClustersForInstance(ctx context.Context, problemInstanceID pgtype.UUID, limit int32) ([]ProblemCluster, error) {
	q := selectPrefix + problemClusterCols + `
		FROM problem_cluster c
		JOIN problem_cluster_member m ON m.cluster_id = c.id
		WHERE m.problem_instance_id = $1
		ORDER BY c.created_at DESC LIMIT $2`
	rows, err := r.db.Query(ctx, q, problemInstanceID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: cluster reverse lookup: %w", err)
	}
	defer rows.Close()

	var out []ProblemCluster
	for rows.Next() {
		c, err := scanProblemCluster(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: cluster reverse lookup iter: %w", err)
	}
	return out, nil
}

func (r *PgxClusterRepository) MemberCount(ctx context.Context, clusterID pgtype.UUID) (int64, error) {
	const q = "SELECT count(*) FROM problem_cluster_member WHERE cluster_id = $1"
	var n int64
	if err := r.db.QueryRow(ctx, q, clusterID).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: problem_cluster_member count: %w", err)
	}
	return n, nil
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S6: ListByStates — viacstavový read-only výber pre digest agregát, bez nového DDL)
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-1: ListLifecycleSweepCandidates resolveAfter parameter (GNOT_TRIAGE_RESOLVE_AFTER) namiesto viazaného lifecycleResolveAfter; lifecycleStaleAfter const ostáva; interface+impl+doc)
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-2: CountQueueSplit + QueueSplit + typedAnchorTypes/typedAnchorINClause — queue depth split clusterovateľné/ghost nad anchors jsonb)
// Modified by AI Kilo, used model litellm/ornith-1.5 (UpdateStateGuarded — chránený CAS zápis state pre sweep, UPDATE... WHERE id AND state=expected, RowsAffected==0 → (false,nil) bez ErrNotFound)
// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
