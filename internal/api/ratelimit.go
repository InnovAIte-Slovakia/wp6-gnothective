// Per-subject rate limit middleware na mutujúce route (requirement
// decision record D3, §2.7.4 item 5).
//
// Prečo hand-rolované a nie golang.org/x/time/rate: rovnaká kultúra ako
// internal/core/tools/ratelimiter.go — repo odmieta aj golang.org/x/time/rate,
// keď stačí vlastný token bucket (frozen-spec: žiadna nová knižnica
// rule 1). Norma je mechanism-only (subject = sub claim
// scope = POST/PUT/DELETE), žiadne čísla; E6:905 odkladá všeobecný per-caller
// throttle na v2 a runtime ladenie patrí do Layer 3 admin/runtime
// requirement) → čísla sú default konštanta v kóde, nie env premenná.
//
// Coupling s auth: subject berie z overenej identity (IdentityFrom), preto sa
// middleware montuje AŽ ZA auth (reťazec auth → ratelimit → idem → handler,
// protectMutating). Bez authenticatoru sa nemontuje (nemá z čoho brať subject).
package api

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// rateLimitCapacity — burst kapacita token bucketu (30 mutácií na subject).
	// Nie je to ladenie: norma je mechanism-only bez čísla a
	// E6:905 per-caller throttle odkladá na v2 → default hodnota; runtime ladenie
	// rezervované pre requirement. 30/min ďaleko presahuje legitímne
	// bursty ručnej operátorskej akcie, ale ohraničí flood.
	rateLimitCapacity = 30.0
	// rateLimitRefillPerSec — dopĺňanie 0.5 tok/s (= 30 tok/min).
	rateLimitRefillPerSec = 0.5
	// rateLimitEvictIdleAfter — idle-evikcia bucketu (~10 min nečinnosti) na
	// bound pamäte: in-memory mapa sub→bucket by inak rástla
	// neobmedzene; zahodený bucket sa pri ďalšom kontakte založí nanovo s
	// plným burstom.
	rateLimitEvictIdleAfter = 10 * time.Minute
)

// retryAfterHeader — HTTP hlavička pre 429 (celé sekundy do ďalšieho tokenu).
const retryAfterHeader = "Retry-After"

// rlBucket — stav token bucketu pre jeden subject (mirror tools/ratelimiter.go).
type rlBucket struct {
	tokens   float64 // aktuálny počet tokenov
	rateSec  float64 // refill rate (tokens/sec)
	capacity float64 // burst kapacita
	last     time.Time
}

// RateLimiter — per-subject token bucket na mutujúce route (ADR D3). Thread-safe
// (mutex), clock injectnuteľný (testy). Subject = sub claim z identity.
type RateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*rlBucket
	now     func() time.Time
}

// NewRateLimiter — limiter s injectnuteľným clock (testy: pevný čas). Nil ⇒
// time.Now. Prázdna mapa = žiadny subject ešte nedostal bucket.
func NewRateLimiter(now func() time.Time) *RateLimiter {
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{buckets: make(map[string]*rlBucket), now: now}
}

// WithRateLimiter — nasadí per-subject rate limit seam (S2). nil = nemontované
// (seam kultúra); keď nie je authenticator, rate limit sa tiež nemontuje
// (potrebuje subject z identity — coupling, protectMutating + ADR D3).
func WithRateLimiter(rl *RateLimiter) ServerOption {
	return func(s *Server) { s.rateLimiter = rl }
}

// allow — spotrebuj token pre subject. Vráti (povolené, retryAfter): true + 0
// keď token dostupný; false + retryAfter>0 keď bucket vyčerpaný (→ 429). Prvý
// kontakt so subjectom = plný burst (capacity tokenov). Clock injectnuteľný ⇒
// replenish aj evikcia sa overujú deterministicky.
func (rl *RateLimiter) allow(subject string) (bool, time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := rl.now()
	b, ok := rl.buckets[subject]
	if !ok {
		b = &rlBucket{tokens: rateLimitCapacity, rateSec: rateLimitRefillPerSec,
			capacity: rateLimitCapacity, last: now}
		rl.buckets[subject] = b
	}
	// replenish podľa uplynutého času (clamp na kapacitu), aktualizuj last.
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * b.rateSec
		if b.tokens > b.capacity {
			b.tokens = b.capacity
		}
		b.last = now
	}
	// sweep idle bucketov iných subjectov (tento práve používame ⇒ keep).
	rl.evictIdleLocked(now, subject)
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	// Chunk chýba: ceil sekúnd do ďalšieho tokenu (need / rateSec).
	need := 1 - b.tokens
	seconds := math.Ceil(need / b.rateSec)
	return false, time.Duration(seconds) * time.Second
}

// evictIdleLocked — zahodź buckety iné ako `keep`, ktoré nevideli kontakt dlhšie
// než rateLimitEvictIdleAfter. Volané pod zámkom (allow). Zahodený bucket sa pri
// ďalšom allow(subject) založí nanovo s plným burstom (správanie sa nestratí,
// iba pamäť — subject bol ≥10 min nečinný).
func (rl *RateLimiter) evictIdleLocked(now time.Time, keep string) {
	for sub, b := range rl.buckets {
		if sub == keep {
			continue
		}
		if now.Sub(b.last).Seconds() > rateLimitEvictIdleAfter.Seconds() {
			delete(rl.buckets, sub)
		}
	}
}

// limit — middleware pre mutujúce route: 429 + Retry-After keď subject vyčerpal
// bucket. Subject berie z overenej identity (IdentityFrom) — preto montáž až za
// auth; ak identity nie je (auth nemontovaný, čo sa tu nedočíta), fallback na
// anonymousSubject (defenzívne; v praxi vždy platný subject po auth middleware).
func (rl *RateLimiter) limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subject := IdentityFrom(r.Context()).Subject
		if subject == "" {
			subject = anonymousSubject
		}
		ok, retryAfter := rl.allow(subject)
		if !ok {
			seconds := int(retryAfter.Seconds())
			w.Header().Set(retryAfterHeader, strconv.Itoa(seconds))
			writeAuthProblem(w, http.StatusTooManyRequests, "rate limit exceeded",
				"too many mutating requests; retry after "+strconv.Itoa(seconds)+"s", "", "")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
