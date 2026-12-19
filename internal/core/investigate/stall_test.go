package investigate

import (
	"math/rand"
	"sync"
	"testing"
	"time"
)

// fakeClock — ručne posúvané hodiny (žiadne spánky), ten istý vzor ako
// statetracker_test.go (triage). Používa sa na deterministické „now" pre
// scheduled retry testy.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// seedFor — deterministický seed z reťazca (bez mapovania globálneho rand).
func seedFor(s string) int64 {
	var h int64
	for _, r := range s {
		h = h*31 + int64(r)
	}
	return h
}

// TestDelayForTable — presná tabuľka oneskorení podľa reason
// llm→5 min, datasource→15 min, protocol→75 s (#101), step_limit→
// 15 min (#217 S3), budget_*→1 h, neznáme→1 h.
func TestDelayForTable(t *testing.T) {
	cases := []struct {
		reason StallReason
		want   time.Duration
	}{
		{StallReasonLLMUnavailable, 5 * time.Minute},
		{StallReasonDatasourceUnavailable, 15 * time.Minute},
		{StallReasonBudgetTokens, time.Hour},
		{StallReasonBudgetWall, time.Hour},
		{StallReasonBudgetCalls, time.Hour},
		{StallReasonStepLimit, 15 * time.Minute},
		{StallReasonProtocolError, 75 * time.Second},
		{StallReason(""), time.Hour},
		{StallReason("kukucko"), time.Hour},
	}
	for _, c := range cases {
		if got := DelayFor(c.reason); got != c.want {
			t.Errorf("DelayFor(%q) = %v, want %v", c.reason, got, c.want)
		}
	}
}

// TestWithJitterBounds — ±20 % uniform hranice pre všetky produkčné bázové
// oneskorenia (75 s, 5 min, 15 min, 1 h) a 0; rng je fixne seednutý (race-safe).
// 5000 vzoriek na dôkaz, že výsledok ostáva v [0.8·base, 1.2·base).
func TestWithJitterBounds(t *testing.T) {
	for _, base := range []time.Duration{75 * time.Second, 5 * time.Minute, 15 * time.Minute, time.Hour, 0} {
		rng := rand.New(rand.NewSource(1)).Float64
		lo := time.Duration(float64(base) * 0.8)
		hi := time.Duration(float64(base) * 1.2)
		for i := 0; i < 5000; i++ {
			got := WithJitter(base, rng)
			if got < lo || got > hi {
				t.Fatalf("WithJitter(%v)=%v mimo [%v, %v] (iter %d)", base, got, lo, hi, i)
			}
		}
	}
}

// TestWithJitterDeterministic — rovnaký seed dáva identický výsledok (kľúč
// pre reprodukovateľné testy retry harmonogramu).
func TestWithJitterDeterministic(t *testing.T) {
	a := WithJitter(time.Hour, rand.New(rand.NewSource(42)).Float64)
	b := WithJitter(time.Hour, rand.New(rand.NewSource(42)).Float64)
	if a != b {
		t.Errorf("seed 42 nedeterministický: %v != %v", a, b)
	}
	if a == 0 {
		t.Errorf("jitter 1 h by nemal byť 0 pri seed 42")
	}
}

// TestWithJitterNilAndZero — nil rng (produkčný wiring, interný time.Now)
// nepadne a dodrží ±20 %; base=0 vráti presne 0.
func TestWithJitterNilAndZero(t *testing.T) {
	base := time.Hour
	got := WithJitter(base, nil)
	if lo := time.Duration(float64(base) * 0.8); got < lo {
		t.Errorf("WithJitter(hour, nil)=%v < dolná hranica %v", got, lo)
	}
	if hi := time.Duration(float64(base) * 1.2); got > hi {
		t.Errorf("WithJitter(hour, nil)=%v > horná hranica %v", got, hi)
	}
	if z := WithJitter(0, rand.New(rand.NewSource(1)).Float64); z != 0 {
		t.Errorf("WithJitter(0, rng)=%v, want 0", z)
	}
}

// TestScheduledRetryTiming — celá dráha reason→DelayFor→WithJitter ukotvená
// k hodinám fakeClock: next_retry_at = now + jitter a posun hodinami to
// potvrdí. Deterministické vďaka seedFor(reason).
func TestScheduledRetryTiming(t *testing.T) {
	reasons := []StallReason{
		StallReasonLLMUnavailable,
		StallReasonDatasourceUnavailable,
		StallReasonBudgetTokens,
	}
	for _, reason := range reasons {
		base := DelayFor(reason)
		rng := rand.New(rand.NewSource(seedFor(string(reason)))).Float64
		j := WithJitter(base, rng)

		now := newTestClock().Now()
		next := now.Add(j)
		lo := now.Add(time.Duration(float64(base) * 0.8))
		hi := now.Add(time.Duration(float64(base) * 1.2))
		if next.Before(lo) || next.After(hi) {
			t.Errorf("retry %s: next %v mimo okno [%v, %v] od now=%v", reason, next, lo, hi, now)
		}

		c := newTestClock()
		c.Advance(j)
		if !c.Now().Equal(next) {
			t.Errorf("posun hodinami o %v (%s) = %v, nie next %v", j, reason, c.Now(), next)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
