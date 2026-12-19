package tools

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// registry_ratelimit_test.go — D5 rate-limit plane (CT-4).
//
// Testuje dispatch enforcement gate na úrovni Registry API (Allow/Wait/
// RetryAfter/SortedNameList), nie priamo RateLimiter. Pokrýva exaktnú RetryAfter
// aritmetiku z token-bucket vzorca (need/rateSec, float64→Duration truncation),
// boundary limity 0 (unlimited) a 1, deterministický konkurenčný stress s
// injektovanými hodinami pod mutexom (presne L povolených z N workerov) a copy
// semantiku SortedNameList. Čas je injektovaný cez syncedClock (vzor
// stall_test.go), nie wall-clock (invariant 4).
//
// SetRate(R>0) dá kapacitu R, tokens R, rateSec R/60 (token/s). Replenish za čas
// "dt" je dt×rateSec, clampnutý na kapacitu. Tvar je kontrakt pre všetky
// nižšie uvedené exaktné hodnoty.

// syncedClock — ručne posúvané hodiny s vlastným mutexom (vzor stall_test.go).
// Race-safe pre konkurenčný test, na rozdiel od fixedClock v ratelimiter_test.go
// (obe kompilujú v balíku tools, mená sa nekolízajú). Posúva sa len medzi
// vlnami workerov, nikdy nie počas nich.
type syncedClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *syncedClock {
	return &syncedClock{t: time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)}
}

func (c *syncedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance — posunie hodiny o duration (race-safe cez mutex).
func (c *syncedClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newTestRegistry — zostaví Registry in-package a injektuje syncedClock namiesto
// time.Now. Biela skrinka: prístup na r.limiter je guardovaný r.limiter.mu
// (vzor ratelimiter_test.go:24-27). Register volaný až po swape → bucket "last"
// = pevný čas, teda žiadny real-time replenish (determinizmus).
func newTestRegistry(clk *syncedClock) *Registry {
	r := New()
	r.limiter.mu.Lock()
	r.limiter.now = clk.now
	r.limiter.mu.Unlock()
	return r
}

// TestRegistry_Allow_Basic: unlimited vždy true, neznámy true, R=3 → 3 true potom
// false, advance 60 s → full recharge na kapacitu, mid-rate replenish (exaktný).
func TestRegistry_Allow_Basic(t *testing.T) {
	clk := newTestClock()
	r := newTestRegistry(clk)

	// Unlimited (RatePerMin=0) → vždy true (core evidence nástroje).
	if err := r.Register(Spec{Name: "core", RatePerMin: 0}); err != nil {
		t.Fatalf("Register core: %v", err)
	}
	for i := 0; i < 100; i++ {
		if !r.Allow("core") {
			t.Fatalf("unlimited Allow zamietnutý po %d pokusoch", i)
		}
	}

	// Neznámy nástroj → true (rate gate neplatí, unknown rieši Lookup).
	if !r.Allow("neznamy_nastroj") {
		t.Fatalf("Allow(neznámy) má byť true")
	}

	// R=3 → prvé 3 true, 4. false (burst = kapacita 3).
	if err := r.Register(Spec{Name: "r3", RatePerMin: 3}); err != nil {
		t.Fatalf("Register r3: %v", err)
	}
	for i := 0; i < 3; i++ {
		if !r.Allow("r3") {
			t.Fatalf("%d. Allow (R=3) má byť true", i+1)
		}
	}
	if r.Allow("r3") {
		t.Fatalf("4. Allow (R=3) má byť false (burst vyčerpaný)")
	}

	// Advance 60 s → replenish 60×(3/60)=3 tokeny = full recharge na kapacitu.
	clk.Advance(60 * time.Second)
	for i := 0; i < 3; i++ {
		if !r.Allow("r3") {
			t.Fatalf("po 60s recharge má byť %d. Allow true", i+1)
		}
	}
	if r.Allow("r3") {
		t.Fatalf("po recharge má byť 4. Allow false (kapacita 3)")
	}

	// Mid-rate replenish: R=120 (rateSec=2.0), vyčerpať, advance 10 s.
	// 10 s × 2.0 = presne 20 tokenov (nie wall-clock, injektovaný čas).
	if err := r.Register(Spec{Name: "r120", RatePerMin: 120}); err != nil {
		t.Fatalf("Register r120: %v", err)
	}
	for i := 0; i < 120; i++ {
		if !r.Allow("r120") {
			t.Fatalf("%d. Allow (R=120) má byť true", i+1)
		}
	}
	if r.Allow("r120") {
		t.Fatalf("121. Allow (R=120) má byť false")
	}
	clk.Advance(10 * time.Second)
	count := 0
	for r.Allow("r120") {
		count++
		if count > 20 {
			t.Fatalf("neočakávane viac ako 20 Allow po 10s recharge pri R=120")
		}
	}
	if count != 20 {
		t.Fatalf("mid-rate replenish: po 10s má byť presne 20 Allow (10×2.0), bolo %d", count)
	}
}

// TestRegistry_Allow_Boundary: R=1 (jeden token potom false) a R=0 (unlimited).
func TestRegistry_Allow_Boundary(t *testing.T) {
	clk := newTestClock()
	r := newTestRegistry(clk)

	// R=1 → jeden token, potom false.
	if err := r.Register(Spec{Name: "r1", RatePerMin: 1}); err != nil {
		t.Fatalf("Register r1: %v", err)
	}
	if !r.Allow("r1") {
		t.Fatalf("1. Allow (R=1) má byť true")
	}
	if r.Allow("r1") {
		t.Fatalf("2. Allow (R=1) má byť false (jeden token)")
	}

	// R=0 → unlimited (bez rate limitu).
	if err := r.Register(Spec{Name: "r0", RatePerMin: 0}); err != nil {
		t.Fatalf("Register r0: %v", err)
	}
	for i := 0; i < 50; i++ {
		if !r.Allow("r0") {
			t.Fatalf("R=0 (unlimited) Allow zamietnutý po %d pokusoch", i)
		}
	}
}

// TestRegistry_Allow_Concurrency: N workerov × Allow raz, clock sa neposúva →
// presne L povolených (kapacita). Bariéra-advance 60 s → full recharge na
// kapacitu → znovu presne L povolených (bez posunu by drained bucket dal 0).
// Deterministické: výsledný počet nezávisí od harmonogramu gorutín.
func TestRegistry_Allow_Concurrency(t *testing.T) {
	clk := newTestClock()
	r := newTestRegistry(clk)

	const (
		workers = 50 // počet gorutín vo vlne.
		limit   = 10 // RatePerMin = kapacita burstu.
	)
	if err := r.Register(Spec{Name: "t", RatePerMin: limit}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Vlna 1: clock stojí → presne `limit` povolených, zvyšok zamietnutý.
	allowed := runAllowWave(workers, r, "t")
	if allowed != limit {
		t.Fatalf("vlna 1: povolených %d, čakám presne %d (kapacita burstu)", allowed, limit)
	}

	// Bariéra: posun o 60 s → replenish 60×(10/60)=10 = full recharge na kapacitu.
	clk.Advance(60 * time.Second)

	// Vlna 2: po recharge znovu presne `limit` povolených.
	allowed = runAllowWave(workers, r, "t")
	if allowed != limit {
		t.Fatalf("vlna 2: po 60s recharge povolených %d, čakám presne %d", allowed, limit)
	}
}

// runAllowWave — spustí `workers` gorutín, každá volá r.Allow(name) raz, vráti
// počet povolených (atomický čítač). Join cez WaitGroup (race-safe).
func runAllowWave(workers int, r *Registry, name string) int64 {
	var allowed int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			if r.Allow(name) {
				atomic.AddInt64(&allowed, 1)
			}
		}()
	}
	wg.Wait()
	return atomic.LoadInt64(&allowed)
}

// TestRegistry_Wait: (a) dostupný token → nil hneď; (b) vyčerpaný bucket + už
// zrušený ctx → ctx.Err() (context.Canceled), konečný beh (žiadna slučka).
func TestRegistry_Wait(t *testing.T) {
	clk := newTestClock()
	r := newTestRegistry(clk)

	// (a) token dostupný hneď → Wait vráti nil bez čakania.
	if err := r.Register(Spec{Name: "avail", RatePerMin: 5}); err != nil {
		t.Fatalf("Register avail: %v", err)
	}
	if err := r.Wait(context.Background(), "avail"); err != nil {
		t.Fatalf("Wait (dostupný token) má vrátiť nil, dostal %v", err)
	}

	// (b) vyčerpaný bucket + už zrušený ctx → ctx.Err(), žiadny nekonečný cyklus.
	if err := r.Register(Spec{Name: "exh", RatePerMin: 1}); err != nil {
		t.Fatalf("Register exh: %v", err)
	}
	if !r.Allow("exh") {
		t.Fatalf("1. Allow (exh) má byť true")
	}
	if r.Allow("exh") {
		t.Fatalf("2. Allow (exh) má byť false (vyčerpanie)")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // zrušené ešte pred volaním Wait.
	start := time.Now()
	err := r.Wait(ctx, "exh")
	if err == nil {
		t.Fatalf("Wait s vyčerpaným bucketom a zrušeným ctx má vrátiť chybu")
	}
	if err != context.Canceled {
		t.Fatalf("Wait vrátil %v, čakám context.Canceled", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("Wait bežal >1 s — pravdepodobne zasekol v retry slučke")
	}
}

// TestRegistry_RetryAfter_Exact: exaktná aritmetika z token-bucket vzorca
// (need=1-tokens; seconds=need/rateSec; Duration=seconds×1s). R=120 → rateSec=2.0.
func TestRegistry_RetryAfter_Exact(t *testing.T) {
	clk := newTestClock()
	r := newTestRegistry(clk)

	if err := r.Register(Spec{Name: "burst", RatePerMin: 120}); err != nil {
		t.Fatalf("Register burst: %v", err)
	}

	// Fresh bucket (tokens=120 ≥ 1) → RetryAfter 0.
	if got := r.RetryAfter("burst"); got != 0 {
		t.Fatalf("fresh bucket RetryAfter=%v, čakám 0", got)
	}

	// Vyčerpať (120 Allow) → tokens=0 → need=1 → 1/2.0=0.5 s = 500 ms (exaktne).
	for i := 0; i < 120; i++ {
		if !r.Allow("burst") {
			t.Fatalf("%d. Allow (R=120) má byť true", i+1)
		}
	}
	if r.Allow("burst") {
		t.Fatalf("121. Allow (R=120) má byť false")
	}
	if got := r.RetryAfter("burst"); got != 500*time.Millisecond {
		t.Fatalf("tokens=0 RetryAfter=%v, čakám presne 500ms", got)
	}

	// Replenish na tokens=0.5: advance 250 ms (0.25 s × 2.0 = 0.5 token), jeden
	// Allow (false), potom need=0.5 → 0.5/2.0=0.25 s = 250 ms. Očakávanú hodnotu
	// počítam tou istou float64 formulou ako produkcia (exaktná zhoda, nie range).
	clk.Advance(250 * time.Millisecond)
	if r.Allow("burst") {
		t.Fatalf("Allow pri tokens=0.5 má byť false")
	}
	tokens := 0.5
	need := 1 - tokens
	rateSec := 120.0 / 60.0
	seconds := need / rateSec
	want := time.Duration(seconds * float64(time.Second))
	if got := r.RetryAfter("burst"); got != want {
		t.Fatalf("tokens=0.5 RetryAfter=%v, čakám %v (seconds=%v)", got, want, seconds)
	}

	// Unlimited → 0.
	if err := r.Register(Spec{Name: "unl", RatePerMin: 0}); err != nil {
		t.Fatalf("Register unl: %v", err)
	}
	if got := r.RetryAfter("unl"); got != 0 {
		t.Fatalf("unlimited RetryAfter=%v, čakám 0", got)
	}

	// Neznámy nástroj → 0.
	if got := r.RetryAfter("neexistuje"); got != 0 {
		t.Fatalf("unknown RetryAfter=%v, čakám 0", got)
	}
}

// TestRegistry_SortedNameList: NewCatalog → vzostupne (26 mien, prvé/posledné);
// New()+Register nezoradených → vzostupne; mutácia vráteného rezu nemení registry
// (copy semantika — žiadny aliasing na r.order).
func TestRegistry_SortedNameList(t *testing.T) {
	// NewCatalog → 26 mien vzostupne.
	cat := NewCatalog()
	list := cat.SortedNameList()
	if len(list) != 26 {
		t.Fatalf("SortedNameList dĺžka=%d, čakám 26", len(list))
	}
	if !sort.StringsAreSorted(list) {
		t.Fatalf("SortedNameList nie je vzostupne zoradený")
	}
	if list[0] != "argocd_api" {
		t.Fatalf("prvý prvok=%q, čakám \"argocd_api\"", list[0])
	}
	if list[len(list)-1] != "zabbix_api" {
		t.Fatalf("posledný prvok=%q, čakám \"zabbix_api\"", list[len(list)-1])
	}

	// New() + Register nezoradených mien → SortedNameList vzostupne.
	r := New()
	for _, nm := range []string{"zeta", "alpha", "mike", "bravo"} {
		if err := r.Register(Spec{Name: nm}); err != nil {
			t.Fatalf("Register %q: %v", nm, err)
		}
	}
	slist := r.SortedNameList()
	want := []string{"alpha", "bravo", "mike", "zeta"}
	if len(slist) != len(want) {
		t.Fatalf("dĺžka=%d, čakám %d", len(slist), len(want))
	}
	for i := range want {
		if slist[i] != want[i] {
			t.Fatalf("poradie[%d]=%q, čakám %q", i, slist[i], want[i])
		}
	}

	// Copy semantika: mutácia vráteného rezu neovplyvní ďalšie volanie.
	slist[0] = "MUTATED"
	again := r.SortedNameList()
	if again[0] != "alpha" {
		t.Fatalf("mutácia rezu presiakla do registry: again[0]=%q", again[0])
	}
	if !sort.StringsAreSorted(again) {
		t.Fatalf("druhý SortedNameList už nie je zoradený (aliasing na order)")
	}
}

// Generated/modified by AI Kilo, used model ornith-1.5
