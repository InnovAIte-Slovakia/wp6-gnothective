// Per-subject rate limit middleware — unit testy (requirement
// decision record D3).
//
// Overujeme token-bucket semantiku (kapacita 30, refill 0.5/s, Retry-After =
// ceil sekúnd do ďalšieho tokenu), idle-evikciu (injectnuteľný clock) a
// middleware (429 + Retry-After header, per-subject buckety, subject z identity
// cez IdentityFrom). Čas je fixný/posuvný (fixedClock + testNow z jwt_test.go),
// nie time.Sleep.
package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// allow: kapacita 30 ⇒ prvých 30 povolených (true, 0), 31. zamietnutý
// (false) s Retry-After = ceil(need/rateSec) = ceil(1 / 0.5) = 2 s.
func TestRateLimiter_Allow_CapacityAndRetryAfter(t *testing.T) {
	rl := NewRateLimiter(fixedClock())
	for i := 1; i <= 30; i++ {
		if ok, d := rl.allow("sub-1"); !ok || d != 0 {
			t.Fatalf("allow #%d = (ok=%v, retry=%v), chceme (true, 0)", i, ok, d)
		}
	}
	ok, d := rl.allow("sub-1")
	if ok {
		t.Fatal("31. allow má byť zamietnutý (kapacita 30 vyčerpaná)")
	}
	if want := 2 * time.Second; d != want {
		t.Errorf("retryAfter = %v, chceme %v (ceil(1/0.5)=2s)", d, want)
	}
}

// Refill: po vyčerpaní posun hodín ⇒ pridané tokeny (0.5/s) ⇒ znovu povolené.
func TestRateLimiter_Refill(t *testing.T) {
	now := testNow
	rl := NewRateLimiter(func() time.Time { return now })
	for i := 0; i < 30; i++ {
		rl.allow("s")
	}
	if ok, _ := rl.allow("s"); ok {
		t.Fatal("po vyčerpaní má byť zamietnuté")
	}
	// +2 s ⇒ refill 0.5/s * 2 = 1 token ⇒ jeden povolený
	now = now.Add(2 * time.Second)
	if ok, d := rl.allow("s"); !ok || d != 0 {
		t.Errorf("po +2s allow = (ok=%v, d=%v), chceme (true, 0) — refill 1 token", ok, d)
	}
	if ok, _ := rl.allow("s"); ok {
		t.Error("po jedinom refillovanom tokene má byť ďalší zamietnutý")
	}
}

// Idle-evikcia: bucket bez kontaktu dlhšie než ~10 min sa zahodí počas sweepu
// pri prístupe k inému subjectu (injectnuteľný clock). Zahodený bucket sa pri
// ďalšom kontakte založí nanovo (správanie sa nestratí, len pamäť).
func TestRateLimiter_EvictIdle(t *testing.T) {
	now := testNow
	rl := NewRateLimiter(func() time.Time { return now })
	rl.allow("a") // a.last = t0
	now = now.Add(20 * time.Minute)
	rl.allow("b") // b.last = t0+20m; sweep eviktuje a (idle 20m > 10 min)
	if len(rl.buckets) != 1 {
		t.Fatalf("po vytvorení b (a idle 20m) = %d bucketov, chceme 1 (a evicted)", len(rl.buckets))
	}
	if _, ok := rl.buckets["a"]; ok {
		t.Error("a mal byť eviktovaný po 20 min idle")
	}
	rl.allow("a") // znovu vytvorí bucket pre a
	if _, ok := rl.buckets["a"]; !ok {
		t.Error("po opätovnom kontakte sa má bucket a vytvoriť nanovo")
	}
}

// limit middleware: 30 mutating requestov povolených (200), 31. = 429 s
// Retry-After = 2 a problem+json telom. Subject berie z identity v contexte.
func TestRateLimiter_Middleware_429AndRetryAfter(t *testing.T) {
	rl := NewRateLimiter(fixedClock())
	h := rl.limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	sub := func(subject string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/config/mute-rules", nil)
		id := identity{Subject: subject, Level: LevelEditor}
		return r.WithContext(context.WithValue(r.Context(), identityKey{}, id))
	}
	for i := 1; i <= 30; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, sub("u1"))
		if rec.Code != http.StatusOK {
			t.Fatalf("request #%d = %d, chceme 200", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, sub("u1"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("31. request = %d, chceme 429", rec.Code)
	}
	if ra := rec.Header().Get(retryAfterHeader); ra != "2" {
		t.Errorf("Retry-After = %q, chceme \"2\" (2 s do ďalšieho tokenu)", ra)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, chceme application/problem+json", ct)
	}
}

// Per-subject: vyčerpanie bucketu u1 neovplyvní u2 (každý subject = vlastný
// bucket — to je zmysel per-subject limitu, nie globálneho).
func TestRateLimiter_Middleware_PerSubject(t *testing.T) {
	rl := NewRateLimiter(fixedClock())
	h := rl.limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	mk := func(subject string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/config/mute-rules", nil)
		return r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{Subject: subject}))
	}
	for i := 0; i < 30; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, mk("u1"))
		if rec.Code != http.StatusOK {
			t.Fatalf("u1 request #%d = %d, chceme 200", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, mk("u2"))
	if rec.Code != http.StatusOK {
		t.Errorf("u2 (iný subject) = %d, chceme 200 (per-subject bucket)", rec.Code)
	}
}

// Bez overenej identity (auth nemontovaný — tu simulované priamo) fallback na
// anonymousSubject: všetky requesty zdieľajú jeden bucket.
func TestRateLimiter_Middleware_NoIdentitySharesAnonymous(t *testing.T) {
	rl := NewRateLimiter(fixedClock())
	h := rl.limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	codes := map[int]int{}
	for i := 0; i < 35; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/x", nil))
		codes[rec.Code]++
	}
	if codes[http.StatusOK] != 30 || codes[http.StatusTooManyRequests] != 5 {
		t.Errorf("rozloženie statusov = %v, chceme 30×200 + 5×429 (spoločný anonymous bucket)", codes)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
