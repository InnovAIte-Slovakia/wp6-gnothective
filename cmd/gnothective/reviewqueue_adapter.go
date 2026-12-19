// reviewqueue_adapter.go — kompozičný adaptér fronty revízie (review finding
// S4, S-R2/S-R3/S-R4). Jediné miesto, kde sa api seam ReviewQueueControl
// (internal/api/reviewqueue.go, konzument) stretne so store repository, report
// downgrade op a existujúcim trigger seamom — vrstvenie §4.5: api
// nepozná store ani core, preto seam deklaruje konzument a implementáciu +
// mapovanie chýb nasadzuje tento adaptér.
//
// Autoritatívne rozhodnutia (ktorý druh smie ktorú akciu, či je bod ešte
// pending, ako sa downgraduje report) drží store; tu je len preklad typov,
// transakčná hranica downgradu a volanie trigger seamu.
//
// Audit (AK-5, EU AI Act Art. 14): audit_log záznam pre každú akciu píše
// protectMutating → auditEntry (ten istý seam ako všetky editor akcie:
// subject/email/role/endpoint/mutation/payload_hash tela). Adaptér audit
// NEduplikuje — „prečo" (note) je súčasťou tela, ktorého hash je v audit riadku,
// a zároveň sa ukladá do review_queue.note (+ verdict_reason pri downgrade).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-time kontrakt: adaptér plní práve svoj api seam (rovnaký dôvod ako
// clusterSplitAdapter/investigationActionsAdapter). Od plní aj
// kalibračný čítací seam sekcie #kalibracia na /sprava.
var _ api.ReviewQueueControl = reviewQueueAdapter{}
var _ api.FeedbackCalibrationProvider = reviewQueueAdapter{}

// reviewUndoWindow — okno, v ktorom môže rozhodujúci editor vrátiť rozhodnutie
// (krok 4) a zároveň oneskorenie reinvestigate dispatchu (LD2)
// JEDNA konštanta, lebo scheduler nesmie spustiť beh skôr, než sa undo stane
// nemožným. Vyhodnocuje sa v DB (store.ReopenWithinWindow), nie časovačom
// v pamäti — reštart procesu nesmie predĺžiť okno.
const reviewUndoWindow = 5 * time.Second

// reviewDecideEvidenceKey* — kľúče jednoprvkovej evidence, ktorá viaže E-08
// feedback na review bod (LD3). Store podľa
// evidence->0->>'review_queue_id' maže feedback pri undo — preto kľúč nesmie
// zmeniť meno bez zmeny DeleteDecideFeedback.
const (
	reviewDecideEvidenceReviewID = "review_queue_id"
	reviewDecideEvidenceAction   = "action"
)

// reviewDowngradeSegmentHead — deterministický anglický segment verdict_reasonu
// (konvencia agentloop.appendVerdictReason, join "; "). Nenesie čas ani ID —
// opakovaný beh musí dať ten istý text (idempotencia); poznámka reviewera sa
// pripája za segment (bounded nižšie, aby sa do store capu 512 vmestila).
const reviewDowngradeSegmentHead = "review_downgrade: disputed PROVEN downgraded to UNRESOLVED by reviewer"

// reviewDowngradeNoteMax — strop poznámky V SEGMENTE verdict_reasonu (znaky).
// review_queue.note drží celú poznámku (api bound 1024); report reason je
// krátka forenzná stopa, preto sa doň zmestí len prvých 300 znakov + elipsa.
const reviewDowngradeNoteMax = 300

// reviewQueueAdapter — api.ReviewQueueControl nad store.ReviewQueueRepository
// (+ Investigations/Clusters pre reinvestigate cieľ, PgxReportRepository pre
// downgrade) a existujúcim api.InvestigationActions trigger seamom.
//
// pool je potrebný pre transakčné akcie: downgrade (fronta + report v jednej
// tx), Decide (fronta + feedback v jednej tx) a Undo (fronta + zmazanie
// feedbacku v jednej tx); store DB seam Begin nemá, preto adaptér berie pool
// (precedens clusterSplitAdapter).
// trigger nil = manager nie je bežiaci (worker vypnutý) → reinvestigate vráti
// Conflict, ostatné akcie fungujú (fronta sa dá čítať/rozhodnúť aj bez neho).
type reviewQueueAdapter struct {
	pool    *pgxpool.Pool
	repos   store.Repos
	trigger api.InvestigationActions
}

// newReviewQueueAdapter — konštrukcia. trigger nil je legálny (reinvestigate
// → 409 Conflict, ostatné akcie fungujú).
func newReviewQueueAdapter(pool *pgxpool.Pool, repos store.Repos, trigger api.InvestigationActions) reviewQueueAdapter {
	return reviewQueueAdapter{pool: pool, repos: repos, trigger: trigger}
}

// PendingCount — pravdivý pending počet fronty pre nav badge (UI-4).
// Deleguje na store COUNT(*) (žiadny limit); List je bounded, takže počet sa
// z neho odvodzovať NESMIE. Chyba čítania ⇒ Internal (GUI badge pri chybe
// vynechá — úprimná neprítomnosť, nie falošná nula).
func (a reviewQueueAdapter) PendingCount(ctx context.Context) (int64, *api.ReviewQueueError) {
	n, err := a.repos.ReviewQueue.PendingCount(ctx)
	if err != nil {
		return 0, api.NewReviewQueueInternal()
	}
	return n, nil
}

// FeedbackActionCounts — kalibračné COUNT-y rozhodnutí z investigation_feedback
// (UI-18, R3 PRIMARY): potvrdené/downgradnuté/re-investigované/
// uzavreté podľa evidence[0].action. Ten istý review_queue repository ako
// Decide (fronta + feedback v jednej tx), takže rozhodnutie z GUI je v počtoch
// vždy vidieť. Chyba čítania ⇒ plain error — api ju premietne na úprimnú
// absenciu/banner, nikdy na falošné nuly (D3).
func (a reviewQueueAdapter) FeedbackActionCounts(ctx context.Context) (api.FeedbackActionCounts, error) {
	counts, err := a.repos.ReviewQueue.FeedbackActionCounts(ctx)
	if err != nil {
		return api.FeedbackActionCounts{}, err
	}
	return api.FeedbackActionCounts{
		Confirmed:      counts.Confirmed,
		Downgraded:     counts.Downgraded,
		Reinvestigated: counts.Reinvestigated,
		Closed:         counts.Closed,
	}, nil
}

// List — filtrovaný zoznam + kalibrácia (S-R4). Filter už overil handler proti
// doméne; store.List validuje znova (obrana do hĺbky). Prázdny výsledok = nil
// slice v store → api dostane prázdne pole (handler robí make s kapacitou).
func (a reviewQueueAdapter) List(ctx context.Context, filter api.ReviewQueueFilter) (api.ReviewQueueList, *api.ReviewQueueError) {
	rows, err := a.repos.ReviewQueue.List(ctx, store.ReviewQueueFilter{
		Status: filter.Status,
		Kind:   filter.Kind,
		Limit:  filter.Limit,
	})
	if err != nil {
		return api.ReviewQueueList{}, api.NewReviewQueueInternal()
	}
	cal, err := a.repos.ReviewQueue.Calibration(ctx)
	if err != nil {
		return api.ReviewQueueList{}, api.NewReviewQueueInternal()
	}
	items := make([]api.ReviewQueueItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, toAPIReviewQueueItem(row))
	}
	return api.ReviewQueueList{
		Items: items,
		Calibration: api.ReviewQueueCalibration{
			Confirmed:      cal.Confirmed,
			Downgraded:     cal.Downgraded,
			Reinvestigated: cal.Reinvestigated,
			Ratio:          cal.ConfirmShare,
		},
	}, nil
}

// Inbox — stránkovaná pending fronta v D4 poradí + pravé počty + focus bod
// (UI-12). Jedno čítanie drží riadky, počty aj kalibráciu, takže
// hlavička, fronta a karta nemôžu ukazovať tri rôzne stavy fronty. Zlyhanie
// ktoréhokoľvek čítania = Internal (GUI vynechá časť, nikdy falošná nula — D3).
func (a reviewQueueAdapter) Inbox(ctx context.Context, req api.ReviewQueueInboxRequest) (api.ReviewQueueInboxPage, *api.ReviewQueueError) {
	rows, err := a.repos.ReviewQueue.ListPendingPage(ctx, req.Offset, req.Limit)
	if err != nil {
		return api.ReviewQueueInboxPage{}, api.NewReviewQueueInternal()
	}
	counts, err := a.repos.ReviewQueue.InboxCounts(ctx)
	if err != nil {
		return api.ReviewQueueInboxPage{}, api.NewReviewQueueInternal()
	}
	cal, err := a.repos.ReviewQueue.Calibration(ctx)
	if err != nil {
		return api.ReviewQueueInboxPage{}, api.NewReviewQueueInternal()
	}
	page := api.ReviewQueueInboxPage{
		Items: make([]api.ReviewQueueInboxItem, 0, len(rows)),
		Counts: api.ReviewQueueCounts{
			PendingDisputed: counts.PendingDisputed,
			PendingUnproven: counts.PendingUnproven,
			Pending:         counts.PendingTotal,
			Decided:         counts.Decided,
		},
		Calibration: api.ReviewQueueCalibration{
			Confirmed:      cal.Confirmed,
			Downgraded:     cal.Downgraded,
			Reinvestigated: cal.Reinvestigated,
			Ratio:          cal.ConfirmShare,
		},
	}
	for _, row := range rows {
		page.Items = append(page.Items, toAPIReviewQueueInboxItem(row))
	}
	// Remaining = pending − zobrazené (offset + táto stránka); nikdy záporné.
	page.Remaining = page.Counts.Pending - int64(req.Offset) - int64(len(page.Items))
	if page.Remaining < 0 {
		page.Remaining = 0
	}
	if focus, ok := a.inboxFocus(ctx, req.ItemID, page.Items); ok {
		page.Focus = &focus
	}
	return page, nil
}

// inboxFocus — focus karta: explicitné ?item= id (aj bod mimo aktuálnej stránky
// alebo už rozhodnutý bod — karta je read-only, keď nie je pending), inak prvý
// riadok stránky. Neplatné/neexistujúce id NIE je chyba stránky: deep-link
// z UI-9 panelu musí vždy otvoriť frontu, nie 404.
func (a reviewQueueAdapter) inboxFocus(ctx context.Context, itemID string, items []api.ReviewQueueInboxItem) (api.ReviewQueueInboxItem, bool) {
	if id := strings.TrimSpace(itemID); id != "" {
		if uid, rerr := parseReviewQueueID(id); rerr == nil {
			if row, err := a.repos.ReviewQueue.GetInboxRow(ctx, uid); err == nil {
				return toAPIReviewQueueInboxItem(row), true
			}
		}
	}
	if len(items) == 0 {
		return api.ReviewQueueInboxItem{}, false
	}
	return items[0], true
}

// toAPIReviewQueueInboxItem — store inbox riadok → api riadok + kontext
// investigácie (band z priority 1..4 = D4 poradie, stav, verdikt, modely).
func toAPIReviewQueueInboxItem(row store.ReviewQueueInboxRow) api.ReviewQueueInboxItem {
	return api.ReviewQueueInboxItem{
		ReviewQueueItem:      toAPIReviewQueueItem(row.ReviewQueueRow),
		Band:                 fmt.Sprintf("P%d", row.Priority),
		InvestigationState:   row.InvState,
		InvestigationVerdict: row.InvVerdict,
		AgentModel:           row.AgentModel,
		VerifierModel:        row.VerifierModel,
	}
}

// Confirm — potvrdenie sporného PROVEN (len disputed_proven). Report sa
// NEMENÍ: PROVEN ostáva, námietka je zamietnutá; fronta nesie rozhodnutie.
func (a reviewQueueAdapter) Confirm(ctx context.Context, id, actor, note string) (api.ReviewQueueActionResult, *api.ReviewQueueError) {
	uid, rerr := parseReviewQueueID(id)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	row, rerr := a.getRow(ctx, uid)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	if row.Kind != store.ReviewKindDisputedProven {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueWrongKind(
			fmt.Sprintf("kind %q cannot be confirmed; confirm applies only to %s", row.Kind, store.ReviewKindDisputedProven))
	}
	if err := a.repos.ReviewQueue.Resolve(ctx, uid, store.ReviewActionConfirmProven, actor, note); err != nil {
		return api.ReviewQueueActionResult{}, mapReviewQueueResolveError(err)
	}
	return reviewQueueResult(row, store.ReviewActionConfirmProven), nil
}

// Downgrade — zhodenie sporného PROVEN na UNRESOLVED (len disputed_proven).
// Fronta + report sa menia v JEDNEJ tx: ak Resolve zistí, že bod je už
// rozhodnutý, rollback vráti aj report (žiadny downgrade bez rozhodnutia).
// Poradie: Get (kind) → report downgrade → Resolve → Commit.
func (a reviewQueueAdapter) Downgrade(ctx context.Context, id, actor, note string) (api.ReviewQueueActionResult, *api.ReviewQueueError) {
	uid, rerr := parseReviewQueueID(id)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	if a.pool == nil {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
	}
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
	}
	defer func() { _ = tx.Rollback(ctx) }()

	repos := store.NewRepos(tx)
	row, err := repos.ReviewQueue.Get(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return api.ReviewQueueActionResult{}, api.NewReviewQueueNotFound()
		}
		return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
	}
	if row.Kind != store.ReviewKindDisputedProven {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueWrongKind(
			fmt.Sprintf("kind %q cannot be downgraded; downgrade applies only to %s", row.Kind, store.ReviewKindDisputedProven))
	}
	// Report downgrade: metóda zámerne mimo ReportRepository rozhrania (S3
	// precedens — volá ju len TTL sweep a teraz review downgrade), preto sa
	// stavia priamo nad tx.
	reports := store.NewPgxReportRepository(tx)
	if err := reports.DowngradeReportToUnresolved(ctx, row.InvestigationID, reviewDowngradeSegment(note)); err != nil {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
	}
	if err := repos.ReviewQueue.Resolve(ctx, uid, store.ReviewActionDowngradeUnresolved, actor, note); err != nil {
		return api.ReviewQueueActionResult{}, mapReviewQueueResolveError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
	}
	result := reviewQueueResult(row, store.ReviewActionDowngradeUnresolved)
	result.ReportRootCauseStatus = "UNRESOLVED"
	return result, nil
}

// Reinvestigate — nový beh nad podkladovým klastrom (oba druhy).
//
// Poradie je TRIGGER PRED Resolve: trigger má vlastnú anti-redundancy bránu
// (12 h okno / bežiaci ekvivalent) a keď ho odmietne, fronta MUSÍ ostať
// pending — inak by review bod tvrdil „poslané na nový beh" bez behu. Ak
// trigger uspeje a Resolve medzitým padne na už-rozhodnutý bod (súbeh dvoch
// reviewerov), vráti sa 409; nový beh už beží (dokumentované race, idempotency
// kľúč chráni retry toho istého volajúceho).
//
// Cieľ: investigation → problem_cluster → prvý člen klastra → existujúci
// TriggerInvestigation (zrkadlo GUI handleGUIProblemInvestigate; štandardný
// toolset v1 — rozšírený toolset je mimo rozsahu S4).
func (a reviewQueueAdapter) Reinvestigate(ctx context.Context, id, actor, note string) (api.ReviewQueueActionResult, *api.ReviewQueueError) {
	uid, rerr := parseReviewQueueID(id)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	row, rerr := a.getRow(ctx, uid)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	problemID, rerr := reviewReinvestigateProblemID(ctx, a.repos, row.InvestigationID)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	if a.trigger == nil {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueConflict(
			"investigation trigger is not mounted; start the investigate worker before reinvestigating")
	}
	outcome, terr := a.trigger.TriggerInvestigation(ctx, problemID)
	if terr != nil {
		return api.ReviewQueueActionResult{}, reviewQueueTriggerError(terr)
	}
	if err := a.repos.ReviewQueue.Resolve(ctx, uid, store.ReviewActionReinvestigate, actor, note); err != nil {
		return api.ReviewQueueActionResult{}, mapReviewQueueResolveError(err)
	}
	result := reviewQueueResult(row, store.ReviewActionReinvestigate)
	result.NewInvestigationID = outcome.InvestigationID
	return result, nil
}

// Close — uzavretie cenného nálezu ako nálezu (len unproven_finding). Report
// ostáva UNPROVEN: „uzavrieť ako nález" je rozhodnutie reviewera, nie zmena
// verdiktu (S-R2).
func (a reviewQueueAdapter) Close(ctx context.Context, id, actor, note string) (api.ReviewQueueActionResult, *api.ReviewQueueError) {
	uid, rerr := parseReviewQueueID(id)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	row, rerr := a.getRow(ctx, uid)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	if row.Kind != store.ReviewKindUnprovenFinding {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueWrongKind(
			fmt.Sprintf("kind %q cannot be closed as a finding; close applies only to %s", row.Kind, store.ReviewKindUnprovenFinding))
	}
	if err := a.repos.ReviewQueue.Resolve(ctx, uid, store.ReviewActionCloseAsFinding, actor, note); err != nil {
		return api.ReviewQueueActionResult{}, mapReviewQueueResolveError(err)
	}
	return reviewQueueResult(row, store.ReviewActionCloseAsFinding), nil
}

// Decide — konsolidované rozhodnutie GUI (UI-10, LD3): fronta +
// prípadný downgrade reportu + E-08 feedback v JEDNEJ tx, takže sa nikdy
// nemôže stať, že fronta tvrdí rozhodnutie a feedback (kalibrácia S-R4,
// notifikačné signály) ho nevidí — alebo naopak.
//
// Poradie: Get (stav + kind) → 2-krokový guard → kind guard → report downgrade
// (len downgrade) → Resolve → feedback insert. reinvestigate sa tu ZÁMERNE
// NEspúšťa: nový beh štartuje až scheduler po undo okne (LD2), aby undo
// neznamenalo ukončenie už bežiaceho behu.
func (a reviewQueueAdapter) Decide(ctx context.Context, req api.ReviewDecideRequest) (api.ReviewQueueActionResult, *api.ReviewQueueError) {
	uid, domain, rerr := a.reviewDecideTarget(req)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
	}
	defer func() { _ = tx.Rollback(ctx) }()

	repos := store.NewRepos(tx)
	row, rerr := a.reviewDecideRow(ctx, repos, uid, domain, req.ConfirmStep)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	if domain == store.ReviewActionDowngradeUnresolved {
		reports := store.NewPgxReportRepository(tx)
		if err := reports.DowngradeReportToUnresolved(ctx, row.InvestigationID, reviewDowngradeSegment(req.Note)); err != nil {
			return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
		}
	}
	if err := repos.ReviewQueue.Resolve(ctx, uid, domain, req.Actor, req.Note); err != nil {
		return api.ReviewQueueActionResult{}, mapReviewQueueResolveError(err)
	}
	if err := repos.Feedback.Create(ctx, reviewDecideFeedback(row, domain, req)); err != nil {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
	}
	if err := tx.Commit(ctx); err != nil {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
	}
	return reviewDecideResult(row, domain), nil
}

// reviewDecideTarget — vstupná časť Decide: id → UUID, akcia →
// doména, actor a pool. Vyčlenené z Decide kvôli gocognit budgetu ≤13
// (sonar go:S3776 má prah 15); poradie kontrol je záväzné — id sa parsuje
// pred doménou, aby nevalidné id nezakrylo nevalidnú akciu.
func (a reviewQueueAdapter) reviewDecideTarget(req api.ReviewDecideRequest) (pgtype.UUID, string, *api.ReviewQueueError) {
	uid, rerr := parseReviewQueueID(req.ID)
	if rerr != nil {
		return pgtype.UUID{}, "", rerr
	}
	domain, ok := api.ReviewDecideDomainAction(req.Action)
	if !ok {
		// Handler akciu validuje skôr; sem sa dostane len programátorská chyba
		// alebo obídený handler — 400, nie tiché domyslenie rozhodnutia.
		return pgtype.UUID{}, "", api.NewReviewQueueValidation(
			fmt.Sprintf("action %q is not a known review decision", req.Action))
	}
	if req.Actor == "" {
		return pgtype.UUID{}, "", api.NewReviewQueueValidation("actor is required for a review decision")
	}
	if a.pool == nil {
		return pgtype.UUID{}, "", api.NewReviewQueueInternal()
	}
	return uid, domain, nil
}

// reviewDecideRow — načítanie bodu + stavový a druhový guard v jednej tx
// non-pending bod vracia 409 s AKTUÁLNYM stavom (operátor vidí
// čo s bodom medzitým urobil niekto iný), kind guard drží 2-krokové PROVEN.
func (a reviewQueueAdapter) reviewDecideRow(ctx context.Context, repos store.Repos, uid pgtype.UUID, domain string, confirmStep int) (store.ReviewQueueRow, *api.ReviewQueueError) {
	row, err := repos.ReviewQueue.Get(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return store.ReviewQueueRow{}, api.NewReviewQueueNotFound()
		}
		return store.ReviewQueueRow{}, api.NewReviewQueueInternal()
	}
	if row.Status != store.ReviewStatusPending {
		return store.ReviewQueueRow{}, api.NewReviewQueueAlreadyResolvedState(row.Status)
	}
	if guard := reviewDecideKindGuard(row.Kind, domain, confirmStep); guard != nil {
		return store.ReviewQueueRow{}, guard
	}
	return row, nil
}

// reviewDecideResult — výsledok po commite: downgrade musí
// operandovi ukázať UNRESOLVED stav reportu, inak je odpoveď zavádzajúca.
func reviewDecideResult(row store.ReviewQueueRow, domain string) api.ReviewQueueActionResult {
	result := reviewQueueResult(row, domain)
	if domain == store.ReviewActionDowngradeUnresolved {
		result.ReportRootCauseStatus = "UNRESOLVED"
	}
	return result
}

// reviewDecideKindGuard — doménové obmedzenia druhu a 2-krokové PROVEN (issue
// #295 krok 2). `confirm` na unproven_finding je potvrdenie cenného nálezu ako
// PROVEN — najsilnejšie tvrdenie v systéme, preto vyžaduje explicitné druhé
// potvrdenie (confirm_step=2); disputed_proven je jednokrokové (reviewer už
// rozhoduje spor, ktorého PROVEN existuje).
func reviewDecideKindGuard(kind, domain string, confirmStep int) *api.ReviewQueueError {
	switch domain {
	case store.ReviewActionConfirmProven:
		if kind == store.ReviewKindUnprovenFinding && confirmStep != api.ReviewDecideConfirmStepSecond {
			return api.NewReviewQueueTwoStepRequired(
				"confirming an unproven finding as PROVEN needs a second explicit confirmation (confirm_step=2)")
		}
		return nil
	case store.ReviewActionDowngradeUnresolved:
		if kind != store.ReviewKindDisputedProven {
			return api.NewReviewQueueWrongKind(fmt.Sprintf(
				"kind %q cannot be downgraded; downgrade applies only to %s", kind, store.ReviewKindDisputedProven))
		}
		return nil
	case store.ReviewActionCloseAsFinding:
		if kind != store.ReviewKindUnprovenFinding {
			return api.NewReviewQueueWrongKind(fmt.Sprintf(
				"kind %q cannot be closed as a finding; close applies only to %s", kind, store.ReviewKindUnprovenFinding))
		}
		return nil
	case store.ReviewActionReinvestigate:
		// reinvestigate patrí obom druhom (S-R2 aj S-R3 akcia).
		return nil
	default:
		return api.NewReviewQueueValidation(fmt.Sprintf("action %q is not a known review decision", domain))
	}
}

// reviewDecideFeedback — E-08 riadok pre rozhodnutie (LD3): rating
// zrkadlí rozhodnutie, note = „prečo" reviewera, evidence = JEDEN element
// s review_queue_id (väzba pre undo) a doménovou akciou (audit/čitateľnosť).
//
// corrected_root_cause ostáva ZÁMERNE prázdny (NULL): jeho neprázdna hodnota
// zapína correctionPresent signál (feedbackSignals v notify_adapters.go), teda
// false-positive pamäť/notifikácie z rozhodnutia, ktoré žiadnu korekciu
// neobsahuje. Reviewerov text patrí do note, nie do koreňovej príčiny.
func reviewDecideFeedback(row store.ReviewQueueRow, domain string, req api.ReviewDecideRequest) store.InvestigationFeedback {
	evidence, err := json.Marshal([]map[string]string{{
		reviewDecideEvidenceReviewID: row.ID.String(),
		reviewDecideEvidenceAction:   domain,
	}})
	if err != nil {
		// Marshal mapy stringov nemôže zlyhať (žiadne nepodporované typy);
		// prázdne evidence by ale rozbilo undo väzbu, preto radšej prázdny tvar
		// objektu — feedback bez väzby sa pri undo nenájde, nie cudzí.
		evidence = []byte("{}")
	}
	fb := store.InvestigationFeedback{
		ID:                 store.NewID(),
		InvestigationID:    row.InvestigationID,
		Rating:             reviewDecideRating(domain),
		CorrectedRootCause: store.NullText(),
		Note:               store.NullText(),
		Evidence:           evidence,
		CreatedBy:          req.Actor,
		CreatedAt:          time.Now().UTC(),
	}
	if req.Note != "" {
		fb.Note = store.Text(req.Note)
	}
	return fb
}

// reviewDecideRating — rozhodnutie → E-08 rating (migrácia 000009 enum).
// confirm aj close = človek potvrdzuje existujúci verdikt (confirmed);
// downgrade = verdikt bol nesprávny (incorrect); reinvestigate = človek
// nehodnotí verdikt, posiela ho na nový beh (partial).
func reviewDecideRating(domain string) string {
	switch domain {
	case store.ReviewActionDowngradeUnresolved:
		return notify.RatingIncorrect
	case store.ReviewActionReinvestigate:
		return notify.RatingPartial
	case store.ReviewActionConfirmProven, store.ReviewActionCloseAsFinding:
		return notify.RatingConfirmed
	default:
		// Kind guard pustí len 4 doménové akcie; defenzívne partial (žiadne
		// tiché „potvrdené" pre neznámu akciu).
		return notify.RatingPartial
	}
}

// Undo — vrátenie rozhodnutia do pending (krok 4): fronta +
// zmazanie feedbacku v JEDNEJ tx. Okno aj actor vynucuje store SQL (nie
// časová matematika v Go), takže undo nemôže obísť clock ani cudzie
// rozhodnutie. Zlyhanie = 409 UndoWindow (mimo okna / cudzí actor / bod nie je
// resolved) alebo 404 (neexistujúci bod).
func (a reviewQueueAdapter) Undo(ctx context.Context, id, actor string) *api.ReviewQueueError {
	uid, rerr := parseReviewQueueID(id)
	if rerr != nil {
		return rerr
	}
	if actor == "" {
		return api.NewReviewQueueValidation("actor is required for undo")
	}
	if a.pool == nil {
		return api.NewReviewQueueInternal()
	}
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return api.NewReviewQueueInternal()
	}
	defer func() { _ = tx.Rollback(ctx) }()

	repos := store.NewRepos(tx)
	row, err := repos.ReviewQueue.ReopenWithinWindow(ctx, uid, actor, reviewUndoWindow)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrReviewUndoWindow):
			return api.NewReviewQueueUndoWindow(
				"the decision is older than the undo window or was made by another actor")
		case isNotFound(err):
			return api.NewReviewQueueNotFound()
		default:
			return api.NewReviewQueueInternal()
		}
	}
	// Dôsledok rozhodnutia musí zmiznúť spolu s rozhodnutím; 0 riadkov je
	// legitímny stav (feedback sa nepodarilo zapísať, alebo ho už niekto zmazal).
	if _, err := repos.ReviewQueue.DeleteDecideFeedback(ctx, row.ID); err != nil {
		return api.NewReviewQueueInternal()
	}
	if err := tx.Commit(ctx); err != nil {
		return api.NewReviewQueueInternal()
	}
	return nil
}

// Claim — prevzatie pending bodu (krok 6). Atomický guard je v SQL
// (store.Claim); tu sa len klasifikuje miss: iný stav = 409 AlreadyResolved so
// stavom, cudzí držiteľ = 409 Claimed s menom. Ten istý actor = idempotentné OK
// (Claim v store je guarded na `actor je prázdny alebo actor=$2`).
func (a reviewQueueAdapter) Claim(ctx context.Context, id, actor string) (api.ReviewQueueActionResult, *api.ReviewQueueError) {
	uid, rerr := parseReviewQueueID(id)
	if rerr != nil {
		return api.ReviewQueueActionResult{}, rerr
	}
	if actor == "" {
		return api.ReviewQueueActionResult{}, api.NewReviewQueueValidation("actor is required for claim")
	}
	row, err := a.repos.ReviewQueue.Claim(ctx, uid, actor)
	if err != nil {
		var taken *store.ReviewClaimTakenError
		switch {
		case errors.As(err, &taken):
			if taken.State != store.ReviewStatusPending {
				return api.ReviewQueueActionResult{}, api.NewReviewQueueAlreadyResolvedState(taken.State)
			}
			return api.ReviewQueueActionResult{}, api.NewReviewQueueClaimed(taken.Actor)
		case isNotFound(err):
			return api.ReviewQueueActionResult{}, api.NewReviewQueueNotFound()
		default:
			return api.ReviewQueueActionResult{}, api.NewReviewQueueInternal()
		}
	}
	// Claim nie je rozhodnutie: status ostáva pending, action prázdna (fronta
	// nesmie tvrdiť rozhodnutie, ktoré ešte nikto neurobil).
	return api.ReviewQueueActionResult{
		ID:              row.ID.String(),
		Status:          row.Status,
		InvestigationID: row.InvestigationID.String(),
	}, nil
}

// NextPending — ďalší pending bod v D4 poradí (krok 7). Poradie drží
// store SQL (priorita → expires_at NULLS LAST → created_at); adaptér len
// prekladá id z tela na UUID (neplatné id sa IGNORUJE — vylučovací zoznam
// nesmie rozhodnúť o chybe ani o cieli; cieľ je vždy id z path).
func (a reviewQueueAdapter) NextPending(ctx context.Context, excludeIDs []string) (api.ReviewQueueItem, bool, *api.ReviewQueueError) {
	ids := make([]pgtype.UUID, 0, len(excludeIDs))
	for _, raw := range excludeIDs {
		if uid, err := store.ParseUUID(strings.TrimSpace(raw)); err == nil {
			ids = append(ids, uid)
		}
	}
	row, err := a.repos.ReviewQueue.NextPending(ctx, ids)
	if err != nil {
		if isNotFound(err) {
			return api.ReviewQueueItem{}, false, nil
		}
		return api.ReviewQueueItem{}, false, api.NewReviewQueueInternal()
	}
	return toAPIReviewQueueItem(row), true, nil
}

// DispatchReinvestigate — oneshot dispatch reinvestigate rozhodnutia pre
// scheduler (LD2). Fronta je už resolved (rozhodol človek), takže sa
// NEresolvuje znova — len cieľ klastra + trigger, tou istou cestou ako živé
// Reinvestigate (reviewReinvestigateProblemID), aby oneskorený dispatch nemal
// druhú pravdu cieľa. Vracia id nového behu (pre log stopy).
func (a reviewQueueAdapter) DispatchReinvestigate(ctx context.Context, row store.ReviewQueueRow) (string, *api.ReviewQueueError) {
	if a.trigger == nil {
		return "", api.NewReviewQueueConflict(
			"investigation trigger is not mounted; start the investigate worker before reinvestigating")
	}
	problemID, rerr := reviewReinvestigateProblemID(ctx, a.repos, row.InvestigationID)
	if rerr != nil {
		return "", rerr
	}
	outcome, terr := a.trigger.TriggerInvestigation(ctx, problemID)
	if terr != nil {
		return "", reviewQueueTriggerError(terr)
	}
	return outcome.InvestigationID, nil
}

// reviewReinvestigateProblemID — investigation → problem_cluster → prvý člen
// klastra. Member lookup berie prvý člen (ORDER BY merged_at, id v store —
// stabilné); investigation bez členov nemá čo re-investigovať → Conflict (nie
// 500: stav dát je legitímna prekážka, ktorú reviewer vidí).
//
// Voľná funkcia (nie metóda), lebo ju potrebuje aj oneskorený dispatch
// v scheduleru (DispatchReinvestigate): cieľ nového behu musí mať JEDNU pravdu,
// inak by scheduler mohol spustiť beh nad iným členom klastra než živá akcia.
func reviewReinvestigateProblemID(ctx context.Context, repos store.Repos, investigationID pgtype.UUID) (string, *api.ReviewQueueError) {
	inv, err := repos.Investigations.Get(ctx, investigationID)
	if err != nil {
		if isNotFound(err) {
			return "", api.NewReviewQueueConflict("underlying investigation no longer exists")
		}
		return "", api.NewReviewQueueInternal()
	}
	members, err := repos.Clusters.ListMembers(ctx, inv.ProblemClusterID)
	if err != nil {
		return "", api.NewReviewQueueInternal()
	}
	if len(members) == 0 {
		return "", api.NewReviewQueueConflict("underlying problem cluster has no member instances to reinvestigate")
	}
	return members[0].ProblemInstanceID.String(), nil
}

// getRow — review bod podľa UUID (NotFound vs Internal). Jediné miesto
// mapovania ErrNotFound pre čítanie.
func (a reviewQueueAdapter) getRow(ctx context.Context, uid pgtype.UUID) (store.ReviewQueueRow, *api.ReviewQueueError) {
	row, err := a.repos.ReviewQueue.Get(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return store.ReviewQueueRow{}, api.NewReviewQueueNotFound()
		}
		return store.ReviewQueueRow{}, api.NewReviewQueueInternal()
	}
	return row, nil
}

// parseReviewQueueID — {id} (holý reťazec z chi) → pgtype.UUID. Neplatný tvar
// = 400 Validation (chi overuje len prítomnosť segmentu, nie UUID gramotnosť;
// rovnaký dôvod ako parseClusterID).
func parseReviewQueueID(id string) (pgtype.UUID, *api.ReviewQueueError) {
	uid, err := store.ParseUUID(strings.TrimSpace(id))
	if err != nil {
		return pgtype.UUID{}, api.NewReviewQueueValidation(fmt.Sprintf("review id %q is not a valid UUIDv7", id))
	}
	return uid, nil
}

// mapReviewQueueResolveError — store Resolve chyba → api chyba. Terminálny bod
// (resolved/expired) = AlreadyResolved; neexistujúci = NotFound; iné = 500.
func mapReviewQueueResolveError(err error) *api.ReviewQueueError {
	switch {
	case errors.Is(err, store.ErrReviewAlreadyResolved):
		return api.NewReviewQueueAlreadyResolved()
	case isNotFound(err):
		return api.NewReviewQueueNotFound()
	default:
		return api.NewReviewQueueInternal()
	}
}

// reviewQueueTriggerError — trigger seam chyba → api chyba. Anti-redundancy a
// utlmenie sú legitímne prekážky (409 Conflict, queue ostáva pending); chyba
// perzistencie = 500. Detail nesie bežiaci beh + zvyšok okna, aby reviewer
// vedel, kedy skúsiť znova.
func reviewQueueTriggerError(terr *api.TriggerError) *api.ReviewQueueError {
	switch terr.Kind {
	case api.TriggerErrProblemNotFound:
		return api.NewReviewQueueConflict("underlying problem instance no longer exists")
	case api.TriggerErrProblemMuted:
		return api.NewReviewQueueConflict("underlying problem is muted; unmute it before reinvestigating")
	case api.TriggerErrAntiRedundancy:
		return api.NewReviewQueueConflict(fmt.Sprintf(
			"equivalent investigation is already running or within the 12 h window (investigation %q, retry after %s)",
			terr.InvestigationID, terr.RetryAfter.String()))
	default:
		return api.NewReviewQueueInternal()
	}
}

// reviewDowngradeSegment — deterministický verdict_reason segment s poznámkou
// reviewera (bounded 300 znakov + elipsa). Prázdna poznámka = holý segment
// (dôvod downgradu ostáva čitateľný, žiadne prázdne „note:").
func reviewDowngradeSegment(note string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return reviewDowngradeSegmentHead
	}
	if utf8.RuneCountInString(note) > reviewDowngradeNoteMax {
		runes := []rune(note)
		note = string(runes[:reviewDowngradeNoteMax]) + "…"
	}
	return reviewDowngradeSegmentHead + "; reason: " + note
}

// reviewQueueResult — úspešný výsledok akcie (ID/status/action/investigation).
func reviewQueueResult(row store.ReviewQueueRow, action string) api.ReviewQueueActionResult {
	return api.ReviewQueueActionResult{
		ID:              row.ID.String(),
		Status:          store.ReviewStatusResolved,
		Action:          action,
		InvestigationID: row.InvestigationID.String(),
	}
}

// toAPIReviewQueueItem — store riadok → api položka. NULL voliteľné polia
// ostávajú nil/rezy (žiadne falošné prázdne objekty). Survivors sú raw jsonb
// bajty (store ich nedecoduje — models.go konvencia); JSON odpoveď ich emituje
// verbatim.
func toAPIReviewQueueItem(row store.ReviewQueueRow) api.ReviewQueueItem {
	item := api.ReviewQueueItem{
		ID:                       row.ID.String(),
		InvestigationID:          row.InvestigationID.String(),
		Kind:                     row.Kind,
		Statement:                row.Statement,
		ContradictingEvidenceIDs: row.ContradictingEvidenceIDs,
		Status:                   row.Status,
		Actor:                    row.Actor,
		Note:                     row.Note,
		CreatedAt:                row.CreatedAt,
	}
	if row.VerifierObjection.Valid {
		objection := row.VerifierObjection.String
		item.VerifierObjection = &objection
	}
	if len(row.Survivors) > 0 {
		item.Survivors = json.RawMessage(row.Survivors)
	}
	if row.Action.Valid {
		item.Action = row.Action.String
	}
	if row.ExpiresAt.Valid {
		expires := row.ExpiresAt.Time
		item.ExpiresAt = &expires
	}
	if row.ResolvedAt.Valid {
		resolved := row.ResolvedAt.Time
		item.ResolvedAt = &resolved
	}
	return item
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// (UI-12: Inbox — stránkovaná pending fronta v D4 poradí (ListPendingPage
// offset/limit) + pravé počty (InboxCounts: pending per druh / celkom / rozhodnuté)
// + kalibrácia + focus bod z ?item= (GetInboxRow, neplatné id padne na prvú položku);
// toAPIReviewQueueInboxItem mapuje band z investigation.priority a kontext investigácie)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
