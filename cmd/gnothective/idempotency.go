// idempotency.go — kompozičný koreň: store implementácia seamu
// api.IdempotencyStore (S8, requirement, E-15).
//
// api NESMIE importovať store a store nepozná api (§4.5) — stretávajú
// sa TU. Jediná práca adaptéra je preložiť stav riadku E-15 na stav claimu,
// ktorý definuje konzument (api). Žiadna politika tu nesídli: dĺžku okna,
// mapovanie na HTTP ani to, či sa mutácia zopakuje, rozhoduje api vrstva;
// tu je len preklad a obalenie chyby o kontext.
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// Compile-time kontrola: adaptér plní seam (chýbajúca metóda = chyba kompilácie,
// nie prekvapenie v behu — rovnaká kultúra ako repo kontrol v store/repos.go).
var _ api.IdempotencyStore = idempotencyStore{}

// idempotencyStore — api.IdempotencyStore nad store.IdempotencyRepository
// (E-15). Hodnotový adaptér bez stavu: celý stav drží tabuľa, čo je jediný
// spôsob, akým môže dedup okno prežiť reštart procesu.
type idempotencyStore struct {
	repo store.IdempotencyRepository
}

// Claim — claim nad E-15. Stavové konštanty sa prekladú 1:1, žiadna interpretácia
// navyše; neznámy stav je chyba (tichý default na „claim získaný" by dovolil
// mutáciu v stave, ktorý nepoznám).
func (s idempotencyStore) Claim(ctx context.Context, key, subject, endpoint string,
	ttl time.Duration) (api.ClaimResult, error) {
	claim, err := s.repo.TryClaim(ctx, key, subject, endpoint, ttl)
	if err != nil {
		return api.ClaimResult{}, fmt.Errorf("cmd: idempotency claim: %w", err)
	}
	switch claim.State {
	case store.IdempotencyClaimed:
		return api.ClaimResult{Status: api.ClaimClaimed}, nil
	case store.IdempotencyInFlight:
		return api.ClaimResult{Status: api.ClaimPending}, nil
	case store.IdempotencyCompleted:
		return api.ClaimResult{Status: api.ClaimCompleted, ResponseHash: claim.ResponseHash}, nil
	default:
		return api.ClaimResult{}, fmt.Errorf("cmd: idempotency claim: neznámy stav %q", claim.State)
	}
}

// Complete — uloží hash odpovede (SetResponse). Riadok mohol medzitým zmiznúť
// (denný purge expirácie) → store vráti ErrNotFound; volajúci (api) chybu
// mapovať nevie, odpoveď je už na drôte. Dôsledok je rovnaký ako pri každom
// zlyhaní Complete: claim ostane in-flight do expirácie, duplikát teda
// nedostane druhú mutáciu.
func (s idempotencyStore) Complete(ctx context.Context, key, subject, responseHash string) error {
	if err := s.repo.SetResponse(ctx, key, subject, responseHash); err != nil {
		return fmt.Errorf("cmd: idempotency complete: %w", err)
	}
	return nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
