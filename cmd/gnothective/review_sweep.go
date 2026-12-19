// review_sweep.go — TTL sweep sporných PROVEN (review finding S3, S-R3/AK-4).
//
// Jeden tick = store.ExpireDue (S1: expires_at <= now → status='expired',
// reason='dispute_expired') + pre KAŽDÝ vrátený riadok downgrade reportu
// (store.DowngradeDisputeExpiredReport → UNRESOLVED + verdict_reason segment).
// Nikdy tiché zmiznutie: queue riadok ostáva trvalou stopou a každý expirovaný
// bod dostane INFO log review_dispute_expired s investigation_id.
//
// Rozsah (hard constraint): iba disputed_proven. unproven_finding má
// expires_at NULL, takže ho ExpireDue SQL nikdy nevyberie — sweep kind
// neduplikuje. Downgrade dostane výhradne investigation_id z ExpireDue
// výsledku: live spory rozhoduje človek, TTL je jediný automatický downgrade
// (S-R3) — sweep nesmie downgradovať nič iné.
//
// Atomicita: ExpireDue commitne queue riadok, downgrade je samostatný UPDATE
// (per-row statement tx — store DB seam nemá Begin, viď
// store.DowngradeDisputeExpiredReport). Ak downgrade zlyhá, riadok ostáva
// expired (audit stopa) a tick to zaloguje ERROR — nikdy nie ticho.
//
// Tvar = lifecycleSweep (lifecycle_sweep.go): wg.Add/go/defer Done, ticker
// s okamžitým prvým tickom, crash-nesmie (chyba ticku = warn + ďalší tick),
// hodiny injektovateľné (now func — AK-4 posúva čas vstupom, žiadny sleep).
package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// reviewExpiryStore — úzky sweep seam: expirácia review_queue (S1). Produkcia
// posiela store.Repos.ReviewQueue, testy fake/reálny repozitár.
type reviewExpiryStore interface {
	ExpireDue(ctx context.Context, now time.Time) ([]store.ReviewQueueRow, error)
}

// disputeDowngradeStore — úzky downgrade seam (S3 store op). Produkcia
// posiela *store.PgxReportRepository (metóda zámerne mimo ReportRepository
// rozhrania — volá ju len tento sweep).
type disputeDowngradeStore interface {
	DowngradeDisputeExpiredReport(ctx context.Context, investigationID pgtype.UUID) error
}

// reinvestigateDueStore — úzky seam oneskoreného reinvestigate dispatchu (issue
// #295/LD2): due čítanie (resolved_at < now-5 s, reason IS NULL) a dispatch
// marker do reason. Produkcia posiela store.Repos.ReviewQueue.
type reinvestigateDueStore interface {
	ListReinvestigateDue(ctx context.Context, dueBefore time.Time) ([]store.ReviewQueueRow, error)
	MarkReinvestigateDispatched(ctx context.Context, id pgtype.UUID, marker string) error
}

// reinvestigateDispatcher — spustí nový beh pre už rozhodnutý reinvestigate bod.
// Produkcia posiela delayedReinvestigateAdapter (rovnaká cesta cieľa ako živá
// akcia); testy fake. Chyba je api-vokabulár, aby sweep vedel rozlíšiť konflikt
// (marker blocked) od internej chyby (nemarkovať, retry).
type reinvestigateDispatcher interface {
	DispatchReinvestigate(ctx context.Context, row store.ReviewQueueRow) (string, *api.ReviewQueueError)
}

// reviewDisputeSweepInterval — konštanta, žiadny nový env (rule 1).
// 1 min: outbox poll má default 30 s, lifecycle sweep 5 min; TTL je 7 dní, takže
// minútová kadencia drží expiráciu v rozumnom okne bez DB záťaže.
const reviewDisputeSweepInterval = time.Minute

// disputeExpirySweep — kompozičný koreň sweepu (bezstavový; stav je v DB).
// reinvestigate je voliteľný (nil = oneskorený reinvestigate dispatch sa
// nespúšťa: expirácia beží, nové behy nie — úprimná absencia, nie tichý beh).
type disputeExpirySweep struct {
	queue         reviewExpiryStore
	reports       disputeDowngradeStore
	reinvestigate *delayedReinvestigate
	log           *slog.Logger
	now           func() time.Time
}

// once — jeden priechod (testovateľný bez tickera). Nil seam = no-op (store
// chýba: nič sa nemaže ani nedowngraduje). Chyba ExpireDue sa vracia volajúcemu
// (run ju zaloguje); chyba downgradu jedného riadka sweep nezastaví — ostatné
// expirované body sa downgradnú a tick zaloguje ERROR (riadok ostáva expired,
// takže stopa sa nestratí).
func (s disputeExpirySweep) once(ctx context.Context) error {
	if s.queue == nil {
		return nil
	}
	expired, err := s.queue.ExpireDue(ctx, s.now())
	if err != nil {
		return err
	}
	for _, row := range expired {
		attrs := []any{
			"investigation_id", row.InvestigationID.String(),
			"review_id", row.ID.String(),
			"reason", store.ReviewReasonDisputeExpired,
		}
		if s.reports != nil {
			if dErr := s.reports.DowngradeDisputeExpiredReport(ctx, row.InvestigationID); dErr != nil {
				s.log.Error("review_dispute_expired: downgrade reportu zlyhal (queue riadok ostáva expired)",
					append(attrs, "error", dErr)...)
				continue
			}
		}
		s.log.Info("review_dispute_expired", attrs...)
	}
	// Oneskorený reinvestigate dispatch (LD2) ide v TOM ISTOM ticku
	// zlyhanie dispatchu nesmie zrušiť už vykonanú expiráciu, preto sa loguje
	// a tick pokračuje (ďalší tick to skúsi znova).
	if s.reinvestigate != nil {
		if rErr := s.reinvestigate.run(ctx); rErr != nil {
			s.log.Warn("review reinvestigate dispatch: tick mal chyby (skúsime ďalší tick)", "error", rErr)
		}
	}
	return nil
}

// delayedReinvestigate — oneskorený reinvestigate dispatch (LD2).
// Rozhodnutie reinvestigate sa NEspúšťa v okamihu kliknutia: 5 s undo okno musí
// najprv uplynúť, inak by undo zanechalo bežiaci beh. Gate je DB dotaz
// (resolved_at < now - reviewUndoWindow, reason IS NULL), NIE časovač v pamäti:
// reštart procesu nesmie stratiť ani predĺžiť čakanie.
type delayedReinvestigate struct {
	queue      reinvestigateDueStore
	dispatcher reinvestigateDispatcher
	log        *slog.Logger
	now        func() time.Time
}

// run — jeden dispatch priechod. Due riadky prichádzajú z review_queue; každý
// dostane práve jeden marker:
//   - úspech → reinvestigate_dispatched + INFO (id nového behu v logu),
//   - konflikt (utlmený problém, anti-redundancy okno, chýbajúci člen klastra,
//     worker nevypnutý) → reinvestigate_blocked + WARN,
//   - interná chyba → BEZ markera + WARN: ďalší tick to skúsi znova (prechodná
//     chyba DB nesmie vyzerať ako trvalý konflikt).
func (d delayedReinvestigate) run(ctx context.Context) error {
	if d.queue == nil || d.dispatcher == nil {
		return nil
	}
	now := time.Now
	if d.now != nil {
		now = d.now
	}
	due, err := d.queue.ListReinvestigateDue(ctx, now().Add(-reviewUndoWindow))
	if err != nil {
		return err
	}
	for _, row := range due {
		attrs := []any{"review_id", row.ID.String(), "investigation_id", row.InvestigationID.String()}
		newID, rerr := d.dispatcher.DispatchReinvestigate(ctx, row)
		switch {
		case rerr == nil:
			d.mark(ctx, row, store.ReviewReasonReinvestigateDispatched,
				append(attrs, "new_investigation_id", newID)...)
		case rerr.Kind == api.ReviewQueueErrInternal:
			d.log.Warn("review_reinvestigate_dispatch: interná chyba, riadok ostáva bez markera (retry v ďalšom ticku)",
				append(attrs, "error", rerr.Detail)...)
		default:
			d.mark(ctx, row, store.ReviewReasonReinvestigateBlocked,
				append(attrs, "detail", rerr.Detail)...)
		}
	}
	return nil
}

// mark — zapíše dispatch marker a zaloguje ho. Zlyhanie marku = WARN bez
// markera: ďalší tick riadok uvidí znova (dispatch sa zopakuje), čo je horšie
// než nič len pre duplicitný beh — anti-redundancy brána triggera ho odstaví.
func (d delayedReinvestigate) mark(ctx context.Context, row store.ReviewQueueRow, marker string, attrs ...any) {
	if err := d.queue.MarkReinvestigateDispatched(ctx, row.ID, marker); err != nil {
		d.log.Warn("review_reinvestigate_dispatch: marker sa nepodarilo zapísať",
			append(attrs, "marker", marker, "error", err)...)
		return
	}
	if marker == store.ReviewReasonReinvestigateBlocked {
		d.log.Warn("review_reinvestigate_blocked",
			append(attrs, "marker", store.ReviewReasonReinvestigateBlocked)...)
		return
	}
	d.log.Info("review_reinvestigate_dispatched", append(attrs, "marker", marker)...)
}

// delayedReinvestigateAdapter — produkčný dispatcher sweepu: trigger sa
// vyžaduje až pri dispatchi (holder naplní investigate worker PO štarte sweepu;
// mutex-guarded holder = bezpečný handoff, žiadny pointer zapisovaný po štarte
// gorutiny). Zvyšok cesty deleguje na reviewQueueAdapter, aby oneskorený
// dispatch nemal druhú pravdu cieľa.
type delayedReinvestigateAdapter struct {
	repos   store.Repos
	trigger func() api.InvestigationActions
}

// DispatchReinvestigate — vyžiada trigger a deleguje na adaptér (nil trigger =
// worker nevypnutý → Conflict, ktorý sweep markuje ako reinvestigate_blocked).
func (d delayedReinvestigateAdapter) DispatchReinvestigate(ctx context.Context, row store.ReviewQueueRow) (string, *api.ReviewQueueError) {
	var trigger api.InvestigationActions
	if d.trigger != nil {
		trigger = d.trigger()
	}
	return reviewQueueAdapter{repos: d.repos, trigger: trigger}.DispatchReinvestigate(ctx, row)
}

// reviewTriggerFromHolder — neskoro viazaný trigger seam pre oneskorený
// reinvestigate dispatch (LD2). Stavia sa na tých istých vstupoch ako
// newReadAPIServer (manager + investigations + repos), takže scheduler aj API
// hovoria tým istým triggerom. Worker vypnutý ⇒ nil (dispatch skončí
// konfliktom, nie tichým behom).
func reviewTriggerFromHolder(holder *investigateHolder, repos store.Repos) func() api.InvestigationActions {
	if holder == nil {
		return nil
	}
	return func() api.InvestigationActions {
		mgr := holder.manager()
		if mgr == nil {
			return nil
		}
		return newInvestigationActions(mgr, holder.investigations(), repos, time.Now)
	}
}

// run — periodický sweep (okamžitý prvý tick + ticker, kanonický tvar
// lifecycleSweep.run). interval <= 0 → konštanta; ctx koniec = return.
func (s disputeExpirySweep) run(ctx context.Context, interval time.Duration) {
	if s.queue == nil {
		s.log.Error("review dispute sweep: chýba review_queue store — sweep NEBEŽÍ")
		return
	}
	if interval <= 0 {
		interval = reviewDisputeSweepInterval
	}
	tick := func() {
		if err := s.once(ctx); err != nil {
			s.log.Warn("review dispute sweep: tick mal chyby (skúsime ďalší tick)", "error", err)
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

// startDisputeExpirySweep — wiring workera (vzor startLifecycleSweep). repos
// nesie frontu (expirácia aj oneskorený dispatch) a ciele reinvestigate cieľa;
// reports nil je bezpečné: expirácia prebehne, downgrade sa preskočí.
// trigger je neskoro viazaný (reviewTriggerFromHolder): sweep nabehne skôr než
// investigate worker, takže sa nesmie spoliehať na trigger z času štartu.
func startDisputeExpirySweep(ctx context.Context, wg *sync.WaitGroup,
	repos store.Repos, reports disputeDowngradeStore, tel *telemetry.Telemetry,
	trigger func() api.InvestigationActions,
) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		logger := tel.Logger("review-sweep")
		sweep := disputeExpirySweep{
			queue:   repos.ReviewQueue,
			reports: reports,
			reinvestigate: &delayedReinvestigate{
				queue:      repos.ReviewQueue,
				dispatcher: delayedReinvestigateAdapter{repos: repos, trigger: trigger},
				log:        logger,
				now:        time.Now,
			},
			log: logger,
			now: time.Now,
		}
		sweep.run(ctx, reviewDisputeSweepInterval)
	}()
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
