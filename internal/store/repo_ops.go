package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	auditLogCols    = "id, ts, subject, role, endpoint, payload_hash, mutation, email"
	idempotencyCols = `"key", subject, endpoint, response_hash, created_at, expires_at`
	deadLetterCols  = "id, entity_type, entity_id, reason, payload, failed_at, attempts"
)

// AuditRepository — E-14 audit_log. Append-only: Update/Delete zámerne nie sú
// (neobmedzená retencia audit trailu, §2 E-14 / §4.4).
type AuditRepository interface {
	Create(ctx context.Context, entry AuditLog) error
	Get(ctx context.Context, id pgtype.UUID) (AuditLog, error)
	ListBySubject(ctx context.Context, subject string, limit int32) ([]AuditLog, error)
	// ListRecent — najnovšie mutácie (ORDER BY ts DESC, id). Cursor je keyset
	// (ts, id) — tá istá dvojica ako anomalies (repo_readapi.go:196); nil =
	// prvá strana. api vrstva ho poskladá z HMAC kurzora (requirement S3, audit.go).
	ListRecent(ctx context.Context, limit int32, cursor *KeysetCursor) ([]AuditLog, error)
}

// PgxAuditRepository — AuditRepository na pgx.
type PgxAuditRepository struct{ db DB }

// NewPgxAuditRepository — DB = pool alebo tx (audit v tx mutácie = atomický zápis).
func NewPgxAuditRepository(db DB) *PgxAuditRepository { return &PgxAuditRepository{db: db} }

func scanAuditLog(s rowScanner) (AuditLog, error) {
	var entry AuditLog
	err := s.Scan(&entry.ID, &entry.Ts, &entry.Subject, &entry.Role, &entry.Endpoint,
		&entry.PayloadHash, &entry.Mutation, &entry.Email)
	return entry, wrapNoRows(err)
}

func (r *PgxAuditRepository) Create(ctx context.Context, entry AuditLog) error {
	const q = `INSERT INTO audit_log (id, ts, subject, role, endpoint, payload_hash, mutation, email)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`
	_, err := r.db.Exec(ctx, q, entry.ID, entry.Ts, entry.Subject, entry.Role, entry.Endpoint,
		entry.PayloadHash, entry.Mutation, entry.Email)
	if err != nil {
		return fmt.Errorf("store: audit_log insert: %w", err)
	}
	return nil
}

func (r *PgxAuditRepository) Get(ctx context.Context, id pgtype.UUID) (AuditLog, error) {
	q := selectPrefix + auditLogCols + " FROM audit_log WHERE id = $1"
	return scanAuditLog(r.db.QueryRow(ctx, q, id))
}

func (r *PgxAuditRepository) ListBySubject(ctx context.Context, subject string, limit int32) ([]AuditLog, error) {
	q := selectPrefix + auditLogCols + " FROM audit_log WHERE subject = $1 ORDER BY ts DESC, id LIMIT $2"
	rows, err := r.db.Query(ctx, q, subject, limit)
	if err != nil {
		return nil, fmt.Errorf("store: audit_log list by subject: %w", err)
	}
	defer rows.Close()
	return collectAuditLog(rows)
}

func (r *PgxAuditRepository) ListRecent(ctx context.Context, limit int32, cursor *KeysetCursor) ([]AuditLog, error) {
	if err := validCursor(cursor); err != nil {
		return nil, err
	}
	// Keyset (ts, id) < kurzor — tá istá row-value dvojica ako anomalies
	// (repo_readapi.go:196, ORDER BY ts DESC, id). Nulový ts parameter = prvá
	// strana (validCursor garantuje, že nastavený kurzor má ts AJ id — inak by
	// row-value porovnanie dostalo SQL NULL a vrátilo ticho prázdnu stranu).
	const q = selectPrefix + auditLogCols + " FROM audit_log" +
		" WHERE ($2::timestamptz IS NULL OR (ts, id) < ($2, $3::uuid))" +
		" ORDER BY ts DESC, id LIMIT $1"
	var curTs, curID any
	if cursor != nil {
		curTs, curID = cursor.Ts, cursor.ID
	}
	rows, err := r.db.Query(ctx, q, limit, curTs, curID)
	if err != nil {
		return nil, fmt.Errorf("store: audit_log list: %w", err)
	}
	defer rows.Close()
	return collectAuditLog(rows)
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (#46 requirement S3: AuditRepository.ListRecent + keyset cursor *KeysetCursor — (ts, id) < kurzor row-value seek, mirror anomalies repo_readapi.go:196)

func collectAuditLog(rows rowIterator) ([]AuditLog, error) {
	defer rows.Close()

	var out []AuditLog
	for rows.Next() {
		entry, err := scanAuditLog(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: audit_log list iter: %w", err)
	}
	return out, nil
}

// IdempotencyRepository — E-15 idempotency_key (F-601, TTL 24 h).
type IdempotencyRepository interface {
	// Claim — pokus o claim kľúča; (false, nil) = kľúč už existuje → replay
	// vráti uloženú odpoveď (Get).
	Claim(ctx context.Context, key IdempotencyKey) (claimed bool, err error)
	// TryClaim — claim s TTL a plnou sémantikou dedup okna (S8, requirement
	// rozlíši získaný / rozpracovaný / dokončený kľúč a pri
	// nároku prepíše expiráciu (prirodzený purge expirovaného claimu).
	TryClaim(ctx context.Context, key, subject, endpoint string, ttl time.Duration) (IdempotencyClaim, error)
	Get(ctx context.Context, key, subject string) (IdempotencyKey, error)
	// SetResponse — uloží hash odpovede pre replay.
	SetResponse(ctx context.Context, key, subject, responseHash string) error
	Delete(ctx context.Context, key, subject string) error
	// DeleteExpired — denný purge expirovaných kľúčov (§DS-02).
	DeleteExpired(ctx context.Context, now time.Time) (int64, error)
}

// IdempotencyClaimState — stav pokusu o claim. Vyjadrený REŤAZCOM, nie číselným
// enumom: store balík drží dátový model (models.go) a reťazec je to isté, čo
// E-15 rozlišuje stĺpcami (response_hash NULL / nenull, expires_at), takže
// stav je čitateľný aj v logu bez tabuľky konštánt.
type IdempotencyClaimState string

const (
	// IdempotencyClaimed — claim získal VOLAJÚCI (nový kľúč alebo prevzatý
	// expirovaný). Spracovať požiadavku a potom zavolať SetResponse.
	IdempotencyClaimed IdempotencyClaimState = "claimed"
	// IdempotencyInFlight — kľúč drží aktívny pokus (response_hash NULL,
	// neexpirovaný). Mutácia sa NESMIE zopakovať.
	IdempotencyInFlight IdempotencyClaimState = "in_flight"
	// IdempotencyCompleted — kľúč bol obslúžený v okne (hash nastavený).
	IdempotencyCompleted IdempotencyClaimState = "completed"
)

// IdempotencyClaim — výsledok TryClaim. ResponseHash je naplnený len pri
// IdempotencyCompleted (E-15 uchováva hash odpovede, nie telo — replay tela
// je requirement).
type IdempotencyClaim struct {
	State        IdempotencyClaimState
	ResponseHash string
}

// PgxIdempotencyRepository — IdempotencyRepository na pgx.
type PgxIdempotencyRepository struct{ db DB }

// NewPgxIdempotencyRepository — DB = pool alebo tx.
func NewPgxIdempotencyRepository(db DB) *PgxIdempotencyRepository {
	return &PgxIdempotencyRepository{db: db}
}

func scanIdempotencyKey(s rowScanner) (IdempotencyKey, error) {
	var k IdempotencyKey
	err := s.Scan(&k.Key, &k.Subject, &k.Endpoint, &k.ResponseHash, &k.CreatedAt, &k.ExpiresAt)
	return k, wrapNoRows(err)
}

func (r *PgxIdempotencyRepository) Claim(ctx context.Context, key IdempotencyKey) (bool, error) {
	const q = `INSERT INTO idempotency_key ("key", subject, endpoint, response_hash, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT ("key", subject) DO NOTHING`
	tag, err := r.db.Exec(ctx, q, key.Key, key.Subject, key.Endpoint, key.ResponseHash,
		key.CreatedAt, key.ExpiresAt)
	if err != nil {
		return false, fmt.Errorf("store: idempotency_key claim: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// TryClaim — atomický claim kľúča s TTL (S8, requirement).
//
// DVA kroky, jeden kontrakt:
//  1. INSERT ... ON CONFLICT (key, subject) DO UPDATE ... WHERE expires_at <=
//     now() — kľúč získame buď novým vložením, alebo prevzatím EXPIROVANÉHO
//     záznamu (upsert/refresh = prirodzený purge, žiadny DELETE pred claimom);
//  2. vrátil 0 riadkov → aktívny záznam existuje: SELECT rozlíši
//     in-flight (response_hash NULL) od completed (hash nastavený).
//
// PREČO len `expires_at <= now()` (nie aj `response_hash IS NULL`): podmienka
// hovorí, kedy je starý záznam NA PREVRATIE, a to nezávisí od toho, či už
// skončil. Prídanie `response_hash IS NULL` by expirovaný KOMPLETNÝ kľúč
// zamklo navždy — DO UPDATE by nesplnil WHERE, SELECT by vrátil completed so
// starým hashom a dedup okno by bolo trvalá zámka až do denného purgu
// (DeleteExpired). To je rozpor s TTL 24 h a klienci by po
// okne nedostali nič iné ako 409.
//
// response_hash sa pri prevzatí VYMAZÁ: prevzatý riadok je NOVÝ in-flight
// claim, nie dokončená operácia. Nechať starý hash by znamenalo, že ďalší
// pokus dostane completed s hashom patricím inej odpovedi — klamlivý dôkaz.
//
// Prečo dva kroky a nie jedna data-modifying CTE: DB rozhranie (store.go:157)
// neexponuje Begin, teda repository NESMIE predpokladať transakciu. Dôsledok
// je zdokumentovaný a neškodný: medzi krokmi môže druhý proces expirovaný
// claim osviežiť — dozvieme sa in_flight pre claim, ktorý práve prevzal
// niekto iný. To je spravodlivý verdikt (výherca je ten, kto UPDATOVAL), nie
// strata dát.
//
// expires_at sa počíta z Go hodín (rovnaká kultúra ako Claim vyššie), kým
// podmienka expirácie hodnotí DB hodiny `now()`: autoritou je DB, Go hodiny
// len dodávajú dĺžku okna.
func (r *PgxIdempotencyRepository) TryClaim(ctx context.Context, key, subject, endpoint string,
	ttl time.Duration) (IdempotencyClaim, error) {
	const claimQ = `INSERT INTO idempotency_key ("key", subject, endpoint, response_hash, created_at, expires_at)
		VALUES ($1, $2, $3, NULL, now(), $4)
		ON CONFLICT ("key", subject) DO UPDATE
			SET created_at = now(), expires_at = EXCLUDED.expires_at, endpoint = EXCLUDED.endpoint,
			    response_hash = NULL
			WHERE idempotency_key.expires_at <= now()`
	tag, err := r.db.Exec(ctx, claimQ, key, subject, endpoint, time.Now().Add(ttl))
	if err != nil {
		return IdempotencyClaim{}, fmt.Errorf("store: idempotency_key claim: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return IdempotencyClaim{State: IdempotencyClaimed}, nil
	}

	// Konflikt: kľúč drží aktívny pokus, alebo bol dokončený v okne.
	const stateQ = `SELECT response_hash FROM idempotency_key WHERE "key" = $1 AND subject = $2`
	var hash pgtype.Text
	if sErr := r.db.QueryRow(ctx, stateQ, key, subject).Scan(&hash); sErr != nil {
		// wrapNoRows: riadok zmizol (denný purge) medzi krokmi → ErrNotFound,
		// nie holá pgx.ErrNoRows — jednotný not-found jazyk navonok.
		return IdempotencyClaim{}, fmt.Errorf("store: idempotency_key claim state: %w", wrapNoRows(sErr))
	}
	if !hash.Valid {
		return IdempotencyClaim{State: IdempotencyInFlight}, nil
	}
	return IdempotencyClaim{State: IdempotencyCompleted, ResponseHash: hash.String}, nil
}

func (r *PgxIdempotencyRepository) Get(ctx context.Context, key, subject string) (IdempotencyKey, error) {
	q := selectPrefix + idempotencyCols + " FROM idempotency_key WHERE \"key\" = $1 AND subject = $2"
	return scanIdempotencyKey(r.db.QueryRow(ctx, q, key, subject))
}

func (r *PgxIdempotencyRepository) SetResponse(ctx context.Context, key, subject, responseHash string) error {
	const q = `UPDATE idempotency_key SET response_hash = $3 WHERE "key" = $1 AND subject = $2`
	tag, err := r.db.Exec(ctx, q, key, subject, responseHash)
	if err != nil {
		return fmt.Errorf("store: idempotency_key response: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxIdempotencyRepository) Delete(ctx context.Context, key, subject string) error {
	const q = `DELETE FROM idempotency_key WHERE "key" = $1 AND subject = $2`
	tag, err := r.db.Exec(ctx, q, key, subject)
	if err != nil {
		return fmt.Errorf("store: idempotency_key delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxIdempotencyRepository) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	const q = "DELETE FROM idempotency_key WHERE expires_at <= $1"
	tag, err := r.db.Exec(ctx, q, now)
	if err != nil {
		return 0, fmt.Errorf("store: idempotency_key purge: %w", err)
	}
	return tag.RowsAffected(), nil
}

// DeadLetterRepository — E-17 dead_letter (DLQ, F-310/requirement).
type DeadLetterRepository interface {
	Create(ctx context.Context, dl DeadLetter) error
	Get(ctx context.Context, id pgtype.UUID) (DeadLetter, error)
	// UpdateAttempts — prepis počtu pokusov + dôvodu pri replay/znovupokuse.
	UpdateAttempts(ctx context.Context, id pgtype.UUID, attempts int32, reason string) error
	ListRecent(ctx context.Context, limit int32) ([]DeadLetter, error)
	// Delete — odstráni položku po úspešnom admin replay (POST /admin/dlq/{id}/reprocess).
	Delete(ctx context.Context, id pgtype.UUID) error
}

// PgxDeadLetterRepository — DeadLetterRepository na pgx.
type PgxDeadLetterRepository struct{ db DB }

// NewPgxDeadLetterRepository — DB = pool alebo tx.
func NewPgxDeadLetterRepository(db DB) *PgxDeadLetterRepository {
	return &PgxDeadLetterRepository{db: db}
}

func scanDeadLetter(s rowScanner) (DeadLetter, error) {
	var dl DeadLetter
	err := s.Scan(&dl.ID, &dl.EntityType, &dl.EntityID, &dl.Reason, &dl.Payload, &dl.FailedAt, &dl.Attempts)
	return dl, wrapNoRows(err)
}

func (r *PgxDeadLetterRepository) Create(ctx context.Context, dl DeadLetter) error {
	const q = `INSERT INTO dead_letter (id, entity_type, entity_id, reason, payload, failed_at, attempts)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7)`
	_, err := r.db.Exec(ctx, q, dl.ID, dl.EntityType, dl.EntityID, dl.Reason,
		jsonbParam(dl.Payload), dl.FailedAt, dl.Attempts)
	if err != nil {
		return fmt.Errorf("store: dead_letter insert: %w", err)
	}
	return nil
}

func (r *PgxDeadLetterRepository) Get(ctx context.Context, id pgtype.UUID) (DeadLetter, error) {
	q := selectPrefix + deadLetterCols + " FROM dead_letter WHERE id = $1"
	return scanDeadLetter(r.db.QueryRow(ctx, q, id))
}

func (r *PgxDeadLetterRepository) UpdateAttempts(ctx context.Context, id pgtype.UUID, attempts int32, reason string) error {
	const q = "UPDATE dead_letter SET attempts = $2, reason = $3 WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id, attempts, reason)
	if err != nil {
		return fmt.Errorf("store: dead_letter update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PgxDeadLetterRepository) ListRecent(ctx context.Context, limit int32) ([]DeadLetter, error) {
	q := selectPrefix + deadLetterCols + " FROM dead_letter ORDER BY failed_at DESC, id LIMIT $1"
	rows, err := r.db.Query(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("store: dead_letter list: %w", err)
	}
	defer rows.Close()

	var out []DeadLetter
	for rows.Next() {
		dl, err := scanDeadLetter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, dl)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: dead_letter list iter: %w", err)
	}
	return out, nil
}

func (r *PgxDeadLetterRepository) Delete(ctx context.Context, id pgtype.UUID) error {
	const q = "DELETE FROM dead_letter WHERE id = $1"
	tag, err := r.db.Exec(ctx, q, id)
	if err != nil {
		return fmt.Errorf("store: dead_letter delete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
