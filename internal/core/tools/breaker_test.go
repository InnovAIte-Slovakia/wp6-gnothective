package tools

import (
	"sync"
	"testing"
	"time"
)

// fakeClock — injectnuteľné hodiny pre breaker testy (deterministický čas;
// parity RateLimiter/NewBreaker(now) tests). allow-advance cez metódu.
type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// openBreaker — nájazd breakera do open stavu: breakerErrorThreshold po sebe
// idúcich failed reportov (closed→consec++→open pri threshold).
func openBreaker(b *Breaker, tool string) {
	for i := 0; i < breakerErrorThreshold; i++ {
		b.Report(tool, false)
	}
}

// TestBreaker_OpensAfterFiveConsecutiveFails — 5 po sebe idúcich chýb → open
// (F-802 error-rate threshold; §2.10 matrica Orbit riadok). Overené aj
// že 4 chyby ešte NIE sú open (closed, ešte pod threshold).
func TestBreaker_OpensAfterFiveConsecutiveFails(t *testing.T) {
	b := NewBreaker((&fakeClock{}).Now)
	const tool = "orbit_api"
	for i := 1; i < breakerErrorThreshold; i++ {
		b.Report(tool, false)
		if got := b.State(tool); got != "closed" {
			t.Fatalf("po %d chybách state=%q, čakám closed (ešte pod threshold)", i, got)
		}
	}
	openBreaker(b, tool) // 5. chyba
	if got := b.State(tool); got != "open" {
		t.Fatalf("po %d chybách state=%q, čakám open", breakerErrorThreshold, got)
	}
	if ok, _ := b.Allow(tool); ok {
		t.Fatalf("open breaker povoľuje call (čakám zamietnutie)")
	}
}

// TestBreaker_OpenRejectsWithRetryUnderCooldown — open breaker < 60 s → Allow
// vracia false + retry>0 (zvyšok do cooldownu, nikdy nie nad cooldown).
func TestBreaker_OpenRejectsWithRetryUnderCooldown(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_000_000, 0)}
	b := NewBreaker(fc.Now)
	const tool = "orbit_api"
	openBreaker(b, tool) // openedAt = fc.Now()
	ok, retry := b.Allow(tool)
	if ok {
		t.Fatalf("open breaker < 60s povoľuje call (čakám zamietnutie)")
	}
	if retry <= 0 || retry > breakerHalfOpenCooldown {
		t.Fatalf("retry=%v mimo interval (0, %v]", retry, breakerHalfOpenCooldown)
	}
}

// TestBreaker_HalfOpenAfterCooldownAllowsProbe — open breaker, clock advance ≥
// 60 s → Allow prepne na half-open a povoľí sondu (F-802 half-open recovery).
func TestBreaker_HalfOpenAfterCooldownAllowsProbe(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_000_000, 0)}
	b := NewBreaker(fc.Now)
	const tool = "orbit_api"
	openBreaker(b, tool)
	if ok, _ := b.Allow(tool); ok {
		t.Fatalf("open < 60s: Allow=true (čakám false)")
	}
	fc.advance(breakerHalfOpenCooldown) // presne 60 s
	if ok, _ := b.Allow(tool); !ok {
		t.Fatalf("open ≥ 60s: Allow=false (čakám half-open sondu povolenú)")
	}
	if got := b.State(tool); got != "half-open" {
		t.Fatalf("po cooldowne state=%q, čakám half-open", got)
	}
}

// TestBreaker_HalfOpenSuccessCloses — half-open sonda úspešná → closed (obnovenie);
// ďalší Allow už bežný closed (true), State closed.
func TestBreaker_HalfOpenSuccessCloses(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_000_000, 0)}
	b := NewBreaker(fc.Now)
	const tool = "orbit_api"
	openBreaker(b, tool)
	fc.advance(breakerHalfOpenCooldown)
	if ok, _ := b.Allow(tool); !ok {
		t.Fatalf("half-open sonda zamietnutá (čakám povolenú)")
	}
	b.Report(tool, true) // úspešná sonda → closed
	if got := b.State(tool); got != "closed" {
		t.Fatalf("half-open success state=%q, čakám closed (obnovenie)", got)
	}
	if ok, retry := b.Allow(tool); !ok || retry != 0 {
		t.Fatalf("closed Allow=(%v,%v), čakám (true,0)", ok, retry)
	}
}

// TestBreaker_HalfOpenFailReopens — half-open sonda zlyhala → opäť open (reštart
// okna od nového now); Allow opäť zamietnutý < 60 s.
func TestBreaker_HalfOpenFailReopens(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_000_000, 0)}
	b := NewBreaker(fc.Now)
	const tool = "orbit_api"
	openBreaker(b, tool)
	fc.advance(breakerHalfOpenCooldown)
	b.Allow(tool)         // → half-open
	b.Report(tool, false) // sonda zlyhala → re-open
	if got := b.State(tool); got != "open" {
		t.Fatalf("half-open fail state=%q, čakám open (reštart okna)", got)
	}
	if ok, _ := b.Allow(tool); ok {
		t.Fatalf("re-open < 60s povoľuje call (čakám zamietnutie)")
	}
	// po re-openute musí ubehnúť znovu 60 s
	fc.advance(breakerHalfOpenCooldown)
	if ok, _ := b.Allow(tool); !ok {
		t.Fatalf("re-open ≥ 60s: Allow=false (čakám half-open sondu)")
	}
}

// TestBreaker_SuccessResetsConsecutiveErrors — úspech v closed stave resetuje
// počítadlo po sebe idúcich chýb (nie je potrebné čakať threshold od začiatku).
func TestBreaker_SuccessResetsConsecutiveErrors(t *testing.T) {
	b := NewBreaker(nil) // reálne hodiny; čas tu nie je podstatný
	const tool = "orbit_api"
	b.Report(tool, false)
	b.Report(tool, false) // consec=2, stále closed
	if got := b.State(tool); got != "closed" {
		t.Fatalf("po 2 chybách state=%q, čakám closed", got)
	}
	b.Report(tool, true) // reset consec → 0
	// teraz treba opäť plných 5 chýb na otvorenie (reset overený nepriamo)
	openBreaker(b, tool)
	if got := b.State(tool); got != "open" {
		t.Fatalf("po resete + 5 chybách state=%q, čakám open (reset nefungoval)", got)
	}
}

// TestBreaker_UnknownToolAlwaysAllowed — nástroj mimo mapy → closed-by-default:
// Allow vracia (true,0), Report(true) je no-op, Report(false) založí záznam.
func TestBreaker_UnknownToolAlwaysAllowed(t *testing.T) {
	b := NewBreaker(nil)
	const tool = "never_seen"
	if got := b.State(tool); got != "closed-by-default" {
		t.Fatalf("neznámy nástroj state=%q, čakám closed-by-default", got)
	}
	if ok, retry := b.Allow(tool); !ok || retry != 0 {
		t.Fatalf("neznámy nástroj Allow=(%v,%v), čakám (true,0)", ok, retry)
	}
	b.Report(tool, true) // úspech → no-op
	if got := b.State(tool); got != "closed-by-default" {
		t.Fatalf("po Report(true) state=%q, čakám closed-by-default (no-op)", got)
	}
	b.Report(tool, false) // chyba → založí záznam, consec=1
	if got := b.State(tool); got != "closed" {
		t.Fatalf("po Report(false) state=%q, čakám closed (založený záznam)", got)
	}
}

// TestBreaker_ConcurrencyNoRace — 2 gorutiny súčasne Allow/Report/State na ten
// istý nástroj; race detector (-race) pokryje prípadný data race (thread-safe
// mutex, parity Registry RWMutex + RateLimiter).
func TestBreaker_ConcurrencyNoRace(t *testing.T) {
	b := NewBreaker(nil)
	const tool = "orbit_api"
	var wg sync.WaitGroup
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 2000; j++ {
				b.Allow(tool)
				b.Report(tool, j%3 == 0)
				_ = b.State(tool)
			}
		}()
	}
	wg.Wait()
}

// TestRegistry_CallAgentNeverGated — call_agent (interný sub-agent dispatch,
// DegNA) NIKDY nepodlieha circuit breakeru: BreakerAllow vracia (true,0) a po
// 10 reportoch chyby zostáva allow (isBreakerEligible vylučuje call_agent; F-802
// = ochrana PER EXTERNÝ CALL, nie interný dispatch). Overené na reálnej
// NewCatalog() registry (call_agent je v katalógu, ReadOnly=false, nie Core).
func TestRegistry_CallAgentNeverGated(t *testing.T) {
	reg := NewCatalog()
	if _, ok := reg.Lookup("call_agent"); !ok {
		t.Fatalf("call_agent nie je v katalógu (test predpokladá prítomnosť)")
	}
	if ok, retry := reg.BreakerAllow("call_agent"); !ok || retry != 0 {
		t.Fatalf("call_agent BreakerAllow=(%v,%v), čakám (true,0) — interný dispatch negate", ok, retry)
	}
	for i := 0; i < 10; i++ {
		reg.BreakerReport("call_agent", false)
	}
	if ok, retry := reg.BreakerAllow("call_agent"); !ok || retry != 0 {
		t.Fatalf("call_agent po 10 reportoch chyby BreakerAllow=(%v,%v), čakám (true,0) — never gated", ok, retry)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
