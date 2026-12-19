// CT-2: overuje ATOMICKÚ claim operáciu pre notification_outbox.
// ClaimOutbox je JEDEN statement UPDATE … WHERE id IN (SELECT … FOR UPDATE SKIP
// LOCKED) + RETURNING (repo_notification_outbox.go:155-168): pod SELECTom sa
// riadky odomknú a rezervujú (SET next_attempt_at = now+lease) v jednej
// transakčnej snímke, takže druhý súbežný worker (READ COMMITTED) tie isté
// riadky už neuzamkne (SKIP LOCKED) a po commite ich nevidí ako due (visibilidad
// push). Dvaja pracovníci preto NEMÔŽU vrátiť ten istý pending riadok naraz =
// claim je atómicá, žiadny double-claim. lease = 1 h: riadok claimovaný v jednom
// kole už nie je due (next_attempt_at = now+lease > now), takže do testovacieho okna
// znovu nevojde — worker nevolá RecordOutboxAttempt, claim je jediný zásah.
package store_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestOutboxClaimAtomicity — 2 pracovníci × rounds volajú ClaimOutbox na spoločnú
// seeded pending množinu. Zdieľaný je IBA výstupný stav (množina ID per worker,
// zlúčená pod mutexom po wg.Wait) — žiadny zdieľaný *bytes.Buffer ani log
// (pitfall note), žiadne sleep-based flakiness. Start-barrier (release) +
// read-barrier zaručujú, že si OBIDVA vezmú claim súčasne; prekryv ID je potom
// deterministický dôkaz atomicity: ak by claim nebol exkluzívny, ten istý riadok
// by vrátila OBOM (double-claim). lease = 1 h garantuje, že scolumovaný riadok
// počas testu znovu nevojde do due okna.
func TestOutboxClaimAtomicity(t *testing.T) {
	pool := requirePool(t)

	const (
		workers  = 2
		rounds   = 20
		seedRows = 20
		dueLimit = 100
	)
	lease := time.Hour // riadok po claimu nevojde späť do due okna počas celého testu

	// --- seed: N committed pending riadkov (spoločný počiatočný stav) ---
	seedCtx, seedCancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer seedCancel()
	seedRepos := store.NewPgxOutboxRepository(pool)
	seedNow := time.Now().UTC()
	for i := 0; i < seedRows; i++ {
		if _, err := seedRepos.InsertOutbox(seedCtx, store.OutboxRecord{
			CreatedAt: seedNow, Tier: "tier1", Priority: 0, NextAttemptAt: seedNow,
			Subject: fmt.Sprintf("ct2-%d", i), Body: "x", Recipients: []string{"oncall"},
		}); err != nil {
			t.Fatalf("seed outbox row %d: %v", i, err)
		}
	}

	// --- atomic claim: 2 workers × rounds, concurrent ClaimOutbox ---
	var mu sync.Mutex
	seen := make([]map[string]struct{}, workers) // per-worker: ID vrátené z ClaimOutbox
	var wg sync.WaitGroup
	release := make(chan struct{})     // štartovací barrier (obaja claimujú súčasne)
	readBarrier := new(sync.WaitGroup) // garantuje claim-before-merge v round 0
	readBarrier.Add(workers)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make(map[string]struct{})
			repos := store.NewPgxOutboxRepository(pool)
			arrived := false
			// Ak by worker spadol skôr, než stihne barrier (napr. chyba DB), musí
			// uvoľniť počítadlo — inak by druhý worker na Wait() ostal visieť navždy.
			defer func() {
				if !arrived {
					readBarrier.Done()
				}
			}()
			<-release
			for r := 0; r < rounds; r++ {
				// ClaimOutbox = atomický UPDATE…SKIP LOCKED + visibility push: čo vráti,
				// pracovník si rezervoval exkluzívne; žiadny RecordOutboxAttempt simulation.
				claim, err := repos.ClaimOutbox(context.Background(), seedNow, lease, dueLimit)
				if err != nil {
					t.Errorf("worker %d round %d: ClaimOutbox: %v", w, r, err)
					return
				}
				for _, rec := range claim {
					local[rec.ID.String()] = struct{}{}
				}
				// read-barrier (round 0): obaja už claimli súčasne skôr, než ktorýkoľvek
				// zlúči výsledok → deterministický prekryv, nie flaky. Done() MUSÍ
				// predchádzať Wait() (WaitGroup nie je bariéra sama o sebe).
				if r == 0 && !arrived {
					arrived = true
					readBarrier.Done()
					readBarrier.Wait()
				}
				// lease = 1 h: po round 0 už nič nie je due (next_attempt_at = now+lease),
				// takže ďalšie roundy nevrátia riadok → koniec drainu.
				if len(claim) == 0 {
					break
				}
			}
			mu.Lock()
			seen[w] = local
			mu.Unlock()
		}(w)
	}
	close(release)
	wg.Wait()

	// --- overlap: ID vrátené OBOMA workermi = double-claim (MUSÍ byť prázdne) ---
	overlap := make([]string, 0)
	if len(seen[0]) > 0 && len(seen[1]) > 0 {
		for id := range seen[0] {
			if _, ok := seen[1][id]; ok {
				overlap = append(overlap, id)
			}
		}
	}

	// --- atomicita: claim je exkluzívny (SKIP LOCKED + visibility push), preto
	// žiadny riadok nevráti dvom workerom; skip odstránený (#104) — test beží
	// vždy, keď je dostupná DB, ako každá iná store DB test. ---
	if len(overlap) > 0 {
		t.Fatalf("double-claim: %d ID vrátených z ClaimOutbox OBOMA workermi naraz "+
			"(workers=%d, rounds=%d, seed=%d) — claim nie je atómicý (no SKIP LOCKED / visibility push), "+
			"issue #104: %s",
			len(overlap), workers, rounds, seedRows, strings.Join(overlap, ","))
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
