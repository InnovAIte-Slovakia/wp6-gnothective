package tools

import (
	"sync"
	"time"
)

// breakerErrorThreshold — počet PO SEBE IDÚCICH chýb (closed stav), po ktorom sa
// circuit breaker otvorí. Viazané na normu komentárom, NIE env (F-802
// „error-rate threshold"; §2.10 matrica Orbit riadok: „5 po sebe idúcich
// chýb → half-open po 60 s"; pravidlo 1: žiadne nové env pre čísla).
const breakerErrorThreshold = 5

// breakerHalfOpenCooldown — doba, po ktorej OTVORENÝ breaker prepne do half-open
// a pustí jeden sondovací call (F-802 „half-open recovery po 60 s"; §2.10
// matrica Orbit riadok). Merané od openedAt; po uplynutí cooldownu prvý Allow
// prepne stav na half-open (jedna sonda) — úspech → closed, neúspech → open
// (reštart okna od nového now).
const breakerHalfOpenCooldown = 60 * time.Second

// breakerState — stav circuit breakera pre jeden nástroj (per external call).
type breakerState int

const (
	stateClosed   breakerState = iota // normálna prevádzka: volania povolené
	stateOpen                         // otvorený: volania zamietnuté do cooldownu
	stateHalfOpen                     // polootvorený: jedna sonda po cooldowne
)

// String — ľudský názov stavu pre State(tool) a logy. Bounded množina (tri
// hodnoty vyššie); default vetva je obrana proti neúplnému switchu, nie nový stav.
func (s breakerState) String() string {
	switch s {
	case stateClosed:
		return "closed"
	case stateOpen:
		return "open"
	case stateHalfOpen:
		return "half-open"
	default:
		return "unknown"
	}
}

// toolBreaker — stav circuit breakera pre jeden konkrétny nástroj.
type toolBreaker struct {
	state    breakerState
	consec   int       // počet po sebe idúcich chýb v closed stave
	openedAt time.Time // kedy bol breaker otvorený (od tohto času sa meria cooldown)
}

// Breaker — per-call circuit breaker (F-802). Thread-safe (mutex — parity
// Registry RWMutex + RateLimiter pattern). Injectnuteľný clock pre testy
// (parity ratelimiter/JWKS tests). NULOVÉ interné závislosti (pitfall note)
// len sync + time; balík tools ostáva jedno-smerný (agentloop importuje tools).
//
// Mapuje nástroj → toolBreaker. Neznámy nástroj (nie je v mape) → Allow vracia
// true (closed-by-default), Report je no-op. Eligibilitu (ktoré nástroje sa
// vôbec sledujú) rieši caller (Registry.BreakerAllow/BreakerReport): Core nástroje
// + call_agent (interný dispatch) breakeru nepodliehajú — DegNA.
type Breaker struct {
	mu    sync.Mutex
	m     map[string]*toolBreaker
	clock func() time.Time
}

// NewBreaker — breaker s injectnuteľnými hodinami (testy: pevný čas). nil clock →
// time.Now (produkčná defaulta; parity NewRateLimiter(now)).
func NewBreaker(clock func() time.Time) *Breaker {
	if clock == nil {
		clock = time.Now
	}
	return &Breaker{
		m:     make(map[string]*toolBreaker),
		clock: clock,
	}
}

// Allow — povoľovací gate pre nástroj (per external call). Návrat:
//   - neznámy nástroj (nie je sledovaný) → (true, 0): closed-by-default.
//   - closed → (true, 0): povoľ call; chyba sa započíta až v Report.
//   - half-open → (true, 0): sonda povolená (stav už prešiel z open).
//   - open && elapsed < cooldown → (false, cooldown-elapsed): zamietni + čakaj.
//   - open && elapsed >= cooldown → prepni na half-open, (true, 0): pusti JEDNU
//     sondu (§2.10 matrica: half-open recovery po 60 s).
func (b *Breaker) Allow(tool string) (ok bool, retryAfter time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	tb, lOK := b.m[tool]
	if !lOK {
		return true, 0
	}
	switch tb.state {
	case stateClosed, stateHalfOpen:
		return true, 0
	case stateOpen:
		elapsed := b.clock().Sub(tb.openedAt)
		if elapsed >= breakerHalfOpenCooldown {
			tb.state = stateHalfOpen // cooldown uplynul → jedna sonda
			return true, 0
		}
		return false, breakerHalfOpenCooldown - elapsed
	default:
		return true, 0
	}
}

// Report — započítaj výsledok tool callu (volané po Run; ok = rerr == nil).
//   - neznámy + chyba → založ closed záznam, consec=1 (prvá chyba).
//   - neznámy + úspech → no-op (netreba sledovať).
//   - closed + úspech → consec=0 (reset).
//   - closed + chyba → consec++; consec >= threshold → open (openedAt=now).
//   - half-open + úspech → closed + consec=0 (obnovenie).
//   - half-open + chyba → open (reštart okna, openedAt=now).
//   - open (neočakávané; Allow pred Report prepne open→half-open) → obrana:
//     úspech→closed, chyba→reštart okna.
func (b *Breaker) Report(tool string, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	tb, lOK := b.m[tool]
	if !lOK {
		if ok {
			return
		}
		b.m[tool] = &toolBreaker{state: stateClosed, consec: 1}
		return
	}
	switch tb.state {
	case stateClosed:
		if ok {
			tb.consec = 0
			return
		}
		tb.consec++
		if tb.consec >= breakerErrorThreshold {
			tb.state = stateOpen
			tb.openedAt = b.clock()
		}
	case stateHalfOpen:
		if ok {
			tb.state = stateClosed
			tb.consec = 0
			return
		}
		tb.state = stateOpen
		tb.openedAt = b.clock()
	case stateOpen:
		if ok {
			tb.state = stateClosed
			tb.consec = 0
		} else {
			tb.openedAt = b.clock()
		}
	}
}

// State — aktuálny stav breakera pre nástroj: „closed" | „open" | „half-open" |
// „closed-by-default" (neznámy nástroj). Bounded množina; každá hodnota
// okomentovaná na normu (F-802 + §2.10 matrica Orbit riadok).
func (b *Breaker) State(tool string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	tb, ok := b.m[tool]
	if !ok {
		return "closed-by-default"
	}
	return tb.state.String()
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
