// Q-203 checker — dohľad nad „zaseknutými" vyšetrovaniami (frozen
// spec requirement „Q-203 checker: ticker counts non-terminal investigations older
// than 24 h → >0 = structured WARN log + Notifier seam (nil, log-only)").
//
// Norma (Q-203): počet neterminálnych investigácií, ktorých vek
// (now − started_at) prekročil 24 h, BY MAL BYŤ 0. Checker je ČISTÉ core jadro
// (rovnaké vrstvenie ako Manager): voči úložisku len Investigations port, voči
// metrikám MetricsRecorder, voči alertom Notifier (nil → log-only). Všetky
// závislosti sú injektované (hodiny Now, seed v testoch) — žiadny wall clock
// (pitfall note).
package investigate

import (
	"context"
	"time"
)

// Q-203 viazané konštanty (norma, nie ladenie): 24 h vek = hranica „stuck",
// 60 s predvolená perióda dohľadu (rovnaká kadencia ako deps ping / Q-203 tick).
const (
	DefaultQ203StaleAfter = 24 * time.Hour
	DefaultQ203Interval   = 60 * time.Second
)

// Q203Options — montáž checkera. Investigations povinný; ostatné fallbackujú
// (nil Notifier/Logger/Recorder → no-op, 0 interval → defaulty, nil Now →
// time.Now).
type Q203Options struct {
	Investigations Investigations
	Recorder       MetricsRecorder
	Notifier       Notifier
	Logger         Logger
	Now            func() time.Time
	// StaleAfter — veková hranica „stuck" (now − started_at). 0 → 24 h.
	StaleAfter time.Duration
	// Interval — perióda tickera. 0 → 60 s.
	Interval time.Duration
}

// Q203Checker — ticker-driven dohľad nad zaseknutými investigáciami.
type Q203Checker struct {
	inv        Investigations
	recorder   MetricsRecorder
	notifier   Notifier
	log        Logger
	now        func() time.Time
	staleAfter time.Duration
	interval   time.Duration
}

// NewQ203Checker — zloží checkera s default-mi pre chýbajúce seam-y.
func NewQ203Checker(o Q203Options) *Q203Checker {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	log := o.Logger
	if log == nil {
		log = nopLogger{}
	}
	rec := o.Recorder
	if rec == nil {
		rec = nopMetricsRecorder{}
	}
	stale := o.StaleAfter
	if stale <= 0 {
		stale = DefaultQ203StaleAfter
	}
	interval := o.Interval
	if interval <= 0 {
		interval = DefaultQ203Interval
	}
	return &Q203Checker{
		inv:        o.Investigations,
		recorder:   rec,
		notifier:   o.Notifier,
		log:        log,
		now:        now,
		staleAfter: stale,
		interval:   interval,
	}
}

// Q203Alert — nosič pre Notifier (obsah alertu, nie správa: dáta na e-mail/
// admin cestu requirementx).
type Q203Alert struct {
	StaleCount int
	StaleAfter time.Duration
	CheckedAt  time.Time
}

// Notifier — odberateľ Q-203 alertu (e-mail/admin seam, requirementx). Nil je platný
// checker píše WARN sám, alert teda nie je tichý ani bez implementácie
// (rovnaký režim ako triage.CapacityNotifier, supervisor.go:115).
type Notifier interface {
	NotifyQ203(ctx context.Context, alert Q203Alert)
}

// nonTerminalWorkStates — Q-203 sleduje tie isté bežiace stavy ako Recover
// neterminálna práca stále beží. Zdieľaná množina s Managerom =
// jedna pravda o „ne-terminálny" (stall je retryable, nie stuck).
func q203States() []State { return nonTerminalWorkStates() }

// Check — jeden priechod dohľadu (frozen spec Q-203): spočítaj neterminálne
// investigácie s vekom > StaleAfter, nastav gauge (count == 0 → 0, norma
// „should be 0"), pri count > 0 štruktúrovaný WARN + Notifier.
func (c *Q203Checker) Check(ctx context.Context) error {
	invs, err := c.inv.ListByStates(ctx, q203States()...)
	if err != nil {
		return err
	}
	stale := 0
	for _, inv := range invs {
		if inv == nil || inv.StartedAt.IsZero() {
			continue // bez času začiatku age nevieme (obrana, nie tiché padnutie)
		}
		if c.now().Sub(inv.StartedAt) > c.staleAfter {
			stale++
		}
	}
	c.recorder.SetNonTerminalStalledGauge(stale)
	if stale == 0 {
		return nil // norma: 0 zaseknutých = gauge 0, nič nealertíme
	}
	c.log.Warn("Q-203: neterminálne investigácie prekročili vekovú SLA", map[string]any{
		"stale":       stale,
		"threshold_h": c.staleAfter.Hours(),
		"checked_at":  c.now().UTC(),
		"kind":        "q203_stuck",
	})
	if c.notifier != nil {
		c.notifier.NotifyQ203(ctx, Q203Alert{StaleCount: stale, StaleAfter: c.staleAfter, CheckedAt: c.now()})
	}
	return nil
}

// Run — ticker loop s okamžitým prvým tickom (kanonický tvar workera,
// Manager.Run/RunRecompute precedens). Pri ctx.Done skončí; chyba v ticku
// je logovaná, dohľad beží ďalej (crash-nesmie).
func (c *Q203Checker) Run(ctx context.Context) error {
	// prvý tick: chyba je informatívna, loop ďalej skúša
	_ = c.checkLogged(ctx)
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := c.checkLogged(ctx); err != nil && ctx.Err() == nil {
				c.log.Error("Q-203: kontrola zaseknutých zlyhala", map[string]any{"err": err.Error()})
			}
		}
	}
}

// checkLogged — Check + log pri chybe (DRY pre immediate + ticker tick).
func (c *Q203Checker) checkLogged(ctx context.Context) error {
	if err := c.Check(ctx); err != nil {
		if ctx.Err() == nil {
			c.log.Error("Q-203: kontrola zaseknutých zlyhala", map[string]any{"err": err.Error()})
		}
		return err
	}
	return nil
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
