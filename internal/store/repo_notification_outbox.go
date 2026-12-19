package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// notificationOutboxCols — poradie stĺpcov pre select aj scan (jediný zdroj
// pravdy; žiadne "SELECT *" — konvencia repo_tier_state.go:10).
const notificationOutboxCols = "id, created_at, tier, priority, state, attempts, " +
	"next_attempt_at, last_attempt_at, sent_at, last_error, subject, body, recipients, " +
	"cluster_id, members"

// OutboxStates — hodnoty `state` z CHECK v 000023 + `dead_letter` z 000041
// (D2, review finding). Bounded množina (rovnaká úvaha ako task stan/y
// konštanta, nie voľný reťazec v SQL literáloch).
const (
	OutboxStatePending    = "pending"
	OutboxStateDelivered  = "delivered"
	OutboxStateFailed     = "failed"
	OutboxStateDeadLetter = "dead_letter"
)

// OutboxRepository — notification_outbox (000023, requirement): fronta
// doručenia. SAMOSTATNÉ rozhranie, NIE rozšírenie NotificationRepository:
// E-13 (pravidlo + história odoslaní) a outbox (fronta doručenia) sú dva
// odlišné životné cykly (D1, frozen-spec) — spoločné rozhranie by tvrdilo
// jeden aggregate. Tabuľka je mimo E-xx číslovania §2 (precedens
// 000020/000022).
//
// Konvencia časov: `Now`/`now` je VŽDY vstup volajúceho (cmd adaptér drží
// hodiny, core dostáva injektovaný čas) — repository nikdy nevolá time.Now().
type OutboxRepository interface {
	// InsertOutbox — zaradí správu do fronty a vráti jej pridelené id.
	// CreatedAt aj NextAttemptAt plní VOLAJÚCI (retry politika je vec core,
	// nie store) — store ich len zapíše. `id` nevyrába volajúci (DEFAULT
	// gen_random_uuid() v DDL) — riadok má identitu od vzniku.
	InsertOutbox(ctx context.Context, rec OutboxRecord) (pgtype.UUID, error)
	// DueOutbox — pending riadky s next_attempt_at <= now, v poradí čerpania
	// priority ASC, created_at ASC (D2: recovery re-send je P1-prvé).
	DueOutbox(ctx context.Context, now time.Time, limit int32) ([]NotificationOutbox, error)
	// ClaimOutbox — ATOMICKÁ claim operácia: JEDEN statement, ktorý
	// lockuje+rezervuje due pending riadky pre volajúceho. Riadky dostane v poradí
	// priority ASC, created_at ASC (D2 — poradie garantované v Go, UPDATE…RETURNING
	// poradie neurčuje). Exkluzivita cez visibilidad push: SET next_attempt_at = now+
	// lease urobí riadok ne-due pre ostaných workerov (READ COMMITTED: FOR UPDATE
	// SKIP LOCKED vynechá už locked riadky; po commite druhý worker riadok nevidí
	// ako due). Crash self-healing: lease expiruje → riadok znova due (žiadne
	// recovery kódy). Guarchy RecordOutboxAttempt/MarkOutboxDelivered (state=
	// 'pending') zostávajú — bránia dvojitému stampovaniu aj po lease. Lease
	// politika: dĺžku volí VOLAJÚCI (store nikdy nevolá time.Now(); precedens
	// TryClaim TTL, repo_ops.go).
	ClaimOutbox(ctx context.Context, now time.Time, lease time.Duration, limit int32) ([]NotificationOutbox, error)
	// RecordOutboxAttempt — JEDEN UPDATE, ktorý orazítkuje VŠETKY stavové
	// polia z aktuálneho vstupu (attempts, next_attempt_at, last_attempt_at,
	// last_error) — žiadny stale read-modify-write (pitfall note).
	// Guard `state = 'pending'`: doručený riadok sa už nepokúša znovu.
	RecordOutboxAttempt(ctx context.Context, id pgtype.UUID, attempts int32,
		nextAttemptAt, lastAttemptAt time.Time, lastError string) error
	// MarkOutboxDelivered — úspech: state = 'delivered' + sent_at, v jednom
	// UPDATE, guard `state = 'pending'`.
	MarkOutboxDelivered(ctx context.Context, id pgtype.UUID, sentAt time.Time) error
	// MarkOutboxFailed — TRVALÉ zlyhanie (D4, 5xx / externý príjemca): state =
	// 'failed' + last_attempt_at + last_error, v jednom UPDATE, guard
	// `state = 'pending'`. Na rozdiel od MarkOutboxDelivered NENASTAVUJE
	// sent_at (doručený a zlyhaný riadok majú odlišné stavové stopy — sent_at
	// ostáva NULL) a NENASTAVUJE attempts (trvalá chyba = koniec retry reťazca,
	// nie ďalší pokus). Žiadna migrácia: CHECK 000023 už povoľuje 'failed'.
	MarkOutboxFailed(ctx context.Context, id pgtype.UUID, at time.Time, reason string) error
	// MarkOutboxDeadLetter — TERMINÁLNY dead-letter po vyčerpaní stropu pokusov
	// (D2, review finding; DDL 000041): state = 'dead_letter' +
	// dead_lettered_at = last_attempt_at = `at` + last_error = `reason` +
	// attempts = `attempts`, v JEDNOM UPDATE (pitfall note — žiadny stale
	// read-modify-write). Guard `state = 'pending'`: terminálny stav sa nikdy
	// neprepíše druhý raz (opakovaný prechod = ErrNotFound, nie nový čas).
	MarkOutboxDeadLetter(ctx context.Context, id pgtype.UUID, attempts int32,
		at time.Time, reason string) error
	// OutboxDepth — počet pending riadkov (gnothective_outbox_depth producer).
	OutboxDepth(ctx context.Context) (int, error)
	// OldestPendingSeconds — vek najstaršieho pending riadku v sekundách;
	// žiadny pending riadok = 0 (nie chyba: prázdna fronta je merateľný stav,
	// rovnako ako prázdny digest v requirement). Vypočítané v DB z `now` (rovnaká
	// vstupná kotva času ako DueOutbox — žiadne miešanie Go a DB hodín).
	OldestPendingSeconds(ctx context.Context, now time.Time) (float64, error)
	// OutboxDeadLetterCount — počet riadkov v termínálnom dead-letteri
	// (D6, review finding; admin outbox karta). Rastúci počet = notifikácie
	// sa nedoručujú napriek pokusom — operátorský signál popri metrike
	// gnothective_notification_dead_letter_total.
	OutboxDeadLetterCount(ctx context.Context) (int, error)
}

// OutboxRecord — vstup pre zaradenie správy do fronty. Nenesie ID/Attempts/
// State/LastAttemptAt/SentAt/LastError: tie vznikajú až životom riadku
// (DDL defaulty + RecordOutboxAttempt), volajúci ich nediktuje.
type OutboxRecord struct {
	CreatedAt     time.Time
	Tier          string
	Priority      int32
	NextAttemptAt time.Time
	Subject       string
	Body          string
	Recipients    []string
	// ClusterID + Members — threading metadáta (requirement); do riadku
	// idú z notify.OutboxInsert (cmd wiring), perzistované v 000027 stĺpcoch.
	ClusterID string
	Members   []string
}

// PgxOutboxRepository — OutboxRepository na pgx.
type PgxOutboxRepository struct{ db DB }

// NewPgxOutboxRepository — DB = pool alebo tx.
func NewPgxOutboxRepository(db DB) *PgxOutboxRepository {
	return &PgxOutboxRepository{db: db}
}

// scanOutboxRow — jeden riadok → model. wrapNoRows prevádza pgx.ErrNoRows na
// store.ErrNotFound (jednotná chybová sémantika balíka).
func scanOutboxRow(s rowScanner) (NotificationOutbox, error) {
	var rec NotificationOutbox
	err := s.Scan(&rec.ID, &rec.CreatedAt, &rec.Tier, &rec.Priority, &rec.State,
		&rec.Attempts, &rec.NextAttemptAt, &rec.LastAttemptAt, &rec.SentAt,
		&rec.LastError, &rec.Subject, &rec.Body, &rec.Recipients,
		&rec.ClusterID, &rec.Members)
	return rec, wrapNoRows(err)
}

// InsertOutbox — pozri komentár v rozhraní. RETURNING id: id prideľuje DB
// (DEFAULT gen_random_uuid()), volajúci ho dostane hneď — bez druhého dotazu
// a bez okna, v ktorom by riadok existoval bez známeho id.
func (r *PgxOutboxRepository) InsertOutbox(ctx context.Context, rec OutboxRecord) (pgtype.UUID, error) {
	const q = `INSERT INTO notification_outbox
			(created_at, tier, priority, next_attempt_at, subject, body, recipients, cluster_id, members)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id`
	var id pgtype.UUID
	if err := r.db.QueryRow(ctx, q, rec.CreatedAt, rec.Tier, rec.Priority,
		rec.NextAttemptAt, rec.Subject, rec.Body, textArrayParam(rec.Recipients),
		rec.ClusterID, textArrayParam(rec.Members)).Scan(&id); err != nil {
		return pgtype.UUID{}, fmt.Errorf("store: notification_outbox insert: %w", err)
	}
	return id, nil
}

// DueOutbox — pozri komentár v rozhraní. ORDER BY je zhodné s indexom
// notification_outbox_pending_order_idx (state, priority, created_at).
func (r *PgxOutboxRepository) DueOutbox(ctx context.Context, now time.Time, limit int32) ([]NotificationOutbox, error) {
	q := selectPrefix + notificationOutboxCols + `
		FROM notification_outbox
		WHERE state = $1 AND next_attempt_at <= $2
		ORDER BY priority ASC, created_at ASC
		LIMIT $3`
	rows, err := r.db.Query(ctx, q, OutboxStatePending, now, limit)
	if err != nil {
		return nil, fmt.Errorf("store: notification_outbox due list: %w", err)
	}
	defer rows.Close()

	var out []NotificationOutbox
	for rows.Next() {
		rec, err := scanOutboxRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: notification_outbox due list iter: %w", err)
	}
	return out, nil
}

// ClaimOutbox — pozri komentár v rozhraní. Tvar UPDATE…WHERE id IN (SELECT …
// FOR UPDATE SKIP LOCKED) + RETURNING: pod SELECTom sa riadky odomknú a
// rezervujú (next_attempt_at = leaseUntil) v jednej transakčnej snímke, takže
// druhý worker (READ COMMITTED) tie isté riadky už neuzamkne (SKIP LOCKED) ani
// po commite nevidí ako due (visibilidad push). RETURNING poradie NIE je
// garantované — preto výsledok triedim v Go rovnakým kľúčom ako DueOutbox
// (priority ASC, created_at ASC), nie reliantný na poradie návratu z DB.
func (r *PgxOutboxRepository) ClaimOutbox(ctx context.Context, now time.Time,
	lease time.Duration, limit int32) ([]NotificationOutbox, error) {
	leaseUntil := now.Add(lease) // mechanické posunutie; store nevolá time.Now()
	const q = `UPDATE notification_outbox
		SET next_attempt_at = $1
		WHERE id IN (
			SELECT id FROM notification_outbox
			WHERE state = $2 AND next_attempt_at <= $3
			ORDER BY priority ASC, created_at ASC
			LIMIT $4
			FOR UPDATE SKIP LOCKED
		)
		RETURNING ` + notificationOutboxCols
	rows, err := r.db.Query(ctx, q, leaseUntil, OutboxStatePending, now, limit)
	if err != nil {
		return nil, fmt.Errorf("store: notification_outbox claim: %w", err)
	}
	defer rows.Close()

	var out []NotificationOutbox
	for rows.Next() {
		rec, err := scanOutboxRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: notification_outbox claim iter: %w", err)
	}
	// Triedenie v Go: RETURNING negarantuje poradie riadkov, takže D2 poradie
	// (zhodné s DueOutbox) musíme vynútiť tu, nie spoliehať sa na SELECT ORDER BY.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// RecordOutboxAttempt — pozri komentár v rozhraní. Žiadny riadok pending =
// ErrNotFound (volajúci vie, že riadok medzitým doručil niekto iný — nie tichý
// úspech, ktorý by skryl stratu plánu).
func (r *PgxOutboxRepository) RecordOutboxAttempt(ctx context.Context, id pgtype.UUID,
	attempts int32, nextAttemptAt, lastAttemptAt time.Time, lastError string) error {
	const q = `UPDATE notification_outbox
		SET attempts = $2, next_attempt_at = $3, last_attempt_at = $4, last_error = $5
		WHERE id = $1 AND state = 'pending'`
	tag, err := r.db.Exec(ctx, q, id, attempts, nextAttemptAt, lastAttemptAt, lastError)
	if err != nil {
		return fmt.Errorf("store: notification_outbox attempt: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkOutboxDelivered — pozri komentár v rozhraní. sent_at je NOT NULL vo
// vetve UPDATE; guard `state = 'pending'` zaručuje, že doručenie sa zapíše
// práve raz (opakovaný pokus na doručenom riadku = ErrNotFound, nie prepis
// času doručenia).
func (r *PgxOutboxRepository) MarkOutboxDelivered(ctx context.Context, id pgtype.UUID, sentAt time.Time) error {
	const q = `UPDATE notification_outbox
		SET state = 'delivered', sent_at = $2
		WHERE id = $1 AND state = 'pending'`
	tag, err := r.db.Exec(ctx, q, id, sentAt)
	if err != nil {
		return fmt.Errorf("store: notification_outbox deliver: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkOutboxFailed — pozri komentár v rozhraní. Trvalé zlyhanie opustí frontu
// natrvalo: state = 'failed', orazítkuje sa last_attempt_at + last_error pre
// diagnostiku operátora. sent_at sa NENASTAVUJE (NULL ostáva = „nebolo
// doručené") a attempts sa NENASTAVUJE (trvalá chyba ukončuje retry reťazec,
// nie ďalší pokus). Guard `state = 'pending'`: rovnaká idempotencia ako pri
// doručení — oneskorený/second pokus na už-ukončenom riadku = ErrNotFound, nie
// prepis času ani dôvodu (DEP-01 „žiadna strata" + žiadny dvojitý stamp).
func (r *PgxOutboxRepository) MarkOutboxFailed(ctx context.Context, id pgtype.UUID, at time.Time, reason string) error {
	const q = `UPDATE notification_outbox
		SET state = 'failed', last_attempt_at = $2, last_error = $3
		WHERE id = $1 AND state = 'pending'`
	tag, err := r.db.Exec(ctx, q, id, at, reason)
	if err != nil {
		return fmt.Errorf("store: notification_outbox failed: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkOutboxDeadLetter — pozri komentár v rozhraní. Terminálny dead-letter
// (D2, review finding): jeden UPDATE stampne state + dead_lettered_at +
// last_attempt_at + last_error + attempts z AKTUÁLNEHO vstupu (pitfall note).
// sent_at sa NENASTAVUJE (riadok nebol doručený). Guard `state = 'pending'`:
// dead-letter je konečný stav — druhý prechod vráti ErrNotFound, nie prepis
// času ani dôvodu (rovnaká idempotencia ako MarkOutboxDelivered/Failed).
func (r *PgxOutboxRepository) MarkOutboxDeadLetter(ctx context.Context, id pgtype.UUID,
	attempts int32, at time.Time, reason string) error {
	const q = `UPDATE notification_outbox
		SET state = 'dead_letter', dead_lettered_at = $2, last_attempt_at = $2,
			last_error = $3, attempts = $4
		WHERE id = $1 AND state = 'pending'`
	tag, err := r.db.Exec(ctx, q, id, at, reason, attempts)
	if err != nil {
		return fmt.Errorf("store: notification_outbox dead letter: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// OutboxDepth — pozri komentár v rozhraní.
func (r *PgxOutboxRepository) OutboxDepth(ctx context.Context) (int, error) {
	const q = "SELECT count(*) FROM notification_outbox WHERE state = 'pending'"
	var depth int
	if err := r.db.QueryRow(ctx, q).Scan(&depth); err != nil {
		return 0, fmt.Errorf("store: notification_outbox depth: %w", err)
	}
	return depth, nil
}

// OldestPendingSeconds — pozri komentár v rozhraní. COALESCE + EXTRACT nad
// `$1` (kotva času od volajúceho): prázdna fronta vráti 0, nie NULL — store
// tak nemá dve reprezentácie „nič nečaká".
func (r *PgxOutboxRepository) OldestPendingSeconds(ctx context.Context, now time.Time) (float64, error) {
	const q = `SELECT COALESCE(EXTRACT(EPOCH FROM $1 - min(created_at)), 0)
		FROM notification_outbox
		WHERE state = 'pending'`
	var secs float64
	if err := r.db.QueryRow(ctx, q, now).Scan(&secs); err != nil {
		return 0, fmt.Errorf("store: notification_outbox oldest pending: %w", err)
	}
	return secs, nil
}

// OutboxDeadLetterCount — pozri komentár v rozhraní. Počíta TERMINÁLNY stav
// dead_letter (D6, review finding), nie `failed` — failed sú trvalé chyby
// (5xx), dead_letter je vyčerpaný retry (nedoručovanie napriek pokusom).
func (r *PgxOutboxRepository) OutboxDeadLetterCount(ctx context.Context) (int, error) {
	const q = `SELECT count(*) FROM notification_outbox WHERE state = $1`
	var n int
	if err := r.db.QueryRow(ctx, q, OutboxStateDeadLetter).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: notification_outbox dead letter count: %w", err)
	}
	return n, nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo, used model litellm/ornith-1.5 (#104: atomic claim ClaimOutbox — SKIP LOCKED + visibility push)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S4: MarkOutboxFailed — trvalé zlyhanie state='failed'+last_attempt_at+last_error, guard pending, bez sent_at)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #41: e-mail threading — notificationOutboxCols/scan/InsertOutbox + OutboxRecord rozšírené o cluster_id/members)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D2: OutboxStateDeadLetter + MarkOutboxDeadLetter (jeden UPDATE, guard state='pending') + OutboxDeadLetterCount pre admin kartu)
