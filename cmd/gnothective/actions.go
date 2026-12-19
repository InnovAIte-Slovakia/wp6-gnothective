// POST /api/v1/problems/{id}/investigate + POST /api/v1/investigations/{id}/cancel —
// kompozičný koreň (requirement frozen-spec S7a). Jediné miesto, kde sa
// api-seam InvestigationActions (api/actions.go, konzument) stretne s core
// investigate.Manager + store repository + triage.AntiRedundancyGate — vrstvenie
// §4.5: api nepozná store ani core, preto seam deklarovaný konzumentom
// a implementáciu + mapovanie chýb nasadzuje tento adaptér (rovnaký režim ako
// auditStore/flowAckStore/configControlAdapter).
//
// Disciplína: wiring-only. Adaptér mapuje typy + obalí core chyby do api-lokálnej
// slovnej zásoby (TriggerError/CancelError). Rozhodovaciu logiku (anti-redundancy
// gate, stavový stroj) drží core/triage; tu je len preklad + nevyhnutné
// konzultácie stavu pred bránou (mute inventár, cluster).
package main

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-time kontrakt: adaptér plní práve svoj api seam.
var _ api.InvestigationActions = investigationActionsAdapter{}

// problemAckKind — diskriminátor E-10 pre problem-ack (parallela k flowAckKind
// flowack.go:41). "problem" = tá istá hodnota ako api.ackKindProblem
// (problemack.go:66); problem-ack zdieľa tú istú tabuľu acknowledgement s
// flow-ack, preto ListActive filtrujeme podľa kind.
const problemAckKind = "problem"

// antiRedundancyGateFunc — pure gate podpis (now injektovaný, cur + hist).
// Oddelený typ = inject seam pre unit testy (fakes), rovnaký dôvod ako
// modelsFetcher (investigate.go).
type antiRedundancyGateFunc func(now time.Time, cur triage.CurrentSeverityState, hist []triage.InvestigationRef) triage.Decision

// antiRedundancyGate — nosič gate funkcie (default = triage.AntiRedundancyGate).
// nil-safe: prázdny nosič padne na core gate (obrana, nie wall-clock-fix).
type antiRedundancyGate struct{ fn antiRedundancyGateFunc }

// defaultAntiRedundancyGate — predvolený nosič = triage.AntiRedundancyGate.
func defaultAntiRedundancyGate() antiRedundancyGate {
	return antiRedundancyGate{fn: triage.AntiRedundancyGate}
}

// eval — nil-safe volanie gate (prázdny nosič → core gate).
func (g antiRedundancyGate) eval(now time.Time, cur triage.CurrentSeverityState, hist []triage.InvestigationRef) triage.Decision {
	if g.fn == nil {
		return triage.AntiRedundancyGate(now, cur, hist)
	}
	return g.fn(now, cur, hist)
}

// antiRedundancyWindow — jediné anti-redundančné okno F-208 (12 h). Zrkadlo
// triage.window12h (antiredundancy.go:33), ktoré nie je exportované; použité
// na výpočet RetryAfter zostatku pre Suppress-rozhodnutie gate (InProgress
// zostatok nesie samotný gate).
const antiRedundancyWindow = 12 * time.Hour

// investigateActionsCore — úzky port pre operátorské Trigger/Cancel (S7a).
// *investigate.Manager ho spĺňa verbatim; unit testy vkladajú fake (bez DB,
// bez stavového stroja). Oddelený typ = adaptér je testovateľný izolovane
// (frozen-spec wiring-only: Manager je len preklad Trigger/Cancel → api outcome,
// rozhodovacia logika ostáva v core/triage).
type investigateActionsCore interface {
	Trigger(ctx context.Context, clusterID string, opts ...investigate.TriggerOption) (*investigate.Investigation, error)
	Cancel(ctx context.Context, id string) (investigate.Investigation, error)
}

// investigationActionsAdapter — api.InvestigationActions nad core
// investigate.Manager (Trigger/Cancel) + store repository + triage gate.
//
// Pole now je injektovateľné hodiny (unit testy), inak time.Now. manager je
// ČISTÉ core jadro (nepozná store); gate-bezpečné konzultácie (mute inventár,
// cluster, hist) robí adaptér nad store repository pred volaním Trigger.
type investigationActionsAdapter struct {
	problems store.ProblemRepository         // Get (404), State (mute)
	acks     store.AcknowledgementRepository // aktívne problem-ack (mute inventár)
	clusters store.ClusterRepository         // Problem → cluster (ListClustersForInstance)
	invs     investigate.Investigations      // hist pre anti-redundancy gate (manager port = bridge)
	mgr      investigateActionsCore          // Trigger / Cancel
	anti     antiRedundancyGate              // pure gate (teraz prázdny cur, hist-drivený)
	now      func() time.Time
}

// newInvestigationActions — konštrukcia adaptéra. now nil → time.Now.
// invs je manager port (store.InvestigationBridge), TEN ISTÝ zdroj histórie,
// aký číta manager.Trigger cez svoju TriggerPolicy — gate v adaptéri teda vidí
// tú istú históriu čo autoritatívny duplicate guard (žiadna divergencia).
func newInvestigationActions(mgr investigateActionsCore, invs investigate.Investigations,
	repos store.Repos, now func() time.Time) investigationActionsAdapter {
	if now == nil {
		now = time.Now
	}
	return investigationActionsAdapter{
		problems: repos.Problems,
		acks:     repos.Acks,
		clusters: repos.Clusters,
		invs:     invs,
		mgr:      mgr,
		anti:     defaultAntiRedundancyGate(),
		now:      now,
	}
}

// problemClusterLookupLimit — strop reverzného cluster-lookupu (parallela
// problemClusterLookupLimit readapi.go:62). Probleminštancia patrí do jedného
// klastra (investigácia je na klaster viazaná); viacero je edge-case po merges,
// preto berieme prvý (index 0, najstarší — dokumentované v Trigger).
const problemClusterLookupLimit = 8

// TriggerInvestigation — frozen-spec S7a: (1) Get problém (404 ak chýba),
// (2) mute inventár (state==muted ALEBO aktívny problem-ack → 409), (3) cluster
// resolve (bez klastra → 404, dokumentované), (4) anti-redundancy gate →
// InProgress/Suppress (429 + Retry-After + link) alebo AllowNew → manager.Trigger.
func (a investigationActionsAdapter) TriggerInvestigation(ctx context.Context, problemID string) (api.TriggerOutcome, *api.TriggerError) {
	if problemID == "" {
		return api.TriggerOutcome{}, api.NewTriggerInternal()
	}
	uid, perr := store.ParseUUID(problemID)
	if perr != nil {
		// neplatný UUID text = interná chyba kódovania (handler krájal z route),
		// nie "problém neexistuje" — fail-closed na 500 (rovnaký dôvod ako
		// readapi GetProblem pri neplatnom kurze).
		return api.TriggerOutcome{}, api.NewTriggerInternal()
	}

	// (1) problém existuje?
	p, err := a.problems.Get(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return api.TriggerOutcome{}, api.NewTriggerProblemNotFound()
		}
		return api.TriggerOutcome{}, api.NewTriggerInternal()
	}

	// (2) mute inventár: trvalý mute (state) ALEBO aktívny problem-ack.
	if a.problemMuted(ctx, p) {
		return api.TriggerOutcome{}, api.NewTriggerProblemMuted()
	}

	// (3) cluster resolve: problem_instance → problem_cluster (reverzný index).
	clusterID, terr := a.resolveCluster(ctx, uid)
	if terr != nil {
		return api.TriggerOutcome{}, terr
	}

	// (4) anti-redundancy gate (pure, injectable clock).
	cur := triage.CurrentSeverityState{} // (a)/(b) false — GAP ako antiRedundancyPolicy
	hist := coreInvestigationsToRefs(a.investigationHistory(ctx, clusterID))
	dec := a.anti.eval(a.now().UTC(), cur, hist)
	switch {
	case dec.IsInProgress():
		e := dec.InProgressError()
		return api.TriggerOutcome{}, api.NewTriggerAntiRedundancy(e.InvestigationID, e.RetryAfter)
	case dec.IsSuppress():
		// Recidíva <12 h bez eskalácie: nová investigácia sa neodôvodňuje. Link
		// na poslednú terminálnu investigáciu + RetryAfter = zostatok 12 h okna.
		id, rem := a.suppressCarrier(hist)
		return api.TriggerOutcome{}, api.NewTriggerAntiRedundancy(id, rem)
	}

	// AllowNew → spusti (duplicate guard v Trigger je autoritatívny proti race).
	// requirement #47: manuálny trigger ostáva POVOLENÝ aj počas maintenance — enqueue
	// (new→queued) nie je exekúcia; row počka v queue a agenti ju vykonajú až keď
	// maintenance pauza klesne (claim loop gated, investigate.go).
	inv, merr := a.mgr.Trigger(ctx, clusterID)
	if merr != nil {
		return api.TriggerOutcome{}, mapTriggerError(merr)
	}
	return api.TriggerOutcome{
		InvestigationID: inv.ID,
		State:           string(inv.State),
		Started:         true,
	}, nil
}

// CancelInvestigation — frozen-spec D1: operátorské zrušenie. Už-zrušené →
// idempotentné 200 (manager vracia riadok nezmenený); iný terminál → 409;
// chýbajúce → 404; chyba perzistencie → 500.
func (a investigationActionsAdapter) CancelInvestigation(ctx context.Context, investigationID string) (api.CancelOutcome, *api.CancelError) {
	if investigationID == "" {
		return api.CancelOutcome{}, api.NewCancelInternal()
	}
	inv, err := a.mgr.Cancel(ctx, investigationID)
	if err != nil {
		return api.CancelOutcome{}, mapCancelError(err)
	}
	outcome := api.CancelOutcome{InvestigationID: inv.ID, State: string(inv.State)}
	if !inv.FinishedAt.IsZero() {
		ft := inv.FinishedAt
		outcome.FinishedAt = &ft
	}
	return outcome, nil
}

// problemMuted — true keď problém je trvalo utlmený (state=="muted") ALEBO
// existuje neprekročený problem-ack na túto inštanciu (aktívny ack = mute
// inventár, flowack.go:154 precedens). store.ErrNotFound / iná chyba čítania →
// false (nezablokujeme vyšetrovanie pre chybu inventára; mute-over-state cestu
// state==muted stále pokryje).
func (a investigationActionsAdapter) problemMuted(ctx context.Context, p store.ProblemInstance) bool {
	if p.State == "muted" {
		return true
	}
	// Aktívne acky (expires_at > now): hľadáme target == problem.id, kind == problem.
	// Target je kanonický UUID text (ack sa ukladá ako text, problem.id pgtype.UUID).
	target := p.ID.String()
	acks, err := a.acks.ListActive(ctx, a.now().UTC(), math.MaxInt32)
	if err != nil {
		return false
	}
	for _, ack := range acks {
		if ack.Kind == problemAckKind && ack.Target == target {
			return true
		}
	}
	return false
}

// resolveCluster — problem_instance → cluster ID. Bez klastra → 404
// (NewTriggerProblemNotFound): investigácia je viazaná na problem_cluster_id,
// takže problém mimo klastra nemá čo vyšetrovať (frozen-spec: "ak problém NEMÁ
// cluster → map na 404"). Viac klastrov (edge-case po merges) → prvý (najstarší).
func (a investigationActionsAdapter) resolveCluster(ctx context.Context, problemID pgtype.UUID) (string, *api.TriggerError) {
	rows, err := a.clusters.ListClustersForInstance(ctx, problemID, problemClusterLookupLimit)
	if err != nil {
		return "", api.NewTriggerInternal()
	}
	if len(rows) == 0 {
		return "", api.NewTriggerProblemNotFound()
	}
	return rows[0].ID.String(), nil
}

// investigationHistory — investigácie klastra pre gate (manager port
// ListByCluster). Port neberie limit ani pgtype.UUID (na rozdiel od store
// InvestigationRepository) — berie kanonický clusterID reťazec. Chyba čítania →
// prázdna hist (gate = AllowNew, manager duplicate guard je autoritatívny —
// rovnaký dôvod ako antiRedundancyPolicy.investigationHistory).
func (a investigationActionsAdapter) investigationHistory(ctx context.Context, clusterID string) []*investigate.Investigation {
	if a.invs == nil {
		return nil
	}
	invs, err := a.invs.ListByCluster(ctx, clusterID)
	if err != nil {
		return nil
	}
	return invs
}

// suppressCarrier — pre Suppress-rozhodnutie: ID najneskoršej terminálnej
// investigácie (link-to-related) + RetryAfter = zostatok 12 h okna od jej
// FinishedAt (triage.retryAfterFor nie je exportovaný → počítame sami;
// záporný/nulový → 0, handler pinuje na min 1 s).
func (a investigationActionsAdapter) suppressCarrier(hist []triage.InvestigationRef) (string, time.Duration) {
	var (
		last  *triage.InvestigationRef
		found bool
	)
	for i := range hist {
		if hist[i].FinishedAt.IsZero() {
			continue
		}
		if !found || hist[i].FinishedAt.After(last.FinishedAt) {
			r := hist[i]
			last = &r
			found = true
		}
	}
	if !found {
		return "", 0
	}
	anchor := last.FinishedAt
	if last.StartedAt.After(anchor) {
		anchor = last.StartedAt
	}
	remaining := antiRedundancyWindow - a.now().UTC().Sub(anchor)
	if remaining < 0 {
		remaining = 0
	}
	return last.ID, remaining
}

// mapTriggerError — core Trigger chyby → api TriggerError. ErrInvestigationInProgress
// (duplicate guard AJ gate) → AntiRedundancy (429); ErrNotFound → NotFound (404);
// iné → Internal (500, detail skrytý).
func mapTriggerError(err error) *api.TriggerError {
	if err == nil {
		return nil
	}
	var inprog *investigate.ErrInvestigationInProgress
	if errors.As(err, &inprog) {
		return api.NewTriggerAntiRedundancy(inprog.InvestigationID, inprog.RetryAfter)
	}
	var nf *investigate.ErrNotFound
	if errors.As(err, &nf) {
		return api.NewTriggerProblemNotFound()
	}
	return api.NewTriggerInternal()
}

// mapCancelError — core Cancel chyby → api CancelError. ErrNotFound → NotFound
// (404); ErrTerminalState → Terminal{state} (409); iné → Internal (500).
func mapCancelError(err error) *api.CancelError {
	if err == nil {
		return nil
	}
	var term *investigate.ErrTerminalState
	if errors.As(err, &term) {
		return api.NewCancelTerminal(string(term.State))
	}
	var nf *investigate.ErrNotFound
	if errors.As(err, &nf) {
		return api.NewCancelNotFound()
	}
	return api.NewCancelInternal()
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
