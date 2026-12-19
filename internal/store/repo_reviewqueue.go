package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// review_queue — doménové hodnoty (review finding). Stĺpcové CHECK
// (migrácia 000036) nesie tú istú množinu; konštanty sú jediný zdroj pravdy
// pre Go stranu (S1192: žiadne rozsypané literály naprieč repozitárom a cmd).
const (
	// ReviewKindDisputedProven — sporné PROVEN (S-R3): verifier mal citation
	// failures bez unknown_evidence, claimy sú neverifikované.
	ReviewKindDisputedProven = "disputed_proven"
	// ReviewKindUnprovenFinding — cenný nález (S-R2): ≥2 survivori s
	// podloženými citáciami, gnothective ho nevie rozhodnúť.
	ReviewKindUnprovenFinding = "unproven_finding"

	// ReviewStatusPending — otvorený review bod.
	ReviewStatusPending = "pending"
	// ReviewStatusResolved — človek (alebo systém) rozhodol, action je vyplnená.
	ReviewStatusResolved = "resolved"
	// ReviewStatusExpired — TTL vypršal bez rozhodnutia (len disputed_proven).
	ReviewStatusExpired = "expired"

	// ReviewActionConfirmProven — reviewer potvrdil PROVEN napriek objectionu.
	ReviewActionConfirmProven = "confirm_proven"
	// ReviewActionDowngradeUnresolved — reviewer zhodil PROVEN na UNRESOLVED.
	ReviewActionDowngradeUnresolved = "downgrade_unresolved"
	// ReviewActionReinvestigate — nový hlbší beh (S-R2 aj S-R3 akcia).
	ReviewActionReinvestigate = "reinvestigate"
	// ReviewActionCloseAsFinding — cenný nález sa uzatvára ako nález (S-R2).
	ReviewActionCloseAsFinding = "close_as_finding"

	// ReviewReasonDisputeExpired — dôvod terminálneho prechodu po TTL (S-R3).
	ReviewReasonDisputeExpired = "dispute_expired"

	// ReviewReasonReinvestigateDispatched — marker oneskoreného reinvestigate
	// dispatchu (LD2).reason ostáva jediný "dôvod terminálneho
	// prechodu" stĺpec, takže dispatch nemarkuje nový riadok ani novú tabuľku
	// (žiadna migrácia).
	ReviewReasonReinvestigateDispatched = "reinvestigate_dispatched"
	// ReviewReasonReinvestigateBlocked — dispatch skončil konfliktom (utlmený
	// problém, anti-redundancy okno, chýbajúci člen klastra, worker nevypnutý...)
	// → nový beh sa NEspustil. Marker je trvalá stopa, že sa to skúsilo; retry
	// nemá zmysel bez zmeny stavu podkladu.
	ReviewReasonReinvestigateBlocked = "reinvestigate_blocked"

	// ReviewDisputeTTL — 7 dní na review sporného PROVEN (S-R3). Unproven
	// nález TTL nemá (S-R3 rozsah: TTL patrí dispute ceste, nie cennému nálezu).
	ReviewDisputeTTL = 7 * 24 * time.Hour

	// reviewQueueDefaultLimit — strop zoznamu, keď volajúci limit nepošle.
	reviewQueueDefaultLimit = 100
)

// reviewQueueCols — poradie stĺpcov pre select aj scan (jediný zdroj pravdy;
// žiadne "SELECT *"). Poradie = DDL 000036 review_queue.
const reviewQueueCols = "id, investigation_id, kind, statement, verifier_objection, " +
	"contradicting_evidence_ids, survivors, status, action, actor, note, reason, " +
	"created_at, expires_at, resolved_at"

// reviewQueueOrder = ORDER BY created_at, id (stabilné poradie fronty; id je
// UUIDv7, takže v rámci rovnakej milisekundy ostáva časové).
const reviewQueueOrder = "ORDER BY created_at, id"

// ReviewQueueRow — jeden review bod (S-R2/S-R3, F-404).
// Model je lokálny pri repozitári: tabuľka je research-born mimo E-xx
// (rovnaký precedens ako mute_rule/notification_outbox), nie E-entita
//
// VerifierObjection a ContradictingEvidenceIDs nesie len disputed_proven
// (S-R3 objection + ID evidence z citation failures); Survivors nesie len
// unproven_finding (S-R2 snapshot [{id, evidence_ids}]). Druhý kind posiela
// NULL — repo NULL nikdy nenahrádza prázdnym objektom, aby sa z review bodu
// nedal vyčítať snapshot, ktorý nikdy neexistoval.
type ReviewQueueRow struct {
	ID                       pgtype.UUID
	InvestigationID          pgtype.UUID
	Kind                     string
	Statement                string
	VerifierObjection        pgtype.Text
	ContradictingEvidenceIDs []string
	Survivors                []byte // jsonb verbatim, store nedecoduje (models.go konvencia)
	Status                   string
	Action                   pgtype.Text
	Actor                    string
	Note                     string
	Reason                   pgtype.Text
	CreatedAt                time.Time
	ExpiresAt                pgtype.Timestamptz
	ResolvedAt               pgtype.Timestamptz
}

// ReviewQueueFilter — filtre zoznamu (prázdne pole = bez filtra; status
// aj kind sa cez CHECK nedostanú do DB mimo domény).
type ReviewQueueFilter struct {
	Status string
	Kind   string
	Limit  int32
}

// ReviewQueueInboxRow — review bod v tvare, ktorý potrebuje inbox karta
// (UI-12, nález D): pôvodný riadok + kontext investigácie. Band sa
// NEpočíta z P-band populácie (D1 percentileBandWindow), ale z
// investigation.priority (1..4 → P1..P4) — fronta revízie radí podľa priority
// vyšetrovania (D4), nie podľa ranku problému, a karta musí ukázať TEN istý pás,
// podľa ktorého je zoradená.
type ReviewQueueInboxRow struct {
	ReviewQueueRow
	Priority      int16  // investigation.priority 1..4
	InvState      string // investigation.state
	InvVerdict    string // report.root_cause_status ('' = bez reportu)
	AgentModel    string
	VerifierModel string
}

// ReviewQueueInboxCounts — pravdivé počty fronty (D3): pending per druh +
// pending celkom + rozhodnuté (resolved). Jeden dotaz bez LIMIT-u — počty sa
// nikdy neodvodzujú z dĺžky stránky.
type ReviewQueueInboxCounts struct {
	PendingDisputed int64
	PendingUnproven int64
	PendingTotal    int64
	Decided         int64
}

// ReviewQueueCalibration — S-R4 kalibračný metric (P2): podiel reviewerom
// potvrdených sporných PROVEN. Reinvestigated sa počíta zvlášť, lebo nový beh
// nie je potvrdenie ani downgrade (do podielu nevstupuje).
type ReviewQueueCalibration struct {
	Confirmed      int64
	Downgraded     int64
	Reinvestigated int64
	// ConfirmShare — Confirmed/(Confirmed+Downgraded); 0 pri prázdnej množine
	// (žiadne rozhodnutie = žiadny podiel, nie delenie nulou).
	ConfirmShare float64
}

// FeedbackActionCounts — počty rozhodnutí reviewera podľa doménovej akcie
// (UI-18, R3 PRIMARY = COUNT-y z investigation_feedback). Zdroj je
// E-08 tabuľka, ktorú zapisuje review Decide: evidence[0]."action" nesie
// doménovú akciu (confirm_proven / downgrade_unresolved / reinvestigate /
// close_as_finding). Riadky bez akcie (formulár detailu investigácie) ani
// riadky zmazané undo-om (DeleteDecideFeedback) sa nepočítajú — čísla sú
// pravé COUNT(*) nad tým istým predikátom ako ich zobrazenie (D3).
type FeedbackActionCounts struct {
	Confirmed      int64
	Downgraded     int64
	Reinvestigated int64
	Closed         int64
}

// ErrReviewUndoWindow — undo nie je možný (krok 4): bod nie je
// resolved, resolved_at je staršie než okno, alebo rozhodol INÝ actor. Jeden
// sentinel, lebo api jazyk má jediný kind (ReviewQueueErrUndoWindow → 409) a
// rozlíšenie patrí banneru, nie triede chyby.
var ErrReviewUndoWindow = errors.New("store: review queue undo window closed")

// ReviewClaimTakenError — claim UPDATE nezasiahol riadok (krok 6).
// State = aktuálny stav bodu (nie pending = už rozhodnuté/expirované), Actor =
// kto si bod prevzal, keď je stav pending (cudzí editor). Adaptér z neho robí
// 409 AlreadyResolved (podľa State) alebo 409 Claimed (podľa Actor).
type ReviewClaimTakenError struct {
	State string
	Actor string
}

// Error — ľudská podoba pre log (rozhodnutie nesie adaptér, nie tento text).
func (e *ReviewClaimTakenError) Error() string {
	return fmt.Sprintf("store: review queue claim taken (state=%q actor=%q)", e.State, e.Actor)
}

// ReviewQueueRepository — review_queue (000036, review finding S-R2/S-R3)
// perzistentná stopa review rozhodnutí (EU AI Act Art. 14: kto, kedy, prečo).
// Samostatné rozhranie, NIE súčasť ReportRepository (D1: report je verdikt
// behu, review_queue je rozhodnutie človeka nad ním; väzba je investigation_id).
type ReviewQueueRepository interface {
	// EnqueueReportReview — idempotentný zápis review bodu. Na konflikt
	// (investigation_id, kind) obnoví pending riadok, ale resolved/expired
	// riadok NIKDY nevzkriesi (WHERE status='pending').
	EnqueueReportReview(ctx context.Context, row ReviewQueueRow) error
	// List — filtrovaný zoznam (bounded limit, default reviewQueueDefaultLimit).
	List(ctx context.Context, filter ReviewQueueFilter) ([]ReviewQueueRow, error)
	// ListPending — fronta na spracovanie (pending, najstaršie prvé).
	ListPending(ctx context.Context, limit int32) ([]ReviewQueueRow, error)
	// PendingCount — počet pending riadkov (COUNT(*); UI-4 nav badge).
	// Nezávislý od limitov List/ListPending: fronta môže mať viac pending bodov
	// než bounded zoznam vráti (reviewQueueDefaultLimit), preto sa počet NIKDY
	// neodvodzuje z dĺžky zoznamu (D3 zásada). Index review_queue_pending_idx
	// (migrácia 000036) pokrýva WHERE status='pending'.
	PendingCount(ctx context.Context) (int64, error)
	Get(ctx context.Context, id pgtype.UUID) (ReviewQueueRow, error)
	// Resolve — pending → resolved + resolved_at; druhý pokus = ErrReviewAlreadyResolved.
	Resolve(ctx context.Context, id pgtype.UUID, action, actor, note string) error
	// ExpireDue — pending disputed_proven s expires_at <= now → expired
	// (reason dispute_expired). Vracia vypršané riadky; downgrade reportu
	// na UNRESOLVED robí volajúci (store nemení report v tej istej metóde).
	ExpireDue(ctx context.Context, now time.Time) ([]ReviewQueueRow, error)
	// Calibration — S-R4 podiel confirm vs downgrade nad resolved disputed_proven.
	Calibration(ctx context.Context) (ReviewQueueCalibration, error)
	// FeedbackActionCounts — COUNT-y rozhodnutí podľa akcie z investigation_feedback
	// (UI-18 kalibrácia; evidence->0->>'action' zapisuje review Decide).
	// Jeden dotaz, žiadny limit — počty sa nikdy neodvodzujú z dĺžky zoznamu (D3).
	FeedbackActionCounts(ctx context.Context) (FeedbackActionCounts, error)
	// ReopenWithinWindow — resolved → pending v rámci undo okna
	// krok 4): len ten istý actor a len v okne, ktoré sa vyhodnocuje V SQL
	// (hodiny aplikácie a DB sa môžu rozísť). Mimo okna/cudzí actor =
	// ErrReviewUndoWindow, neexistujúci = ErrNotFound. Vracia obnovený riadok.
	ReopenWithinWindow(ctx context.Context, id pgtype.UUID, actor string, window time.Duration) (ReviewQueueRow, error)
	// DeleteDecideFeedback — odstráni feedback zapísaný rozhodnutím (väzba
	// evidence->0->>'review_queue_id'); vracia počet zmazaných riadkov. Undo
	// musí vrátiť aj dôsledok, inak by feedback niesol neplatné rozhodnutie.
	DeleteDecideFeedback(ctx context.Context, id pgtype.UUID) (int64, error)
	// Claim — prevzatie pending bodu (krok 6): atomický guarded
	// UPDATE zapíše actor; miss vráti *ReviewClaimTakenError (stav + cudzí actor).
	Claim(ctx context.Context, id pgtype.UUID, actor string) (ReviewQueueRow, error)
	// NextPending — ďalší pending bod v D4 poradí (priorita vyšetrovania ASC →
	// expires_at ASC NULLS LAST → created_at ASC) okrem vylúčených id; prázdna
	// fronta = ErrNotFound.
	NextPending(ctx context.Context, excludeIDs []pgtype.UUID) (ReviewQueueRow, error)
	// ListPendingPage — pending fronta v D4 poradí po stránkach (UI-12)
	// offset/limit bez vplyvu na počty (InboxCounts je vždy COUNT(*) celku).
	ListPendingPage(ctx context.Context, offset, limit int32) ([]ReviewQueueInboxRow, error)
	// GetInboxRow — jeden bod v inbox tvare (focus karta ?item={id}); neexistujúci
	// = ErrNotFound (handler potom padne na prvú položku D4 poradia).
	GetInboxRow(ctx context.Context, id pgtype.UUID) (ReviewQueueInboxRow, error)
	// InboxCounts — pravdivé počty (D3): pending per druh, pending celkom a
	// rozhodnuté (resolved). Jeden dotaz, žiadny limit.
	InboxCounts(ctx context.Context) (ReviewQueueInboxCounts, error)
	// ListReinvestigateDue — reinvestigate rozhodnutia s uplynutým undo oknom
	// (resolved_at < dueBefore) a bez dispatch markera (reason IS NULL).
	ListReinvestigateDue(ctx context.Context, dueBefore time.Time) ([]ReviewQueueRow, error)
	// MarkReinvestigateDispatched — zapíše dispatch marker do reason
	// (reinvestigate_dispatched | reinvestigate_blocked); iba reinvestigate riadok.
	MarkReinvestigateDispatched(ctx context.Context, id pgtype.UUID, marker string) error
}

// PgxReviewQueueRepository — ReviewQueueRepository na pgx.
type PgxReviewQueueRepository struct{ db DB }

// NewPgxReviewQueueRepository — DB = pool alebo tx. Tx variant je dôvod, prečo
// je EnqueueReportReview na repozitári: cmd adaptér ho volá na tom istom pgx.Tx
// ako upsert reportu (precedens Hypotheses.UpsertAll).
func NewPgxReviewQueueRepository(db DB) *PgxReviewQueueRepository {
	return &PgxReviewQueueRepository{db: db}
}

// scanReviewQueueRow — jedna pomôcka pre Get aj List (rowScanner = pgx.Row aj pgx.Rows).
func scanReviewQueueRow(s rowScanner) (ReviewQueueRow, error) {
	var row ReviewQueueRow
	err := s.Scan(&row.ID, &row.InvestigationID, &row.Kind, &row.Statement,
		&row.VerifierObjection, &row.ContradictingEvidenceIDs, &row.Survivors,
		&row.Status, &row.Action, &row.Actor, &row.Note, &row.Reason,
		&row.CreatedAt, &row.ExpiresAt, &row.ResolvedAt)
	return row, wrapNoRows(err)
}

// reviewJSONB — jsonb, ktorý je pre druhý kind NULL: prázdne []byte sa
// posiela ako NULL (jsonbParam by dal '{}', čo je falošný snapshot).
func reviewJSONB(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

// reviewTextArray — text[], ktorý je pre druhý kind NULL: prázdny zoznam sa
// posiela ako NULL (textArrayParam by dal prázdne pole, čo tvrdí "objection
// bez evidence" namiesto "objection sa netýka tohto review bodu").
func reviewTextArray(vals []string) []string {
	if len(vals) == 0 {
		return nil
	}
	return vals
}

// validateReviewKind — doména kind (CHECK v 000036 je posledná záchranná sieť).
func validateReviewKind(kind string) error {
	switch kind {
	case ReviewKindDisputedProven, ReviewKindUnprovenFinding:
		return nil
	default:
		return fmt.Errorf("store: neznámy review_queue kind %q", kind)
	}
}

// validateReviewStatus — doména status pre filtre List.
func validateReviewStatus(status string) error {
	switch status {
	case ReviewStatusPending, ReviewStatusResolved, ReviewStatusExpired:
		return nil
	default:
		return fmt.Errorf("store: neznámy review_queue status %q", status)
	}
}

// validateReviewAction — doména action (rozhodnutie reviewera).
func validateReviewAction(action string) error {
	switch action {
	case ReviewActionConfirmProven, ReviewActionDowngradeUnresolved,
		ReviewActionReinvestigate, ReviewActionCloseAsFinding:
		return nil
	default:
		return fmt.Errorf("store: neznáma review_queue action %q", action)
	}
}

// reviewExpiry — TTL pre disputed_proven: created_at + 7 dní, keď volajúci
// expires_at nepošle. Unproven nález ostáva bez TTL (NULL).
func reviewExpiry(row ReviewQueueRow, createdAt time.Time) pgtype.Timestamptz {
	if row.ExpiresAt.Valid || row.Kind != ReviewKindDisputedProven {
		return row.ExpiresAt
	}
	return TstzOr(createdAt.Add(ReviewDisputeTTL))
}

// EnqueueReportReview — idempotentný zápis review bodu (S-R2/S-R3).
// ON CONFLICT ... WHERE status='pending': pending riadok sa obnoví (nový beh
// priniesol nové znenie/objection/snapshot), terminálny riadok sa NIKDY
// neprepíše — inak by re-run vzkriesil už rozhodnutý review a zmazal audit.
func (r *PgxReviewQueueRepository) EnqueueReportReview(ctx context.Context, row ReviewQueueRow) error {
	if err := validateReviewKind(row.Kind); err != nil {
		return err
	}
	id := row.ID
	if !id.Valid {
		id = NewID()
	}
	createdAt := row.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	const q = `INSERT INTO review_queue
			(id, investigation_id, kind, statement, verifier_objection,
			 contradicting_evidence_ids, survivors, status, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8, $9)
		ON CONFLICT ON CONSTRAINT review_queue_investigation_kind_key DO UPDATE SET
			statement = EXCLUDED.statement,
			verifier_objection = EXCLUDED.verifier_objection,
			contradicting_evidence_ids = EXCLUDED.contradicting_evidence_ids,
			survivors = EXCLUDED.survivors,
			expires_at = EXCLUDED.expires_at
		WHERE review_queue.status = 'pending'`
	_, err := r.db.Exec(ctx, q, id, row.InvestigationID, row.Kind, row.Statement,
		row.VerifierObjection, reviewTextArray(row.ContradictingEvidenceIDs),
		reviewJSONB(row.Survivors), createdAt, reviewExpiry(row, createdAt))
	if err != nil {
		return fmt.Errorf("store: review_queue enqueue: %w", err)
	}
	return nil
}

// List — filtrovaný zoznam review bodov (status/kind prázdne = bez filtra).
func (r *PgxReviewQueueRepository) List(ctx context.Context, filter ReviewQueueFilter) ([]ReviewQueueRow, error) {
	if filter.Status != "" {
		if err := validateReviewStatus(filter.Status); err != nil {
			return nil, err
		}
	}
	if filter.Kind != "" {
		if err := validateReviewKind(filter.Kind); err != nil {
			return nil, err
		}
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = reviewQueueDefaultLimit
	}

	q := selectPrefix + reviewQueueCols + " FROM review_queue" +
		" WHERE ($1 = '' OR status = $1) AND ($2 = '' OR kind = $2) " +
		reviewQueueOrder + " LIMIT $3"
	return r.collect(ctx, q, filter.Status, filter.Kind, limit)
}

// ListPending — fronta: pending riadky, najstaršie prvé.
func (r *PgxReviewQueueRepository) ListPending(ctx context.Context, limit int32) ([]ReviewQueueRow, error) {
	if limit <= 0 {
		limit = reviewQueueDefaultLimit
	}
	q := selectPrefix + reviewQueueCols +
		" FROM review_queue WHERE status = '" + ReviewStatusPending + "' " +
		reviewQueueOrder + " LIMIT $1"
	return r.collect(ctx, q, limit)
}

// PendingCount — počet pending bodov fronty (UI-4 nav badge).
// Jediný skalárny dotaz; žiadny limit (počet fronty nesmie byť capnutý).
// Index review_queue_pending_idx (status='pending') pokrýva WHERE vetvu.
func (r *PgxReviewQueueRepository) PendingCount(ctx context.Context) (int64, error) {
	var n int64
	q := "SELECT COUNT(*) FROM review_queue WHERE status = '" + ReviewStatusPending + "'"
	if err := r.db.QueryRow(ctx, q).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: review_queue pending count: %w", err)
	}
	return n, nil
}

// collect — spoločná iterácia zoznamu (List aj ListPending).
func (r *PgxReviewQueueRepository) collect(ctx context.Context, q string, args ...any) ([]ReviewQueueRow, error) {
	rows, err := r.db.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: review_queue list: %w", err)
	}
	defer rows.Close()

	var out []ReviewQueueRow
	for rows.Next() {
		row, err := scanReviewQueueRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: review_queue list iter: %w", err)
	}
	return out, nil
}

// Get — jeden review bod podľa ID.
func (r *PgxReviewQueueRepository) Get(ctx context.Context, id pgtype.UUID) (ReviewQueueRow, error) {
	q := selectPrefix + reviewQueueCols + " FROM review_queue WHERE id = $1"
	return scanReviewQueueRow(r.db.QueryRow(ctx, q, id))
}

// Resolve — pending → resolved (S-R3: rozhodnutie + audit stopa).
// Druhý pokus vracia ErrReviewAlreadyResolved, nikdy ticho neprepíše pôvodné
// rozhodnutie; neexistujúce ID = ErrNotFound.
func (r *PgxReviewQueueRepository) Resolve(ctx context.Context, id pgtype.UUID,
	action, actor, note string,
) error {
	if err := validateReviewAction(action); err != nil {
		return err
	}
	const q = `UPDATE review_queue
		SET status = 'resolved', action = $2, actor = $3, note = $4, resolved_at = now()
		WHERE id = $1 AND status = 'pending'`
	tag, err := r.db.Exec(ctx, q, id, action, actor, note)
	if err != nil {
		return fmt.Errorf("store: review_queue resolve: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	return r.resolveMiss(ctx, id)
}

// resolveMiss — UPDATE nezasiahol pending riadok: buď ID neexistuje, alebo je
// riadok terminálny. Terminálny stav (resolved aj expired) = ErrReviewAlreadyResolved,
// lebo rozhodnutie je jednorazové a expire je tiež rozhodnutie času.
func (r *PgxReviewQueueRepository) resolveMiss(ctx context.Context, id pgtype.UUID) error {
	var status string
	err := r.db.QueryRow(ctx, "SELECT status FROM review_queue WHERE id = $1", id).Scan(&status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("store: review_queue status lookup: %w", err)
	}
	return ErrReviewAlreadyResolved
}

// ExpireDue — TTL expirácia sporných PROVEN (S-R3: expires_at <= now
// → expired, reason dispute_expired). resolved_at = now (parameter, nie clock v SQL)
// drží testovateľnosť bez spánia (AK-4: čas sa posúva vstupom).
// Report downgrade na UNRESOLVED reason=dispute_expired robí volajúci — store
// nemení cudziu tabuľku implicitne.
func (r *PgxReviewQueueRepository) ExpireDue(ctx context.Context, now time.Time) ([]ReviewQueueRow, error) {
	q := `UPDATE review_queue
		SET status = 'expired', reason = $2, resolved_at = $1
		WHERE status = 'pending' AND kind = '` + ReviewKindDisputedProven + `'
			AND expires_at IS NOT NULL AND expires_at <= $1
		RETURNING ` + reviewQueueCols
	rows, err := r.db.Query(ctx, q, now, ReviewReasonDisputeExpired)
	if err != nil {
		return nil, fmt.Errorf("store: review_queue expire: %w", err)
	}
	defer rows.Close()

	var out []ReviewQueueRow
	for rows.Next() {
		row, scanErr := scanReviewQueueRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: review_queue expire iter: %w", err)
	}
	return out, nil
}

// Calibration — S-R4 kalibračný metric nad resolved spornými PROVEN: koľko
// reviewer potvrdil, koľko zhodil, koľko poslal na nový beh; podiel
// Confirmed/(Confirmed+Downgraded) (0 bez rozhodnutí).
func (r *PgxReviewQueueRepository) Calibration(ctx context.Context) (ReviewQueueCalibration, error) {
	const q = `SELECT
			count(*) FILTER (WHERE action = '` + ReviewActionConfirmProven + `'),
			count(*) FILTER (WHERE action = '` + ReviewActionDowngradeUnresolved + `'),
			count(*) FILTER (WHERE action = '` + ReviewActionReinvestigate + `')
		FROM review_queue
		WHERE status = 'resolved' AND kind = '` + ReviewKindDisputedProven + `'`

	var cal ReviewQueueCalibration
	if err := r.db.QueryRow(ctx, q).Scan(&cal.Confirmed, &cal.Downgraded, &cal.Reinvestigated); err != nil {
		return ReviewQueueCalibration{}, fmt.Errorf("store: review_queue calibration: %w", err)
	}
	if decided := cal.Confirmed + cal.Downgraded; decided > 0 {
		cal.ConfirmShare = float64(cal.Confirmed) / float64(decided)
	}
	return cal, nil
}

// FeedbackActionCounts — COUNT-y rozhodnutí podľa doménovej akcie z
// investigation_feedback (UI-18, R3 PRIMARY). Akcia je v
// evidence[0]."action" (review Decide ju zapisuje spolu s review_queue_id,
// cmd/gnothective/reviewqueue_adapter.go); WHERE action IS NOT NULL vylučuje
// feedback z formulára detailu, ktorý žiadne rozhodnutie nenesie. Jeden dotaz,
// žiadny limit — D3: počty sú pravé COUNT(*), nie dĺžka zoznamu.
func (r *PgxReviewQueueRepository) FeedbackActionCounts(ctx context.Context) (FeedbackActionCounts, error) {
	q := `SELECT
			count(*) FILTER (WHERE evidence->0->>'action' = '` + ReviewActionConfirmProven + `'),
			count(*) FILTER (WHERE evidence->0->>'action' = '` + ReviewActionDowngradeUnresolved + `'),
			count(*) FILTER (WHERE evidence->0->>'action' = '` + ReviewActionReinvestigate + `'),
			count(*) FILTER (WHERE evidence->0->>'action' = '` + ReviewActionCloseAsFinding + `')
		FROM investigation_feedback
		WHERE evidence->0->>'action' IS NOT NULL`

	var counts FeedbackActionCounts
	if err := r.db.QueryRow(ctx, q).Scan(
		&counts.Confirmed, &counts.Downgraded, &counts.Reinvestigated, &counts.Closed,
	); err != nil {
		return FeedbackActionCounts{}, fmt.Errorf("store: investigation_feedback action counts: %w", err)
	}
	return counts, nil
}

// ReopenWithinWindow — resolved → pending v undo okne (krok 4).
// Okno sa vyhodnocuje V SQL (`resolved_at >= now() - $3 * interval '1 second'`),
// nie porovnaním časov v Go: hodiny aplikácie a DB sa môžu rozísť a rozhodnutie
// by potom bolo vrátiteľné inokedy, než tvrdí api. Actor je súčasťou WHERE —
// cudzí editor nesmie vrátiť cudzie rozhodnutie ani v okne. Riadok sa vracia
// v podobe PO obnovení (status pending, prázdne action/actor/note/reason,
// resolved_at NULL) — rozhodnutie aj jeho dôsledky miznú spolu.
func (r *PgxReviewQueueRepository) ReopenWithinWindow(ctx context.Context, id pgtype.UUID,
	actor string, window time.Duration,
) (ReviewQueueRow, error) {
	if window <= 0 {
		// Okno <= 0 by z undo urobilo tichý no-op (nikdy žiadny riadok) — chyba
		// volajúceho, nie doménový stav.
		return ReviewQueueRow{}, fmt.Errorf("store: review_queue undo okno musí byť kladné (dostal %s)", window)
	}
	const q = `UPDATE review_queue
		SET status = 'pending', action = NULL, actor = '', note = '', reason = NULL, resolved_at = NULL
		WHERE id = $1 AND status = 'resolved' AND actor = $2
			AND resolved_at IS NOT NULL AND resolved_at >= now() - $3 * interval '1 second'
		RETURNING ` + reviewQueueCols
	row, err := scanReviewQueueRow(r.db.QueryRow(ctx, q, id, actor, window.Seconds()))
	if err == nil {
		return row, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return ReviewQueueRow{}, fmt.Errorf("store: review_queue undo: %w", err)
	}
	return ReviewQueueRow{}, r.reopenMiss(ctx, id)
}

// reopenMiss — UPDATE nezasiahol: neexistujúci riadok = ErrNotFound, inak
// ErrReviewUndoWindow (nie resolved / cudzí actor / mimo okna — všetky tri sú
// pre api ten istý 409 kind).
func (r *PgxReviewQueueRepository) reopenMiss(ctx context.Context, id pgtype.UUID) error {
	var status string
	err := r.db.QueryRow(ctx, "SELECT status FROM review_queue WHERE id = $1", id).Scan(&status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("store: review_queue undo lookup: %w", err)
	}
	return ErrReviewUndoWindow
}

// DeleteDecideFeedback — zmaže feedback zapísaný rozhodnutím (undo vracia aj
// dôsledok: fronta pending + feedback s neplatným rozhodnutím by si navzájom
// odporovali). Väzba je jeden element evidence s review_queue_id
// LD3). Vracia počet zmazaných riadkov, aby undo mohol overiť, že nič
// neostalo (0 = rozhodnutie feedback nemalo, čo je legitímny stav).
func (r *PgxReviewQueueRepository) DeleteDecideFeedback(ctx context.Context, id pgtype.UUID) (int64, error) {
	const q = `DELETE FROM investigation_feedback WHERE evidence->0->>'review_queue_id' = $1`
	tag, err := r.db.Exec(ctx, q, id.String())
	if err != nil {
		return 0, fmt.Errorf("store: investigation_feedback delete by review id: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Claim — prevzatie pending bodu (krok 6). UPDATE je jediný
// rozhodca: WHERE status='pending' AND (actor je prázdny alebo actor=$2), takže dva
// súbežné claimy toho istého bodu nemôžu obísť jeden druhého (žiadny
// read-then-write v Go). Miss = doménový konflikt, nie chyba perzistencie —
// preto typovaná *ReviewClaimTakenError.
func (r *PgxReviewQueueRepository) Claim(ctx context.Context, id pgtype.UUID, actor string) (ReviewQueueRow, error) {
	const q = `UPDATE review_queue SET actor = $2
		WHERE id = $1 AND status = 'pending' AND (actor = '' OR actor = $2)
		RETURNING ` + reviewQueueCols
	row, err := scanReviewQueueRow(r.db.QueryRow(ctx, q, id, actor))
	if err == nil {
		return row, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return ReviewQueueRow{}, fmt.Errorf("store: review_queue claim: %w", err)
	}
	return ReviewQueueRow{}, r.claimMiss(ctx, id)
}

// claimMiss — UPDATE nezasiahol: neexistujúci = ErrNotFound, inak typovaný
// konflikt so stavom a držiteľom (adaptér z neho robí 409).
func (r *PgxReviewQueueRepository) claimMiss(ctx context.Context, id pgtype.UUID) error {
	var state, holder string
	err := r.db.QueryRow(ctx, "SELECT status, actor FROM review_queue WHERE id = $1", id).Scan(&state, &holder)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("store: review_queue claim lookup: %w", err)
	}
	return &ReviewClaimTakenError{State: state, Actor: holder}
}

// NextPending — ďalší pending bod v D4 poradí (krok 7): priorita
// vyšetrovania ASC (1 = najvyššia) → expires_at ASC NULLS LAST (bod bez TTL
// neponáhľa) → created_at ASC. Poradie drží SQL, nie volajúci: fronta sa nesmie
// triediť podľa poradia riadkov v prehliadači (prototyp-1.2 trieda chýb, LD3).
// Vylúčené id sú už videné/rozhodnuté body, aby fragment nevrátil ten istý
// riadok. Prázdna fronta = ErrNotFound.
func (r *PgxReviewQueueRepository) NextPending(ctx context.Context, excludeIDs []pgtype.UUID) (ReviewQueueRow, error) {
	if excludeIDs == nil {
		// nil slice by sa enkódoval ako NULL a `NOT (id = ANY(NULL))` je NULL →
		// žiadny riadok; prázdne pole je korektné "nič nevylučujeme".
		excludeIDs = []pgtype.UUID{}
	}
	const q = `SELECT ` + reviewQueueCols + ` FROM review_queue WHERE id = (
		SELECT rq.id FROM review_queue rq
			JOIN investigation i ON i.id = rq.investigation_id
		WHERE rq.status = 'pending' AND NOT (rq.id = ANY($1))
		ORDER BY i.priority ASC, rq.expires_at ASC NULLS LAST, rq.created_at ASC, rq.id ASC
		LIMIT 1)`
	row, err := scanReviewQueueRow(r.db.QueryRow(ctx, q, excludeIDs))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return ReviewQueueRow{}, fmt.Errorf("store: review_queue next pending: %w", err)
	}
	return row, err
}

// reviewQueueInboxCols — kvalifikované stĺpce inbox dotazu (join robí holé
// `id` viacznačným); poradie = scanReviewQueueInboxRow. Modely investigácie sú
// NULL-abilné (migrácia 000005) — bez COALESCE by scan do string padol a celá
// fronta by sa nedala prečítať (rovnaký precedens ako verdikt z reportu).
const reviewQueueInboxCols = "rq.id, rq.investigation_id, rq.kind, rq.statement, " +
	"rq.verifier_objection, rq.contradicting_evidence_ids, rq.survivors, rq.status, " +
	"rq.action, rq.actor, rq.note, rq.reason, rq.created_at, rq.expires_at, rq.resolved_at, " +
	"i.priority, i.state, COALESCE(rep.root_cause_status, ''), " +
	"COALESCE(i.agent_model, ''), COALESCE(i.verifier_model, '')"

// reviewQueueInboxFrom — FROM vetva inbox dotazu: fronta + investigácia (band,
// stav, modely) + report (verdikt). report je 1:1 na investigáciu, preto LEFT
// JOIN nemôže zdvojiť riadok fronty.
const reviewQueueInboxFrom = ` FROM review_queue rq
	JOIN investigation i ON i.id = rq.investigation_id
	LEFT JOIN report rep ON rep.investigation_id = i.id`

// reviewQueueInboxOrder — D4 poradie fronty (jediný zdroj pravdy pre stránku aj
// focus kartu): priorita vyšetrovania ASC (1 = najvyššia) → expires_at ASC NULLS
// LAST (bod bez TTL neponáhľa) → created_at ASC → id ASC (stabilita pri zhodách).
const reviewQueueInboxOrder = " ORDER BY i.priority ASC, rq.expires_at ASC NULLS LAST," +
	" rq.created_at ASC, rq.id ASC"

// scanReviewQueueInboxRow — review riadok + 5 polí kontextu investigácie
// (rowScanner = pgx.Row aj pgx.Rows).
func scanReviewQueueInboxRow(s rowScanner) (ReviewQueueInboxRow, error) {
	var row ReviewQueueInboxRow
	err := s.Scan(&row.ID, &row.InvestigationID, &row.Kind, &row.Statement,
		&row.VerifierObjection, &row.ContradictingEvidenceIDs, &row.Survivors,
		&row.Status, &row.Action, &row.Actor, &row.Note, &row.Reason,
		&row.CreatedAt, &row.ExpiresAt, &row.ResolvedAt,
		&row.Priority, &row.InvState, &row.InvVerdict, &row.AgentModel, &row.VerifierModel)
	return row, wrapNoRows(err)
}

// ListPendingPage — jedna stránka pending fronty v D4 poradí (UI-12).
// offset je počet už zobrazených riadkov (load-more), limit = veľkosť stránky.
// Počty sa tým NEMENIA — tie drží InboxCounts (D3: limit nikdy neovplyvní count).
func (r *PgxReviewQueueRepository) ListPendingPage(ctx context.Context, offset, limit int32) ([]ReviewQueueInboxRow, error) {
	if limit <= 0 {
		limit = reviewQueueDefaultLimit
	}
	if offset < 0 {
		offset = 0
	}
	q := selectPrefix + reviewQueueInboxCols + reviewQueueInboxFrom +
		" WHERE rq.status = '" + ReviewStatusPending + "'" + reviewQueueInboxOrder +
		" LIMIT $1 OFFSET $2"
	rows, err := r.db.Query(ctx, q, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("store: review_queue inbox page: %w", err)
	}
	defer rows.Close()

	var out []ReviewQueueInboxRow
	for rows.Next() {
		row, scanErr := scanReviewQueueInboxRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: review_queue inbox page iter: %w", err)
	}
	return out, nil
}

// GetInboxRow — jeden bod v inbox tvare pre focus kartu (?item={id}); riadok
// nemusí byť pending (karta ukáže aj rozhodnutý bod, ak ho URL nesie) — stav
// nesie riadok, nie dotaz, aby deep-link nikdy neklamal „neexistuje".
func (r *PgxReviewQueueRepository) GetInboxRow(ctx context.Context, id pgtype.UUID) (ReviewQueueInboxRow, error) {
	q := selectPrefix + reviewQueueInboxCols + reviewQueueInboxFrom + " WHERE rq.id = $1"
	return scanReviewQueueInboxRow(r.db.QueryRow(ctx, q, id))
}

// InboxCounts — pravdivé počty fronty (D3): pending per druh, pending celkom
// a rozhodnuté (resolved). Jeden dotaz bez LIMIT-u; partial index
// review_queue_pending_idx pokrýva pending vetvu.
func (r *PgxReviewQueueRepository) InboxCounts(ctx context.Context) (ReviewQueueInboxCounts, error) {
	const q = `SELECT
			count(*) FILTER (WHERE status = '` + ReviewStatusPending + `' AND kind = '` + ReviewKindDisputedProven + `'),
			count(*) FILTER (WHERE status = '` + ReviewStatusPending + `' AND kind = '` + ReviewKindUnprovenFinding + `'),
			count(*) FILTER (WHERE status = '` + ReviewStatusPending + `'),
			count(*) FILTER (WHERE status = '` + ReviewStatusResolved + `')
		FROM review_queue`

	var c ReviewQueueInboxCounts
	if err := r.db.QueryRow(ctx, q).Scan(&c.PendingDisputed, &c.PendingUnproven,
		&c.PendingTotal, &c.Decided); err != nil {
		return ReviewQueueInboxCounts{}, fmt.Errorf("store: review_queue inbox counts: %w", err)
	}
	return c, nil
}

// ListReinvestigateDue — reinvestigate rozhodnutia, ktorých undo okno už
// uplynulo a dispatch ešte neprebehol (LD2; reason IS NULL = bez
// markera). dueBefore = now - 5 s počíta volajúci sweep (injektovateľné hodiny,
// AK-4: žiadny sleep v testoch). Zoradené podľa resolved_at, aby oneskorený
// dispatch nepredbehol staršie rozhodnutia.
func (r *PgxReviewQueueRepository) ListReinvestigateDue(ctx context.Context, dueBefore time.Time) ([]ReviewQueueRow, error) {
	q := selectPrefix + reviewQueueCols +
		" FROM review_queue WHERE status = 'resolved' AND action = '" + ReviewActionReinvestigate + "'" +
		" AND reason IS NULL AND resolved_at < $1 ORDER BY resolved_at, id"
	return r.collect(ctx, q, dueBefore)
}

// MarkReinvestigateDispatched — zapíše dispatch marker do reason (existujúci
// nullable stĺpec; žiadna migrácia). WHERE action='reinvestigate' bráni prepisu
// dôvodu inej akcie (dispute_expired nesie expirácia). Marker je validovaný
// proti doméne, aby do stĺpca nemohlo prejsť čokoľvek z volajúceho.
func (r *PgxReviewQueueRepository) MarkReinvestigateDispatched(ctx context.Context, id pgtype.UUID, marker string) error {
	if err := validateReinvestigateMarker(marker); err != nil {
		return err
	}
	const q = `UPDATE review_queue SET reason = $2
		WHERE id = $1 AND status = 'resolved' AND action = '` + ReviewActionReinvestigate + `'`
	tag, err := r.db.Exec(ctx, q, id, marker)
	if err != nil {
		return fmt.Errorf("store: review_queue reinvestigate marker: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// validateReinvestigateMarker — doména dispatch markerov (reason).
func validateReinvestigateMarker(marker string) error {
	switch marker {
	case ReviewReasonReinvestigateDispatched, ReviewReasonReinvestigateBlocked:
		return nil
	default:
		return fmt.Errorf("store: neznámy reinvestigate marker %q", marker)
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
