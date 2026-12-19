// notification_outbox (000023) — round-trip testy repository (requirement
// F-503). Rovnaký vzor ako repo_tier_state_test.go: každý
// test beží vo vlastnej transakcii s rollbackom (withTx), takže testy sa
// navzájom nevidia a ich poradie je ľubovoľné.
//
// Overuje sa celý životný cyklus fronty doručenia, ktorý je záväzný pre
// retry state machine (D4) a recovery re-send (D2/D3):
//   - InsertOutbox pridelí id a riadok vzniká v stave pending (DDL default),
//   - DueOutbox vracia len riadky s next_attempt_at <= now a v poradí
//     priority ASC, created_at ASC (P1-prvé — recovery poradie),
//   - RecordOutboxAttempt orazítkuje VŠETKY stavové polia jedným UPDATE
//     (pitfall note: žiadny read-modify-write)
//   - MarkOutboxDelivered prepne state + sent_at a je idempotentne guardovaný
//     (druhý pokus na doručenom riadku = ErrNotFound, nie prepis),
//   - OutboxDepth/OldestPendingSeconds = dáta pre gnothective_outbox_depth
//     a admin alert po 6 h (D5); prázdna fronta = 0, nie chyba.
package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// outboxRecord — záznam fronty s explicitnými hodnotami. created_at je
// odvodený z testTime (mikrosekundová presnosť — round-trip by inak nesedel
// na nižších rádoch, rovnako ako v repo_crud_test.go).
func outboxRecord(tier string, priority int32, createdAt time.Time) store.OutboxRecord {
	return store.OutboxRecord{
		CreatedAt:     createdAt,
		Tier:          tier,
		Priority:      priority,
		NextAttemptAt: createdAt,
		Subject:       "gnothective: tier1 — litellm",
		Body:          "čo sa deje: latencia",
		Recipients:    []string{"oncall@example.com", "owner@example.com"},
	}
}

// TestOutboxInsertRoundTrip — insert vráti id a riadok existuje v stave
// pending s DEFAULTmi: attempts=0, state='pending', sent_at NULL,
// last_attempt_at NULL, last_error ” (tabuľka nemá nullable text stĺpce).
func TestOutboxInsertRoundTrip(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		created := testTime(-time.Minute)
		id, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, created))
		if err != nil {
			return err
		}
		if !id.Valid {
			return errors.New("InsertOutbox vrátil neplatné id")
		}

		// due s now = created → riadok je naplánovaný práve teraz, teda due.
		due, err := repo.DueOutbox(ctx, created, 10)
		if err != nil {
			return err
		}
		if len(due) != 1 {
			return errors.New("očakávaný práve 1 due riadok po insert")
		}
		rec := due[0]
		eq(t, "id", rec.ID, id)
		eq(t, "state", rec.State, store.OutboxStatePending)
		eq(t, "tier", rec.Tier, "tier1")
		eq(t, "priority", rec.Priority, int32(0))
		eq(t, "attempts (default)", rec.Attempts, int32(0))
		eq(t, "last_error (default)", rec.LastError, "")
		eq(t, "last_attempt_at (NULL)", rec.LastAttemptAt.Valid, false)
		eq(t, "sent_at (NULL)", rec.SentAt.Valid, false)
		timeEq(t, "created_at", rec.CreatedAt, created)
		timeEq(t, "next_attempt_at", rec.NextAttemptAt, created)
		eq(t, "recipients", len(rec.Recipients), 2)
		eq(t, "recipients[0]", rec.Recipients[0], "oncall@example.com")
		return nil
	})
}

// TestOutboxDueOrderingPriorityThenCreated — poradie čerpania je ZÁVÄZNÉ pre
// recovery re-send (D2/D3): tier1 (priority 0) ide prvé, aj keď vznikol
// neskôr; v rámci tej istej priority rozhoduje created_at ASC.
func TestOutboxDueOrderingPriorityThenCreated(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		anchor := testTime(-time.Hour)

		// Vkladané v zámerne „opačnom" poradí voči očakávanému čerpaniu.
		digest, err := repo.InsertOutbox(ctx, outboxRecord("digest", 2, anchor))
		if err != nil {
			return err
		}
		tier1Newer, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, anchor.Add(10*time.Second)))
		if err != nil {
			return err
		}
		tier1Older, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, anchor))
		if err != nil {
			return err
		}
		tier2, err := repo.InsertOutbox(ctx, outboxRecord("tier2", 1, anchor))
		if err != nil {
			return err
		}

		due, err := repo.DueOutbox(ctx, anchor.Add(time.Minute), 10)
		if err != nil {
			return err
		}
		if len(due) != 4 {
			return errors.New("očakávané 4 due riadky")
		}
		eq(t, "poradie[0] (tier1 najstarší)", due[0].ID, tier1Older)
		eq(t, "poradie[1] (tier1 novší)", due[1].ID, tier1Newer)
		eq(t, "poradie[2] (tier2)", due[2].ID, tier2)
		eq(t, "poradie[3] (digest)", due[3].ID, digest)
		return nil
	})
}

// TestOutboxDueRespectsNextAttemptAndLimit — due vracia LEN riadky s
// next_attempt_at <= now (budúci pokus ešte nečaká na doručenie) a rešpektuje
// limit dávky; dávka NIKDY nesmie vrátiť riadok, ktorý ešte nie je na rade.
func TestOutboxDueRespectsNextAttemptAndLimit(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		now := testTime(0)

		future := outboxRecord("tier1", 0, now.Add(-time.Minute))
		future.NextAttemptAt = now.Add(time.Hour) // ešte nečaká na pokus
		if _, err := repo.InsertOutbox(ctx, future); err != nil {
			return err
		}
		ready := outboxRecord("tier2", 1, now.Add(-2*time.Minute))
		ready.NextAttemptAt = now.Add(-time.Second)
		if _, err := repo.InsertOutbox(ctx, ready); err != nil {
			return err
		}

		due, err := repo.DueOutbox(ctx, now, 10)
		if err != nil {
			return err
		}
		if len(due) != 1 {
			return errors.New("budúci pokus sa nesmie objaviť v due dávke")
		}
		eq(t, "due riadok", due[0].Tier, "tier2")

		limited, err := repo.DueOutbox(ctx, now, 0)
		if err != nil {
			return err
		}
		eq(t, "limit 0 (žiadna dávka)", len(limited), 0)
		return nil
	})
}

// TestOutboxRecordAttemptStampsAllFields — jeden UPDATE orazítkuje VŠETKY
// stavové polia z aktuálneho vstupu (pitfall note): attempts
// next_attempt_at, last_attempt_at aj last_error sa čítajú z jedného zápisu,
// takže neexistuje okno so zmiešanými starými a novými hodnotami.
func TestOutboxRecordAttemptStampsAllFields(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		created := testTime(-2 * time.Minute)
		id, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, created))
		if err != nil {
			return err
		}

		// D4: prvý neúspešný pokus → +30 s.
		attempted := testTime(-time.Minute)
		next := attempted.Add(30 * time.Second)
		if err := repo.RecordOutboxAttempt(ctx, id, 1, next, attempted, "smtp: connection refused"); err != nil {
			return err
		}

		due, err := repo.DueOutbox(ctx, next, 10)
		if err != nil {
			return err
		}
		if len(due) != 1 {
			return errors.New("plánovaný pokus po backoffe nie je due")
		}
		rec := due[0]
		eq(t, "attempts", rec.Attempts, int32(1))
		eq(t, "last_error", rec.LastError, "smtp: connection refused")
		eq(t, "state (ostáva pending)", rec.State, store.OutboxStatePending)
		timeEq(t, "next_attempt_at", rec.NextAttemptAt, next)
		timeEq(t, "last_attempt_at", rec.LastAttemptAt.Time, attempted)
		return nil
	})
}

// TestOutboxRecordAttemptGuardedByPending — guard `state = 'pending'`:
// doručený riadok sa už nepokúša znovu (ErrNotFound), takže oneskorený pokus
// nemôže prepísať čas doručenia ani vrátiť riadok do fronty.
func TestOutboxRecordAttemptGuardedByPending(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		id, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, testTime(-time.Minute)))
		if err != nil {
			return err
		}
		if err := repo.MarkOutboxDelivered(ctx, id, testTime(0)); err != nil {
			return err
		}
		err = repo.RecordOutboxAttempt(ctx, id, 2, testTime(time.Hour), testTime(0), "too late")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("pokus na doručenom riadku: got %v, want store.ErrNotFound", err)
		}
		return nil
	})
}

// TestOutboxMarkDeliveredIdempotentGuard — doručenie sa zapíše PRÁVE RAZ:
// druhý MarkOutboxDelivered vracia ErrNotFound a nemení sent_at (žiadny tichý
// prepis času doručenia = žiadny posun admin alertu).
func TestOutboxMarkDeliveredIdempotentGuard(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		id, err := repo.InsertOutbox(ctx, outboxRecord("tier2", 1, testTime(-time.Minute)))
		if err != nil {
			return err
		}
		sentAt := testTime(0)
		if err := repo.MarkOutboxDelivered(ctx, id, sentAt); err != nil {
			return err
		}
		err = repo.MarkOutboxDelivered(ctx, id, testTime(time.Minute))
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("druhé doručenie: got %v, want store.ErrNotFound", err)
		}

		// doručený riadok už nie je due (state != pending)
		due, err := repo.DueOutbox(ctx, testTime(time.Hour), 10)
		if err != nil {
			return err
		}
		eq(t, "doručený riadok nie je due", len(due), 0)
		return nil
	})
}

// TestOutboxMarkFailedWritesState — trvalé zlyhanie (D4): state = 'failed' +
// last_attempt_at + last_error v JEDNOM UPDATE. Na rozdiel od doručenia sa
// NENASTAVUJE sent_at (ostáva NULL = „nebolo doručené") a attempts sa NEMENÍ
// (trvalá chyba ukončuje retry reťazec, nie ďalší pokus). Overené priamym
// readom riadku aj tým, že failed riadok už nie je due (state != pending).
func TestOutboxMarkFailedWritesState(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		id, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, testTime(-time.Minute)))
		if err != nil {
			return err
		}
		attempted := testTime(0)
		reason := "smtp permanent [550]: mailbox unavailable"
		if err := repo.MarkOutboxFailed(ctx, id, attempted, reason); err != nil {
			return err
		}

		// Priamy read skutočného stavu riadku v DB (nie len návratovej hodnoty).
		var state, lastError string
		var attempts int32
		var sentAtNull, lastAttemptAtNull bool
		var lastAttemptAt time.Time
		if err := db.QueryRow(ctx,
			"SELECT state, last_error, attempts, sent_at IS NULL, last_attempt_at IS NULL, last_attempt_at "+
				"FROM notification_outbox WHERE id = $1", id).
			Scan(&state, &lastError, &attempts, &sentAtNull, &lastAttemptAtNull, &lastAttemptAt); err != nil {
			return err
		}
		eq(t, "state (failed)", state, store.OutboxStateFailed)
		eq(t, "last_error", lastError, reason)
		eq(t, "attempts (nezmenené)", attempts, int32(0))
		eq(t, "sent_at (NULL)", sentAtNull, true)
		if !lastAttemptAtNull {
			timeEq(t, "last_attempt_at", lastAttemptAt, attempted)
		} else {
			return errors.New("last_attempt_at má byť nastavený, nie NULL")
		}

		// failed riadok už nie je due (guard state='pending' v DueOutbox).
		due, err := repo.DueOutbox(ctx, testTime(time.Hour), 10)
		if err != nil {
			return err
		}
		eq(t, "failed riadok nie je due", len(due), 0)
		return nil
	})
}

// TestOutboxMarkFailedGuardedByPending — guard `state = 'pending'`: (1) failed
// na DORUČENOM riadku = ErrNotFound (oneskorený pokus nesmie prepísať konečný
// stav) a (2) DRUHÝ failed na už-failed riadku = tiež ErrNotFound (idempotencia
// — žiadny prepis času ani dôvodu, rovnaká úvaha ako MarkOutboxDelivered).
func TestOutboxMarkFailedGuardedByPending(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)

		// (1) failed na doručenom riadku = ErrNotFound.
		deliveredID, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, testTime(-time.Minute)))
		if err != nil {
			return err
		}
		if err := repo.MarkOutboxDelivered(ctx, deliveredID, testTime(0)); err != nil {
			return err
		}
		err = repo.MarkOutboxFailed(ctx, deliveredID, testTime(time.Hour), "too late")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("failed na doručenom riadku: got %v, want store.ErrNotFound", err)
		}

		// (2) druhý failed na už-failed riadku = ErrNotFound.
		failedID, err := repo.InsertOutbox(ctx, outboxRecord("tier2", 1, testTime(-time.Minute)))
		if err != nil {
			return err
		}
		if err := repo.MarkOutboxFailed(ctx, failedID, testTime(0), "prvý dôvod"); err != nil {
			return err
		}
		err = repo.MarkOutboxFailed(ctx, failedID, testTime(time.Hour), "druhý dôvod")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("druhý failed na failed riadku: got %v, want store.ErrNotFound", err)
		}
		return nil
	})
}

// TestOutboxDepthAndOldestPending — dáta pre gnothective_outbox_depth a admin
// alert po 6 h (D5): depth = LEN pending riadky (doručené sa nerátajú) a
// oldest = vek najstaršieho pending riadku z injektovanej kotvy času.
func TestOutboxDepthAndOldestPending(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		now := testTime(0)

		// kotva: pred týmto testom mohli v schéme ostať riadky z iných
		// testov? Nie — withTx rollbackuje; napriek tomu meriame DELTU, aby
		// test nezávisel od absolútneho stavu tabuľky.
		baseDepth, err := repo.OutboxDepth(ctx)
		if err != nil {
			return err
		}

		oldest := outboxRecord("tier1", 0, now.Add(-7*time.Hour))
		oldest.NextAttemptAt = now.Add(-time.Hour)
		oldestID, err := repo.InsertOutbox(ctx, oldest)
		if err != nil {
			return err
		}
		fresh := outboxRecord("digest", 2, now.Add(-time.Minute))
		fresh.NextAttemptAt = now
		if _, err := repo.InsertOutbox(ctx, fresh); err != nil {
			return err
		}
		// doručený riadok sa do depth NESMIE počítať
		done := outboxRecord("tier2", 1, now.Add(-2*time.Hour))
		done.NextAttemptAt = now.Add(-2 * time.Hour)
		doneID, err := repo.InsertOutbox(ctx, done)
		if err != nil {
			return err
		}
		if err := repo.MarkOutboxDelivered(ctx, doneID, now); err != nil {
			return err
		}

		depth, err := repo.OutboxDepth(ctx)
		if err != nil {
			return err
		}
		eq(t, "depth (delta = 2 pending)", depth-baseDepth, 2)

		secs, err := repo.OldestPendingSeconds(ctx, now)
		if err != nil {
			return err
		}
		// 7 h = 25200 s; tolerancia len na mikrosekundové zaokrúhlenie.
		if secs < 25199 || secs > 25201 {
			t.Fatalf("oldest pending = %f s, očakávané ~25200 s (7 h)", secs)
		}
		_ = oldestID
		return nil
	})
}

// TestOutboxDepthEmptyIsZero — prázdna fronta = 0 (a 0 sekúnd), NIE chyba:
// „nič nečaká" je merateľný stav (rovnaká úvaha ako prázdny digest v requirement).
// Beží vo vlastnej transakcii, ktorú pred meraním vyprázdni.
func TestOutboxDepthEmptyIsZero(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		if _, err := db.Exec(ctx, "DELETE FROM notification_outbox"); err != nil {
			return err
		}
		depth, err := repo.OutboxDepth(ctx)
		if err != nil {
			return err
		}
		eq(t, "depth (prázdna fronta)", depth, 0)
		secs, err := repo.OldestPendingSeconds(ctx, testTime(0))
		if err != nil {
			return err
		}
		eq(t, "oldest (prázdna fronta)", secs, 0.0)
		return nil
	})
}

// TestOutboxTierCheckRejectsUnknown — CHECK na tier (tier1|tier2|digest) je
// vynútené v DB: neznáma hodnota padá na vpise, nie sa ticho hromadí.
func TestOutboxTierCheckRejectsUnknown(t *testing.T) {
	withTxWantErr(t, "notification_outbox_tier_check", func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		_, err := repo.InsertOutbox(ctx, outboxRecord("tier9", 0, testTime(0)))
		return err
	})
}

// TestOutboxEmptyRecipientsIsEmptyArrayNotNull — NOT NULL text[] s DEFAULT
// '{}': správa bez príjemcu drží prázdne pole, NIE NULL (čítanie nemá dve
// „prázdne" hodnoty; konvencia 000022 pre textové stĺpce).
func TestOutboxEmptyRecipientsIsEmptyArrayNotNull(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		rec := outboxRecord("digest", 2, testTime(-time.Minute))
		rec.Recipients = nil // nil → prázdne pole (textArrayParam)
		id, err := repo.InsertOutbox(ctx, rec)
		if err != nil {
			return err
		}
		var isNull bool
		if err := db.QueryRow(ctx,
			"SELECT recipients IS NULL FROM notification_outbox WHERE id = $1", id).Scan(&isNull); err != nil {
			return err
		}
		eq(t, "recipients IS NULL", isNull, false)

		due, err := repo.DueOutbox(ctx, testTime(0), 10)
		if err != nil {
			return err
		}
		if len(due) != 1 {
			return errors.New("očakávaný 1 due riadok")
		}
		eq(t, "recipients (prázdne pole)", len(due[0].Recipients), 0)
		return nil
	})
}

// TestOutboxClaimOrderPriorityThenCreated — claim vracia poradie priority ASC,
// created_at ASC (D2): rovnaké poradie ako DueOutbox, lebo ClaimOutbox triedi
// výsledok v Go rovnakým kľúčom (UPDATE…RETURNING poradie negarantuje —
// repo_notification_outbox.go:185). Vkladané zámerne „opačne" voči čerpaniu.
func TestOutboxClaimOrderPriorityThenCreated(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		anchor := testTime(-time.Hour)

		digest, err := repo.InsertOutbox(ctx, outboxRecord("digest", 2, anchor))
		if err != nil {
			return err
		}
		tier1Newer, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, anchor.Add(10*time.Second)))
		if err != nil {
			return err
		}
		tier1Older, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, anchor))
		if err != nil {
			return err
		}
		tier2, err := repo.InsertOutbox(ctx, outboxRecord("tier2", 1, anchor))
		if err != nil {
			return err
		}

		// now = anchor+minute: všetky riadky sú due (next_attempt_at = created_at <= now).
		claim, err := repo.ClaimOutbox(ctx, anchor.Add(time.Minute), time.Minute, 10)
		if err != nil {
			return err
		}
		if len(claim) != 4 {
			return errors.New("očakávané 4 claim riadky")
		}
		eq(t, "poradie[0] (tier1 najstarší)", claim[0].ID, tier1Older)
		eq(t, "poradie[1] (tier1 novší)", claim[1].ID, tier1Newer)
		eq(t, "poradie[2] (tier2)", claim[2].ID, tier2)
		eq(t, "poradie[3] (digest)", claim[3].ID, digest)
		return nil
	})
}

// TestOutboxClaimRespectsLimit — claim rešpektuje limit dávky: zo seed n > limit
// vráti práve `limit` riadkov a sú to tie najvyššie prioritné / najstaršie (z D2
// poradia); zvyšok ostáva vo fronte (claim ho len rezervoval, neodoberal).
func TestOutboxClaimRespectsLimit(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		now := testTime(0)

		const seedN = 5
		// Všetky riadky sú due pri `now`: created_at (a tým aj next_attempt_at z
		// outboxRecord) leží v minulosti (-5s..-1s) a rastie pre D2 poradie.
		for i := 0; i < seedN; i++ {
			created := now.Add(-time.Duration(seedN-i) * time.Second)
			if _, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, created)); err != nil {
				return err
			}
		}

		claim, err := repo.ClaimOutbox(ctx, now, time.Hour, 2)
		if err != nil {
			return err
		}
		eq(t, "claim limit (2 z 5)", len(claim), 2)

		due, err := repo.DueOutbox(ctx, now.Add(time.Hour), 10) // po lease expirácii všetky due
		if err != nil {
			return err
		}
		eq(t, "po expirácii lease due všetkých 5", len(due), seedN)
		return nil
	})
}

// TestOutboxClaimLeaseStamp — claim posunie next_attempt_at na now+lease: hneď
// po claimu riadok už NIE je due (iný worker ho pri `now` nevidí), ale pri
// now+lease je due znovu (lease expirovala → self-healing bez recovery kódu).
func TestOutboxClaimLeaseStamp(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		now := testTime(0)
		lease := time.Hour

		id, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, now))
		if err != nil {
			return err
		}

		claim, err := repo.ClaimOutbox(ctx, now, lease, 10)
		if err != nil {
			return err
		}
		if len(claim) != 1 {
			return errors.New("očakávaný práve 1 claim riadok")
		}
		timeEq(t, "next_attempt_at == now+lease", claim[0].NextAttemptAt, now.Add(lease))

		// NOT due at now: lease push vykázal riadok z due množiny
		dueNow, err := repo.DueOutbox(ctx, now, 10)
		if err != nil {
			return err
		}
		eq(t, "po claimu nie je due (now)", len(dueNow), 0)

		// due again at now+lease: lease expirovala → riadok sa vracia do fronty
		dueAfter, err := repo.DueOutbox(ctx, now.Add(lease), 10)
		if err != nil {
			return err
		}
		if len(dueAfter) != 1 {
			return errors.New("po expirácii lease očakávaný 1 due riadok")
		}
		eq(t, "due po expirácii je ten istý riadok", dueAfter[0].ID, id)
		return nil
	})
}

// TestOutboxClaimKeepsStatePending — claim NEMENÍ stav: po claimu ostáva riadok
// 'pending', takže sa stále počíta do OutboxDepth aj OldestPendingSeconds (claim
// len rezervuje slot, nie doručuje). Overené cez depth-deltu pred/po claimu a
// priamym readom state/attempts z riadku (claim ich nesmie zmeniť).
func TestOutboxClaimKeepsStatePending(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		now := testTime(0)

		baseDepth, err := repo.OutboxDepth(ctx)
		if err != nil {
			return err
		}

		id, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, now))
		if err != nil {
			return err
		}

		claim, err := repo.ClaimOutbox(ctx, now, time.Hour, 10)
		if err != nil {
			return err
		}
		if len(claim) != 1 {
			return errors.New("očakávaný práve 1 claim riadok")
		}
		eq(t, "stav ostáva pending", claim[0].State, store.OutboxStatePending)

		// depth sa po claimu NEMENÍ (claim-covered): insertion stále pending
		depth, err := repo.OutboxDepth(ctx)
		if err != nil {
			return err
		}
		eq(t, "depth pred == po claim (claim-covered)", depth, baseDepth+1)

		var state string
		var attempts int32
		if err := db.QueryRow(ctx,
			"SELECT state, attempts FROM notification_outbox WHERE id = $1", id).Scan(&state, &attempts); err != nil {
			return err
		}
		eq(t, "riadok po claimu je pending", state, store.OutboxStatePending)
		eq(t, "attempts po claimu nezmenené", attempts, int32(0))
		return nil
	})
}

// TestOutboxClaimSkipsNonPending — claim ignoruje nepending riadky: doručený
// riadok (MarkOutboxDelivered) sa nikdy neoclaimuje, ani keď by inak spĺňal
// next_attempt_at <= now (guard state='pending' v claim SELECTe:160).
func TestOutboxClaimSkipsNonPending(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		now := testTime(0)

		// doručený riadok: starý created_at, ale state = delivered
		deliveredID, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, now.Add(-time.Minute)))
		if err != nil {
			return err
		}
		if err := repo.MarkOutboxDelivered(ctx, deliveredID, now); err != nil {
			return err
		}

		// jeden pending riadok
		pendingID, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, now))
		if err != nil {
			return err
		}

		claim, err := repo.ClaimOutbox(ctx, now, time.Hour, 10)
		if err != nil {
			return err
		}
		eq(t, "claim len pending riadky", len(claim), 1)
		eq(t, "claim ignoroval doručený", claim[0].ID, pendingID)
		return nil
	})
}

// TestOutboxReclaimAfterLeaseExpiry — po expirácii lease ten istý riadok vráti
// druhý ClaimOutbox: next_attempt_at (== now+lease) je pri now+lease zase due,
// takže claim ho znova vezme (crash self-healing: žiadne recovery kódy, len lease).
// Medzipokres: druhý claim hneď pri `now` nevráti nič (lease stále aktívna).
func TestOutboxReclaimAfterLeaseExpiry(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		now := testTime(0)
		lease := time.Hour

		id, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, now))
		if err != nil {
			return err
		}

		first, err := repo.ClaimOutbox(ctx, now, lease, 10)
		if err != nil {
			return err
		}
		if len(first) != 1 {
			return errors.New("prvý claim vráti práve 1")
		}

		// druhý claim hneď po now: riadok už nie je due (lease aktívna)
		second, err := repo.ClaimOutbox(ctx, now, lease, 10)
		if err != nil {
			return err
		}
		eq(t, "druhý claim pri now nevráti nič (lease aktívna)", len(second), 0)

		// claim pri now+lease: lease expirovala → riadok znova due → znova claim
		third, err := repo.ClaimOutbox(ctx, now.Add(lease), lease, 10)
		if err != nil {
			return err
		}
		if len(third) != 1 {
			return errors.New("claim po expirácii vráti práve 1")
		}
		eq(t, "claim po expirácii je ten istý riadok", third[0].ID, id)
		return nil
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
