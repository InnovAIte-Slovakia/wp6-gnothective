// DB testy TryClaim — plná sémantika dedup okna Idempotency-Key (S8, requirement
// §2 E-15, tabuľa idempotency_key z
// migrácie 000016).
//
// TryClaim rozlišuje TRI stavy, ktoré nad E-15 existujú len ako kombinácia
// (response_hash NULL / nenull) × (expires_at minulé / budúce): získaný,
// rozpracovaný, dokončený. API kontrakt (internal/api/idempotency_test.go)
// hrá na fake seam — tento súbor je dôkaz, že SKUTOČNÁ perzistencia hrá
// rovnako. Kde sa nezhodujú, je to drift vrstiev, nie detail.
//
// Expirácia sa nedá nastaviť cez repository (TryClaim vždy píše budúcu
// expiráciu), preto staré stavy nasadzuje seedIdem priamym INSERT-om.
//
// DB testy: testcontainers (main_test.go), skip bez Dockera. Každý test beží
// vo vlastnej transakcii s rollbackom (withTx), teda kľúče sa medzi testami
// nemusia ladiť a zdieľaný pool ostáva čistý.
package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	idemAckEndpoint   = "POST /api/v1/flows/prometheus_node_health/acknowledge"
	idemRearmEndpoint = "POST /api/v1/flows/prometheus_node_health/rearm"
	idemTTL           = time.Hour
)

// seedIdem — nasadí riadok E-15 v stave, ktorý cez repository vytvoriť nevieme
// (mínulá expirácia). responseHash prázdny reťazec = NULL (NULLIF), teda
// in-flight claim. created_at je umelo o 2 h starší, aby bol rozdiel
// created_at vs. refresh viditeľný aj pri manuálnom skúmaní.
func seedIdem(ctx context.Context, db store.DB, key, subject, endpoint, responseHash string,
	expiresAt time.Time) error {
	const q = `INSERT INTO idempotency_key ("key", subject, endpoint, response_hash, created_at, expires_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), now() - interval '2 hours', $5)`
	if _, err := db.Exec(ctx, q, key, subject, endpoint, responseHash, expiresAt); err != nil {
		return fmt.Errorf("seed %s/%s: %w", key, subject, err)
	}
	return nil
}

// countIdemRows — dôkaz, že claim/prídavný pokus nepridal druhý riadok
// (PK (key, subject) je polovica kontraktu E-15).
func countIdemRows(ctx context.Context, db store.DB, key string) (int, error) {
	var n int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM idempotency_key WHERE "key" = $1`, key).Scan(&n); err != nil {
		return 0, fmt.Errorf("count %s: %w", key, err)
	}
	return n, nil
}

// wantState — kontrola stavu + stavom očakávaného hashu (hash sa overuje len ak
// wantHash nie je testovaný independently; tu kvôli jednému miestu hlášky).
func wantState(got store.IdempotencyClaim, want store.IdempotencyClaimState) error {
	if got.State != want {
		return fmt.Errorf("stav = %q, chcelo sa %q", got.State, want)
	}
	return nil
}

// TestIdempotencyTryClaimNewKeyIsClaimed — nový kľúč: claim patrí volajúcemu,
// riadok nesie endpoint, response_hash je NULL (ešte nič neodpovedáme) a
// expirácia sedí na dĺžku okna. Bez tohto testu by sme nevedeli, či TTL vôbec
// putuje do DB.
func TestIdempotencyTryClaimNewKeyIsClaimed(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewRepos(db).Idempotency

		got, err := repo.TryClaim(ctx, "k-new", "subj-a", idemAckEndpoint, idemTTL)
		if err != nil {
			return fmt.Errorf("TryClaim: %w", err)
		}
		if err := wantState(got, store.IdempotencyClaimed); err != nil {
			return err
		}
		if got.ResponseHash != "" {
			return fmt.Errorf("ResponseHash = %q pri novom claimu, chcelo sa prázdne", got.ResponseHash)
		}

		row, err := repo.Get(ctx, "k-new", "subj-a")
		if err != nil {
			return fmt.Errorf("Get: %w", err)
		}
		if row.Endpoint != idemAckEndpoint {
			return fmt.Errorf("endpoint = %q, chcelo sa %q", row.Endpoint, idemAckEndpoint)
		}
		if row.ResponseHash.Valid {
			return fmt.Errorf("response_hash = %q, chcelo sa NULL (claim pred spracovaním)", row.ResponseHash.String)
		}
		// Dôkaz TTL: expirácia je v budúcnosti a sedí na idemTTL s rezervou na
		// Go-vs-DB hodiny (authoritou je DB now(), dĺžku dodáva Go).
		left := time.Until(row.ExpiresAt)
		if left < 50*time.Minute || left > 70*time.Minute {
			return fmt.Errorf("do expirácie ostáva %v, wanted ~%v", left, idemTTL)
		}
		return nil
	})
}

// TestIdempotencyTryClaimWhileInFlightIsSecondState — druhý pokus bez odpovede:
// InFlight, ŽIADNY druhý riadok, endpoint ani expirácia sa neprepísali
// (WHERE neplatil → UPDATE nebehol). Nepísaný endpoint je zámerný: aktívny
// claim patrí prvému volajúcemu a jeho endpoint je to, čo sa reálne spracúva.
func TestIdempotencyTryClaimWhileInFlightIsSecondState(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewRepos(db).Idempotency

		if _, err := repo.TryClaim(ctx, "k-inflight", "subj-a", idemAckEndpoint, idemTTL); err != nil {
			return fmt.Errorf("prvý TryClaim: %w", err)
		}
		first, err := repo.Get(ctx, "k-inflight", "subj-a")
		if err != nil {
			return fmt.Errorf("Get po prvom claime: %w", err)
		}

		got, err := repo.TryClaim(ctx, "k-inflight", "subj-a", idemRearmEndpoint, idemTTL)
		if err != nil {
			return fmt.Errorf("druhý TryClaim: %w", err)
		}
		if err := wantState(got, store.IdempotencyInFlight); err != nil {
			return err
		}
		if got.ResponseHash != "" {
			return fmt.Errorf("ResponseHash = %q pre in-flight, chcelo sa prázdne", got.ResponseHash)
		}

		second, err := repo.Get(ctx, "k-inflight", "subj-a")
		if err != nil {
			return fmt.Errorf("Get po druhom claime: %w", err)
		}
		if second.Endpoint != idemAckEndpoint {
			return fmt.Errorf("aktívny claim prepísal endpoint na %q, chcelo sa %q",
				second.Endpoint, idemAckEndpoint)
		}
		if !second.ExpiresAt.Equal(first.ExpiresAt) {
			return fmt.Errorf("aktívny claim osviežil expiráciu %v → %v, okno sa nesmie predlžovať",
				first.ExpiresAt, second.ExpiresAt)
		}
		n, err := countIdemRows(ctx, db, "k-inflight")
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("riadkov nad kľúčom = %d, chcelo sa 1", n)
		}
		return nil
	})
}

// TestIdempotencyTryClaimAfterCompletedReturnsStoredHash — dokončený kľúč
// v okne: Completed + uložený hash. Hash je to, čo E-15 drží (nie telo) —
// replay tela je requirement a tento test preto merá len hash, nie odpoveď.
func TestIdempotencyTryClaimAfterCompletedReturnsStoredHash(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewRepos(db).Idempotency

		if _, err := repo.TryClaim(ctx, "k-done", "subj-a", idemAckEndpoint, idemTTL); err != nil {
			return fmt.Errorf("TryClaim: %w", err)
		}
		if err := repo.SetResponse(ctx, "k-done", "subj-a", "sha256:hotove"); err != nil {
			return fmt.Errorf("SetResponse: %w", err)
		}

		got, err := repo.TryClaim(ctx, "k-done", "subj-a", idemAckEndpoint, idemTTL)
		if err != nil {
			return fmt.Errorf("TryClaim po dokončení: %w", err)
		}
		if err := wantState(got, store.IdempotencyCompleted); err != nil {
			return err
		}
		if got.ResponseHash != "sha256:hotove" {
			return fmt.Errorf("ResponseHash = %q, chcelo sa uložený hash", got.ResponseHash)
		}
		n, err := countIdemRows(ctx, db, "k-done")
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("riadkov = %d, chcelo sa 1", n)
		}
		return nil
	})
}

// TestIdempotencyTryClaimReclaimsExpiredInFlight — expirovaný in-flight claim
// sa MUSÍ dať prevziať: inak by nedokončený pokus (odpojený klient) zámkoval
// kľúč navždy. Prevzatí = refresh expirácie + prepísaný endpoint.
func TestIdempotencyTryClaimReclaimsExpiredInFlight(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewRepos(db).Idempotency
		if err := seedIdem(ctx, db, "k-exp", "subj-a", idemAckEndpoint, "", testTime(-time.Hour)); err != nil {
			return err
		}

		got, err := repo.TryClaim(ctx, "k-exp", "subj-a", idemRearmEndpoint, idemTTL)
		if err != nil {
			return fmt.Errorf("TryClaim na expirovanom: %w", err)
		}
		if err := wantState(got, store.IdempotencyClaimed); err != nil {
			return err
		}

		row, err := repo.Get(ctx, "k-exp", "subj-a")
		if err != nil {
			return fmt.Errorf("Get po prevzatí: %w", err)
		}
		if row.Endpoint != idemRearmEndpoint {
			return fmt.Errorf("endpoint = %q, prevzatie malo prepísať na %q", row.Endpoint, idemRearmEndpoint)
		}
		if time.Until(row.ExpiresAt) <= 0 {
			return fmt.Errorf("prevzatý claim má expiráciu %v v minulosti, okno sa neosviežilo", row.ExpiresAt)
		}
		n, err := countIdemRows(ctx, db, "k-exp")
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("riadkov = %d, chcelo sa 1 (prevzatie nie je vložený druhý riadok)", n)
		}
		return nil
	})
}

// TestIdempotencyTryClaimReclaimsExpiredCompletedAndClearsHash — REGRESNÝ test
// na podmienku prevzatia. E-15 s nastaveným hashom a MINULOU expiráciou sa MUSÍ
// dať znova claimnúť (okno 24 h vypršalo) a starý hash MUSÍ zmiznúť: prevzatý
// riadok je nový in-flight claim, nie dokončená operácia.
//
// Pôvodná podmienka (`response_hash IS NULL AND expires_at <= now()`) by tu
// vrátila Completed so hashom patricím inej, dávno prečítanej odpovedi a kľúč
// by bol zamknutý až do purgu. Práve preto tento test existuje.
func TestIdempotencyTryClaimReclaimsExpiredCompletedAndClearsHash(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewRepos(db).Idempotency
		if err := seedIdem(ctx, db, "k-expdone", "subj-a", idemAckEndpoint, "sha256:stara-odpoved",
			testTime(-time.Hour)); err != nil {
			return err
		}

		got, err := repo.TryClaim(ctx, "k-expdone", "subj-a", idemAckEndpoint, idemTTL)
		if err != nil {
			return fmt.Errorf("TryClaim na expirovanom completed: %w", err)
		}
		if err := wantState(got, store.IdempotencyClaimed); err != nil {
			return err
		}
		if got.ResponseHash != "" {
			return fmt.Errorf("prevzatie vrátil starý hash %q, chcelo sa prázdne", got.ResponseHash)
		}

		row, err := repo.Get(ctx, "k-expdone", "subj-a")
		if err != nil {
			return fmt.Errorf("Get po prevzatí: %w", err)
		}
		if row.ResponseHash.Valid {
			return fmt.Errorf("response_hash = %q, prevzatie ho malo vymazať", row.ResponseHash.String)
		}

		// Ďalší pokus už je klasický in-flight — teda riadok sa správa ako
		// nový claim a nie ako zbytok po tej starej odpovedi.
		again, err := repo.TryClaim(ctx, "k-expdone", "subj-a", idemAckEndpoint, idemTTL)
		if err != nil {
			return fmt.Errorf("TryClaim po prevzatí: %w", err)
		}
		return wantState(again, store.IdempotencyInFlight)
	})
}

// TestIdempotencyTryClaimIsScopedToSubject — PK je (key, subject): tentýž
// kľúč od dvoch subjektov sú DVE operácie. Bez tohto by dedup okno zlučovalo
// operátora A a B a jednému by zjedlo mutáciu (E-15 §2).
func TestIdempotencyTryClaimIsScopedToSubject(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewRepos(db).Idempotency

		for _, subject := range []string{"operater-a", "operater-b"} {
			got, err := repo.TryClaim(ctx, "k-shared", subject, idemAckEndpoint, idemTTL)
			if err != nil {
				return fmt.Errorf("TryClaim %s: %w", subject, err)
			}
			if err := wantState(got, store.IdempotencyClaimed); err != nil {
				return fmt.Errorf("%s: %w", subject, err)
			}
		}
		n, err := countIdemRows(ctx, db, "k-shared")
		if err != nil {
			return err
		}
		if n != 2 {
			return fmt.Errorf("riadkov nad kľúčom = %d, chcelo sa 2 (subjekt je súčasť kľúča)", n)
		}

		// Dokončenie jedného subjektu nesmie meniť stav druhého.
		if err := repo.SetResponse(ctx, "k-shared", "operater-a", "sha256:a"); err != nil {
			return fmt.Errorf("SetResponse: %w", err)
		}
		got, err := repo.TryClaim(ctx, "k-shared", "operater-b", idemAckEndpoint, idemTTL)
		if err != nil {
			return fmt.Errorf("TryClaim operater-b: %w", err)
		}
		return wantState(got, store.IdempotencyInFlight)
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
