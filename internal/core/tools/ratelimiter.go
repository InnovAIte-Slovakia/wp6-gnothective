package tools

import (
	"context"
	"sync"
	"time"
)

// RateLimiter — per-tool token bucket (hand-rolled; golang.org/x/time/rate NIE
// je v go.mod — frozen spec constraint: žiadna nová dependencia). Burst =
// RatePerMin tokenov (minúta práce), refill rate = RatePerMin/60 tok/s.
// RatePerMin<=0 = unlimited (Allow vracia true). Thread-safe (mutex).
//
// Token bucket semantika (nie leaky bucket): krátky burst povolený (až RatePerMin
// požiadaviek naraz), potom throttle na priemernej sadzbe. Pre testy injektovať
// now func() (deterministický čas).
type RateLimiter struct {
	mu      sync.Mutex
	rates   map[string]float64 // name → tokens/sec (0 = unlimited)
	buckets map[string]*bucket
	now     func() time.Time
}

// bucket — stav token bucketu pre jeden nástroj.
type bucket struct {
	tokens   float64 // aktuálny počet tokenov
	rateSec  float64 // refill rate (tokens/sec)
	capacity float64 // burst kapacita (= RatePerMin)
	last     time.Time
}

// NewRateLimiter — limiter s injectnuteľnými hodinami (testy: pevný čas).
func NewRateLimiter(now func() time.Time) *RateLimiter {
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{
		rates:   make(map[string]float64),
		buckets: make(map[string]*bucket),
		now:     now,
	}
}

// SetRate — nastav rate pre nástroj (volá Register). ratePerMin<=0 → unlimited
// (rates[name]=0). Vytvorí bucket s plným burstom (= RatePerMin tokenov).
func (rl *RateLimiter) SetRate(name string, ratePerMin int) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if ratePerMin <= 0 {
		rl.rates[name] = 0
		delete(rl.buckets, name)
		return
	}
	rate := float64(ratePerMin)
	rl.rates[name] = rate
	rl.buckets[name] = &bucket{tokens: rate, rateSec: rate / 60, capacity: rate, last: rl.now()}
}

// Allow — spotrebuj token pre nástroj (true = povolené). unlimited/neznaný →
// true (rate gate neplatný; unknown tool rieši Lookup samostatne).
func (rl *RateLimiter) Allow(name string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rate, ok := rl.rates[name]
	if !ok || rate <= 0 {
		return true
	}
	b := rl.buckets[name]
	if b == nil {
		b = &bucket{tokens: rate, rateSec: rate / 60, capacity: rate, last: rl.now()}
		rl.buckets[name] = b
	}
	now := rl.now()
	// replenish podľa uplynutého času (clamp na kapacitu).
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * b.rateSec
		if b.tokens > b.capacity {
			b.tokens = b.capacity
		}
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// RetryAfter — čas do ďalšieho dostupného tokenu (0 = dostupný/ unlimited).
func (rl *RateLimiter) RetryAfter(name string) time.Duration {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rate, ok := rl.rates[name]
	if !ok || rate <= 0 {
		return 0
	}
	b := rl.buckets[name]
	if b == nil || b.tokens >= 1 {
		return 0
	}
	need := 1 - b.tokens
	seconds := need / b.rateSec
	return time.Duration(seconds * float64(time.Second))
}

// Wait — blokuj kým Allow vráti true, alebo ctx zrušenie (dispatch gate).
func (rl *RateLimiter) Wait(ctx context.Context, name string) error {
	for {
		if rl.Allow(name) {
			return nil
		}
		d := rl.RetryAfter(name)
		if d <= 0 {
			d = 10 * time.Millisecond // safety floor (clock granularity)
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
