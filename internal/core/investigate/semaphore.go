// Priority-aware concurrency semaphore (requirement F-302
// frozen spec TASK-20260910-agent-loop-stack).
//
// SlotAllocator obmedzuje počet súbežných LLM requestov naprieč CELÝM systémom
// (nie per-investigácia) na GNOT_MAX_CONCURRENT. Veľkosť sa číta dynamicky cez
// func() int seam pred každým rozhodnutím (slider runtime-meniteľný, contract
// config.go:460), takže administratívna zmena MaxConcurrent() sa prejaví na
// ďalšom acquire/release bez reštartu.
//
// Priority: P1 (1) > P2 > P3 > P4 (4). Čakajúci P1 je nikdy neprebije novší P4
// („P4 nikdy neblokuje P1 sloty"): nový P4 príjem sa zaradí ZA čakajúci P1 aj
// keď je v momente príchodu voľný slot (arrival-race invariant). Naopak bežiaci
// P4 sa NERUŠÍ (no preemption) — po uvoľnení ide slot najprv najvyššej priorite,
// FIFO v rámci rovnakej priority.
//
// ČISTÉ core jadro (D5 layering): stdlib-only, bez importu config/store/telemetry.
// Veľkosť aj clock sú injekčné seamy; gauge gnothective_agent_slots_busy montuje
// až cmd adaptér cez BusySlots()/Waiters(). Determinizmus: žiadny wall-clock ani
// math/rand (gosec G404); P1 čakací strop ide cez injected now + ctx deadline.
package investigate

import (
	"context"
	"sync"
	"time"
)

// DefaultP1WaitCeiling — normatívny maximálny čas čakania pre P1 (frozen spec:
// „P1 čaká max 20 min"). Vyššie priority strop nemajú; nižšie priority (P2..P4)
// nemajú žiadny hard strop zo samotného semafora — ich wall-budget rieši až
// budget guard (requirement). Semafor rešpektuje ctx zrušenie pre všetky priority.
const DefaultP1WaitCeiling = 20 * time.Minute

// Priority — priorita príjmu slotu; nižšie číslo = vyššia priorita (P1=1 je
// najvyššia, P4=4 najnižšia). Hodnoty sú viazané na funnel L4 bands (P1..P4).
type Priority int

const (
	// PrioP1 — najvyššia priorita (kritický cluster).
	PrioP1 Priority = 1
	// PrioP2 — vysoká priorita.
	PrioP2 Priority = 2
	// PrioP3 — stredná priorita.
	PrioP3 Priority = 3
	// PrioP4 — predvolená/najnižšia priorita (zero-value aj neznáma → P4, D3).
	PrioP4 Priority = 4
)

// String — kanonické meno priority (P1..P4), použité v Error() a logoch.
func (p Priority) String() string {
	switch p {
	case PrioP1:
		return "P1"
	case PrioP2:
		return "P2"
	case PrioP3:
		return "P3"
	case PrioP4:
		return "P4"
	default:
		return "P?"
	}
}

// NormalizePriority — zero-value a neznáma hodnota (mimo 1..4) mapne na PrioP4
// (D3: resumed investigations → P4 default). Platné 1..4 vracia nezmenené.
func NormalizePriority(p Priority) Priority {
	if p >= PrioP1 && p <= PrioP4 {
		return p
	}
	return PrioP4
}

// ErrSlotWaitTimeout — nosič vyčerpania P1 čakacieho stropu (DefaultP1WaitCeiling).
// Typovaný sentinel (ako ErrInvestigationInProgress v manager_types.go): umožňuje
// errors.As v StallClassifier (requirement) a jeho Error nesie klasifikovateľný token
// „semaphore_wait_timeout" spolu s prioritou a stropom. Vracia sa IBA pre P1.
type ErrSlotWaitTimeout struct {
	// Priority — priorita, ktorej strop vypršal (vždy PrioP1).
	Priority Priority
	// Ceiling — dĺžka stropu, po ktorej sa čakanie odmietne.
	Ceiling time.Duration
}

// Error — klasifikovateľný text: token semaphore_wait_timeout + priorita + strop.
func (e *ErrSlotWaitTimeout) Error() string {
	return "semaphore_wait_timeout: " + e.Priority.String() +
		" exceeded wait ceiling " + e.Ceiling.String()
}

// waiter — čakajúci príjem v FIFO fronte. grant sa doručí uzavretím signal
// kanála (token handoff); granted je nastavené POD zámkom pred uzavretím, takže
// čakateľ po prebudení (aj v race s ctx/timeout) spoľahlivo vie, či slot dostal.
type waiter struct {
	prio    Priority
	signal  chan struct{}
	granted bool
}

// SlotAllocator — priority-aware semafor na obmedzenie súbežných LLM requestov.
// Nie je viazaný na konkrétny store/config: veľkosť číta cez size seam a čas cez
// now seam. Je race-free a deadlock-free pod „go test -race" (sync.Mutex +
// channel token-handoff s explicitným wake-poradím: najvyššia priorita, FIFO).
type SlotAllocator struct {
	// size — aktuálna kapacita (func() int seam, mení sa za behu; čítané per
	// operation). Nil → 1.
	size func() int
	// now — clock seam pre P1 čakací strop; nil → time.Now.
	now func() time.Time

	mu      sync.Mutex
	busy    int       // obsadené sloty (0..size)
	waiters []*waiter // FIFO fronta čakateľov (poradie príchodu; priorita sa
	// rieši v pickNext/reconcile, nie usporiadaním slice).
}

// Option — funkcionálna voľba pre NewSlotAllocator (minimal surface, len čo
// testy potrebujú: injekcia clocku pre deterministický P1 strop).
type Option func(*SlotAllocator)

// WithNow — injektuj clock seam (testy; produkcia používa time.Now).
func WithNow(now func() time.Time) Option {
	return func(s *SlotAllocator) { s.now = now }
}

// NewSlotAllocator — konštruktor. size je func() int seam (D5: core neimportuje
// config; veľkosť dodá cmd z config.RuntimeConfig.MaxConcurrent()). Veľkosť sa
// prečíta pri každom acquire/release rozhodnutí, nie len pri štarte.
func NewSlotAllocator(size func() int, opts ...Option) *SlotAllocator {
	s := &SlotAllocator{now: time.Now}
	if size == nil {
		s.size = func() int { return 1 }
	} else {
		s.size = size
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s
}

// Acquire — získa slot pre prioritu p (zero-value/neznáma → P4). Vracia release
// closure (idempotentná) a chybu. Non-nil chyba: ctx.Err() (zrušenie čakateľa)
// alebo *ErrSlotWaitTimeout (vyčerpaný P1 strop).
//
// Rýchla cesta (non-blocking): voľný slot a žiadny čakateľ s vyššou/rovnakou
// prioritou → obslúži sa hneď. Inak sa príjem zaradí a čaká na wake z release
// (najvyššia priorita, FIFO v rámci priority).
//
// P1 strop: pre P1 sa odvodí deadline z now seamu (now()+DefaultP1WaitCeiling)
// cez context.WithDeadline (spec-sanctioned prístup); po vypršaní →
// ErrSlotWaitTimeout. Nižšie priority strop zo semafora nemajú (documented vyššie),
// ale rešpektujú ctx zrušenie. ctx.Err() sa kontroluje PRED konaním po prebudení
// (pitfall note disciplína).
func (s *SlotAllocator) Acquire(ctx context.Context, p Priority) (func(), error) {
	p = NormalizePriority(p)
	callerCtx := ctx

	// P1 čakací strop: absolútna deadline z injekčného clocku. Pre nep1 priority
	// sa táto vetva preskočí → nemajú hard strop (len ctx).
	if p == PrioP1 {
		deadline := s.now().Add(DefaultP1WaitCeiling)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}

	s.mu.Lock()
	// Non-blocking fast path: voľný slot a žiadny čakateľ s vyššou/rovnakou
	// prioritou (nižšie/rovné číslo) — nový príjem sa obslúži hneď, bez fronty.
	if s.busy < s.size() && !s.hasPrioritizedWaiterLocked(p) {
		s.busy++
		s.mu.Unlock()
		return s.releaseCaller(), nil
	}
	// Slow path: zaradiť sa a nechať reconcile obslúžiť podľa priority (tento
	// príjem sa pridá do frontyPredtým, než reconcile beží, takže vysoká priorita
	// dostane slot pred nižšími čakateľmi — P1 pred P4).
	w := &waiter{prio: p, signal: make(chan struct{})}
	s.waiters = append(s.waiters, w)
	s.reconcileLocked()
	if w.granted {
		s.mu.Unlock()
		return s.releaseCaller(), nil
	}
	s.mu.Unlock()

	select {
	case <-w.signal:
		// grant doručený z release/reconcile
	case <-ctx.Done():
		// čakateľ zrušený ALEBO (pre P1) vypršal strop
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if w.granted {
		// Slot bol pridelený súbežne so zrušením/stropom: čakateľ ho vlastní,
		// vrátime release (caller ho okamžite uvoľní). Žiadny stratený slot.
		return s.releaseCaller(), nil
	}
	// Nebol grant: vypadnúť z fronty (idempotentné, ak už odstránený).
	s.removeWaiterLocked(w)
	if callerCtx.Err() != nil {
		// Zrušenie prišlo od volajúceho (nie od stropu).
		return nil, callerCtx.Err()
	}
	// Dosiahnuteľné len pre P1: strop vypršal, kým caller ctx ešte žil.
	return nil, &ErrSlotWaitTimeout{Priority: p, Ceiling: DefaultP1WaitCeiling}
}

// hasPrioritizedWaiterLocked — čaká aspoň jeden waiter s prioritou vyššou alebo
// rovnakou ako p (w.prio <= p)? Takýto čakateľ má prednosť → nový príjem sa
// Nesmie obslúžiť non-blocking (zachováva invariant „P4 neblokuje P1 sloty").
func (s *SlotAllocator) hasPrioritizedWaiterLocked(p Priority) bool {
	for _, w := range s.waiters {
		if w.prio <= p {
			return true
		}
	}
	return false
}

// reconcileLocked — obsluha fronty: kým je voľný slot (busy < size) a sú
// čakatelia, prideľ slot najvyššej priorite (FIFO v rámci priority) uzavretím
// jej signal kanála. Volané z acquire (po pridání seba) aj z release. Rieši aj
// GROW: zväčšenie size sa prejaví na ďalšom acquire/release, ktorý reconcile
// spustí (pending lower-priority čakatelia sa obslúžia až po higher-priority).
func (s *SlotAllocator) reconcileLocked() {
	for s.busy < s.size() && len(s.waiters) > 0 {
		idx := s.pickNextLocked()
		w := s.waiters[idx]
		s.waiters = append(s.waiters[:idx], s.waiters[idx+1:]...)
		w.granted = true
		s.busy++ // slot prešiel z uvoľňujúceho na čakateľa (busy sa mení
		// o 0 oproti release; tu len presúvame voľný slot na čakateľa)
		close(w.signal)
	}
}

// pickNextLocked — index čakateľa s najvyššou prioritou (najnižšie číslo), FIFO
// v rámci rovnakej priority (stabilné: strict `<` zachováva skorší príchod).
func (s *SlotAllocator) pickNextLocked() int {
	idx := 0
	for i := 1; i < len(s.waiters); i++ {
		if s.waiters[i].prio < s.waiters[idx].prio {
			idx = i
		}
	}
	return idx
}

// removeWaiterLocked — vyhoď waiter z fronty (ak tam je). Idempotentné: ak už
// bol grantom odstránený, je to no-op.
func (s *SlotAllocator) removeWaiterLocked(w *waiter) {
	for i, x := range s.waiters {
		if x == w {
			s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
			return
		}
	}
}

// release — uvoľní slot (volané cez release closure). Ak nie sú voľné sloty,
// nič sa nedeje (double-release guard v releaseCaller). Po uvoľnení reconcile
// prideľ slot čakateľovi (najvyššia priorita). Bežiaci P4 sa tým neruší.
func (s *SlotAllocator) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy == 0 {
		return
	}
	s.busy--
	s.reconcileLocked()
}

// releaseCaller — idempotentný release closure pre jeden úspešný acquire.
func (s *SlotAllocator) releaseCaller() func() {
	var once sync.Once
	return func() { once.Do(s.release) }
}

// BusySlots — počet aktuálne obsadených slotov (0..size); pre gauge
// gnothective_agent_slots_busy (contract telemetry metrics.go:86).
func (s *SlotAllocator) BusySlots() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy
}

// Waiters — počet čakajúcich príjmov (zaradené, nie bežiace); pre telemetry
// queue-hĺbky a invariantné testy.
func (s *SlotAllocator) Waiters() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.waiters)
}

// newAcquireWouldQueue — testovací invariant (locked): vráti true práve vtedy,
// keď by sa NOVÝ príjem priority p musel zaradiť do fronty namiesto okamžitej
// obsluhy — t.j. neexistuje voľný slot ALEBO čaká waiter s vyššou/rovnakou
// prioritou. Doslovný zápis invariantu „P4 nikdy neblokuje P1 sloty": kým čaká
// P1 (alebo iný vyšší/rovný), nový P4 sa zaradí, aj keď je slot dočasne voľný.
func (s *SlotAllocator) newAcquireWouldQueue(p Priority) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p = NormalizePriority(p)
	return s.busy >= s.size() || s.hasPrioritizedWaiterLocked(p)
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
