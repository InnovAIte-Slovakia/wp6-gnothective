// Funnel fast-path — known-pattern lookup pri vzniku NOVEJ kopy (requirement, issue
// #19, S3). Jadro fast-pathu: nový klaster (po L3 merge) sa matchne proti
// aktivovaným human_confirmed vzorom ešte pred tým, než prebehne drahá LLM
// investigácia — pri matche je kopu treba označiť ako known-critical (notify
// wiring ju prečíta v tierInputFor → Tier 1 bez čakania na PROVEN verdikt) a
// paralelne spustiť vyšetrovanie s vysokou prioritou.
//
// Layering: match logika je ČISTÁ (triage.MatchKnownPattern, core/triage),
// perzistencia cez store.KnownPatterns (core/store), kompozícia tu v cmd.
// Všetky externé vstupy idú cez seam-y (repos.KnownPatterns, investigateTrigger),
// reálnu montáž robí cmd/gnothective.
package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	// fastPathPatternLimit — strop aktivovaných known_patternov na matchovanie
	// v fast-path lookupu. List(true, limit) vyžaduje limit (ClusterRepository
	// vzor); hodnota pokrýva reálny počet aktivovaných vzorov s rezervou a bráni
	// neobmedzenému rastu ak by ich niekto aktivoval veľké množstvo.
	fastPathPatternLimit = int32(100)

	// fastPathEmitTimeout — časový strop jedného emit-at-birth behu (requirement S4
	// async tier rozhodnutie (tierInputFor → Gate → applyTierDecision
	// → markTierSent + insertOutbox) musí mať strop aj recover, aby jeden
	// known-critical cluster nikdy neblokoval ani nepoložil funnel tick
	// (crash-nesmie). 10 s pokrýva DB zápis tier stavu + outbox row s rezervou;
	// vzor funnel.drain (context.WithoutCancel + WithTimeout, funnel.go:198).
	fastPathEmitTimeout = 10 * time.Second
)

// fastPathRegistry — in-memory záznam known-critical kôp z fast-path lookupu
// pri ich vzniku. Funnel do neho zapisuje keď NOVÝ klaster matchne aktivovaný
// human_confirmed vzor; notify wiring z neho číta v tierInputFor
// (KnownCriticalPattern namiesto hardcoded false, notify_adapters.go).
//
// In-memory = zámer pre v1 (GNOT_NOTIFY_FASTPATH_TIER1 default OFF, known_pattern
// knižnica v1 prázdna): po reštarte sa known-critical klastre stratia, ale ďalšie
// notify rozhodnutie (close/terminal) klasifikuje kopu štandardnou PROVEN cestou —
// žiadna strata notifikácie, len oneskorenie fast-path klasifikácie o jeden beh.
// Trvalé uloženie by vyžadovalo schému (problem_instance/cluser stĺpec) — migrácie
// sú OUT of scope (spec §Scope). Mutex = bezpečný proti súbežnému čítaniu z
// notify hooku (iný gorutínový beh) aj zápisu z ticku.
type fastPathRegistry struct {
	mu      sync.Mutex
	matched map[string]time.Time // clusterID → bornAt (čas fast-path matchu = zrod kopy)
}

// newFastPathRegistry — prázdny registrátor (inicializuje ho newFunnel, takže
// produkčný funnel ho má vždy; guard nil pre staršie montáže/testy).
func newFastPathRegistry() *fastPathRegistry {
	return &fastPathRegistry{matched: make(map[string]time.Time)}
}

// mark — zaznamenaj kopu ako known-critical (fast-path match pri vzniku) a
// vráť jej čas zrodu (bornAt). bornAt je TTFA základ (requirement S4: TTFA = emit −
// zrod). Čas sa berie v zápise pod zámkom, nie pred ním — rovnaký okamih, v
// ktorom sa kopa stáva known-critical.
func (r *fastPathRegistry) mark(clusterID string) time.Time {
	if r == nil || clusterID == "" {
		return time.Time{}
	}
	bornAt := time.Now()
	r.mu.Lock()
	r.matched[clusterID] = bornAt
	r.mu.Unlock()
	return bornAt
}

// isKnown — je táto kopa known-critical z fast-path lookupu? Nil-safe: nil
// registrátor = žiadny fast-path (false), rovnaké správanie ako doteraz.
func (r *fastPathRegistry) isKnown(clusterID string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.matched[clusterID]
	return ok
}

// bornAt — čas zrodu known-critical kopy (fast-path match). (zero, false) keď
// kopa nie je v registri — TTFA sa potom nedá namerať (merané len pri známom
// zrode, nikdy fake hodnota).
func (r *fastPathRegistry) bornAt(clusterID string) (time.Time, bool) {
	if r == nil {
		return time.Time{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.matched[clusterID]
	if !ok {
		return time.Time{}, false
	}
	return t, true
}

// len — počet zaznamenaných known-critical kôp (unit testy, nie produkcia).
func (r *fastPathRegistry) len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.matched)
}

// fastPathLookup — known-pattern lookup pre NOVÝ klaster (requirement S3). Volá sa
// len pri vzniku novej kopy (mergeGroup: created==true), NIE pri merge do
// existujúcej kopy. Gated flagom GNOT_NOTIFY_FASTPATH_TIER1 (f.fastPathEnabled):
// keď je OFF (default), je to no-op bez čítania DB (regresia nula).
//
// Postup (dodržuje kontrakt issue: signature match + anchor subset):
//  1. candidate signatures = per-finding fingerprinty členov (uložený
//     p.Fingerprint z E-02 — kanonická jednotka fingerprint.go:149
//     FingerprintFinding; NEvymýšľame novú kanonizáciu, berieme uložený údaj);
//  2. cluster anchors = sharedAnchors(rows, group) (dôvod zlúčenia, E-03);
//  3. načíta aktivované vzory List(true, limit) a zmapuje na
//     triage.PatternCandidate (pgtype.Float8 confidence → float64, NULL → 0;
//     pattern anchors nie sú v schéme known_pattern → prázdna footprint);
//  4. triage.MatchKnownPattern → najvyššie postavený pasúci vzor.
//
// Pri matche:
//   - označí kopu v registri (notify wiring → KnownCriticalPattern=true →
//     tier rozhodnutie je Tier 1 cez fast-path vetvu, precedencia 7, BEZ čakania
//     na PROVEN verdikt — to je „okamžitý Tier 1" v S3) a zaznamená jej zrod
//     (bornAt, TTFA základ pre requirement S4)
//   - spustí vyšetrovanie s najvyššou prioritou (PrioP1) paralelne a
//     neblokujúco; duplicate guard v Manager.Trigger rieši recidívu aj keď by
//     ten istý klaster tento tick spustil aj runInvestigateStage;
//   - requirement S4: ASYNCHRÓNNE vyhodnotí notify tier rozhodnutie pre túto kopu
//     (emit-at-birth) — priamo cez štandardnú cestu tierInputFor→Gate→
//     applyTierDecision (markTierSent + insertOutbox), s recover + timeout,
//     aby nezatiekalo funnel tick. Gate rešpektuje 1h cooldown (recidíva <1h =
//     suppressed, mail nejde = správne); žiadny bypass cooldownu, žiadna ďalšia
//     investigácia (agent trigger rieši vyšetrovanie, nie tento emit).
//
// Nil-safe: investigateTrigger == nil (worker OFF, GNOT_INVESTIGATE_ENABLED) →
// len registry mark, agent sa nespustí; repos.KnownPatterns == nil (test) →
// skip; notifyEmitAtBirth == nil (emit OFF / staršia montáž / test) → žiadny
// emit-at-birth (správanie S3). Chyba lookupu/triggera/emitu sa loguje
// (crash-nesmie), tick pokračuje.
func (f *funnel) fastPathLookup(ctx context.Context, rows []store.ProblemInstance,
	group []int, clusterID pgtype.UUID) {
	if f == nil || !f.fastPathEnabled || f.fastPath == nil {
		return // flag OFF (default) = inertné, bez DB čítania (regresia nula)
	}
	sigs := memberSignatures(rows, group)
	if len(sigs) == 0 {
		return
	}
	patterns, err := f.loadActivePatterns(ctx)
	if err != nil {
		telemetry.LogError(ctx, f.log, "funnel: fast-path lookup patternov zlyhal", err)
		return
	}
	in := triage.FastPathInput{
		CandidateSignatures: sigs,
		ClusterAnchors:      sharedAnchors(rows, group),
	}
	match, ok := triage.MatchKnownPattern(in, patterns)
	if !ok {
		return
	}
	clusterKey := clusterID.String()
	f.fastPath.mark(clusterKey)
	f.log.Info("funnel: fast-path known critical pattern",
		"cluster_id", clusterKey, "signature", match.Signature, "source", match.Source)
	// Paralelný agent s najvyššou prioritou (neblokujúco, rovnaký vstupný bod
	// ako runInvestigateStage — manager.go:318 Trigger, duplicate guard vo
	// vnútri). investigateTrigger == nil = worker OFF, len mark.
	if f.investigateTrigger != nil {
		if err := f.investigateTrigger(ctx, clusterKey, investigate.PrioP1); err != nil {
			telemetry.LogError(ctx, f.log, "funnel: fast-path investigate trigger zlyhal",
				fmt.Errorf("cluster %s: %w", clusterKey, err))
		}
	}
	// requirement S4: okamžitý Tier-1 emit pri zrode kopy (emit-at-birth). Podmienený
	// matchom (tu) aj injektovaným seamom (nil = worker OFF / staršia montáž /
	// test → byte-identické so S3). go func = neblokujúci (nezatieka funnel
	// tick); recover + timeout v emitAtBirthAsync (crash-nesmie). bornAt už
	// zaznačený vyššie → TTFA metrika (recordFastPathTTFA) v seame.
	if f.notifyEmitAtBirth != nil {
		go f.emitAtBirthAsync(ctx, clusterKey)
	}
}

// memberSignatures — unikátne per-finding fingerprinty členov skupiny ako
// kandidátske signatúry pre fast-path match. Prázdne fingerprinty a duplikáty
// sa preskakujú (ten istý finding = tá istá signatúra).
func memberSignatures(rows []store.ProblemInstance, group []int) []string {
	sigs := make([]string, 0, len(group))
	seen := make(map[string]struct{}, len(group))
	for _, idx := range group {
		fp := rows[idx].Fingerprint
		if fp == "" {
			continue
		}
		if _, dup := seen[fp]; dup {
			continue
		}
		seen[fp] = struct{}{}
		sigs = append(sigs, fp)
	}
	return sigs
}

// loadActivePatterns — aktivované known-patterny ako []triage.PatternCandidate
// (requirement S3). List(true, limit) vráti aktivované vzory zoradené Confidence DESC
// (repo_memory.go:146); mapujeme store.KnownPattern → triage.PatternCandidate:
//
//   - Confidence: pgtype.Float8 → float64, NULL (nevalidný) → 0.0 (MatchKnownPattern
//     vyradí cez MinFastPathConfidence, takže chýbajúca dôvera = žiadny fast-path);
//   - Anchors: pattern anchors nie sú v schéme known_pattern (store/models.go
//     KnownPattern nemá anchor pole, knižnica v1) → prázdna footprint; S1
//     MatchKnownPattern to povoľuje (signature match stačí, anchor subset sa
//     aplikuje len keď footprint neprázdny).
//
// Signature match: MatchKnownPattern porovnáva pattern.Signature ∈ candidate
// signatures — to JE exact signature match (rovnaký kontrakt ako
// store.KnownPatterns.GetBySignature), preto stačí JEDEN List(true, limit)
// namiesto N GetBySignature dotazov po jednom kandidátovi (knižnica v1 malá,
// ale rastie lineárne s počtom kandidátov). Voľba List+MatchKnownPattern
// zdokumentovaná: signature membership cez S1 = signature match per kontrakt
// issue (signature match GetBySignature + anchor subset).
func (f *funnel) loadActivePatterns(ctx context.Context) ([]triage.PatternCandidate, error) {
	if f.repos.KnownPatterns == nil {
		return nil, nil
	}
	rows, err := f.repos.KnownPatterns.List(ctx, true, fastPathPatternLimit)
	if err != nil {
		return nil, fmt.Errorf("cmd: funnel fast-path list patterns: %w", err)
	}
	out := make([]triage.PatternCandidate, 0, len(rows))
	for _, p := range rows {
		conf := 0.0
		if p.Confidence.Valid {
			conf = p.Confidence.Float64
		}
		out = append(out, triage.PatternCandidate{
			Signature:  p.PatternSignature,
			Anchors:    []domain.Anchor{}, // pattern anchors nie sú v schéme → prázdna footprint
			Confidence: conf,
			Source:     p.Source,
			Activated:  p.Activated,
		})
	}
	return out, nil
}

// -- requirement S4: emit-at-birth (okamžitý Tier-1 emit pri zrode kopy) + TTFA ----

// emitAtBirthAsync — async obálka emit-at-birth (requirement S4): recover
// + timeout podľa vzoru funnel.drain (context.WithoutCancel + WithTimeout), aby
// jeden known-critical cluster nikdy nepoložil ani neblokoval funnel tick
// (crash-nesmie). Chyba sa loguje, tick pokračuje. Volá injektovaný seam
// notifyEmitAtBirth (buildInvestigateRunner → emitNotifyAtBirth + recordFastPathTTFA).
func (f *funnel) emitAtBirthAsync(ctx context.Context, clusterKey string) {
	defer func() {
		if r := recover(); r != nil {
			telemetry.LogError(ctx, f.log, "funnel: fast-path emit-at-birth panic",
				fmt.Errorf("cluster %s: %v", clusterKey, r))
		}
	}()
	// DB zápis (markTierSent + insertOutbox) potrebuje živý pool aj po zrušení
	// tick ctx — WithoutCancel (vzor drain, funnel.go:198) + vlastný strop.
	emitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fastPathEmitTimeout)
	defer cancel()
	if f.notifyEmitAtBirth == nil {
		return // emit vypnutý (worker OFF / staršia montáž / test)
	}
	f.notifyEmitAtBirth(emitCtx, clusterKey)
}

// emitNotifyAtBirth — priame tier rozhodnutie pre čerstvo vzniknutú
// known-critical kopu (requirement S4). Builduje minimálny
// NotificationContext (iba ClusterID — pri zrode ešte niet closed investigáciu
// na načítanie kontextu cez payload loader) a prejde ŠTANDARDNOU cestou
// tierInputFor → Gate → applyTierDecision (vrátane markTierSent + insertOutbox
// pri Tier1/2 emit).
//
// Prázdny investigationID: feedback/reportSteps sa nečítajú (pri zrode ich
// niet), median/state/knownPattern áno (stačí clusterID). Prázdny MaxSeverity
// je zámer: fast-path vetva (Decide branch 4, tier.go:307) nevyžaduje
// severity ≥ high, takže known-critical match → Tier1 emitted aj bez verdiktu
// (na rozdiel od PROVEN vetvy). Gate rešpektuje 1h cooldown (ResultSuppressed-
// Cooldown → mail nejde = správne, recidíva <1h; issue scope 3). Žiadny bypass
// cooldownu (requirement L-6), žiadna ďalšia investigácia sa nespúšťa (agent trigger
// rieši fastPathLookup). Ak cluster ešte nie je viditeľný pre notify query (race
// s L4 rescore), stav je zero → Gate ho emitne (prvý emit, cooldown neaktívny)
// = graceful, notify tick by ho vzal aj neskôr.
//
// Vracia rozhodnutie (pre metrický záznam TTFA a testy).
func emitNotifyAtBirth(ctx context.Context, wiring notifyTierWiring, clusterID string, logger invLogger) notify.TierDecision {
	nctx := domain.NotificationContext{ClusterID: clusterID}
	input := wiring.tierInputFor(ctx, "", nctx)
	decision := notify.Gate(input)
	wiring.applyTierDecision(ctx, "", clusterID, decision, input, logger)
	return decision
}

// recordFastPathTTFA — TTFA metrika (gnothective_fastpath_ttfa_seconds, requirement
// S4, AC1): pri Tier-1 emit (outbox insert) known-critical kopy
// zaznamená čas zrod (bornAt vo fastPathRegistry) → emit. Rozsah sekundy (nie
// minúty). nil metrika / chýbajúci bornAt = žiadny záznam (nikdy fake hodnota;
// §2.8: žiadne per-kopa labely — meria sa rozdelenie času, nie per-kopa séria).
func recordFastPathTTFA(ctx context.Context, metrics *telemetry.Metrics, reg *fastPathRegistry, clusterID string, decision notify.TierDecision) {
	if metrics == nil || reg == nil {
		return
	}
	if decision.Tier != notify.Tier1 || decision.Result != notify.ResultEmitted {
		return // TTFA meriame len pri skutočnom Tier-1 emite (outbox insert)
	}
	bornAt, ok := reg.bornAt(clusterID)
	if !ok || bornAt.IsZero() {
		return
	}
	metrics.FastPathTTFASeconds.Record(ctx, time.Since(bornAt).Seconds())
}

// wireFastPathSeams — requirement S3/S4: known-critical clustre z funnel fast-path
// lookupu → tier wiring (knownPattern seam → tierInputFor.KnownCriticalPattern)
// + spätná väzba emit-at-birth: funnel (cez fastPathLookup) dostane seam, ktorý
// priamo vyhodnotí tier rozhodnutie pre čerstvo vzniknutú known-critical kopu
// (emitNotifyAtBirth: tierInputFor → Gate → applyTierDecision, rešpektuje
// cooldown 1 h/cluster) a pri Tier-1 emite zaznamená TTFA metriku
// (recordFastPathTTFA: bornAt → outbox insert). verdictMetrics = NewMetrics
// z toho istého metra ako business metriky (§2.8 idempotencia, shared
// inštrument). nil fn / nil fastPath (testy, staršia montáž, worker OFF) →
// seams nil → fastPathLookup inertný, byte-identické s hardcoded false
// (regresia nula). Extrahované z buildInvestigateRunner (funlen, requirement S6).
func wireFastPathSeams(tier notifyTierWiring, fn *funnel, verdictMetrics *telemetry.Metrics, log invLogger) {
	if fn == nil || fn.fastPath == nil {
		return
	}
	tier.knownPattern = func(_ context.Context, clusterID string) bool {
		return fn.fastPath.isKnown(clusterID)
	}
	fn.notifyEmitAtBirth = func(ctx context.Context, clusterID string) {
		decision := emitNotifyAtBirth(ctx, tier, clusterID, log)
		recordFastPathTTFA(ctx, verdictMetrics, fn.fastPath, clusterID, decision)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
