// Ready-to-deliver smoke (requirement, S4; impl-plan S4 bod 2, GPT S-14
// exit kritérium: „outbox funguje, ready-to-deliver").
//
// Na rozdiel od repo_notification_outbox_test.go tento test NEROZDEĽUJE
// životný cyklus na izolované operácie: prejde ho CELÝ v jednom behu a na
// REÁLNEJ schéme (testcontainers postgres, migrácia v23) — insert → due →
// attempt (D4 plán) → due po backoffe → delivered → už nie due. Tým dokazuje
// presne to, čo M4a sľubuje: fronta doručenia je pripravená a správanie je
// konzistentné naprieč migráciou (v23), takže ju M4b len napojí na transport.
//
// Čas: kotvy sú odvodené od testTime (main_test.go) — žiadne čakanie ani
// systémový čas; backoff sa dokazuje posunom kotvy, nie spánkom.
//
// Súbor je ZÁMERNE samostatný (nie ďalšia položka v repo_*_test.go): smoke má
// vlastné zlyhanie („fronta nie je priechodná") a vlastný skip bez Dockera —
// test s iným druhom tvrdenia si drží vlastný menný priestor (pitfall note
// rodiny: kolízia mien testov sa rieši rozdelením, nie premenovaním na dvojča).
package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// smokeDueRow — riadok fronty s explicitným created_at (mikrosekundová
// presnosť round-tripu je dôvod, prečo čas pochádza z testTime).
func smokeDueRow(tier string, priority int32, createdAt time.Time) store.OutboxRecord {
	return store.OutboxRecord{
		CreatedAt:     createdAt,
		Tier:          tier,
		Priority:      priority,
		NextAttemptAt: createdAt,
		Subject:       "gnothective: " + tier + " — ready-to-deliver smoke",
		Body:          "telo",
		Recipients:    []string{"oncall@example.com"},
	}
}

// TestOutboxReadyToDeliverSmoke — plný round trip fronty doručenia nad
// migráciou:
//
//  1. zaradenie troch správ (tier1/tier2/digest) je IDEMPOTENTNÉ voči
//     čítaniu: práve vložené riadky sú hneď due (next_attempt_at = created_at),
//  2. due dávka je P1-prvá a rešpektuje limit (D2 + batch strop),
//  3. zlyhaný pokus sa zapíše jedným UPDATE a riadok sa vráti do due až po
//     svojom plánovanom čase (D4) — medzitým NIE JE due (žiadny predčasný
//     retry),
//  4. doručenie prepne riadok a vyradí ho z due NAVŽDY; súčet doručených
//     sa rovná súčtu vložených (žiadna strata, žiadny duplicitný řádek).
func TestOutboxReadyToDeliverSmoke(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		now := testTime(0)

		// --- 1) zaradenie: tři správy, všechny hneď due ---------------------
		older := now.Add(-2 * time.Minute)
		tier1Older, err := repo.InsertOutbox(ctx, smokeDueRow("tier1", 0, older))
		if err != nil {
			return err
		}
		tier2, err := repo.InsertOutbox(ctx, smokeDueRow("tier2", 1, older.Add(time.Second)))
		if err != nil {
			return err
		}
		digest, err := repo.InsertOutbox(ctx, smokeDueRow("digest", 2, older.Add(2*time.Second)))
		if err != nil {
			return err
		}
		if !tier1Older.Valid || !tier2.Valid || !digest.Valid {
			return errors.New("insert nevrátil id pre každý riadok")
		}

		due, err := repo.DueOutbox(ctx, now, 10)
		if err != nil {
			return err
		}
		if len(due) != 3 {
			return errors.New("práve vložené riadky musia byť hneď due (ready-to-deliver)")
		}

		// --- 2) due poradie = P1-prvé, limit drží dávku ---------------------
		eq(t, "due[0] (tier1)", due[0].ID, tier1Older)
		eq(t, "due[1] (tier2)", due[1].ID, tier2)
		eq(t, "due[2] (digest)", due[2].ID, digest)

		limited, err := repo.DueOutbox(ctx, now, 2)
		if err != nil {
			return err
		}
		eq(t, "limit 2 (batch strop)", len(limited), 2)
		eq(t, "limit 2: prvý riadok je stále P1", limited[0].ID, tier1Older)

		// --- 3) zlyhaný pokus → plán +30 s, riadok NIE JE due pred ním ------
		attempted := now
		next := attempted.Add(30 * time.Second)
		if err := repo.RecordOutboxAttempt(ctx, tier1Older, 1, next, attempted,
			"smtp: connection refused"); err != nil {
			return err
		}
		beforePlan, err := repo.DueOutbox(ctx, attempted.Add(29*time.Second), 10)
		if err != nil {
			return err
		}
		eq(t, "pred plánom nie je riadok due", len(beforePlan), 2)

		atPlan, err := repo.DueOutbox(ctx, next, 10)
		if err != nil {
			return err
		}
		eq(t, "v čase plánu je riadok due", len(atPlan), 3)

		// --- 4) recovery: doručiť všetko, fronta sa vyprázdni -----------------
		if err := repo.MarkOutboxDelivered(ctx, tier1Older, next); err != nil {
			return err
		}
		if err := repo.MarkOutboxDelivered(ctx, tier2, next); err != nil {
			return err
		}
		if err := repo.MarkOutboxDelivered(ctx, digest, next); err != nil {
			return err
		}

		after, err := repo.DueOutbox(ctx, next.Add(24*time.Hour), 10)
		if err != nil {
			return err
		}
		eq(t, "po doručení je due prázdne (žiadny re-attempt)", len(after), 0)

		depth, err := repo.OutboxDepth(ctx)
		if err != nil {
			return err
		}
		eq(t, "hĺbka fronty po doručení (delta)", depth, 0)
		return nil
	})
}

// TestOutboxReadyToDeliverMigrationV23 — fronta funguje nad PRÁVE tou schémou,
// ktorú migrácia vytvorila: stĺpce, CHECK a index na stave sú prítomné (M4b
// napojí transport na tento tvar, nie na predpoklad). Test je záměrně úzký:
// overuje existenciu kontraktu v schéme, nie ďalšiu kópiu CRUD testov.
func TestOutboxReadyToDeliverMigrationV23(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		// Not-null stĺpce fronty (payload nesmie byť nullable: čítanie by
		// malo dve „prázdne" hodnoty — konvence 000022).
		rows, err := db.Query(ctx, `SELECT column_name, is_nullable, data_type
			FROM information_schema.columns
			WHERE table_name = 'notification_outbox'
			ORDER BY column_name`)
		if err != nil {
			return err
		}
		defer rows.Close()
		cols := map[string]string{}
		nullable := map[string]string{}
		for rows.Next() {
			var name, isNullable, dataType string
			if err := rows.Scan(&name, &isNullable, &dataType); err != nil {
				return err
			}
			cols[name] = dataType
			nullable[name] = isNullable
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, want := range []string{"id", "created_at", "tier", "priority", "state",
			"attempts", "next_attempt_at", "last_attempt_at", "sent_at", "last_error",
			"subject", "body", "recipients"} {
			if _, ok := cols[want]; !ok {
				return errors.New("notification_outbox nemá stĺpec " + want)
			}
		}
		for _, notNull := range []string{"id", "created_at", "tier", "priority", "state",
			"attempts", "next_attempt_at", "subject", "body", "recipients"} {
			if nullable[notNull] != "NO" {
				return errors.New("stĺpec " + notNull + " musí byť NOT NULL (payload fronty)")
			}
		}
		// Drain scan index musí existovať — bez neho je čerpanie fronty
		// sekvenčný scan pri každom ticku.
		var idxCount int
		if err := db.QueryRow(ctx, `SELECT count(*) FROM pg_indexes
			WHERE tablename = 'notification_outbox' AND indexdef ILIKE '%state%priority%created_at%'`).
			Scan(&idxCount); err != nil {
			return err
		}
		if idxCount == 0 {
			return errors.New("chýba index (state, priority, created_at) pre čerpanie fronty")
		}
		return nil
	})
}

// TestOutboxDeadLetterStateMigrationV41 — schéma 000041 (D2, review finding)
// stĺpec dead_lettered_at existuje (nullable timestamptz) a CHECK povolí nový
// stav dead_letter, ale NEPOVOLÍ neznámy stav (bounded množina zostáva
// vynútená na vpise). Overuje sa priamo DDL, nie ďalšia kópia CRUD testov.
func TestOutboxDeadLetterStateMigrationV41(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		var dataType, isNullable string
		if err := db.QueryRow(ctx, `SELECT data_type, is_nullable
			FROM information_schema.columns
			WHERE table_name = 'notification_outbox' AND column_name = 'dead_lettered_at'`).
			Scan(&dataType, &isNullable); err != nil {
			return errors.New("chýba stĺpec dead_lettered_at (000041): " + err.Error())
		}
		eq(t, "dead_lettered_at typ", dataType, "timestamp with time zone")
		eq(t, "dead_lettered_at nullable (NULL = nikdy)", isNullable, "YES")

		// Nový stav prejde CHECK constraintom…
		if _, err := db.Exec(ctx, `INSERT INTO notification_outbox
			(tier, priority, next_attempt_at, state, dead_lettered_at)
			VALUES ('tier1', 0, now(), 'dead_letter', now())`); err != nil {
			return errors.New("CHECK nepovolil state='dead_letter' (000041): " + err.Error())
		}
		// …a neznámy stav ostáva odmietnutý (bounded množina).
		if _, err := db.Exec(ctx, `INSERT INTO notification_outbox
			(tier, priority, next_attempt_at, state)
			VALUES ('tier1', 0, now(), 'dead_letter_typo')`); err == nil {
			return errors.New("CHECK povolil neznámy state — bounded množina sa stratila")
		}
		return nil
	})
}

// TestOutboxDeadLetterSmoke — MarkOutboxDeadLetter nad reálnou schémou (D2,
// review finding): jeden UPDATE stampne state, dead_lettered_at
// last_attempt_at, last_error aj attempts; riadok opustí due frontu a hĺbku;
// dead-letter count ho vidí; druhý prechod je ErrNotFound (guard
// state='pending' — terminálny stav sa neprepíše).
func TestOutboxDeadLetterSmoke(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOutboxRepository(db)
		now := testTime(0)

		id, err := repo.InsertOutbox(ctx, smokeDueRow("tier1", 0, now))
		if err != nil {
			return err
		}
		if err := repo.MarkOutboxDeadLetter(ctx, id, 5, now, "smtp: dial i/o timeout"); err != nil {
			return err
		}
		// Terminálny stav opustil frontu: žiadne due, hĺbka 0, count 1.
		due, err := repo.DueOutbox(ctx, now.Add(time.Hour), 10)
		if err != nil {
			return err
		}
		eq(t, "dead-letter riadok nie je due", len(due), 0)
		depth, err := repo.OutboxDepth(ctx)
		if err != nil {
			return err
		}
		eq(t, "hĺbka pending po dead-letteri", depth, 0)
		deadLetters, err := repo.OutboxDeadLetterCount(ctx)
		if err != nil {
			return err
		}
		eq(t, "dead-letter count", deadLetters, 1)

		// Stavové polia sú orazítkované z JEDNÉHO vstupu (pitfall note).
		var (
			state     string
			attempts  int32
			lastErr   string
			at        time.Time
			sentIsNil bool
		)
		if err := db.QueryRow(ctx, `SELECT state, attempts, last_error, dead_lettered_at,
			sent_at IS NULL FROM notification_outbox WHERE id = $1`, id).
			Scan(&state, &attempts, &lastErr, &at, &sentIsNil); err != nil {
			return err
		}
		eq(t, "state", state, store.OutboxStateDeadLetter)
		eq(t, "attempts", attempts, int32(5))
		eq(t, "last_error", lastErr, "smtp: dial i/o timeout")
		eq(t, "dead_lettered_at = čas pokusu", at.Unix(), now.Unix())
		eq(t, "sent_at ostáva NULL", sentIsNil, true)

		// Guard: druhý prechod na terminálnom riadku = ErrNotFound (žiadny prepis).
		if err := repo.MarkOutboxDeadLetter(ctx, id, 6, now.Add(time.Minute), "druhý"); !errors.Is(err, store.ErrNotFound) {
			return errors.New("druhý MarkOutboxDeadLetter nemá vrátiť ErrNotFound (guard state='pending')")
		}
		return nil
	})
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D2: smoke testy — 000041 schéma (dead_lettered_at + CHECK) a MarkOutboxDeadLetter round trip s guardom)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
