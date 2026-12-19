package main

// Notify adaptér — kompozičný koreň notifikačnej vrstvy requirement
// F-501, §2.6). Core balík internal/core/notify je import-free
// voči store/config/telemetry (vrstvenie §4.5): tento súbor je JEDINÉ
// miesto, kde sa notify stretne s reálnym store (E-12/E-13), configom
// (authority matrix) a otel metrom — rovnaký vzor ako investigate/funnel.
//
// Tok: Manager.OnClosed (closed prechod) → notifyOnClosed → načítaj
// investigation → cluster → members → instances → report → NotificationContext
// → Dispatcher.Dispatch (routing + enforcement) → RoutingDecision[]
// (odoslanie samotné je requirement, tu sa len rozhodne a zapíše metrika).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// --- E-12 pravidlá: store → notify.RulesReader -----------------------------

// notifyRulesReader — adaptér store.NotificationRepository na
// notify.RulesReader. Mapuje store.NotificationRule na doménový view
// (projekcia byte-za-byte; jsonb `match` parsuje až rules engine — fail-loud
// na neznámy kľúč je jeho zodpovednosť, AK-501-1).
type notifyRulesReader struct {
	repo store.NotificationRepository
}

func (r notifyRulesReader) ListRules(ctx context.Context, limit int32) ([]domain.NotificationRuleView, error) {
	rows, err := r.repo.ListRules(ctx, limit)
	if err != nil {
		return nil, err
	}
	out := make([]domain.NotificationRuleView, 0, len(rows))
	for _, row := range rows {
		out = append(out, domain.NotificationRuleView{
			ID:          uuidString(row.ID),
			Match:       row.Match,
			Channel:     row.Channel,
			Target:      row.Target,
			Template:    row.Template,
			MuteWindow:  int(row.MuteWindow),
			MinInterval: int(row.MinInterval),
		})
	}
	return out, nil
}

// --- E-13 história: store → notify.SentProvider ----------------------------

// notifySentProvider — adaptér store.NotificationRepository na
// notify.SentProvider. E-13 nemá cluster_id (schéma zamrznutá): store metóda
// LastSentForRuleCluster odvodí kopu cez report → investigation → cluster.
type notifySentProvider struct {
	repo store.NotificationRepository
}

func (p notifySentProvider) LastSent(ctx context.Context, ruleID, clusterID string) (notify.SentRecord, error) {
	rid, err := store.ParseUUID(ruleID)
	if err != nil {
		return notify.SentRecord{}, err
	}
	cid, err := store.ParseUUID(clusterID)
	if err != nil {
		return notify.SentRecord{}, err
	}
	lastSent, lastRetry, err := p.repo.LastSentForRuleCluster(ctx, rid, cid)
	if err != nil {
		return notify.SentRecord{}, err
	}
	rec := notify.SentRecord{RuleID: ruleID, ClusterID: clusterID}
	if lastSent.Valid {
		rec.LastSentAt = lastSent.Time
	}
	if lastRetry.Valid {
		rec.LastRetryAt = lastRetry.Time
	}
	return rec, nil
}

// --- requirement tier engine: store → notify seams -------------------------------
//
// Tier engine (internal/core/notify/tier.go, decision record) zostáva import-free
// voči store/config/telemetry (§4.5, AK-502-8) — všetky reálne vstupy
// montuje tento súbor, rovnako ako pri requirement dispatcherovi.

// tierStateAdapter — adaptér store.TierStateRepository na
// notify.TierStateProvider (ADR D2). Nenájdený stav = zero TierState, nil
// error (SentProvider sémantika: chýbajúca história nie je chyba, je to
// "cooldown sa neuplatní" — nikdy pád notifikačného hooku na prázdnej DB).
type tierStateAdapter struct {
	repo store.TierStateRepository
}

func (a tierStateAdapter) TierStateForCluster(ctx context.Context, clusterID string) (notify.TierState, error) {
	if a.repo == nil {
		return notify.TierState{}, nil
	}
	row, err := a.repo.GetTierState(ctx, clusterID)
	if errors.Is(err, store.ErrNotFound) {
		return notify.TierState{}, nil
	}
	if err != nil {
		return notify.TierState{}, err
	}
	return notify.TierState{
		LastSentAt:         row.LastSentAt,
		LastVerdict:        row.LastVerdict,
		LastSeverityMedian: row.LastSeverityMedian,
		LastDigestDay:      row.LastDigestDay,
		LastStallReason:    row.LastStallReason,
	}, nil
}

// MarkTierSent — ADR D8: "sent" = rozhodnutie emitted (doručenie je requirement
// outbox). Zapisuje sa CELÝ stav riadku (upsert na cluster_id), takže Tier-1
// aj Tier-2 rozhodnutia zdieľajú JEDEN riadok kopy: cooldown číta cluster-wide
// last_sent_at, once-per-verdict gate posledný last_verdict.
//
// POZOR (mark-on-emission): cooldown kotva LastSentAt sa aktualizuje len pri
// TIER-1 emit — Tier-2 odoslanie nesmie predĺžiť Tier-1 cooldown okno (inak
// by časté Tier-2 notifikácie ticho blokovali alarmy Tier 1).
//
// Tier sa odvodzuje, lebo core rozhranie notify.TierStateProvider (zamrznuté,
// S1-S4) nesie len stav — rozhodnutie sa sem neposiela. Signál je
// LastSeverityMedian: to pole plní VÝHRADNE Tier-1 vetva (Gate eskalácia
// baseline, ADR D3); Tier-1 decision je tiež jediný, ktorý median
// zaznamenáva. `failed` alert (D6) má len stall_reason → tier2, Tier-2
// digest/verdict majú verdict → tier2.
func (a tierStateAdapter) MarkTierSent(ctx context.Context, clusterID string, state notify.TierState) error {
	if a.repo == nil {
		return nil
	}
	tier := notify.Tier2
	if state.LastSeverityMedian != "" {
		tier = notify.Tier1
	}
	next := state
	var err error
	if tier == notify.Tier1 {
		next, err = a.preserveTier1Median(ctx, clusterID, next)
	} else {
		next, err = a.preservePrevTier2(ctx, clusterID, next)
	}
	if err != nil {
		return err
	}
	return a.repo.UpsertTierState(ctx, store.NotificationTierState{
		ClusterID:          clusterID,
		Tier:               tier,
		LastSentAt:         next.LastSentAt,
		LastVerdict:        state.LastVerdict,
		LastSeverityMedian: next.LastSeverityMedian,
		LastStallReason:    state.LastStallReason,
		LastDigestDay:      state.LastDigestDay,
	})
}

// preserveTier1Median — Tier-1 emit bez známeho medianu (chýbajúci supplier)
// nesmie prepísať uloženú median baseline prázdnym: ticho by sa tým zrušila
// eskalácia override (D3). Chýbajúci riadok = bez histórie (ErrNotFound je
// tolerovaný, iná chyba sa vracia volajúcemu — rovnaká disciplína ako
// preservePrevTier2). Kotva cooldownu sa tu NEMENÍ: Tier-1 emit ju nesie
// čerstvú v `next` (ADR D8, na rozdiel od Tier-2 vetvy).
func (a tierStateAdapter) preserveTier1Median(ctx context.Context, clusterID string,
	next notify.TierState) (notify.TierState, error) {
	if next.LastSeverityMedian != "" {
		return next, nil
	}
	prev, err := a.repo.GetTierState(ctx, clusterID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return next, err
	}
	next.LastSeverityMedian = prev.LastSeverityMedian
	return next, nil
}

// preservePrevTier2 — Tier-2 emit nesmie prepísať Tier-1 kotvy uložené
// v riadku kopy: pôvodná kotva cooldownu (LastSentAt) ani median baseline (D3,
// prázdne pole by ticho zrušilo eskalácia override). Chýbajúci riadok = bez
// histórie (ErrNotFound je tolerovaný, iná chyba sa vracia volajúcemu).
func (a tierStateAdapter) preservePrevTier2(ctx context.Context, clusterID string,
	next notify.TierState) (notify.TierState, error) {
	prev, err := a.repo.GetTierState(ctx, clusterID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return next, err
	}
	if !prev.LastSentAt.IsZero() {
		// Zachovaj pôvodnú Tier-1 kotvu cooldownu.
		next.LastSentAt = prev.LastSentAt
	}
	// Median baseline (D3) patrí Tier-1 rozhodnutiu: Tier-2 emit nesmie
	// prepísať uložený median prázdnym (ticho by zrušil eskaláciu).
	if next.LastSeverityMedian == "" {
		next.LastSeverityMedian = prev.LastSeverityMedian
	}
	return next, nil
}

// MarkDigestSent — globálny digest riadok (cluster_id = "", ADR D2). Deň sa
// zapisuje ako day-key, ktorý vyrobil cmd v konfigurovanej zóne (GNOT_TIMEZONE,
// default UTC —, D2); core ho len porovnáva (ADR rev. 1 D10).
// Existujúci riadok si ponechá svoje ostatné
// polia — digest zápis nesmie prepísať tier históriu nejakej kopy (a naopak:
// riadok "" nie je kopa, takže prenos polí nemá zmysel).
func (a tierStateAdapter) MarkDigestSent(ctx context.Context, dayKey string) error {
	if a.repo == nil {
		return nil
	}
	prev, err := a.repo.GetTierState(ctx, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	sentAt := time.Now()
	if !prev.LastSentAt.IsZero() {
		sentAt = prev.LastSentAt
	}
	return a.repo.UpsertTierState(ctx, store.NotificationTierState{
		ClusterID:          "",
		Tier:               notify.TierDigest,
		LastSentAt:         sentAt,
		LastVerdict:        prev.LastVerdict,
		LastSeverityMedian: prev.LastSeverityMedian,
		LastStallReason:    prev.LastStallReason,
		LastDigestDay:      dayKey,
	})
}

// feedbackAdapter — adaptér store.FeedbackRepository na notify.FeedbackReader
// (ADR D4). Mapuje store.InvestigationFeedback na doménový view (UUID → text,
// pgtype.Text → string); READ-ONLY — requirement feedback nikdy nezapisuje.
type feedbackAdapter struct {
	repo store.FeedbackRepository
}

func (a feedbackAdapter) ListByInvestigation(ctx context.Context, investigationID string) ([]domain.InvestigationFeedbackView, error) {
	if a.repo == nil {
		return nil, nil
	}
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return nil, err
	}
	rows, err := a.repo.ListByInvestigation(ctx, invID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.InvestigationFeedbackView, 0, len(rows))
	for _, fb := range rows {
		out = append(out, domain.InvestigationFeedbackView{
			ID:                 uuidString(fb.ID),
			InvestigationID:    uuidString(fb.InvestigationID),
			Rating:             fb.Rating,
			CorrectedRootCause: fb.CorrectedRootCause.String,
			Note:               fb.Note.String,
			CreatedBy:          fb.CreatedBy,
		})
	}
	return out, nil
}

// classifyFP — FP klasifikácia notifikačnej vrstvy (ADR D4, F-502:196):
// rating=incorrect = potvrdený FP (má ABSOLÚTNU precedenciu — jeden incorrect
// stačí, aj keď iný riadok korekciu nesie); inak korekcia existuje ⇒ nie je
// kandidát; inak (ELIMINATED_ALL ∧ žiadna korekcia) = kandidát FP. Vstupom
// je už zatriedený verdict — táto funkcia je čistá (žiadne I/O), aby sa dala
// testovať bez store (D4: klasifikácia je čitateľný seam).
func classifyFP(ratingIncorrect, correctionPresent, eliminatedAll bool) (confirmed, candidate bool) {
	if ratingIncorrect {
		return true, false
	}
	if correctionPresent {
		return false, false
	}
	return false, eliminatedAll
}

// --- requirement S6: digest agregát (DigestSource + denný timer 06:00) ------------
//
// Digest má v requirement len KLASIFIKÁCIU + deň-mark (ADR D5): transport (SMTP
// outbox, retry) je requirement. Preto tu nie je žiadny send — je tu (a) adaptér
// otvorených kôp nad E-02/E-03 a (b) in-process denný timer, ktorý agregát
// spočíta, zaloguje a označí deň.

// digestOpenStates — stavy kôp, ktoré patria do denného digestu: OTVORENÉ /
// NEVYRIEŠENÉ. `resolved` je zámerne NEprítomné — (E3) ho
// z digestu vylučuje, aby sa agregát nedeformoval mŕtvou históriou. Zoznam je
// zrkadlom domain.ProblemState hodnôt (cmd nesmie obísť store validáciu —
// ListByStates neznámy stav odmietne fail-loud).
var digestOpenStates = []string{"active", "stale", "muted"}

// digestClusterLimit — strop kôp jedného digest behu. Digest je súhrn, nie
// inventár: strop bráni neobmedzenému dopytu a je dostatočne vysoký, aby v1
// objem (jednotky kôp denne) nikdy neodrezal. Bounded, nie ladený.
const digestClusterLimit = 500

// digestInvestigationLimit — strop investigácií klastra pri FP klasifikácii
// (rovnaká bounded úvaha ako digestClusterLimit).
const digestInvestigationLimit int32 = 20

// notifyDigestSource — adaptér store.ProblemRepository + store.ClusterRepository
// na notify.DigestSource (S6). Číta otvorené/nevyriešené kopy a skladá
// deterministické DigestEntry: služby z anchorov členov (`svc`), severity a
// recidívy z E-02 (max cez členov), FP klasifikáciu cez FeedbackReader.
//
// `resolved` sa NEČÍTA vôbec (digestOpenStates), nie je to len filter navyše —
// inak by mŕtva história deformovala agregát.
type notifyDigestSource struct {
	problems       store.ProblemRepository
	clusters       store.ClusterRepository
	investigations store.InvestigationRepository
	feedback       notify.FeedbackReader
	// reports — E-07 report kopy pre quorum signál (D-3). Quorum nesie
	// `report.quorum_degraded` (models.go:116); E-02 quorum stĺpec nemá.
	// nil = bez signálu (marker sa neuplatní, nikdy pád).
	reports store.ReportRepository
	// now — injektovaný zdroj času pre LastSeenAt fallback (nil-safe).
	now func() time.Time
}

// DigestEntries — kopy so severity < threshold („default pre
// severity < high"), vrátane FP klasifikácie. Best-effort per kopa: neúplný
// člen (E-02 NotFound) sa preskočí; iná chyba sa propaguje (no silent skip).
func (s notifyDigestSource) DigestEntries(ctx context.Context, threshold domain.Severity) ([]notify.DigestEntry, error) {
	if s.problems == nil {
		return nil, nil
	}
	rows, err := s.problems.ListByStates(ctx, digestOpenStates, digestClusterLimit)
	if err != nil {
		return nil, err
	}
	// Kandidát podľa severity: digest je default pre severity < high; kopa bez
	// známej severity sa NEVYRAĎUJE (neznáma nie je dôkazom nízkej severity —
	// tichý výpadok kopy z digestu je presne ten fail-open, ktorý sa zakazuje).
	out := make([]notify.DigestEntry, 0, len(rows))
	for _, p := range rows {
		if !digestSeverityCandidate(p.SeverityMedian, threshold) {
			continue
		}
		out = append(out, s.entryFor(ctx, p))
	}
	return out, nil
}

// entryFor — jeden záznam digestu z E-02 riadku. Member-derived polia
// (služby, quorum, FP) sa čítajú len ak je kopa zviazaná s klasterom; kopa
// bez členov (orphan member záznam) je stále platný digest riadok — operátor
// ju musí vidieť (nikdy tichý výpadok).
func (s notifyDigestSource) entryFor(ctx context.Context, p store.ProblemInstance) notify.DigestEntry {
	sev := domain.Severity(p.SeverityMedian.String)
	entry := notify.DigestEntry{
		ClusterID:       uuidString(p.ID),
		Severity:        sev,
		RecurrenceCount: int(p.RecurrenceCount),
		LastSeenAt:      p.LastSeen,
	}
	if entry.LastSeenAt.IsZero() && s.now != nil {
		entry.LastSeenAt = s.now()
	}
	services := s.memberSignals(ctx, p.ID)
	entry.QuorumDegraded = s.degradedQuorum(ctx, p.ID)
	entry.CategoryFP = s.fpFor(ctx, p.ID, services)
	entry.ProblemSummary = notify.DigestSummary(services, sev, entry.RecurrenceCount)
	return entry
}

// memberSignals — služby (`svc` anchory členov kopy, zoradené). Chýbajúci
// klaster repo = bez služieb (dokumentovaná medzera; digest sa nesmie
// zastaviť kvôli chýbajúcemu členstvu).
//
// Quorum NIE JE tu: `problem_instance` (E-02) quorum stĺpec NEMÁ — quorum
// nesie **E-07 report** (`report.quorum_degraded`, models.go:116; migrácia
// 000008:15). Signál sa preto číta z reportov investigácií klastra
// (degradedQuorum), čo je reálny producent marker-a „degradovaná verifikácia"
// Predtým bol `degraded` lokálna premenná vždy `false`, takže
// marker bol v produkcii nedosiahnuteľný napriek pokrytému fake-only testu.
func (s notifyDigestSource) memberSignals(ctx context.Context, clusterID pgtype.UUID) []string {
	if s.clusters == nil {
		return nil
	}
	svc := map[string]struct{}{}
	for _, id := range s.memberIDs(ctx, clusterID) {
		inst, err := s.problems.Get(ctx, id)
		if err != nil {
			continue
		}
		for _, a := range decodeAnchors(inst.Anchors) {
			if a.Type == "svc" && a.Value != "" {
				svc[a.Value] = struct{}{}
			}
		}
	}
	return sortedKeys(svc)
}

// degradedQuorum — aspoň jeden report investigácie kopy nesie degradovanú
// verifikáciu (E-07 `report.quorum_degraded`; /357). Čítanie je
// best-effort: chýbajúci repo/report alebo chyba = bez signálu (nikdy fake
// klasifikácia ani pád digest behu — rovnaká disciplína ako fpFor).
func (s notifyDigestSource) degradedQuorum(ctx context.Context, clusterID pgtype.UUID) bool {
	if s.reports == nil || s.investigations == nil || !clusterID.Valid {
		return false
	}
	for _, invID := range s.clusterInvestigationIDs(ctx, clusterID) {
		uid, err := store.ParseUUID(invID)
		if err != nil {
			continue
		}
		rep, err := s.reports.GetByInvestigation(ctx, uid)
		if err != nil {
			continue
		}
		if rep.QuorumDegraded {
			return true
		}
	}
	return false
}

// memberIDs — E-03b členovia kopy (prázdne pri chybe čítania: členstvo nie je
// dôvod na pád digest behu — best-effort súhrn).
func (s notifyDigestSource) memberIDs(ctx context.Context, clusterID pgtype.UUID) []pgtype.UUID {
	if !clusterID.Valid {
		return nil
	}
	members, err := s.clusters.ListMembers(ctx, clusterID)
	if err != nil {
		return nil
	}
	out := make([]pgtype.UUID, 0, len(members))
	for _, m := range members {
		out = append(out, m.ProblemInstanceID)
	}
	return out
}

// fpFor — FP klasifikácia kopy (ADR D4): `ELIMINATED_ALL` cez najnovšiu
// investigáciu klastra + feedback. V1 realita: digest číta FP signál, ale
// verdict z E-07 sa tu NEDÁ získať bez investigation lookupu — preto je
// signál LEN to, čo vie cmd overiť priamo: existuje feedback s ratingom
// `incorrect` na niektorej investigácii kopy ⇒ potvrdený FP.
//
// Keď investigation/feedback nie je nakonfigurovaný (v1 prevádzka), FP
// kandidát sa NEUPLATŇUJE (false) — nikdy fake klasifikácia.
func (s notifyDigestSource) fpFor(ctx context.Context, clusterID pgtype.UUID, _ []string) bool {
	if s.feedback == nil || !clusterID.Valid {
		return false
	}
	invIDs := s.clusterInvestigationIDs(ctx, clusterID)
	for _, invID := range invIDs {
		fbs, err := s.feedback.ListByInvestigation(ctx, invID)
		if err != nil {
			continue
		}
		for _, fb := range fbs {
			if fb.Rating == notify.RatingIncorrect {
				return true
			}
		}
	}
	return false
}

// clusterInvestigationIDs — investigácie klastra (kusy pre FP klasifikáciu).
// Neúspech = žiadne (FP sa neuplatní) — dokumentovaná medzera, nie pád.
func (s notifyDigestSource) clusterInvestigationIDs(ctx context.Context, clusterID pgtype.UUID) []string {
	if s.investigations == nil {
		return nil
	}
	rows, err := s.investigations.ListByCluster(ctx, clusterID, digestInvestigationLimit)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(rows))
	for _, inv := range rows {
		out = append(out, uuidString(inv.ID))
	}
	return out
}

// digestSeverityCandidate — kopa patrí do digestu, keď jej MAX severity je
// POD threshold (default pre severity < high). Neznáma severity
// (prázdne/null stĺpec) sa NEVYRAĎUJE — neznámy údaj nie je dôkaz nízkej
// severity; vyradenie by bolo tiché (fail-open zakázaný).
func digestSeverityCandidate(sev pgtype.Text, threshold domain.Severity) bool {
	if !sev.Valid || sev.String == "" {
		return true
	}
	return domain.Severity(sev.String).Weight() < threshold.Weight()
}

// --- denný timer (06:00 v konfigurovanej zóne) ------------------------------

// digestHour — hodina denného digest behu (Q-704
// „digest 1× denne 06:00"). Zóna je GNOT_TIMEZONE (D2: default
// UTC; interný deployment pinuje Europe/Bratislava). Hodina parameterizovaná
// NIE je: je to väzbová norma, nie ladenie.
const digestHour = 6

// notifyDigestWiring — závislosti denného digest behu (S6). `now` a `loc`
// sú injektovateľné (determinizmus: testy nikdy nespia ani nečítajú systémový
// čas), nil `loc` znamená UTC (D2: GNOT_TIMEZONE defaultuje UTC).
type notifyDigestWiring struct {
	src   notify.DigestSource
	state notify.TierStateProvider
	now   func() time.Time
	loc   *time.Location
	// threshold — horná hranica severity digestu (< high).
	threshold domain.Severity
	// metrics — histogram počtu záznamov digestu (requirement S7, ADR D8); nil =
	// bez metrík (staršia montáž / test), nikdy pád.
	metrics notify.MetricsRecorder
	// log — diagnostický logger behu.
	log invLogger
}

// nextDigestFire — najbližší 06:00 v danej zóne PO `from`. Deterministická
// funkcia (žiadny time.Now vnútri): testy ju overujú priamo na hraniciach
// (DST: Europe/Bratislava CET/CEST — prechodom sa posúva wall-clock kotva, nie
// časová os; preto sa počíta z kalendárnych polí v zóne, nie sčítaním
// `24 * time.Hour`, čo by na 23 h/25 h dňoch prešlo na 05:00/07:00).
//
// Ak dnešná 06:00 ešte len má nastať, vráti dnes; inak zajtra. Presne 06:00:00
// = UŽ NASTALO (vráti zajtra) — interval je [fire, fire+24 h), takže beh na
// presnej hranici sa nesmie spustiť dvakrát.
func nextDigestFire(from time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	at := from.In(loc)
	fire := time.Date(at.Year(), at.Month(), at.Day(), digestHour, 0, 0, 0, loc)
	if !fire.After(at) {
		fire = time.Date(at.Year(), at.Month(), at.Day()+1, digestHour, 0, 0, 0, loc)
	}
	return fire
}

// startNotifyDigest — denný digest worker (S6; vzor startFunnelRecompute:
// wg.Add/go/defer Done, telo končí na ctx). Timer sa počíta na najbližšiu
// 06:00 v zóne wiringu (GNOT_TIMEZONE, default UTC —, D2) a po
// KAŽDOM behu sa prepočíta znova (timer sa
// neopakuje sám — jednorazový timer korektne prežije DST aj suspend stroja,
// `time.Ticker` s 24 h by na 23 h/25 h dňoch utekal o hodinu).
//
// Chýbajúci seam (nil src) = worker sa nespustí vôbec (žiadna gorutina, žiadny
// tichý beh naprázdno — rovnaká úvaha ako investigate worker).
func startNotifyDigest(ctx context.Context, wg *sync.WaitGroup, w notifyDigestWiring) {
	if w.src == nil {
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		now := w.nowOrNow()
		loc := orUTC(w.loc)
		timer := time.NewTimer(w.untilNext(now, loc))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				w.runDigest(ctx)
				timer.Reset(w.untilNext(w.nowOrNow(), loc))
			}
		}
	}()
}

// untilNext — čas do najbližšej 06:00 (nikdy ≤ 0, aby Reset nespustil beh
// okamžite v slučke). Chýbajúci interval prepínač je len na čítateľnosť.
func (w notifyDigestWiring) untilNext(now time.Time, loc *time.Location) time.Duration {
	d := nextDigestFire(now, loc).Sub(now)
	if d <= 0 {
		d = time.Minute
	}
	return d
}

// runDigest — jeden denný beh: postav agregát, zaloguj VŽDY (aj prázdny —
// prázdny digest nie je tichý stav) a pri neprázdnom obsahu označ deň.
//
// Poradie je viazané (ADR rev. 1 D10/D11): BuildDigest → log → MarkDigestSent
// LEN pri neprázdnom digeste. Prázdny digest sa deň NEmarkuje: inak by prázdny
// beh v 06:00 zablokoval reálny digest, ktorý vznikne o hodinu neskôr (kopa
// pribudne po 06:00) — a to by bol tichý výpadok notifikácie.
//
// Rozhodnutie emitted/suppressed_digest sa NErobí cez Gate (digest agregát nie
// je per-kopa rozhodnutie): deň-mark drží globálny riadok a dedup je
// idempotentný upsert — opakovaný beh v ten istý deň prepíše ten istý day-key
// (žiadny duplicitný zápis histórie).
func (w notifyDigestWiring) runDigest(ctx context.Context) {
	now := w.nowOrNow()
	dayKey := w.todayKey(now)
	decision, err := notify.BuildDigest(ctx, w.src, w.threshold, dayKey)
	if err != nil {
		// No silent skip: chyba zdroja sa hlási, deň sa NEmarkuje (ďalší beh
		// v ten deň má šancu doplniť reálny digest).
		w.logger().Error("notify: digest agregát zlyhal", map[string]any{
			"day_key": dayKey, "err": err.Error(),
		})
		return
	}
	entries := len(decision.Entries)
	result := "empty"
	if entries > 0 {
		result = "emitted"
	}
	// Metrika (S7) sa počíta pre KAŽDÝ beh agregátu — aj prázdny: prázdny
	// digest je merateľný stav (a deň sa pritom NEmarkuje, ADR rev. 1 D11).
	if w.metrics != nil {
		w.metrics.DigestEntries(entries)
	}
	w.logger().Info("notify: digest agregát", map[string]any{
		"day_key": decision.DayKey, "entries_count": entries, "result": result,
		"marker": decision.Marker,
	})
	if entries == 0 || w.state == nil {
		return
	}
	if err := w.state.MarkDigestSent(ctx, decision.DayKey); err != nil {
		w.logger().Error("notify: zápis digest dňa zlyhal", map[string]any{
			"day_key": decision.DayKey, "err": err.Error(),
		})
	}
}

// DEFER (requirement S3, digest enqueue — item 5): digest emit sa do outboxu
// NEZARAĎUJE, hoci obsah (DigestDecision.Entries + Marker) je deterministicky
// renderovateľný už v čase rozhodnutia. Blokuje to PRÍJEMCOVIA: frozen spec
// (ai_docs/tasks/TASK-2026-09-13-t503-smtp-outbox/frozen-spec.md) ani
// neviažu, KOMU má denný digest ísť (na rozdiel od Tier-1/2, kde príjemcu
// určuje authority matrix cez notify.FinalRecipients). Vymyslieť príjemcu
// (napr. „union AIRecipient+InfraRecipient") by bolo presne to inventovanie
// hodnôt, ktoré zakazuje — a doprava na nesprávnu adresu je horšia než
// žiadna (tichá strata + nesprávny kanál).
//
// Dôsledok (bez straty): digest sa DEŇ-MARKUJE (MarkDigestSent vyššie) a jeho
// obsah sa zaloguje (entries_count/marker) — deň sa nestratí a M4b (#67,
// reálny transport) doplní príjemcu aj zaradenie. Toto je zámerné ODLOŽENIE,
// nie zabudnutý kus: návrat k tomu vyžaduje binding zdroja príjemcu digestu
// (§2.6 doplnenie), nie kód.

// nowOrNow — zdroj času (nil-safe).
func (w notifyDigestWiring) nowOrNow() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

// todayKey — kalendárny deň v zóne wiringu (rovnaká sémantika ako
// notifyTierWiring.todayKey;, D2: GNOT_TIMEZONE, default UTC
// digest deň NIKDY neprekladá core — ADR rev. 1 D10).
func (w notifyDigestWiring) todayKey(now time.Time) string {
	return now.In(orUTC(w.loc)).Format("2006-01-02")
}

// logger — slog z invLogger (nil-safe: chýbajúci logger = WARN cez default).
func (w notifyDigestWiring) logger() invLogger { return w.log }

// --- otel metriky: notify.MetricsRecorder ----------------------------------

// notifyMetrics — adaptér notify.MetricsRecorder nad ZDIEĽANÝMI inštrumentmi
// telemetry.Metrics (requirements, §2.8; review finding F3).
// Jediný registračný bod notify metrík je telemetry.newNotifyInstruments —
// adaptér tu už NEREGISTRUJE druhé inštrumenty s tými istými menami (predtým
// vznikali dve sady: telemetry.Metrics ich registroval, ale neinkrementoval,
// kým táto sada registrovala a inkrementovala). Mená ani unit sa nemenia
// (Grafana kontrakt). nil metrics aj nil inštrument → no-op.
type notifyMetrics struct {
	m *telemetry.Metrics
}

// newNotifyMetrics — obal zdieľaných inštrumentov; žiadna registrácia sa tu
// nedeje (meter je už spotrebovaný v telemetry.NewMetrics, fail-fast v boote).
func newNotifyMetrics(m *telemetry.Metrics) *notifyMetrics {
	return &notifyMetrics{m: m}
}

func (m *notifyMetrics) Route(result string) {
	if m == nil || m.m == nil || m.m.NotifyRouteTotal == nil {
		return
	}
	m.m.NotifyRouteTotal.Add(context.Background(), 1, metric.WithAttributes(attribute.String("result", result)))
}

func (m *notifyMetrics) Recipients(count int) {
	if m == nil || m.m == nil || m.m.NotifyRecipients == nil {
		return
	}
	m.m.NotifyRecipients.Record(context.Background(), float64(count))
}

// Tier — gnothective_notify_tier_total{tier,result} (requirement). Prázdny `tier`
// (rozhodnutie skipped_no_decision nemá tier) sa NEEMITUJE ako prázdny label:
// séria bez hodnoty by bola nerozoznateľná od chýbajúcej — radšej sa dosadí
// ohraničená hodnota `none` (mimo Result*/Tier* enumu, len pre tento prípad).
func (m *notifyMetrics) Tier(tier, result string) {
	if m == nil || m.m == nil || m.m.NotifyTierTotal == nil {
		return
	}
	if tier == "" {
		tier = tierLabelNone
	}
	m.m.NotifyTierTotal.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("tier", tier), attribute.String("result", result)))
}

func (m *notifyMetrics) DigestEntries(count int) {
	if m == nil || m.m == nil || m.m.NotifyDigestEntries == nil {
		return
	}
	m.m.NotifyDigestEntries.Record(context.Background(), float64(count))
}

// Link — gnothective_notify_links_total{kind} (#359). `kind` prichádza
// z notify.LinkKind* slovníka (bounded 4 hodnoty); adaptér label neupravuje —
// kardinalitu drží konštrukt, nie reťazcová sanitizácia.
func (m *notifyMetrics) Link(kind string) {
	if m == nil || m.m == nil || m.m.NotifyLinksTotal == nil {
		return
	}
	m.m.NotifyLinksTotal.Add(context.Background(), 1, metric.WithAttributes(attribute.String("kind", kind)))
}

// tierLabelNone — bounded náhrada prázdneho tieru pri skipped_no_decision
// (klasifikátor nemá tier). Zámerne MIMO Tier*/Result* enumu (tier.go), aby
// sa nedal pomýliť s reálnym tierom.
const tierLabelNone = "none"

// --- payloa d: investigationID → NotificationContext ------------------------

// notifyPayloadLoader — načítanie E-04 investigation → E-03 cluster → E-03b
// members → E-02 instances → E-07 report a zloženie NotificationContext
// (frozen spec: hook dostane len investigationID). Služby sa parsujú
// z anchorov členov (`svc` anchor — rovnaká sémantika ako
// triage.ExtractAnchors, funnel.go).
type notifyPayloadLoader struct {
	investigations store.InvestigationRepository
	clusters       store.ClusterRepository
	problems       store.ProblemRepository
	reports        store.ReportRepository
}

// Load — poskladá kontext kopy. Chýbajúci report = bez verdiktu (root cause
// prázdne, quorum full) — nie chyba: notifikačný hook beží po closed, report
// existuje, ale loader je tolerantný voči neúplným dátam (best-effort).
// Tenký orchester: investigation aggregate → členovia/agregáty → report.
func (l notifyPayloadLoader) Load(ctx context.Context, investigationID string) (domain.NotificationContext, error) {
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return domain.NotificationContext{}, err
	}
	inv, err := l.investigations.Get(ctx, invID)
	if err != nil {
		return domain.NotificationContext{}, err
	}
	nctx := domain.NotificationContext{ClusterID: uuidString(inv.ProblemClusterID)}

	members, err := l.clusters.ListMembers(ctx, inv.ProblemClusterID)
	if err != nil {
		return domain.NotificationContext{}, err
	}
	agg := newClusterAggregate()
	if err := l.aggregateMembers(ctx, members, &nctx, agg); err != nil {
		return domain.NotificationContext{}, err
	}
	l.applyClusterCategory(ctx, inv.ProblemClusterID, &nctx)
	if err := l.applyReport(ctx, invID, &nctx); err != nil {
		return domain.NotificationContext{}, err
	}
	nctx.Services = sortedKeys(agg.services)
	nctx.MemberCategories = sortedKeys(agg.categories)
	// MemberFingerprints = fingerprinty členov (dedup + sorted) pre hlavičku
	// X-Gnothective-Members (requirement #41); prázdne keď kopa nemá členov.
	nctx.MemberFingerprints = sortedKeys(agg.fingerprints)
	// Flows ostáva prázdne: v1 nemá flow provider (viď requirement poznámka).
	nctx.Flows = nil
	return nctx, nil
}

// clusterAggregate — množiny z členov kopy (služby/kategórie); maximá
// severity/recurrence sa zapisujú priamo do kontextu. Oddelené od Load, aby
// plnenie nebolo jedno veľké telo (gocognit).
type clusterAggregate struct {
	services     map[string]struct{}
	categories   map[string]struct{}
	fingerprints map[string]struct{}
}

func newClusterAggregate() *clusterAggregate {
	return &clusterAggregate{
		services:     map[string]struct{}{},
		categories:   map[string]struct{}{},
		fingerprints: map[string]struct{}{},
	}
}

// aggregateMembers — prejde členov kopy a naplní agregát + maximá v kontexte.
// Neúplný člen (E-02 NotFound) sa preskočí (best-effort, rovnako ako triage
// sweep); iná chyba sa propaguje.
func (l notifyPayloadLoader) aggregateMembers(ctx context.Context, members []store.ClusterMember,
	nctx *domain.NotificationContext, agg *clusterAggregate) error {
	for _, mem := range members {
		inst, err := l.problems.Get(ctx, mem.ProblemInstanceID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return err
		}
		aggregateMember(inst, nctx, agg)
	}
	return nil
}

// aggregateMember — jeden člen: `svc` anchory → služby, kategória z anchorov,
// maximá severity/recurrence (funnel.go ExtractAnchors sémantika; typ „svc" =
// service anchor).
func aggregateMember(inst store.ProblemInstance, nctx *domain.NotificationContext, agg *clusterAggregate) {
	anchors := decodeAnchors(inst.Anchors)
	for _, a := range anchors {
		if a.Type == "svc" && a.Value != "" {
			agg.services[a.Value] = struct{}{}
		}
	}
	// fingerprint člena (16-hex sha256) = metadáta vlákna; zdedené z rovnakej
	// root cause, preto sa deduplikuje (viac členov = jeden fingerprint) a v
	// hlavičke X-Gnothective-Members nesie ako "fp-..." (requirement #41).
	if inst.Fingerprint != "" {
		agg.fingerprints[inst.Fingerprint] = struct{}{}
	}
	if inst.SeverityMedian.Valid {
		if sev := domain.Severity(inst.SeverityMedian.String); sev.Weight() > nctx.MaxSeverity.Weight() {
			nctx.MaxSeverity = sev
		}
	}
	if int(inst.RecurrenceCount) > nctx.RecurrenceCount {
		nctx.RecurrenceCount = int(inst.RecurrenceCount)
	}
	if c := triageCategoryOf(anchors); c != "" {
		agg.categories[c] = struct{}{}
	}
}

// applyClusterCategory — kategória E-03 kopy je primárna (pridá sa do
// množiny kategórií). Neúspešné čítanie sa ignoruje (best-effort — kopa
// medzitým zmazaná nesmie zhodiť notifikáciu).
func (l notifyPayloadLoader) applyClusterCategory(ctx context.Context, clusterID pgtype.UUID, nctx *domain.NotificationContext) {
	cluster, err := l.clusters.Get(ctx, clusterID)
	if err != nil || cluster.Category == "" {
		return
	}
	// kategória sa pridá do množiny cez znovupoužitie sortedKeys sémantiky:
	// držíme ju v dočasnej množine, aby dedup fungoval rovnako ako pri
	// členoch (duplicitná kategória kopy aj člena sa nesmie zdvojnásobiť).
	set := map[string]struct{}{cluster.Category: {}}
	for _, c := range nctx.MemberCategories {
		set[c] = struct{}{}
	}
	nctx.MemberCategories = sortedKeys(set)
}

// applyReport — doplní verdikt (root cause status + quorum). Chýbajúci report
// = bez verdiktu (nie chyba); iná chyba sa propaguje volajúcemu.
func (l notifyPayloadLoader) applyReport(ctx context.Context, invID pgtype.UUID, nctx *domain.NotificationContext) error {
	if l.reports == nil {
		return nil
	}
	rep, err := l.reports.GetByInvestigation(ctx, invID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	nctx.RootCauseStatus = rep.RootCauseStatus
	nctx.QuorumDegraded = rep.QuorumDegraded
	// Cenný nález (C11): pri UNPROVEN nesie notifikácia zoznam
	// survivorov s citáciami. Parsuje sa LEN pre tento stav — ostatné behy
	// report.json nečítajú (zero-diff starých notifikácií).
	nctx.UnprovenSurvivors = unprovenSurvivors(rep.RootCauseStatus, rep.JSON)
	return nil
}

// unprovenSurvivors — survivors pre payload „cenného nálezu" (C11).
//
// Survivor slovník NIE JE lokálny: rozhoduje agentloop.IsSurvivingHypothesisStatus
// (jediný zdroj definície, pattern) — vlastná kópia v adaptéri by sa
// mohla rozísť s Q7 aritmetikou a notifikácia by tvrdila iný počet survivorov
// než root_cause.status. Citácie = evidence_ids survivora (referencie do E-05),
// triedené a deduplikované, aby bol obsah deterministický; text hypotézy sa
// NEPRENÁŠA (modelový voľný text, AK-502-6).
//
// Prázdny/nevalidný report.json = prázdny zoznam (úprimná degradácia —
// notifikácia potom nesie ContentValuableFindNoSurvivors, nikdy chybu behu).
func unprovenSurvivors(status string, doc []byte) []domain.Survivor {
	if status != domain.RootCauseUnproven || len(bytes.TrimSpace(doc)) == 0 {
		return nil
	}
	var report agentloop.FinalReport
	if err := json.Unmarshal(doc, &report); err != nil {
		return nil
	}
	return survivorsFromHypotheses(report.Hypotheses)
}

// survivorsFromHypotheses — jediná extrakcia survivorov (C11
// notifikácia, S2 review queue snapshot): survivor slovník rozhoduje
// agentloop.IsSurvivingHypothesisStatus, citácie sú triedené a deduplikované
// (deterministický obsah), text hypotézy sa NEPRENÁŠA (modelový voľný text).
// Zdieľanie drží notify payload a review queue snapshot na tej istej množine —
// vlastná kópia by sa mohla rozísť s Q7 aritmetikou.
func survivorsFromHypotheses(hyps []agentloop.Hypothesis) []domain.Survivor {
	out := make([]domain.Survivor, 0, len(hyps))
	for i := range hyps {
		h := hyps[i]
		if !agentloop.IsSurvivingHypothesisStatus(h.Status) {
			continue
		}
		out = append(out, domain.Survivor{ID: h.ID, EvidenceIDs: sortedUniqueIDs(h.EvidenceIDs)})
	}
	return out
}

// sortedUniqueIDs — prázdne ID sa zahadzuje, duplicity zlúčia, výsledok
// lexikograficky triedený (deterministický obsah notifikácie).
func sortedUniqueIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// triageCategoryOf — kategória z anchorov (rovnaká sémantika ako
// triage.Category; tu lokálne, aby adaptér nepotreboval plný triage import
// v hot-path notifikácie — kategória kopy je aj tak primárna).
func triageCategoryOf(anchors []domain.Anchor) string {
	for _, a := range anchors {
		if a.Type != "err" {
			continue
		}
		up := strings.ToUpper(a.Value)
		switch {
		case strings.Contains(up, "ENOTFOUND"), strings.Contains(up, "EAI_AGAIN"):
			return "dns"
		case strings.Contains(up, "ECONNREFUSED"), strings.Contains(up, "ECONNRESET"), strings.Contains(up, "EPIPE"):
			return "conn"
		case strings.Contains(up, "401"), strings.Contains(up, "403"), strings.Contains(up, "UNAUTHORIZED"), strings.Contains(up, "FORBIDDEN"):
			return "auth"
		case strings.Contains(up, "X509"), strings.Contains(up, "CERTIFICATE"):
			return "certs"
		case strings.Contains(up, "429"), strings.Contains(up, "500"), strings.Contains(up, "502"), strings.Contains(up, "503"):
			return "http5xx"
		}
	}
	has := func(t string) bool {
		for _, a := range anchors {
			if a.Type == t {
				return true
			}
		}
		return false
	}
	if has("k8s") {
		return "k8s"
	}
	if has("host") || has("ip") {
		return "net"
	}
	return "generic"
}

// uuidString — pgtype.UUID → kanonický reťazec (neplatné UUID = "").
func uuidString(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return u.String()
}

// sortedKeys — deterministické poradie (mapy sa triedia, AK-501-2).
func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

// sortStrings — insertion sort (žiadny nový import; zoznamy sú malé).
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// --- authority config: config → notify.AuthorityConfig ---------------------

// notifyAuthorityConfig — config pola → authority matrix (config nesmie
// importovať notify; mapovanie robí cmd wiring, L1Channels vzor).
// ParseServiceOwners chyba sa vracia volajúcemu (fail-loud pri štarte).
func notifyAuthorityConfig(cfg config.Config) (notify.AuthorityConfig, error) {
	owners, err := notify.ParseServiceOwners(cfg.NotifyServiceOwners)
	if err != nil {
		return notify.AuthorityConfig{}, err
	}
	return notify.AuthorityConfig{
		// CSV príjemci: optionalCSVVar už trimuje položky — žiadny dodatočný
		// TrimSpace (rovnaké pravidlo ako AIServices/InfraCategories).
		AIRecipients:    cfg.NotifyAIRecipients,
		InfraRecipients: cfg.NotifyInfraRecipients,
		ServiceOwners:   owners,
		AIServices:      cfg.NotifyAIServices,
		InfraCategories: cfg.NotifyInfraCategories,
	}, nil
}

// --- requirement tier wiring (OnClosed + OnTerminal) ------------------------------

// notifyTierWiring — kompozičná závislosť tier rozhodnutia. Všetky externé
// vstupy core enginu sa montujú tu; nil komponent = dokumentovaná medzera
// (engine funguje ďalej, len bez histórie/feedbacku/medianu — nikdy pád).
type notifyTierWiring struct {
	state    notify.TierStateProvider
	feedback notify.FeedbackReader
	median   severityMedianSupplier
	reopened reopenDetector
	// reports — E-07 report (materializovaný artefakt F-402) pre kroky
	// navrhovaného riešenia v obsahu (D-2: „1–3 jasné kroky").
	// nil = bez krokov (obsah nesie deterministickú poznámku, nikdy pád).
	reports store.ReportRepository
	// uiBaseURL — GNOT_UI_BASE_URL pre link na detail v obsahu (D-2).
	// Prázdne = pole nesie fallback text bez absolútnej URL (žiadny
	// vymyslený host).
	uiBaseURL string
	// fastPath — GNOT_NOTIFY_FASTPATH_TIER1 (default off, AK-502-1).
	fastPath bool
	// knownPattern — číta či je kopa known-critical z funnel fast-path lookupu
	// pri jej vzniku (requirement S3, fastpath.go: fastPathRegistry). Nulový seam =
	// žiadny fast-path zápis (false) = byte-identické správanie s hardcoded
	// KnownCriticalPattern: false (regresia nula). Montuje startInvestigateWorker
	// (fn.fastPath.isKnown), lebo funnel je zostavený SKÔR než tento wiring.
	knownPattern func(context.Context, string) bool
	// outbox — hranica zaradenia správy do fronty doručenia (requirement
	// S3, D1): pri ÚSPEŠNOM emite (ResultEmitted, tier1|tier2) sa správa
	// zaradí do fronty; E-13 (história odoslaní) ostáva nedotknutá — doručenie
	// sa v M4a nevykonáva. nil = zaradenie sa preskočí (staršia montáž/test).
	outbox notify.OutboxInserter
	// authority — authority matrix pre príjemcov outbox správy (rovnaká ako
	// routing dispatchera: union vlastníkov + fallback). Prázdna konfigurácia
	// = príjemcovia prázdni (dokumentovaný stav, nie pád).
	authority notify.AuthorityConfig
	// metrics — notify.MetricsRecorder (requirement S7, ADR D8): KAŽDÉ rozhodnutie
	// Gate sa počíta (`Tier(tier,result)`), takže žiadny vstup nemá tichú
	// cestu (rovnaká filozofia ako ResultSkippedNoDecision — AK-502-4).
	// nil = bez metrík (staršia montáž / test), nikdy pád.
	metrics notify.MetricsRecorder
	// now — zdroj času (rovnaký vzor ako Dispatcher deps.Now v cmd:
	// buildNotifyDispatcher predáva time.Now; tu je injektovaný kvôli
	// deterministickým testom rozhodnutia).
	now func() time.Time
	// loc — kalendárna zóna day-key digestu (GNOT_TIMEZONE, default UTC —
	// D2). nil = UTC; produkčná montáž ju berie z konfigurácie.
	loc *time.Location
}

// orUTC — zóna alebo UTC (D2: kód defaultuje UTC; konfigurovaná
// zóna chodí z GNOT_TIMEZONE cez wiring, nikdy nie je zapečená v kóde).
func orUTC(loc *time.Location) *time.Location {
	if loc != nil {
		return loc
	}
	return time.UTC
}

// todayKey — kalendárny deň kopy v KONFIGUROVANEJ zóne (YYYY-MM-DD; issue
// #386, D2: default UTC). Nikdy sa neprekladá v core (ADR rev. 1 D10).
func (w notifyTierWiring) todayKey(now time.Time) string {
	return now.In(orUTC(w.loc)).Format("2006-01-02")
}

// tierInputFor — zloží TierInput z už načítaného kontextu kopy, načíta
// históriu (state provider) a feedback (E-08). Chyby voliteľných vstupov
// rozhodnutie NEzastavujú: chýbajúci state = bez histórie (cooldown sa
// neuplatní), chýbajúci feedback = bez FP signálu — obe sú dokumentované
// medzery, nie tichý skip (rozhodnutie vždy existuje).
//
// Vracia CELÝ vstup (nielen rozhodnutie), lebo `applyTierDecision` z neho
// pri emite stavia ČERSTVÝ stav (D-1): kotva cooldownu = `Now`, verdict =
// `Ctx.RootCauseStatus`, median baseline = `SeverityMedian`.
func (w notifyTierWiring) tierInputFor(ctx context.Context, investigationID string,
	nctx domain.NotificationContext) notify.TierInput {
	now := time.Now()
	if w.now != nil {
		now = w.now()
	}
	ratingIncorrect, correctionPresent := false, false
	if w.feedback != nil {
		fbs, err := w.feedback.ListByInvestigation(ctx, investigationID)
		if err == nil {
			ratingIncorrect, correctionPresent = feedbackSignals(fbs)
		}
	}
	median := ""
	if w.median != nil {
		if got, err := w.median(ctx, nctx.ClusterID); err == nil {
			median = got
		}
	}
	fpConfirmed, fpCandidate := classifyFP(ratingIncorrect, correctionPresent,
		nctx.RootCauseStatus == domain.RootCauseEliminatedAll)
	reopened := false
	if w.reopened != nil {
		reopened = w.reopened(ctx, investigationID)
	}
	in := w.bodyInput(ctx, investigationID)
	in.Ctx = nctx
	in.State = w.stateFor(ctx, nctx.ClusterID)
	in.FPConfirmed = fpConfirmed
	in.FPCandidate = fpCandidate
	in.FastPathEnabled = w.fastPath
	// KnownCriticalPattern — výsledok fast-path lookupu pri vzniku kopy
	// (requirement S3): funnel matchol aktivovaný human_confirmed vzor → known
	// critical (fastpath.go: fastPathRegistry). Prenos z funnel/cluster
	// stavu do tierInputFor = minimálna zmena bez novej tier logiky:
	// knownPattern seam číta in-memory registrátor, ktorý funnel plní pri
	// vzniku novej kopy. Nulový seam (staršia montáž / test / žiadny
	// fast-path zápis) = false = byte-identické správanie s pôvodným
	// hardcoded false (regresia nula). Známá v1 medzera: in-memory po
	// reštarte stratený → klasifikácia padne na PROVEN cestu (nie strata
	// notifikácie).
	in.KnownCriticalPattern = w.knownPatternValue(ctx, nctx.ClusterID)
	in.Reopened = reopened
	in.SeverityMedian = median
	in.Now = now
	in.TodayKey = w.todayKey(now)
	return in
}

// stateFor — perzistovaný tier stav kopy (ADR D2); nil/err = zero stav (bez
// histórie, cooldown sa neuplatní — dokumentovaná medzera, nie tichý skip).
// Vytiahnuté z tierInputFor (review finding S1), aby funkcia ostala pod prahmi
// funlen/CC pri rozšírení o polia tela.
func (w notifyTierWiring) stateFor(ctx context.Context, clusterID string) notify.TierState {
	if w.state == nil {
		return notify.TierState{}
	}
	got, err := w.state.TierStateForCluster(ctx, clusterID)
	if err != nil {
		return notify.TierState{}
	}
	return got
}

// bodyInput — polia tela notifikácie z materializovaného reportu (review finding S1)
// kroky (D-2), veta nálezu (AK-1), claimy s citáciami (AK-3), data-limited
// zdroje (AK-4), pokrytie dát a priame odkazy GUI (#359 — investigationID je
// E-04 id behu, NIKDY cluster; cluster ostáva notifikačná jednotka). Jedno
// čítanie reportu pre všetky polia.
func (w notifyTierWiring) bodyInput(ctx context.Context, investigationID string) notify.TierInput {
	body := w.reportBody(ctx, investigationID)
	return notify.TierInput{
		ReportSteps:        body.Steps,
		Statement:          body.Statement,
		Confidence:         body.Confidence,
		Claims:             body.Claims,
		DataLimited:        body.DataLimited,
		DataLimitedSources: body.DataLimitedSources,
		DataCoverage:       body.DataCoverageRatio,
		HasDataCoverage:    body.HasDataCoverage,
		UILinkBase:         w.uiBaseURL,
		InvestigationID:    investigationID,
	}
}

// knownPatternValue — nil-safe čítanie knownPattern seamu (rovnaký vzor ako
// state/feedback/median/reopened vyššie): nulový seam (staršia montáž / test /
// buildTierWiring bez fn) = false = byte-identické správanie s pôvodným
// hardcoded KnownCriticalPattern: false.
func (w notifyTierWiring) knownPatternValue(ctx context.Context, clusterID string) bool {
	if w.knownPattern == nil {
		return false
	}
	return w.knownPattern(ctx, clusterID)
}

// reportBody — polia tela notifikácie z materializovaného reportu investigácie
// (F-402 review finding S1): kroky, veta nálezu, claimy s citáciami
// a pokrytie dát z `report.json` + data-limited anotácia z DB stĺpcov
// (`data_limited`, `data_limited_sources` — v report.json NIE SÚ, overené na
// korpuse). Čítanie je best-effort — chýbajúci report/repo znamená prázdne
// polia (obsah nesie deterministické poznámky), NIKDY pád notifikačnej cesty.
// Zdroj pravdy pre parsovanie je notify.ReportBodyFromJSON /
// DataLimitedSourcesFromJSON (core, čistá dekompozícia JSON-u).
func (w notifyTierWiring) reportBody(ctx context.Context, investigationID string) notify.ReportBody {
	if w.reports == nil || investigationID == "" {
		return notify.ReportBody{}
	}
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return notify.ReportBody{}
	}
	rep, err := w.reports.GetByInvestigation(ctx, invID)
	if err != nil {
		return notify.ReportBody{}
	}
	body := notify.ReportBodyFromJSON(rep.JSON)
	body.DataLimited = rep.DataLimited
	body.DataLimitedSources = notify.DataLimitedSourcesFromJSON(rep.DataLimitedSources)
	return body
}

// feedbackSignals — reducer E-08 riadkov na dva klasifikačné signály:
// ratingIncorrect (aspoň jeden `incorrect`) a correctionPresent (aspoň jeden
// NEprázdny corrected_root_cause). Poznámky operátora sa nikdy nepoužijú
// (voľný text nikdy do rozhodnutia ani do mailu).
func feedbackSignals(fbs []domain.InvestigationFeedbackView) (ratingIncorrect, correctionPresent bool) {
	for _, fb := range fbs {
		if fb.Rating == notify.RatingIncorrect {
			ratingIncorrect = true
		}
		if strings.TrimSpace(fb.CorrectedRootCause) != "" {
			correctionPresent = true
		}
	}
	return ratingIncorrect, correctionPresent
}

// applyTierDecision — zapíše stav pri ÚSPEŠNEJ decision-emission (ADR D8) a
// zaloguje rozhodnutie. Suppressed_* / deferred_retry NIKDY nezapisujú stav
// (cooldown sa nemarkuje pri potlačení — inak by sa okno samo predlžovalo).
// Log envelope nesie tier/result/detail — requirement behavior sa zachováva
// žiadny transport, žiadny E-13 zápis (outbox = requirement).
//
// STAMPING (D-1, BLOCKER): zapisuje sa ČERSTVÝ stav, nie stav prečítaný PRED
// rozhodnutím. Pôvodná verzia brala `state` (stale DB read) a menila len
// `LastStallReason` — dôsledok: `UpsertTierState` fail-fast na nulový
// `last_sent_at` odmietol PRVÝ emit každej kopy (cooldown aj raz-per-verdict
// tak boli v produkcii inertné) a ďalšie emity zapisovali staré kotvy.
// Kotvy sa preto konštruujú z `input` (rozhodovací vstup) — viď freshState.
//
// Metriky (requirement S7): `gnothective_notify_tier_total{tier,result}` sa počíta
// pre KAŽDÝ výsledok Gate — vrátane suppressed_*/deferred_retry/
// skipped_no_decision. Metrika meria ROZHODNUTIA, nie odoslania: chýbajúca
// séria pre potlačený výsledok by skryla presne to, čo anti-fatigue robí.
func (w notifyTierWiring) applyTierDecision(ctx context.Context, investigationID, clusterID string,
	decision notify.TierDecision, input notify.TierInput, logger invLogger) {
	if w.metrics != nil {
		w.metrics.Tier(decision.Tier, decision.Result)
	}
	switch decision.Result {
	case notify.ResultEmitted:
		// Digest (S6) NIE JE per-kopa notifikácia: zapisuje sa LEN globálny
		// riadok (cluster_id = ""), nikdy riadok kopy — digest je denný súhrn
		// za systém, nie stav jednej kopy. Zápis kopy by navyše tvrdil
		// cooldown kotvu pre kopu, ktorá žiadnu Tier-1 notifikáciu nemala.
		if decision.Tier == notify.TierDigest {
			w.markDigestSent(ctx, investigationID, logger)
		} else {
			w.markTierSent(ctx, investigationID, clusterID, decision, input, logger)
			// requirement (D1): emit = zaradenie do fronty doručenia. Tier-1/2
			// notifikácia má obsah (BuildContent) aj príjemcov (authority);
			// digest tu NIE JE — nemá per-kopa obsah a jeho zaradenie rieši
			// digest beh (runDigest). Zlyhanie zápisu = WARN (rozhodnutie už
			// prebehlo; tichý skip zakázaný).
			w.insertOutbox(ctx, investigationID, decision, input, logger)
		}
		logger.Info("notify: tier rozhodnutie", map[string]any{
			"investigation_id": investigationID, "cluster_id": clusterID,
			"tier": decision.Tier, "result": decision.Result, "detail": decision.Detail,
			// class (C11): "valuable_find" pre UNPROVEN „cenný
			// nález" — strojový marker pre #208; prázdne pre bežné tiery.
			"class": decision.Class,
		})
	// review finding AK-2: suppressed_no_action je potlačenie s
	// ROZLÍŠITEĽNÝM dôvodom (SuppressReasonNoAction) — log ho nesie v
	// `reason`, metrika v `result` (bounded label). Stav sa NEzapisuje
	// (rovnaké pravidlo ako ostatné suppressed_*).
	case notify.ResultSuppressedCooldown, notify.ResultSuppressedOncePerVerdict,
		notify.ResultSuppressedDigest, notify.ResultSuppressedNoAction:
		logger.Info("notify: tier rozhodnutie potlačené", map[string]any{
			"investigation_id": investigationID, "cluster_id": clusterID,
			"tier": decision.Tier, "result": decision.Result, "reason": decision.SuppressReason,
		})
	case notify.ResultDeferredRetry, notify.ResultSkippedNoDecision:
		// Terminálny retry a fail-visible klasifikácia: rozhodnutie existuje,
		// ale nič sa neodosiela a stav sa nemení (D6; NIE tichý skip).
		logger.Warn("notify: tier rozhodnutie bez odoslania", map[string]any{
			"investigation_id": investigationID, "cluster_id": clusterID,
			"tier": decision.Tier, "result": decision.Result, "detail": decision.Detail,
		})
	}
}

// markDigestSent — deň-mark globálneho digest riadku (S6, ADR D2). Digest
// nemá riadok kopy, preto sa markuje LEN riadok ""; zápis zlyhania je
// fail-visible (Error log), samotné rozhodnutie sa nemení.
func (w notifyTierWiring) markDigestSent(ctx context.Context, investigationID string, logger invLogger) {
	if w.state == nil {
		return
	}
	if err := w.state.MarkDigestSent(ctx, w.todayKey(w.nowOrNow())); err != nil {
		logger.Error("notify: zápis digest dňa zlyhal", map[string]any{
			"investigation_id": investigationID, "err": err.Error(),
		})
	}
}

// markTierSent — zápis ČERSTVÉHO stavu kopy pri Tier-1/2 emit (D-1); kotvy
// stavby sú v `freshState` (kotva cooldownu = čas rozhodnutia, verdict =
// kontext kopy). Zápis zlyhania je fail-visible (Error log).
func (w notifyTierWiring) markTierSent(ctx context.Context, investigationID, clusterID string,
	decision notify.TierDecision, input notify.TierInput, logger invLogger) {
	if w.state == nil {
		return
	}
	if err := w.state.MarkTierSent(ctx, clusterID, w.freshState(input, decision)); err != nil {
		logger.Error("notify: zápis tier stavu zlyhal", map[string]any{
			"investigation_id": investigationID, "cluster_id": clusterID, "err": err.Error(),
		})
	}
}

// nowOrNow — zdroj času pre zápis (nil-safe).
func (w notifyTierWiring) nowOrNow() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

// insertOutbox — zaradí Tier-1/2 emit do fronty doručenia (requirement S3, D1).
//
// Zdroj obsahu: notify.BuildContent (deterministické polia + subject/body) —
// NIKDY raw LLM text (AK-502-6). Príjemcovia: FinalRecipients nad authority
// matrix (rovnaký union ako routing dispatchera); tier správy nemajú
// rule.Target, preto fallback target = "" (prázdny union = prázdni príjemcovia
// — dokumentovaný stav, transport v M4b rozhodne, či je prázdna obálka dôvod
// na zlyhanie pokusu).
//
// Body sa skladá z 6 polí obsahu + krokov + UI linku (BuildContent body má
// polia `Fields`; telo je deterministický text, nie HTML — SMTP transport to
// pošle ako plain text). Priority = OutboxPriority(tier) (D2, tier1 prvé).
// FirstAttempt = now (okamžitý prvý pokus). CreatedAt = now.
//
// Nil outbox inserter alebo nil obsah (nemalo by nastať pri emit) → preskoč
// s WARN; chyba zápisu → WARN (rozhodnutie už prebehlo — nesmie zhodiť hook).
func (w notifyTierWiring) insertOutbox(ctx context.Context, investigationID string,
	decision notify.TierDecision, input notify.TierInput, logger invLogger) {
	if w.outbox == nil {
		return
	}
	content := notify.BuildContent(decision, input)
	if content == nil {
		logger.Warn("notify: emit bez obsahu — outbox zápis preskočený", map[string]any{
			"investigation_id": investigationID, "tier": decision.Tier,
		})
		return
	}
	recips := notify.FinalRecipients(input.Ctx, w.authority, "")
	now := w.nowOrNow()
	// #359: každý emitovaný priamy odkaz sa počíta — fail-visible meranie
	// dopadu prázdneho GNOT_UI_BASE_URL (bez base = žiadne série, žiadny
	// tichý výpadok linkov v grafoch).
	w.recordContentLinks(content)
	if err := w.outbox.InsertOutbox(ctx, notify.OutboxInsert{
		CreatedAt: now, Tier: decision.Tier,
		Priority: notify.OutboxPriority(decision.Tier),
		// Prvý pokus okamžitý (impl-plan S3): next_attempt_at = created_at.
		NextAttemptAt: now,
		Subject:       content.Subject,
		Body:          contentBody(content),
		Recipients:    recips.Addresses,
		// Threading kontext (requirement #41): cluster_id + member fingerprinty z
		// kontextu vyšetrovania; z nich buildMessage (smtp_transport.go)
		// vygeneruje In-Reply-To/References/X-Gnothective-Members.
		ClusterID: input.Ctx.ClusterID,
		Members:   input.Ctx.MemberFingerprints,
	}); err != nil {
		logger.Warn("notify: zaradenie do outboxu zlyhalo", map[string]any{
			"investigation_id": investigationID, "tier": decision.Tier, "err": err.Error(),
		})
	}
}

// recordContentLinks — inkrementuje gnothective_notify_links_total{kind} za
// každý odkaz, ktorý obsah naozaj nesie (#359). Action row aj evidence odkazy
// chodia z notify (ContentLink.Kind = bounded LinkKind*); nil metrika = no-op
// (staršia montáž/test, rovnaká nil-safe kultúra ako zvyšok wiringu).
func (w notifyTierWiring) recordContentLinks(content *notify.Content) {
	if w.metrics == nil {
		return
	}
	for _, link := range content.ActionLinks {
		w.metrics.Link(link.Kind)
	}
	for _, link := range content.EvidenceLinks {
		w.metrics.Link(link.Kind)
	}
}

// Sekcie tela notifikácie (review finding S2, AK-1/AK-3/AK-4; D4 — prototyp zo zadania).
// Plain text, žiadne HTML značky: SMTP M4b posiela telo ako text.
const (
	bodySectionWhat  = "WHAT IS HAPPENING"
	bodySectionWhy   = "WHY WE BELIEVE IT"
	bodySectionSteps = "WHAT TO CHECK"
)

// contentBody — deterministické telo správy (review finding S2): sekcionovaný plain
// text, ktorý operátor prečíta zhora dole — čo sa deje (veta nálezu), akčné
// odkazy do GUI (#359), prečo tomu veríme (citácie), čo skontrolovať (kroky),
// čo sme nevideli (data-limited zdroje) a kde je detail. Existujúce hodnoty
// (verdict/severity/dopad/quorum, kroky v pôvodnom poradí, cenný nález notes)
// sa zachovávajú; subject sa NEMENÍ (D5). GUI link nesie akčný riadok
// (investigation/problem/review queue, #359) a posledný riadok „Detail: <url>"
// (jediná URL investigácie pre textový klient) — obe zámerné.
func contentBody(c *notify.Content) string {
	if emptyContent(c) {
		return ""
	}
	var b strings.Builder
	writeFindingSection(&b, c)
	writeActionRow(&b, c)
	writeReasonSection(&b, c)
	writeStepsSection(&b, c)
	writeDetailLine(&b, c)
	return b.String()
}

// writeActionRow — akčný riadok s priamymi odkazmi do GUI (#359), hneď za
// sekciou nálezu a PRED dôvodmi/krokmi: príjemca má kliknúť skôr, než čítá
// detaily. Poradie a labely vlastní notify (ActionLabel*, BuildActionLinks);
// prázdny zoznam (bez base URL) riadok nevykreslí — fallback text nesie
// pole 5 a posledný riadok (žiadna slepá URL).
func writeActionRow(b *strings.Builder, c *notify.Content) {
	for _, l := range c.ActionLinks {
		b.WriteString("[" + l.Label + "] " + l.URL + "\n")
	}
}

// emptyContent — prázdny obsah = prázdne telo (kontrakt pôvodného renderera;
// žiadne osirelé hlavičky sekcií).
func emptyContent(c *notify.Content) bool {
	if c.Finding != "" || c.UILink != "" || c.Confidence > 0 ||
		len(c.Steps) > 0 || len(c.Notes) > 0 || len(c.WhyBelieve) > 0 ||
		len(c.ActionLinks) > 0 || len(c.DataLimitedSources) > 0 {
		return false
	}
	for _, f := range c.Fields {
		if f != "" {
			return false
		}
	}
	return true
}

// writeFindingSection — „ČO SA DEJE": marker nepotvrdeného nálezu (AK-1),
// veta nálezu a pôvodné polia verdict/severity/dopad/quorum + cenný nález
// notes. Linkové pole (index 5) sa sem NEpíše — patrí do posledného riadku.
func writeFindingSection(b *strings.Builder, c *notify.Content) {
	b.WriteString(bodySectionWhat + "\n")
	if c.Unconfirmed {
		b.WriteString(notify.ContentUnconfirmedMarker + "\n")
	}
	writeLine(b, findingLine(c))
	for i := 1; i < notify.ContentFieldCount-1; i++ {
		writeLine(b, c.Fields[i])
	}
	for _, n := range c.Notes {
		writeLine(b, n)
	}
}

// findingLine — veta nálezu z reportu (AK-1); starší report bez statementu
// padá na pôvodný riadok „čo sa deje: …" (žiadna strata informácie).
func findingLine(c *notify.Content) string {
	if c.Finding != "" {
		return c.Finding
	}
	return c.Fields[0]
}

// writeReasonSection — „PREČO TOMU VERÍME" (max 3 claimy s doslovnou citáciou,
// AK-3) a „DÔVERA <confidence>" (len keď je známa).
func writeReasonSection(b *strings.Builder, c *notify.Content) {
	if len(c.WhyBelieve) > 0 {
		b.WriteString(bodySectionWhy + "\n")
		for _, cl := range c.WhyBelieve {
			b.WriteString("• „" + cl.Quote + "\" — " + cl.Text + "\n")
		}
	}
	if c.Confidence > 0 {
		b.WriteString("CONFIDENCE " + strconv.FormatFloat(c.Confidence, 'f', 2, 64) + "\n")
	}
}

// writeStepsSection — „ČO SKONTROLOVAŤ" (pôvodné kroky a ich poradie),
// „Nevideli sme: …" (AK-4, len pri data-limited reporte) a pokrytie dát (D3).
func writeStepsSection(b *strings.Builder, c *notify.Content) {
	b.WriteString(bodySectionSteps + "\n")
	if len(c.Steps) == 1 && c.Steps[0] == notify.ContentNoStepsNote {
		b.WriteString(notify.ContentNoStepsNote + "\n")
	} else {
		for _, s := range c.Steps {
			b.WriteString("- " + s + "\n")
		}
	}
	if len(c.DataLimitedSources) > 0 {
		b.WriteString(dataLimitedLine(c) + "\n")
	}
}

// dataLimitedLine — „čo sme nevideli" (AK-4): chýbajúce zdroje + pokrytie dát,
// ak ho report niesol (D3).
func dataLimitedLine(c *notify.Content) string {
	line := notify.ContentDataLimitedLabel + strings.Join(c.DataLimitedSources, ", ")
	if c.HasDataCoverage {
		line += " (" + notify.ContentDataCoverageLabel +
			strconv.FormatFloat(c.DataCoverage*100, 'f', -1, 64) + " %)"
	}
	return line
}

// writeDetailLine — posledný riadok tela: „Detail: <url>" (jediný výskyt linku)
// alebo pôvodný fallback text, keď base URL nie je nakonfigurovaná.
func writeDetailLine(b *strings.Builder, c *notify.Content) {
	if c.UILink != "" {
		b.WriteString("Detail: " + c.UILink)
		return
	}
	b.WriteString(c.Fields[notify.ContentFieldCount-1])
}

// writeLine — zapíše riadok s oddeľovačom; prázdny riadok sa vynechá (nikdy
// prázdne pole v tele — príjemca nemá vidieť dieru v skladbe).
func writeLine(b *strings.Builder, line string) {
	if line == "" {
		return
	}
	b.WriteString(line + "\n")
}

// freshState — ČERSTVÝ stav kopy zapisovaný pri emit (D-1, BLOCKER). Kotvu
// cooldownu berie z injektovaného `Now` ROZHODNUTIA (NIE z DB čítania pred
// rozhodnutím — práve to bola príčina, prečo prvý emit narazil na fail-fast
// nulového `last_sent_at` a cooldown/raz-per-verdict boli v produkcii inertné);
// verdict z kontextu kopy; median baseline podľa tieru:
//
//   - Tier-1 emit = NOVÁ baseline eskalácie (aktuálny `SeverityMedian`);
//   - Tier-2/failed emit = baseline sa NEMENÍ (prázdne pole — adapter doplní
//     uloženú hodnotu z riadku). Inak by bežný Tier-2 mail ticho zrušil
//     eskalácia override (D3).
//
// `LastVerdict` sa berie z `Ctx.RootCauseStatus`; pri `failed` je prázdny
// (verdict neexistuje) — Gate raz-per-verdict guard počíta s prázdnym
// verdictom na OBOCH stranách (zapísanie starého verdictu by ticho blokovalo
// ďalšie alerty, viď Gate komentár). `LastStallReason` nesie decision.Detail.
//
// `LastSentAt` je NENULOVÝ (`input.Now` musí byť nastavený volajúcim — oba
// hooky ho plnia injektovaným časom); zero by store fail-fast odmietol, čo je
// presne ten defekt, ktorý táto funkcia odstraňuje.
func (w notifyTierWiring) freshState(input notify.TierInput, decision notify.TierDecision) notify.TierState {
	median := ""
	if decision.Tier == notify.Tier1 {
		median = input.SeverityMedian
	}
	return notify.TierState{
		LastSentAt:         input.Now,
		LastVerdict:        input.Ctx.RootCauseStatus,
		LastSeverityMedian: median,
		LastStallReason:    decision.Detail,
	}
}

// notifyOnTerminal — Manager.OnTerminal hook (requirement D6; manager.go:127-135)
// volá sa VÝHRADNE po úspešnom prechode do terminálneho neúspechu. `failed`
// → deterministický Tier-2 alert so stall_reason (+ cooldown mark pri emit);
// `stalled` → deferred_retry rozhodnutie (log, žiadny mark, žiadny send).
// iný toState sa ignoruje (hook kontrakt: len stalled|failed).
func notifyOnTerminal(loader notifyPayloadLoader, wiring notifyTierWiring,
	logger invLogger) func(context.Context, string, string, string, string) {
	return func(ctx context.Context, investigationID, fromState, toState, reason string) {
		if toState != notify.TerminalStateFailed && toState != notify.TerminalStateStalled {
			return
		}
		nctx, err := loader.Load(ctx, investigationID)
		if err != nil {
			logger.Error("notify: načítanie kontextu kopy (terminál) zlyhalo", map[string]any{
				"investigation_id": investigationID, "from": fromState, "to": toState, "err": err.Error(),
			})
			return
		}
		now := time.Now()
		if wiring.now != nil {
			now = wiring.now()
		}
		state := notify.TierState{}
		if wiring.state != nil {
			if got, err := wiring.state.TierStateForCluster(ctx, nctx.ClusterID); err == nil {
				state = got
			}
		}
		input := notify.TierInput{
			Ctx:           nctx,
			State:         state,
			TerminalState: toState,
			StallReason:   reason,
			Now:           now,
			TodayKey:      wiring.todayKey(now),
		}
		decision := notify.Gate(input)
		wiring.applyTierDecision(ctx, investigationID, nctx.ClusterID, decision, input, logger)
	}
}

// --- OnClosed hook ----------------------------------------------------------

// notifyOnClosed — Manager.OnClosed hook (requirement, AK-501-4): na uzavretí
// investigácie načíta kontext kopy a spustí routing. Nil dispatcher =
// WARN + nič (nil-safe, CapacityNotifier vzor supervisor.go:112). Best-effort:
// chyba sa do stavového stroja nevracia (investigation je už closed).
func notifyOnClosed(loader notifyPayloadLoader, disp notify.Dispatcher, wiring notifyTierWiring,
	logger invLogger) func(context.Context, string) {
	return func(ctx context.Context, investigationID string) {
		if disp == nil {
			logger.Warn("notify: dispatcher nie je nakonfigurovaný — routing preskočený", map[string]any{
				"investigation_id": investigationID,
			})
			return
		}
		nctx, err := loader.Load(ctx, investigationID)
		if err != nil {
			logger.Error("notify: načítanie kontextu kopy zlyhalo", map[string]any{
				"investigation_id": investigationID, "err": err.Error(),
			})
			return
		}
		// requirement (D1): tier rozhodnutie beží PARALELNE s routingom — tier
		// negate-uje pravidlá, Dispatch zostáva nezmenený.
		input := wiring.tierInputFor(ctx, investigationID, nctx)
		decision := notify.Gate(input)
		wiring.applyTierDecision(ctx, investigationID, nctx.ClusterID, decision, input, logger)
		decisions, err := disp.Dispatch(ctx, nctx)
		if err != nil {
			logger.Error("notify: dispatch zlyhal", map[string]any{
				"investigation_id": investigationID, "cluster_id": nctx.ClusterID, "err": err.Error(),
			})
			return
		}
		if len(decisions) == 0 {
			return
		}
		for _, d := range decisions {
			// skip rozhodnutia logujeme viditeľne (mute = WARN, §2.6
			// interval = INFO — je to normálny anti-spam stav, nie chyba).
			switch {
			case d.Result == notify.ResultSkippedMute:
				logger.Warn("notify: mute okno aktívne — notifikácia preskočená", map[string]any{
					"cluster_id": nctx.ClusterID, "rule_id": d.RuleID, "channel": d.Channel,
				})
			case d.Result == notify.ResultSkippedInterval:
				logger.Info("notify: min_interval nedodržaný — notifikácia preskočená", map[string]any{
					"cluster_id": nctx.ClusterID, "rule_id": d.RuleID, "channel": d.Channel,
				})
			case d.Sent:
				logger.Info("notify: routing rozhodnutie", map[string]any{
					"cluster_id": nctx.ClusterID, "rule_id": d.RuleID, "channel": d.Channel,
					"recipients": len(d.Recipients), "multi_service": d.MultiService,
				})
			}
		}
	}
}

// --- severita a reopen: E-02/E-04 → tier vstupy ----------------------------

// severityMedianSupplier — aktuálny bucketed median severity kopy z E-02
// (ADR D3: `problem_instance.severity_median`; baseline eskalácie override
// je `last_severity_median` uložený pri poslednom Tier-1 sende).
type severityMedianSupplier func(ctx context.Context, clusterID string) (string, error)

// reopenDetector — deterministic reopen signál (ADR D3: reopen obchádza
// cooldown). V1 ho NEMÁ: E-04 investigation nemá `kind` ani href/open flag a
// odvodenie z histórie E-16 by bolo vymyslená heuristika (zakázané), preto
// je detektor nil a `TierInput.Reopened` ostáva vždy false — eskalácia cez
// reopen je tak Dokumentovaná medzera (uplatní sa len medián-delta vetva).
type reopenDetector func(ctx context.Context, investigationID string) bool

// systemSeverityMedian — medián severity kopy spočíta cmd z ČLENOV kopy
// (E-03b members → E-02 problem_instance.severity_median), nie z jedného
// člena (ten by bol "max", nie medián). Chýbajúce členy sa preskočia
// (best-effort, rovnako ako payload loader); prázdny výsledok = neznámy
// median (eskalácia override sa neuplatní — nikdy fake hodnota).
func systemSeverityMedian(clusters store.ClusterRepository, problems store.ProblemRepository) severityMedianSupplier {
	return func(ctx context.Context, clusterID string) (string, error) {
		if clusters == nil || problems == nil || clusterID == "" {
			return "", nil
		}
		cid, err := store.ParseUUID(clusterID)
		if err != nil {
			return "", err
		}
		members, err := clusters.ListMembers(ctx, cid)
		if err != nil {
			return "", err
		}
		values, err := collectClusterSeverities(ctx, problems, members)
		if err != nil {
			return "", err
		}
		return medianSeverity(values), nil
	}
}

// collectClusterSeverities — zber severít ČLENOV kopy pre medián (E-02
// problem_instance.severity_median). Vykreslený z tela systemSeverityMedian
// bez zmeny sémantiky: chýbajúci člen (store.ErrNotFound) sa preskočí
// (best-effort, rovnako ako payload loader), iná chyba sa vracia volajúcemu;
// prázdny alebo neplatný SeverityMedian sa NEpridáva (nikdy fake hodnota).
func collectClusterSeverities(ctx context.Context, problems store.ProblemRepository,
	members []store.ClusterMember) ([]string, error) {
	values := make([]string, 0, len(members))
	for _, mem := range members {
		inst, err := problems.Get(ctx, mem.ProblemInstanceID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if inst.SeverityMedian.Valid && inst.SeverityMedian.String != "" {
			values = append(values, inst.SeverityMedian.String)
		}
	}
	return values, nil
}

// medianSeverity — medián z bucketed severity hodnôt (poradie tried
// critical>high>medium|low>info; pri párnom počte sa berie NIŽŠIA z dvoch
// stredných hodnôt = konzervatívne voči eskalácii — falošná eskalácia by
// obchádzala anti-fatigue cooldown, čo je práve to, čo D3 zakazuje).
func medianSeverity(values []string) string {
	if len(values) == 0 {
		return ""
	}
	ranks := make([]int, 0, len(values))
	names := make(map[int]string, len(values))
	for _, v := range values {
		r := severityRankOf(v)
		ranks = append(ranks, r)
		names[r] = v
	}
	sortInts(ranks)
	mid := ranks[len(ranks)/2]
	if len(ranks)%2 == 0 {
		mid = ranks[len(ranks)/2-1]
	}
	return names[mid]
}

// severityRankOf — poradie tried severity pre medián (bucketed hodnoty E-02:
// info|low|medium|high|critical). Neznáma hodnota = 0 (pod najnižšou), takže
// neznáma severity nikdy nevytvorí falošnú eskaláciu.
func severityRankOf(s string) int {
	switch domain.Severity(s) {
	case domain.SeverityCritical:
		return 4
	case domain.SeverityHigh:
		return 3
	case domain.SeverityMedium:
		return 2
	case domain.SeverityLow:
		return 1
	}
	return 0
}

// sortInts — insertion sort (zoznamy členov kopy sú malé; žiadny nový import
// — rovnaká úvaha ako sortStrings).
func sortInts(s []int) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// --- montáž ----------------------------------------------------------------

// chainOnClosed — zreťazí investigate.OnClosed hooky v poradí (nil hooky sa
// preskočia; žiadny hook = nil, manager má vlastný nil-safe no-op).
func chainOnClosed(hooks ...func(context.Context, string)) func(context.Context, string) {
	var live []func(context.Context, string)
	for _, h := range hooks {
		if h != nil {
			live = append(live, h)
		}
	}
	switch len(live) {
	case 0:
		return nil
	case 1:
		return live[0]
	}
	return func(ctx context.Context, investigationID string) {
		for _, h := range live {
			h(ctx, investigationID)
		}
	}
}

// chainOnTerminal — zreťazí investigate.OnTerminal hooky v poradí (nil hooky
// sa preskočia; žiadny hook = nil, manager má vlastný nil-safe no-op).
// Rovnaký vzor ako chainOnClosed.
func chainOnTerminal(hooks ...func(context.Context, string, string, string, string)) func(context.Context, string, string, string, string) {
	var live []func(context.Context, string, string, string, string)
	for _, h := range hooks {
		if h != nil {
			live = append(live, h)
		}
	}
	switch len(live) {
	case 0:
		return nil
	case 1:
		return live[0]
	}
	return func(ctx context.Context, investigationID, fromState, toState, reason string) {
		for _, h := range live {
			h(ctx, investigationID, fromState, toState, reason)
		}
	}
}

// buildTierWiring — zloží tier závislosti z reálneho store + configu. Repo
// TierState môže byť nil (staršia DB bez 000022 / test) — adaptér je nil-safe
// a tier engine potom beží bez histórie (dokumentovaná medzera).
//
// metrics (requirement S7) je voliteľný: nil = rozhodnutia sa nepočítajú, engine
// funguje ďalej (rovnaká nil-safe úvaha ako TierState repo). Od review finding F3
// (#230) ide o ZDIEĽANÚ inštanciu telemetry.Metrics — žiadna druhá
// registrácia notify inštrumentov v cmd.
//
// requirement (S3, D1): tier wiring nesie aj outbox inserter — emit Tier-1/2 sa
// zaradí do fronty doručenia (E-13 sa NEMENÍ, doručenie je M4b). Authority
// matrix sa parsuje tu best-effort: chybná konfigurácia vlastníkov sa loguje
// WARN (príjemcovia outboxu ostávajú prázdni), routing dispatchera má vlastnú
// fail-path (buildNotifyDispatcher).
func buildTierWiring(appCfg config.Config, repos store.Repos, metrics *telemetry.Metrics,
	now func() time.Time, logger invLogger) notifyTierWiring {
	tierMetrics := newNotifyMetrics(metrics)
	authority, authErr := notifyAuthorityConfig(appCfg)
	if authErr != nil {
		logger.Warn("notify: authority matrix sa nepodarilo načítať — outbox správy bez príjemcov",
			map[string]any{"err": authErr.Error()})
	}
	// #359 fail-visible: prázdny GNOT_UI_BASE_URL znamená e-maily bez priamych
	// odkazov do GUI (fallback text + nulové série
	// gnothective_notify_links_total). WARN je presne RAZ — tu, pri montáži
	// (štart), NIE per správa; nil logger (test montáž) WARN preskočí.
	if strings.TrimSpace(appCfg.NotifyUIBaseURL) == "" && logger.log != nil {
		logger.Warn("notify: GNOT_UI_BASE_URL nie je nastavené — e-maily ponesú fallback text bez odkazov do GUI", nil)
	}
	return notifyTierWiring{
		state:    tierStateAdapter{repo: repos.TierState},
		feedback: feedbackAdapter{repo: repos.Feedback},
		median:   systemSeverityMedian(repos.Clusters, repos.Problems),
		// reports — kroky reportu do obsahu Tier 1/2 (D-2); nil repo = bez
		// krokov (deterministická poznámka v obsahu, žiadny pád).
		reports:   repos.Reports,
		uiBaseURL: appCfg.NotifyUIBaseURL,
		// reopen — v1 bez deterministického signálu (viď reopenDetector):
		// nil = Reopened false, dokumentovaná medzera, žiadna heuristika.
		reopened: nil,
		fastPath: appCfg.NotifyFastPathTier1,
		metrics:  tierMetrics,
		now:      now,
		// loc — zóna day-key digestu z GNOT_TIMEZONE (D2).
		loc: appCfg.Location(),
		// requirement: emit → zaradenie do fronty doručenia (D1).
		outbox:    outboxInsertAdapter{repo: repos.Outbox},
		authority: authority,
	}
}

// buildNotifyDigestWiring — zloží závislosti denného digestu (S6) z reálneho
// store + configu. Zdroj agregátu potrebuje E-02/E-03 (+ E-08/E-04 pre FP
// signál): chýbajúci repo = nil-safe pásy v adaptéri, nie pád. Threshold je
// VÄZBOVÁ norma (severity < high), nie config — digest je default
// pre nízku severity, nie tunable.
//
// Worker sa spustí len keď existuje zdroj (Problems): bez neho by gorutina
// tikala naprázdno každých 24 hodín — tichý beh zakázaný (rovnaká úvaha ako
// investigate worker).
func buildNotifyDigestWiring(repos store.Repos, metrics *telemetry.Metrics, now func() time.Time,
	loc *time.Location, logger invLogger) notifyDigestWiring {
	// Metriky best-effort (vzor buildTierWiring): nil metrics = no-op adaptér,
	// denný digest beží ďalej — agregát je dôležitejší než jeho histogram.
	digestMetrics := newNotifyMetrics(metrics)
	return notifyDigestWiring{
		src: notifyDigestSource{
			problems:       repos.Problems,
			clusters:       repos.Clusters,
			investigations: repos.Investigations,
			feedback:       feedbackAdapter{repo: repos.Feedback},
			reports:        repos.Reports,
			now:            now,
		},
		state:     tierStateAdapter{repo: repos.TierState},
		metrics:   digestMetrics,
		now:       now,
		loc:       orUTC(loc),
		threshold: domain.SeverityHigh,
		log:       logger,
	}
}

// startNotifyDigestWorker — montáž denného digest workera (S6; vzor
// startFunnelRecompute: vlastná gorutina odpočítaná WaitGroup-om). `now` je
// injektovateľný čas (testy nikdy nespia); loc = kalendárna zóna digestu
// z GNOT_TIMEZONE (default UTC —, D2).
//
// POZOR (deploy): day-key aj kotva 06:00 sa počítajú v tejto zóne, preto
// image MUSÍ mať tzdata (tzdb) — bez nich `time.LoadLocation` pri Load zlyhá
// (fail-fast) a zóna sa nedá vôbec nastaviť.
//
// POZNÁMKA (D-5): parameter `appCfg` bol odstránený — worker žiadny config
// nepotrebuje (spúšťa sa podľa `repos.Problems != nil`; samostatný GNOT_*
// off-switch je ZÁMERNE mimo rozsahu, viď requirement poznámku).
func startNotifyDigestWorker(ctx context.Context, wg *sync.WaitGroup,
	repos store.Repos, metrics *telemetry.Metrics, now func() time.Time,
	loc *time.Location, logger invLogger) {
	if repos.Problems == nil {
		logger.Warn("notify: digest worker nespustený — chýba problem repository (E-02)", nil)
		return
	}
	startNotifyDigest(ctx, wg, buildNotifyDigestWiring(repos, metrics, now, loc, logger))
}

// buildNotifyDispatcher — zostaví dispatcher z reálneho store + configu.
// konfigurácia notify: chyba → LogError + routing disabled pre beh (nil
// dispatcher — CapacityNotifier vzor; volajúci v investigate.go chybu
// zaloguje a pokračuje s nil dispatcherom, hook potom len WARN-uje).
func buildNotifyDispatcher(appCfg config.Config, repos store.Repos, metrics *telemetry.Metrics,
	logger invLogger) (notify.Dispatcher, error) {
	if repos.Notifications == nil {
		// Bez notify repository nie je z čoho čítať pravidlá ani históriu —
		// routing je vypnutý (nil dispatcher), hook potom len WARN-uje.
		logger.Warn("notify: repository notifikácií nie je nakonfigurované — routing vypnutý", nil)
		return nil, nil
	}
	authority, err := notifyAuthorityConfig(appCfg)
	if err != nil {
		return nil, err
	}
	deps := notify.Deps{
		Rules:     notifyRulesReader{repo: repos.Notifications},
		Sent:      notifySentProvider{repo: repos.Notifications},
		Authority: authority,
		Metrics:   newNotifyMetrics(metrics),
		Now:       time.Now,
	}
	// MuteRules (requirement, AK-2): config-layer mute pravidlá majú prednosť pred
	// tier/cooldown bránou. store.MuteRules je v produkcii vždy
	// prítomný (NewRepos, migrácia 000024 garantuje tabuľku); guard `!= nil`
	// drží byte-identické správanie keď repo chýba (čiastočný store v teste,
	// nil matcher = žiadne mute = súčasný tok, dispatcher guard).
	if repos.MuteRules != nil {
		deps.MuteRules = muteRuleMatcher{repo: repos.MuteRules, limit: muteRuleMatchLimit}
	}
	return notify.NewDispatcher(deps), nil
}

// notifyLoader — zostaví payload loader (store-only, bez metrík).
func notifyLoader(repos store.Repos) notifyPayloadLoader {
	return notifyPayloadLoader{
		investigations: repos.Investigations,
		clusters:       repos.Clusters,
		problems:       repos.Problems,
		reports:        repos.Reports,
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S6: digest agregát — notifyDigestSource nad E-02/E-03, nextDigestFire 06:00 Europe/Bratislava, startNotifyDigest/runDigest s deň-markom; bez transportu — requirement)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S7: metriky — notifyMetrics.Tier/DigestEntries, emisia na každý Gate outcome v applyTierDecision, digest entries v runDigest, meter v buildTierWiring/buildNotifyDigestWiring)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#39/remediation-1: D-1 čerstvý stav pri emite — freshState + applyTierDecision nad TierInput, digest zapisuje len globálny riadok; D-2 ReportSteps/UILinkBase; D-3 quorum z E-07 reportu (degradedQuorum); D-4 tzdata WARN raz; D-5 misspell/unused appCfg+interval)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#39/remediation-2: lint regresie — unparam wrapper tierDecisionFor odstránený (volajúci → tierInputFor+Gate), Gate dekomponovaný na gateFailedCooldown/suppressedFailedCooldown/gateOncePerVerdict (poradie vetiev zachované), nestif → preservePrevTier2 + markDigestSent/markTierSent, _ = os.Unsetenv)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#39/remediation-3: lint-advisory nestif v tierStateAdapter.MarkTierSent — Tier-1 median preservation extrahovaná do preserveTier1Median (odstránený redundantný vnútorný if duplikujúci vetvu), MarkTierSent má plochú štruktúru tier → Tier-1/Tier-2 → jediný UpsertTierState; sémantika nezmenená)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (#91: sonar go:S3776 v systemSeverityMedian cc 20>15 — mechanická extrakcia zberného cyklu členov do collectClusterSeverities (helper hneď za volajúcim, rovnaký vzor ako preservePrevTier2/preserveTier1Median), logika bajt-identická, testy nezmenené)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 S5: muteRuleMatcher (notify.MuteRuleMatcher) nad store.MuteRules + zápis do buildNotifyDispatcher Deps.MuteRules; guard repos.MuteRules != nil)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #41: e-mail threading — member fingerprinty z aggregateMembers do Ctx.MemberFingerprints (dedup+sorted) + ClusterID/Members do OutboxInsert)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: funnel fast-path wiring — notifyTierWiring.knownPattern seam + knownPatternValue (nil-safe), tierInputFor.KnownCriticalPattern číta fast-path registrátor namiesto hardcoded false)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (Q8 C11: applyReport plní UnprovenSurvivors cez unprovenSurvivors (survivor slovník = agentloop.IsSurvivingHypothesisStatus, citácie sortedUniqueIDs), contentBody renderuje Content.Notes, decision log nesie Class — strojový marker pre #208 review queue)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S2: extrakcia survivorov vyčlenená do survivorsFromHypotheses — zdieľaná s review_queue snapshotom; notify payload behavior-preserving, testy zelené)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3/AK-2: applyTierDecision — ResultSuppressedNoAction v potlačenej (log-only) vetve s reason v logu; stav sa nezapisuje, outbox len emitted)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: bodyInput nesie InvestigationID, contentBody renderuje akčný riadok za sekciou nálezu, recordContentLinks meria gnothective_notify_links_total{kind}, notifyMetrics.Link, buildTierWiring WARN raz pri prázdnom GNOT_UI_BASE_URL)
// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
