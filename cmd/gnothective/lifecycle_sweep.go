// lifecycle_sweep.go — periodický sweep lifecycle prechodov
// CR-135-1): periodicky vyberie kandidátov (store.ListLifecycleSweepCandidates),
// aplikuje triage.NextStateWithin (stale → resolved po GNOT_TRIAGE_RESOLVE_AFTER,
// active → stale po 72 h) a stav zapíše GUARDED UpdateStateGuarded (#139,
// WHERE state = expected) + audit_log.mutation (reason carrier, append-only
// migrácia 000015).
//
// Kompozícia core↔store je výhradne tu (§4.5): seam-y plnia
// store.ProblemRepository + store.AuditRepository, čistú logiku dodáva
// triage.NextStateWithin. Sweep je background worker (nie HTTP mutácia), preto
// audit píše priamo (store.AuditLog), nie cez api.AuditStore middleware.
//
// (TOCTOU): state zápis je GUARDED (UpdateStateGuarded — WHERE
// state = expected). Kandidát sa môže medzi výberom a zápisom zmeniť (funnel
// OnRecurrence reaktivuje inštanciu); taký prechod sa NENEKONÁ → sweep skipuje
// bez auditu, žiadny falošný audit_log záznam.
//
// Tvar = startFlowAck / RunRecompute (wg.Add/go/defer Done, ticker s okamžitým
// prvým tickom, crash-nesmie, vracia sa po ctx).
package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// lifecycleSweepStore — úzky sweep seam — výber kandidátov + GUARDED state
// zápis (#139): zápis podmieňuje očakávaným stavom, aby race s funnel
// OnRecurrence (reaktivácia) neprepísal čerstvý stav. fakeProblems (testy)
// ho plní celé; produkcia posiela store.Repos.Problems.
type lifecycleSweepStore interface {
	ListLifecycleSweepCandidates(ctx context.Context, now time.Time, resolveAfter time.Duration) ([]store.ProblemInstance, error)
	UpdateStateGuarded(ctx context.Context, id pgtype.UUID, expected, state string) (bool, error)
}

// auditSweepStore — append-only audit_log (reason carrier). fakeAudit (testy)
// a store.AuditRepository (produkcia) ho plnia.
type auditSweepStore interface {
	Create(ctx context.Context, entry store.AuditLog) error
}

// lifecycleSweep — kompozičný koreň sweepu. Stav je len v DB (problem_instance +
// audit_log), tu je bezstavová kompozícia + logger + hodiny (now) pre testy.
type lifecycleSweep struct {
	problems     lifecycleSweepStore
	audit        auditSweepStore
	log          *slog.Logger
	now          func() time.Time
	resolveAfter time.Duration
	// gate — maintenance pauza (requirement #47): tá istá zdieľaná inštancia ako
	// recomputeTick (funnel_l4.go:184). Enabled → sweep tick no-op, aby počas
	// admin maintenance freeze nepísal problem_instance ani audit_log.
	gate *maintenanceGate
}

// auditMutationFor — reason carrier pre sweepový prechod (audit_log.mutation,
// decision record-001). resolved = auto_no_recurrence (ghost vymizol bez recidívy)
// stale = auto_stale (72 h bez výskytu). Iný stav sweep nerieši (defenzíva).
func auditMutationFor(next domain.ProblemState) string {
	switch next {
	case domain.ProblemResolved:
		return "auto_no_recurrence"
	case domain.ProblemStale:
		return "auto_stale"
	default:
		return "lifecycle"
	}
}

// once — jeden priechod sweepu (testovateľný bez tickera). Vrátí chybu len pri
// zlyhaní store (sweep je crash-nesmie: run ju zaloguje a pokračuje ďalším
// tikom). Pre každého kandidáta:
//
//   - namapuje store.ProblemInstance → triage.ProblemSnapshot (READ-ONLY vstup),
//   - triage.NextStateWithin rozhodne nasledujúci stav (single-step, čistá),
//   - ak sa stav mení → UpdateStateGuarded (IBA state, last_change/kotvy sa neposúvajú —
//     lifecycle.go:145; guarded zápis je state-only, teda NENESIE mark-on-
//     emission trap z pitfall note: nijaký iný stĺpec sa neprepisuje)
//   - guarded zápis WHERE state = expected (#139 TOCTOU): RowsAffected == 0
//     (inštancia sa medzitým zmenila, typicky recidíva) → prechod sa nekonal →
//     skip bez auditu a pokračuje ďalším kandidátom,
//   - append-ne audit_log.mutation = reason prechodu (len po úspešnom zápise).
//
// muted sa nedotkne dvojnásobne: store kandidátov vracia len active|stale
// (query filter) a NextStateWithin pre muted vracia muted (default vetva), takže
// sweep muted inštanciu nikdy neposunie (sticky, F-211).
func (s lifecycleSweep) once(ctx context.Context) error {
	// requirement #47 maintenance gate: rovnaký early-return ako recomputeTick
	// (funnel_l4.go:184). Enabled → žiadny state-write, žiadny audit (freeze).
	if s.gate != nil && s.gate.Enabled() {
		return nil
	}
	now := s.now()
	candidates, err := s.problems.ListLifecycleSweepCandidates(ctx, now, s.resolveAfter)
	if err != nil {
		return err
	}
	for _, c := range candidates {
		snap := triage.ProblemSnapshot{
			State:      domain.ProblemState(c.State),
			FirstSeen:  c.FirstSeen,
			LastSeen:   c.LastSeen,
			LastChange: c.LastChange,
			Recurrence: int(c.RecurrenceCount),
		}
		next := triage.NextStateWithin(snap.State, snap.LastSeen, now, s.resolveAfter)
		if next == snap.State {
			continue // muted/terminal/nezmenený — nič sa nepíše
		}
		updated, err := s.problems.UpdateStateGuarded(ctx, c.ID, string(snap.State), string(next))
		if err != nil {
			return err
		}
		if !updated {
			// TOCTOU guard (#139): stav sa medzi výberom kandidátov a zápisom
			// zmenil (typicky OnRecurrence recidíva — funnel reaktivoval
			// inštanciu na active). Prechod sa nekonal → žiadny audit_log
			// záznam, sweep pokračuje ďalším kandidátom.
			s.log.Info("lifecycle sweep: prechod sa nekonal (stav sa medzitým zmenil — recidíva?)",
				"fp", c.Fingerprint, "expected", string(snap.State), "to", string(next))
			continue
		}
		if s.audit != nil {
			if aErr := s.audit.Create(ctx, store.AuditLog{
				ID:       store.NewID(),
				Ts:       now,
				Subject:  "gnothective", // background worker, nie overená identita
				Email:    "",            // žiadny autentikátor (systémový zápis)
				Role:     "system",
				Endpoint: "lifecycle-sweep",
				Mutation: auditMutationFor(next), // reason carrier (append-only)
			}); aErr != nil {
				// audit je best-effort doplnok k already-vykonanému prechodu:
				// fail-closed by vyžadoval revert stavu, čo by rozbilo single-step
				// reťazec — preto warn a pokračuj (rovnaký tradeoff ako warn pri
				// chybách ticku v RunFlowAck/RunCapacitySupervisor).
				s.log.Warn("lifecycle sweep: audit záznam zlyhal (prechod už zapísaný)",
					"fp", c.Fingerprint, "state", string(next), "error", aErr)
			}
		}
		s.log.Info("lifecycle sweep: prechod", "fp", c.Fingerprint,
			"from", string(snap.State), "to", string(next),
			"reason", auditMutationFor(next))
	}
	return nil
}

// run — periodický sweep (ticker s okamžitým prvým tickom, kanonický tvar
// RunFlowAck:1158-1168 / funnel_l4.go:156). Prvý tick hneď: reštart nesmie
// čakať interval, kým prvý raz presunie stale za oknom. interval prichádza z
// wiring (IngestInterval = 5-min worker perióda, tá istá kadencia ako recompute
// tick/orbit-sync/L5 — §4 nemá vlastnú normu pre lifecycle tick).
func (s lifecycleSweep) run(ctx context.Context, interval time.Duration) {
	if s.problems == nil {
		s.log.Error("lifecycle sweep: chýba ProblemRepository — sweep NEBEŽÍ")
		return
	}
	if interval <= 0 {
		interval = config.DefaultIngestInterval
	}
	tick := func() {
		if err := s.once(ctx); err != nil {
			s.log.Warn("lifecycle sweep: tick mal chyby (skúsime ďalší tick)", "error", err)
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	tick()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

// startLifecycleSweep — wiring sweep workera (CR-135-1). Tvar
// startFlowAck: wg.Add/go/defer Done, telo končí na ctx. resolveAfter z
// GNOT_TRIAGE_RESOLVE_AFTER (appCfg.TriageResolveAfter), interval = IngestInterval.
func startLifecycleSweep(ctx context.Context, wg *sync.WaitGroup, appCfg config.Config, repos store.Repos, tel *telemetry.Telemetry, gate *maintenanceGate) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		sweep := lifecycleSweep{
			problems:     repos.Problems,
			audit:        repos.Audit,
			log:          tel.Logger("lifecycle-sweep"),
			now:          time.Now,
			resolveAfter: appCfg.TriageResolveAfter,
			gate:         gate, // tá istá zdieľaná inštancia ako funnel/investigate/loki
		}
		sweep.run(ctx, appCfg.IngestInterval)
	}()
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
