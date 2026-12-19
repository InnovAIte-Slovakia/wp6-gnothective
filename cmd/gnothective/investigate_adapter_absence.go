package main

// Absence classification and survivor repair recompute (requirements) plus
// statement claim grounding and verdict-reason segment helpers.

// Wiretové adaptéry agent loop zásobníka (requirements
// dispatch F Step 8; #25/#26/#32/#33). Jediné miesto, kde core
// porty (investigate.Executor/DeadLetterSink, agentloop.Evidence*/ReportSink)
// stretnú store repository — vrstvenie §4.5: adaptéry žijú v cmd
// core nesmie importovať store (D5).
//
// Disciplina: wiring-only. Žiadna business logika v adaptéroch — len mapovanie
// polí + nevyhnutná ochrana zápisu (jsonb-safe obálka, DS-08 truncácia je
// volanie agentloop pomôcky, nie lokálna logika).
//
// Per-investigation väzba: agentloop.EvidenceRecorder port NENESIE
// investigation_id (loop.go:81). Recorder sa preto viaže per-run —
// investigationExecutor stavia AgentLoop na každú investigáciu zvlášť
// (čistá konštrukcia, žiadny I/O) a recorder dostane ID do closure.
// Zdieľané zostávajú len stateless závislosti (LLM klient, fetcher, report
// sink, slot allocator).

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// reasonEliminationNotBacked — Q7/B8 verdict_reason marker pre
// gate-backed repair pass: eliminácia bez deklarovaného a gate-verified
// protidôkazu (eliminated_by) nie je eliminácia — hypotéza sa demuje na
// survivora (repair pass, nie terminálny fail).
const reasonEliminationNotBacked = "elimination_not_backed"

// gateVerifiedEvidenceIDs — autoritatívna množina evidence ID, ktoré prešli
// rozšíreným D12 gate-om: evidence_ids PASS claimov (ClaimIndex je index do
// PÔVODNÉHO claims[] — volá sa pred ApplyDowngrade) + PASS povrchové verdikty
// (root_cause, surviving hypotheses, eliminated_by). Neoverené ID sa nikdy
// nepovažuje za podloženie (Q7 „overený protidôkaz").
func gateVerifiedEvidenceIDs(report agentloop.FinalReport, gate citation.GateResult) map[string]bool {
	verified := make(map[string]bool)
	for _, v := range gate.Claims {
		if !v.Pass || v.ClaimIndex < 0 || v.ClaimIndex >= len(report.Claims) {
			continue
		}
		for _, id := range report.Claims[v.ClaimIndex].EvidenceIDs {
			if id != "" {
				verified[id] = true
			}
		}
	}
	for _, v := range gate.Surfaces {
		if v.Pass && v.EvidenceID != "" {
			verified[v.EvidenceID] = true
		}
	}
	return verified
}

// absenceBackingCandidates — #204 rezíduum 1a + review finding
// deterministické (sorted unique) evidence ID, ktoré vstupujú do absence
// klasifikácie:
//   - eliminated_by ∪ evidence_ids ELIMINOVANÝCH hypotéz (presne vstupy oboch
//     vetiev agentloop.IsEliminationBacked),
//   - evidence_ids SURVIVING hypotéz (review finding): pravidlo „survivor musí mať ≥1
//     pozitívny dôkaz" (agentloop.anyPositiveID) filtruje per-ID práve touto
//     množinou — absencia citovaná LEN survivorom (report bez jedinej
//     eliminácie) by sa inak počítala ako pozitívny dôkaz a pravidlo by bolo
//     obídeľné (probe 7c, #240).
//
// Klasifikujú sa len tieto ID, nie celý store.
func absenceBackingCandidates(hypotheses []agentloop.Hypothesis) []string {
	seen := make(map[string]struct{}, len(hypotheses))
	ids := make([]string, 0, len(hypotheses))
	add := func(candidates []string) {
		for _, id := range candidates {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	for i := range hypotheses {
		switch {
		case agentloop.IsEliminatedHypothesisStatus(hypotheses[i].Status):
			add(hypotheses[i].EliminatedBy)
			add(hypotheses[i].EvidenceIDs)
		case agentloop.IsSurvivingHypothesisStatus(hypotheses[i].Status):
			// review finding: survivor dôkazy sú kandidáti klasifikácie —
			// absencia, ktorú cituje iba survivor, musí byť rozpoznaná.
			add(hypotheses[i].EvidenceIDs)
		}
	}
	sort.Strings(ids)
	return ids
}

// eliminationAbsence — review finding: výsledok deterministickej
// klasifikácie absence kandidátskych protidôkazov (eliminated_by ∪ evidence_ids
// ELIMINOVANÝCH hypotéz ∪ evidence_ids SURVIVING hypotéz, review finding).
// Jeden beh klasifikátora obsluhuje gate decider, survivor_repair, survivor
// recompute aj report diagnostiku (absence_kinds[]).
type eliminationAbsence struct {
	// all — všetky evidence ID s absence payloadom (rovnaká množina ako pred
	// review finding: IsCitableEmpty ∪ IsEmptyEvidence ∪ IsAbsenceLike), vrátane
	// absence citovanej len survivorom (review finding). Survivor
	// positive-support filter ju používa na vylúčenie absence z pozitívneho
	// dôkazu.
	all map[string]struct{}
	// conclusive — podmnožina all s KONKLUZÍVNOU absenciou
	// (citation.AbsenceKind falsifies_existence/closed_world). Iba táto smie
	// podložiť elimináciu (komisia 3/3).
	conclusive map[string]struct{}
	// diagnostics — per-ID trieda + reason pre report.absence_kinds[].
	diagnostics map[string]absenceClass
	// seeds — review finding: ID evidence riadkov s Tool
	// cluster_context_seed (pred-seednutý kontext, META). Také ID nikdy
	// nepodloží survivora ani elimináciu — autoritatívne recompute dostáva
	// túto množinu ako DÁTA (D5: agentloop nesmie importovať store/citation).
	// Prázdna množina pri ok=false = seed klasifikácia nedostupná.
	seeds map[string]struct{}
	// toolErrors — review finding: ID evidence riadkov, ktorých uložený
	// payload je tool_error obálka (E14 záznam zlyhaného tool callu,
	// diskriminátor citation.IsToolErrorEnvelope). Survivor, ktorého
	// pozitívna podpora stojí VÝHRADNE na týchto ID, nesmie uniesť PROVEN —
	// verdikt je max UNPROVEN + reason marker; tool_error ostáva podloženie
	// (strict unbacked vetva sa nemení). Množina sa skladá z TOHTO ISTÉHO
	// snapshotu ako absence a seed klasifikácia (jeden ListByInvestigation).
	// Prázdna množina pri ok=false = tool_error klasifikácia nedostupná.
	toolErrors map[string]struct{}
	// ok — store dostupný; false = fail-closed (filter sa nesmie aplikovať
	// naslepo, review finding #228 vzor).
	ok bool
}

// absenceClass — jedna klasifikácia kandidáta (tool + kind + stabilný reason).
type absenceClass struct {
	tool   string
	kind   citation.AbsenceKind
	reason string
}

// eliminationAbsenceIDs — #204 rezíduum 1a + review finding (#234) kompatibilný vstup
// množina evidence ID, ktorých ULOŽENÝ payload je absencia (citovateľná
// prázdna obálka, kanonický absence text bez flagu alebo syntakticky prázdny
// záznam). Deleguje na klasifikátor review finding — množina `all` je bajtovo rovnaká
// ako pred review finding; konkluzívnosť je nová dimenzia (conclusive).
//
// Klasifikuje sa PLNÝ uložený raw_result, nie orezaný key-line view.
// Neexistencia ID → žiadny payload, preskočiť (backing aj tak vyžaduje
// verified členstvo). Store chyba → ok=false a volajúci MUSÍ fail-closed.
func (a *reportSinkAdapter) eliminationAbsenceIDs(ctx context.Context, investigationID string, hypotheses []agentloop.Hypothesis) (map[string]struct{}, bool) {
	classified := a.classifyEliminationAbsence(ctx, investigationID, hypotheses)
	return classified.all, classified.ok
}

// classifyEliminationAbsence — review finding: deterministická
// klasifikácia absence kandidátskych protidôkazov s kontextom z INVESTIGÁCIE
// (tool/query uloženého riadku, typ tvrdenia eliminovanej hypotézy, existencia
// podmetu a aktivita domény z ostatných pozitívnych dôkazov, pokrytie okna).
// Klasifikátor je čistý (citation.ClassifyAbsence) — kontext skladá tento
// adaptér, citation nesmie čítať repo.
// review finding: kandidáti zahŕňajú aj evidence_ids surviving hypotéz —
// inak by absencia citovaná len survivorom nebola klasifikovaná a
// agentloop.anyPositiveID by ju počítal ako pozitívny dôkaz.
func (a *reportSinkAdapter) classifyEliminationAbsence(ctx context.Context, investigationID string, hypotheses []agentloop.Hypothesis) eliminationAbsence {
	out := eliminationAbsence{
		all:         make(map[string]struct{}),
		conclusive:  make(map[string]struct{}),
		diagnostics: make(map[string]absenceClass),
	}
	// review finding: seed množina sa skladá z TOHTO ISTÉHO snapshotu ako
	// absence klasifikácia (jeden ListByInvestigation) — a to aj pre reporty
	// bez absence kandidátov, inak by seed-only PROVEN mohol prejsť s
	// "neznámou" (prázdnou) seed množinou.
	index, rowsByID, ok := a.absenceEvidenceIndex(ctx, investigationID)
	if !ok {
		return out // fail-closed (ok=false): seed aj absence klasifikácia nedostupné
	}
	// review finding: seeds a toolErrors sú PROJEKCIE rolovej taxonómie —
	// META, resp. ERROR rola z jediného klasifikačného core
	// (citation.PayloadRoleOf). Precedencia META → ERROR je vlastníctvom core;
	// korpusy dnes nemajú prekryv (0 seed riadkov s tool_error obálkou ani
	// s absence payloadom), takže projekcie sú bajtovo identické so starými
	// množinami (review finding, review finding).
	out.seeds, out.toolErrors = projectedRoleSets(rowsByID, &index)
	candidates := absenceBackingCandidates(hypotheses)
	if len(candidates) == 0 {
		out.ok = true
		return out
	}
	hypothesisText := absenceCandidateHypothesisTexts(hypotheses)
	view := evidenceStoreView{repo: a.evidence}
	for _, id := range candidates {
		raw, tool, query, found := absenceCandidatePayload(ctx, view, rowsByID, id)
		if !found {
			continue
		}
		role, kind, reason := citation.PayloadRoleOf(raw, tool, query, &index, hypothesisText[id])
		if reason == citation.AbsenceReasonUnclassifiedAbsenceText && a.metrics != nil {
			// review finding (AK-3): prázdnotový text z NEREGISTROVANEJ
			// rodiny (fail-closed partial) — operátorský signál „ktoré nástroje
			// generujú nepoznané prázdne texty" = priorita registrácie tvarov.
			// Label tool je bounded registrovanými nástrojmi (§2.8, rovnaká
			// kardinalita ako tool_errors_total). Oddelené od #234 unflagged
			// counteru (ten meria kanonický text bez empty flagu — iný jav).
			a.metrics.AbsenceUnclassifiedTotal.Add(ctx, 1,
				metric.WithAttributes(attribute.String("tool", tool)))
		}
		if role != agentloop.RoleAbsenceStrong && role != agentloop.RoleAbsenceWeak {
			continue // META/ERROR/POSITIVE — mimo absence projekcií
		}
		out.all[id] = struct{}{}
		if citation.IsAbsenceLike(string(raw)) && a.metrics != nil {
			// review finding (AK-1/AK-4): unflagged detekcia sa počíta
			// nezávisle od konkluzívnosti — obídenie write choke pointu je
			// merateľné vždy.
			a.metrics.AbsenceUnflaggedTotal.Add(ctx, 1)
		}
		out.recordAbsenceRow(id, role, tool, kind, reason)
	}
	out.ok = true
	return out
}

// projectedRoleSets — review finding: projekcie rolovej taxonómie pre
// seeds (META) a toolErrors (ERROR); jediný klasifikačný core je
// citation.PayloadRoleOf (žiadny druhý výklad meta/tool_error typu).
func projectedRoleSets(rowsByID map[string]store.Evidence, index *citation.AbsenceEvidenceIndex) (map[string]struct{}, map[string]struct{}) {
	seeds := make(map[string]struct{}, len(rowsByID))
	toolErrors := make(map[string]struct{}, len(rowsByID))
	for id, ev := range rowsByID {
		role, _, _ := citation.PayloadRoleOf(ev.RawResult, ev.Tool, ev.Query, index, "")
		switch role {
		case agentloop.RoleMeta:
			seeds[id] = struct{}{}
		case agentloop.RoleError:
			toolErrors[id] = struct{}{}
		}
	}
	return seeds, toolErrors
}

// recordAbsenceRow — zapíše absenčný riadok do projekcií (conclusive pre
// ABSENCE_STRONG, diagnostics pre obe absenčné roly); kind/reason VERBATIM.
func (out *eliminationAbsence) recordAbsenceRow(id string, role agentloop.Role, tool string, kind citation.AbsenceKind, reason string) {
	if role == agentloop.RoleAbsenceStrong {
		out.conclusive[id] = struct{}{}
	}
	out.diagnostics[id] = absenceClass{tool: tool, kind: kind, reason: reason}
}

// weakAbsenceOnlyIndexes — #274 (review finding): indexy ELIMINOVANÝCH hypotéz, ktorých
// eliminated_by stojí VÝHRADNE na slabej absencii (projekcia all − conclusive z
// jediného rolového core, žiadny druhý výklad tvaru). Taká eliminácia nesmie
// refutovať rivala pre PROVEN — adjudikátor ju dostane ako
// WeakAbsenceEliminations a rival ostane POTENTIAL_CANDIDATE s kill-krokom
// (missing_role=absence_strong). Poradie = poradie reportu (deterministické).
func (out eliminationAbsence) weakAbsenceOnlyIndexes(hypotheses []agentloop.Hypothesis) []int {
	var indexes []int
	for i := range hypotheses {
		if !agentloop.IsEliminatedHypothesisStatus(hypotheses[i].Status) {
			continue
		}
		if out.weakAbsenceOnly(hypotheses[i].EliminatedBy) {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

// weakAbsenceOnly — eliminated_by nesie aspoň jednu SLABÚ absenciu a ANI JEDEN
// iný dôkaz: konkluzívna absencia (ABSENCE_STRONG) alebo pozitívny payload
// (potenciálny COUNTER) z eliminačnej množiny vypína flag. Neoverený pozitívny
// ID sa počíta ako „iný dôkaz" zámerne — proti refutácii ho drží rolový počet
// (refuted() vyžaduje VERIFIED counter/strong), takže flag ostáva presný.
func (out eliminationAbsence) weakAbsenceOnly(eliminatedBy []string) bool {
	weak := false
	for _, id := range eliminatedBy {
		if id == "" {
			continue
		}
		if _, strong := out.conclusive[id]; strong {
			return false
		}
		if _, isAbsence := out.all[id]; isAbsence {
			weak = true
			continue
		}
		return false
	}
	return weak
}

// absenceEvidenceIndex — kontext investigácie: pozitívne evidence riadky
// (tool + query stopa) pre DomainActive a EntityExists (review finding). Pozitívny
// riadok s kotvou v tool/query je deterministický dôkaz existencie podmetu —
// presne to, čo komisia nazýva „existential claim actually observed".
func (a *reportSinkAdapter) absenceEvidenceIndex(ctx context.Context, investigationID string) (citation.AbsenceEvidenceIndex, map[string]store.Evidence, bool) {
	rowsByID := make(map[string]store.Evidence)
	if a.evidence == nil {
		return citation.AbsenceEvidenceIndex{}, rowsByID, true
	}
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		// Ne-UUID investigation (syntetické/testovacie behy): index ostáva
		// prázdny (konzervatívne partial), store sa nevolá s nezmyselným ID.
		return citation.AbsenceEvidenceIndex{}, rowsByID, true
	}
	rows, err := a.evidence.ListByInvestigation(ctx, invID)
	if err != nil {
		a.log.Warn("elimination_absence_context_store_unavailable", map[string]any{
			"investigation_id": investigationID,
			"err":              err.Error(),
		})
		return citation.AbsenceEvidenceIndex{}, rowsByID, false
	}
	contextRows := make([]citation.AbsenceEvidenceRow, 0, len(rows))
	for _, ev := range rows {
		if ev.ID.Valid {
			rowsByID[ev.ID.String()] = ev
		}
		contextRows = append(contextRows, citation.AbsenceEvidenceRow{
			Tool:  ev.Tool,
			Query: ev.Query,
			Raw:   ev.RawResult,
		})
	}
	return citation.NewAbsenceEvidenceIndex(contextRows), rowsByID, true
}

// absenceEvidenceRow — kontextový index a jeho assembly žijú v citation
// (AbsenceEvidenceRow/AbsenceEvidenceIndex/BuildAbsenceContext
// P4) — qualityreplay runtime partition test musí merať TIE ISTÉ helpery ako
// produkcia, druhý mirror by bol drift.

// absenceCandidateHypothesisTexts — mapa evidence ID → text hypotézy, ktorá ID
// cituje (deterministicky prvý výskyt v poradí reportu; eliminované hypotézy
// majú prednosť pred surviving, rovnako ako poradie kandidátov). Text určuje
// HypothesisKind klasifikácie (review finding), preto review finding pokrýva aj
// surviving hypotézy — inak by ich absencia bola klasifikovaná naslepo.
func absenceCandidateHypothesisTexts(hypotheses []agentloop.Hypothesis) map[string]string {
	out := make(map[string]string)
	for _, status := range []func(string) bool{
		agentloop.IsEliminatedHypothesisStatus,
		agentloop.IsSurvivingHypothesisStatus,
	} {
		for i := range hypotheses {
			if status(hypotheses[i].Status) {
				recordCandidateHypothesisText(out, hypotheses[i])
			}
		}
	}
	return out
}

// recordCandidateHypothesisText — zapíše text hypotézy ku každému jej
// kandidátskemu evidence ID (eliminated_by ∪ evidence_ids); prvý výskyt v
// poradí reportu vyhráva. Vydelené z absenceCandidateHypothesisTexts kvôli
// cognitive complexity (Sonar go:S3776) — správanie identické.
func recordCandidateHypothesisText(out map[string]string, h agentloop.Hypothesis) {
	for _, id := range append(append([]string{}, h.EliminatedBy...), h.EvidenceIDs...) {
		if id == "" {
			continue
		}
		if _, seen := out[id]; !seen {
			out[id] = h.Text
		}
	}
}

// absenceCandidatePayload — plný uložený raw + tool/query kandidáta: primárne
// z kontextového listu riadkov (tool/query sú súčasťou riadku), fallback
// GetGroundingRaw (fake/replay store, kde list riadok nemá; tool/query ostávajú
// prázdne → klasifikácia konzervatívne partial).
func absenceCandidatePayload(ctx context.Context, view evidenceStoreView, rowsByID map[string]store.Evidence, id string) ([]byte, string, string, bool) {
	if ev, ok := rowsByID[id]; ok {
		return ev.RawResult, ev.Tool, ev.Query, true
	}
	raw, _, found, err := view.GetGroundingRaw(ctx, id)
	if err != nil || !found {
		return nil, "", "", false
	}
	return raw, "", "", true
}

// absenceAnchorPriorityLabels až absenceWindowCovers — presunuté do
// citation/absence_context.go (P4): tie isté deterministické
// helpery používa produkcia aj qualityreplay runtime partition test.

// applyAbsenceKindDiagnostics — review finding: report.absence_kinds[] z
// klasifikácie (report-only diagnostika; deterministické poradie evidence ID).
func applyAbsenceKindDiagnostics(report agentloop.FinalReport, absence eliminationAbsence) agentloop.FinalReport {
	if len(absence.diagnostics) == 0 {
		report.AbsenceKinds = nil
		return report
	}
	ids := make([]string, 0, len(absence.diagnostics))
	for id := range absence.diagnostics {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]agentloop.AbsenceKindDiagnostic, 0, len(ids))
	for _, id := range ids {
		class := absence.diagnostics[id]
		out = append(out, agentloop.AbsenceKindDiagnostic{
			Tool:       class.tool,
			EvidenceID: id,
			Kind:       string(class.kind),
			Reason:     class.reason,
		})
	}
	report.AbsenceKinds = out
	return report
}

// applySurvivorRepair — Q7/B8 gate-backed repair pass v cmd
// adaptéri (pattern: aritmetika žije v agentloop, citation nesmie
// poznať survivor slovník a agentloop nesmie importovať citation).
//
// Poradie:
//  1. nepodložené eliminácie = (eliminated_by ∪ legacy evidence_ids) ∩
//     gate-verified = ∅ ALEBO kandidát klasifikovaný ako absencia (#204
//     rezíduum 1a — absencia nesmie podložiť elimináciu; klasifikácia sa
//     počíta raz, pred repair passom),
//  2. cielený D12 pass (GateEvidenceIDs) nad ich evidence_ids SKÔR, než sa
//     status zmení — invariant „každý FINÁLNY survivor má evidence_ids
//     pokryté D12" (option (a): repair môže vytvoriť survivorov až po hlavnom
//     Gate passe); store chyba = repair sa NEAPLIKUJE (statusy sa nemenia),
//     ale krok 4 sa vykoná s fail-closed signálom (review finding #228 — viď nižšie)
//  3. demuj ich na survivora + verdict_reason (repair, nie fail),
//  4. prepočítaj agentloop.DeriveSurvivorVerdict s gate-verified množinou +
//     REÁLNYMI citation_failures (claim FAILy viazané na identitu claimu a
//     prečistené voči finálnym claims[] + root_cause/surviving povrchy)
//     a aplikuj ZÚŽUJÚCI gate na root_cause.status (+ decisive_evidence_ids
//     iba pri finálnom PROVEN — B9).
//
// review finding: failures sa NEstavajú tu — volajúci ich dodáva už
// prečistené (citation.LiveClaimFailures voči finálnym claims[]), takže
// failure pre claim, ktorý downgrade odstránil alebo model prepísal, nikdy
// nezhodí verdikt. Failures pre claimy, ktoré v reporte ostali, sú
// re-konštruovateľné z uloženého reportu.
//
// review finding (P3/AK-1): store chyba v repair gate-i UŽ NIE JE early
// return — report dostane fail-closed signál ("gate_unavailable:
// survivor_repair") a recompute (applyDerivedSurvivorVerdict) sa vykoná aj tak
// (zúžujúci gate nesmie zostať preskočený); repairRan=false prenáša
// "neoverené" do passed. To isté platí pre klasifikáciu absencie (#204
// rezíduum 1a): bez nej sa filter nesmie aplikovať naslepo — statusy sa
// nemenia a report nesie fail-closed signál.
//
// review finding: adjudication nesie aditívne vstupy adjudikátora
// (quote-support failures + negrounded eliminácie); zero value = #265/#267
// správanie.
func (a *reportSinkAdapter) applySurvivorRepair(ctx context.Context, investigationID string, report agentloop.FinalReport, failures []string, verified map[string]bool, absence eliminationAbsence, adjudication agentloop.AdjudicationVerifierInput) (agentloop.FinalReport, bool, bool) {
	repairRan := true
	// review finding: failures patria volajúcemu (prečistené voči finálnym
	// claims[]) — appends nižšie (cielený D12 pass) nesmú meniť jeho slice.
	failures = slices.Clone(failures)
	if !absence.ok {
		// review finding: klasifikácia absence nedostupná → filter sa nesmie aplikovať
		// naslepo; fail-closed signál + recompute aj tak (review finding #228).
		markGateUnavailable(&report, gateIDSurvivorRepair)
		repairRan = false
	}
	// #274 (review finding): weak-absence eliminácie idú do adjudikátora ako DÁTA —
	// eliminácia na prázdnom/jednobodovom výsledku bez meraného porovnania
	// nesmie refutovať rivala pre PROVEN (indexy sú poradie reportu, rovnaké
	// ako pre UngroundedEliminations).
	adjudication.WeakAbsenceEliminations = absence.weakAbsenceOnlyIndexes(report.Hypotheses)
	unbacked := unbackedEliminationIndexes(report.Hypotheses, verified, absence.all, absence.conclusive, absence.seeds)
	if len(unbacked) > 0 {
		if !a.verifyRepairedSurvivors(ctx, investigationID, report.Hypotheses, unbacked, verified, &failures) {
			// review finding (P3): repair sa neaplikuje (statusy sa nemenia —
			// invariant ostáva splnený), ale report MUSÍ niesť fail-closed signál
			// a recompute nižšie MUSÍ bežať (predtým early return preskočil aj
			// zúženie → PROVEN zostal).
			markGateUnavailable(&report, gateIDSurvivorRepair)
			repairRan = false
		} else {
			report = a.markRepairedSurvivors(investigationID, report, unbacked)
		}
	}
	// review finding: quote-support flag VIAZAL verdikt, len keď adjudikátor
	// označil zúženie za quote-support príčinu A status sa naozaj pohol —
	// inak je to periférne zlyhanie (caveat), nie dôvod verdiktu.
	beforeStatus := report.RootCause.Status
	quoteDowngrade := a.applyDerivedSurvivorVerdict(investigationID, &report, verified, failures, absence, adjudication)
	quoteBound := quoteDowngrade && report.RootCause.Status != beforeStatus
	// #274 (review finding): forenzný záznam pre eliminácie na slabej absencii (status
	// mení výhradne adjudikátor vyššie; segment + WARN sú diagnostika).
	a.applyWeakAbsenceDiagnostics(investigationID, &report, report.Hypotheses, adjudication.WeakAbsenceEliminations)
	// review finding (AK-4): decider beží PO survivor recompute — vidí
	// post-repair root_cause.status aj kept claims po ApplyDowngrade; beží len
	// pri PROVEN (nižší verdikt nemá čo degradovať). Fail-closed: nedostupná
	// seed klasifikácia = degradácia + gate_unavailable, nikdy tichý PROVEN.
	a.applyStatementClaimGrounding(investigationID, &report, verified, absence)
	return report, repairRan, quoteBound
}

// unbackedEliminationIndexes — B8: eliminated hypotéza bez overeného
// protidôkazu. Definícia backingu je ZDIEĽANÁ s agentloop
// (agentloop.IsEliminationBacked): eliminated_by je autoritatívne, keď je
// neprázdne; prázdne eliminated_by (legacy reporty pred B7) padá na
// kompatibilnú stopu evidence_ids ∩ gate-verified (M8 definícia). Adapter
// NESMIE mať druhý výklad — predtým bez fallbacku demoval všetkých 157
// legacy eliminácií korpusu na survivorov (S3.5).
// #204 rezíduum 1a + review finding: `absence` (ID s absence payloadom) sa
// vylučuje v OBOCH vetvách, POKIAĽ nie je v množine konkluzívnej absencie
// (falsifies_existence/closed_world) — nekonkluzívna absencia nie je
// protidôkaz (invariant I1), konkluzívna áno (komisia 3/3).
// review finding: `seeds` (Tool == cluster_context_seed ID) sa vylučuje v
// oboch vetvách — pred-seednutý kontext nie je protidôkaz ani keď je overený.
func unbackedEliminationIndexes(hypotheses []agentloop.Hypothesis, verified map[string]bool, absence, conclusiveAbsence, seeds map[string]struct{}) []int {
	out := make([]int, 0)
	for i := range hypotheses {
		if !agentloop.IsEliminatedHypothesisStatus(hypotheses[i].Status) {
			continue
		}
		if agentloop.IsEliminationBacked(hypotheses[i], verified, absence, conclusiveAbsence, seeds) {
			continue
		}
		out = append(out, i)
	}
	return out
}

// verifyRepairedSurvivors — cielený D12 pass nad hypotézami, ktoré repair
// demuje na survivorov: ich evidence_ids musia byť pokryté gate-om ešte pred
// zmenou statusu. PASS ID rozširujú verified množinu, FAIL sa stáva
// citation_failure (survivor bez overenej citácie nesmie držať PROVEN).
// Store chyba → false (repair sa neaplikuje; invariant ostáva splnený, lebo
// statusy sa nezmenili). review finding (P3): volajúci applySurvivorRepair
// na false nastaví fail-closed signál a recompute vykoná aj tak — false tu
// NIE JE ticho preskočený gate.
func (a *reportSinkAdapter) verifyRepairedSurvivors(ctx context.Context, investigationID string, hypotheses []agentloop.Hypothesis, unbacked []int, verified map[string]bool, failures *[]string) bool {
	view := evidenceStoreView{repo: a.evidence}
	for _, idx := range unbacked {
		h := hypotheses[idx]
		verdicts, err := citation.GateEvidenceIDs(ctx, citation.SurfaceHypothesis, idx, h.ID, h.EvidenceIDs, view)
		if err != nil {
			a.log.Warn("survivor_repair_gate_store_unavailable", map[string]any{
				"investigation_id": investigationID,
				"hypothesis_id":    h.ID,
				"err":              err.Error(),
			})
			return false
		}
		for _, v := range verdicts {
			if v.Pass {
				if v.EvidenceID != "" {
					verified[v.EvidenceID] = true
				}
				continue
			}
			*failures = append(*failures, v.Detail())
		}
	}
	return true
}

// markRepairedSurvivors — B8 repair: eliminated → survived + verdict_reason
// segment (existing mechanizmus, konštanta reasonEliminationNotBacked) + WARN
// pre observability. Deterministické poradie (indexy v poradí reportu).
func (a *reportSinkAdapter) markRepairedSurvivors(investigationID string, report agentloop.FinalReport, unbacked []int) agentloop.FinalReport {
	for _, idx := range unbacked {
		h := &report.Hypotheses[idx]
		h.Status = agentloop.HypothesisStatusSurvivedInput
		appendVerdictReasonSegment(&report, fmt.Sprintf(
			"elimination: hypothesis %q not backed by gate-verified counter-evidence (reason=%s) downgraded to survived",
			h.ID, reasonEliminationNotBacked))
		a.log.Warn("elimination_unbacked_repaired", map[string]any{
			"investigation_id": investigationID,
			"hypothesis_id":    h.ID,
			"reason":           reasonEliminationNotBacked,
		})
	}
	return report
}

// gateSurfaceCitationFailures — D12 povrchové FAILy, ktoré sú citation_failures
// (blokujú PROVEN): root_cause + hypotheses SURVIVING (po repair passe).
// eliminated_by FAIL citation_failure NIE JE — je to nepodložená eliminácia
// (rieši ju repair pass, nie status root_cause).
func gateSurfaceCitationFailures(report agentloop.FinalReport, gate citation.GateResult) []string {
	out := make([]string, 0)
	for _, v := range gate.Surfaces {
		if v.Pass {
			continue
		}
		switch v.Surface {
		case citation.SurfaceRootCause:
			out = append(out, v.Detail())
		case citation.SurfaceHypothesis:
			if v.HypothesisIndex >= 0 && v.HypothesisIndex < len(report.Hypotheses) &&
				agentloop.IsSurvivingHypothesisStatus(report.Hypotheses[v.HypothesisIndex].Status) {
				out = append(out, v.Detail())
			}
		}
	}
	return out
}

// applyDerivedSurvivorVerdict — prepočet Q7/B8 aritmetiky s autoritatívnou
// (gate-verified) množinou + reálnymi citation_failures. review finding
// toto je JEDINÉ volanie verdiktu nad plnými dátami — aplikáciu (zúžujúci
// status, confidence penalty, verdict_reason segment, decisive ID) robí
// agentloop.ApplySurvivorVerdictToReport; in-loop okno v assembleFinalReport
// bolo zrušené. B9: decisive_evidence_ids sa plnia IBA pri finálnom PROVEN
// (inak sa vyprázdnia — repair mohol PROVEN zrušiť).
// #204 rezíduum 1a + review finding: obe absence množiny idú do aritmetiky
// — nekonkluzívna absencia nesmie podložiť elimináciu ani figurovať ako
// decisive protidôkaz, konkluzívna podloží; jediný survivor bez pozitívneho
// dôkazu padá na UNPROVEN s reason markerom (no_positive_survivor_support).
// review finding: seed/meta ID (absence.seeds) sa vylučuje z backing
// rozhodnutí — jediný survivor podložený len cluster_context_seed row padá na
// UNRESOLVED, nikdy PROVEN.
// review finding: tool_error klasifikácia (absence.toolErrors) sa odovzdáva
// do aritmetiky ako DÁTA — survivor s pozitivitou VÝHRADNE z tool_error obálok
// padá na UNPROVEN + reason marker (evidence_is_tool_error). tool_error ostáva
// podloženie (unbacked vetva bez zmeny); pri ok=false je klasifikácia
// nedostupná a PROVEN nesmie ostať ticho — fail-closed degradáciu drží
// applyStatementClaimGrounding (AK-4).
// review finding: vstupom adjudikátora sú PRESNE tie isté per-ID rolové
// projekcie, ktoré skladá tento adaptér z jediného core (#264): absence.payloads
// (PayloadRoleOf → META/ERROR/ABSENCE_*/POSITIVE) tvoria absence.all/
// conclusive/seeds/toolErrors a gateVerifiedEvidenceIDs je verifikačná os;
// pozícia eliminated_by je v hypotézach. agentloop.Adjudicate z nich počíta
// per-hypotéza SUPPORT/COUNTER/ABSENCE_STRONG/UNVERIFIED počítadlá (jediná
// implementácia, žiadny druhý resolver v cmd — D5/S1192). Rivals payload
// (verdict.Rivals) nesie výsledok; na report sa dostane výhradne cez
// ApplySurvivorVerdictToReport.
func (a *reportSinkAdapter) applyDerivedSurvivorVerdict(investigationID string, report *agentloop.FinalReport, verified map[string]bool, failures []string, absence eliminationAbsence, adjudication agentloop.AdjudicationVerifierInput) bool {
	// review finding: adjudikátor dostáva aj quote-support failures (claim
	// s flagom = UNVERIFIED rola) a negrounded eliminácie (COUNTER rola padá na
	// UNVERIFIED). Zero value bundle = pôvodné #265/#267 volanie.
	verdict := agentloop.DeriveSurvivorVerdictWithVerifierFailures(agentloop.SurvivorVerdictInput{
		Hypotheses:        report.Hypotheses,
		Verified:          verified,
		CitationFailures:  failures,
		Absence:           absence.all,
		ConclusiveAbsence: absence.conclusive,
		Seeds:             absence.seeds,
		ToolErrors:        absence.toolErrors,
		Verifier:          adjudication,
	})
	// review finding: status + confidence penalty + verdict_reason + decisive
	// ID aplikuje jediný helper v agentloop. Tento adaptér je AUTORITATÍVNE
	// volanie nad plnými dátami (gate-verified množina + reálne klasifikácie
	// absence/seeds/toolErrors); text segmentu sa tu už nekomponuje.
	// review finding: helper zároveň drží write-path disciplínu refinovania
	// (UNPROVEN→POTENTIAL_CANDIDATE len cez RefineRootCause, bez penalty) a
	// laterálne zápisy odmieta (rank porovnanie).
	from := report.RootCause.Status
	changed := agentloop.ApplySurvivorVerdictToReport(report, verdict)
	to := report.RootCause.Status
	if from == agentloop.StatusUnproven && to == agentloop.StatusPotentialCandidate {
		// Refine nie je downgrade (Apply vracia false) — vlastný event drží
		// rozlíšiteľnú diagnostiku rozpoznania kandidáta.
		a.log.Warn("root_cause_refined_potential_candidate", map[string]any{
			"investigation_id": investigationID,
			"rivals":           len(verdict.Rivals),
			"reason":           verdict.Reason,
		})
		return verdict.QuoteSupportDowngrade
	}
	if !changed {
		return verdict.QuoteSupportDowngrade
	}
	// Log event mená aj polia ostávajú na call site (dashboards ich môžu
	// konzumovať); rozhodnutie o downgrade už spravil helper.
	switch from {
	case agentloop.StatusProven:
		a.log.Warn("proven_downgraded_survivor_arithmetic_gate", map[string]any{
			"investigation_id":      investigationID,
			"effective_survivors":   verdict.EffectiveSurvivors,
			"repaired_eliminations": verdict.RepairedEliminations,
			"to":                    to,
		})
	case agentloop.StatusUnproven:
		a.log.Warn("unproven_downgraded_survivor_arithmetic_gate", map[string]any{
			"investigation_id":    investigationID,
			"effective_survivors": verdict.EffectiveSurvivors,
			"to":                  to,
		})
	}
	// review finding: príčinu zúženia vracia volajúci — applySurvivorRepair podľa
	// nej rozdelí quote-support záznam na verdict_reason (viazal verdikt) vs
	// caveats[] (periférne zlyhanie).
	return verdict.QuoteSupportDowngrade
}

// verifierBindingGate — review finding: bunka (4) kvórum tabuľky (citation
// failures bez unknown_evidence → PROVEN + UnverifiedClaims). Bunka (5) hard
// reject má vlastný downgrade a bunka (3b) failures nezrkadlí, takže podmienka
// degraded ∧ failures vyberá práve bunku (4).
func verifierBindingGate(report *agentloop.FinalReport) bool {
	return report.VerifierVerdict == agentloop.VerifierVerdictDegraded && len(report.CitationFailures) > 0
}

// applyVerifierFailureBinding — review finding: DRUHÝ recompute verdiktu v
// sinku. Verifier beží v loop fáze až PO gate a po jedinom doterajšom recompute
// (applyDerivedSurvivorVerdict); bunka (4) kvórum tabuľky jeho failures iba
// zrkadlí do report metadata (Degraded/UnverifiedClaims/CitationFailures) a
// status necháva PROVEN — verdikt verifikátora tak nebol záväzný pre nikoho
// (trojvrstvový nález: gate, aritmetika aj verifier videli problém, žiadny ho
// neviazal). Tento recompute dá adjudikátoru verifier failures ako VSTUP
// (claim-scoped touch-set → SUPPORT držiteľ) a aplikuje výsledok zúžujúcim
// write pathom (ApplySurvivorVerdictToReport): PROVEN→PC/UNRESOLVED prejde,
// povýšenie nikdy. Report bez bunky (4) sa nedotkne — bajtová parita.
//
// Vstupy: absence klasifikácia z existujúceho klasifikátora (rovnaká
// single-snapshot disciplína ako gate/repair — jeden ListByInvestigation) a
// verified os rekonštruovaná z finálneho reportu (viď
// verifierBindingVerifiedIDs); gate failures sa neposielajú — v bunke (4) je
// status PROVEN, čo v pôvodnom recompute znamená prázdne gate failures, takže
// ich absencia nemení výsledok (narrowing navyše nikdy nepovýši status).
func (a *reportSinkAdapter) applyVerifierFailureBinding(ctx context.Context, investigationID string, report *agentloop.FinalReport) {
	if !verifierBindingGate(report) {
		return
	}
	absence := a.classifyEliminationAbsence(ctx, investigationID, report.Hypotheses)
	verified := verifierBindingVerifiedIDs(*report)
	verdict := agentloop.DeriveSurvivorVerdictWithVerifierFailures(agentloop.SurvivorVerdictInput{
		Hypotheses:        report.Hypotheses,
		Verified:          verified,
		Absence:           absence.all,
		ConclusiveAbsence: absence.conclusive,
		Seeds:             absence.seeds,
		ToolErrors:        absence.toolErrors,
		Verifier: agentloop.AdjudicationVerifierInput{
			Failures:             report.CitationFailures,
			Claims:               report.Claims,
			RootCauseEvidenceIDs: report.RootCause.EvidenceIDs,
			// verifier failure na counter-claim claime eliminovaného
			// rivala (backed-but-unverified protidôkaz) → UNPROVEN, nie PROVEN
			// ani UNRESOLVED.
			UnverifiedEliminations: agentloop.UnverifiedEliminationIndexes(
				report.Hypotheses, report.CitationFailures, report.Claims, report.RootCause.EvidenceIDs),
		},
	})
	if verdict.Status == report.RootCause.Status {
		// Bez zmeny statusu sa report NESMIE meniť vôbec (decisive IDs by sa
		// prepočítali z rekonštruovanej množiny — byte-diff bez verdiktovej
		// zmeny by bol falošný signál; AK #267: cudzí/rival failure nemení nič).
		return
	}
	from := report.RootCause.Status
	changed := agentloop.ApplySurvivorVerdictToReport(report, verdict)
	to := report.RootCause.Status
	if !changed || to == from {
		return
	}
	a.log.Warn("verifier_downgrade_applied", map[string]any{
		"investigation_id": investigationID,
		"from":             from,
		"to":               to,
		"failures":         len(report.CitationFailures),
	})
}

// verifierBindingVerifiedIDs — review finding: rekonštrukcia gate-verified
// osi z FINÁLNEHO reportu pre druhý recompute (gate verdicty sa do Save
// neperzistujú). Gate-verified množina (gateVerifiedEvidenceIDs) = evidence_ids
// PASS claimov + PASS povrchy (root_cause, surviving evidence_ids, eliminated_by
// eliminated hypotéz). Po gate/repair platí: report.Claims obsahuje LEN PASS
// claimy (FAIL claimy sú downgradované/zahodené) a PROVEN report nemohol mať
// ani jeden FAIL povrch (R3 blokuje pri akomkoľvek gate failure), takže pre
// bunku (4) je zjednotenie citovaných ID PRESNÁ rekonštrukcia pôvodnej osi.
// Hypotézy bez lifecycle statusu sa nekryjú — presne ako gateSurfaces (D12
// nesmie zaviesť nový výklad).
func verifierBindingVerifiedIDs(report agentloop.FinalReport) map[string]bool {
	verified := make(map[string]bool)
	add := func(ids []string) {
		for _, id := range ids {
			if id != "" {
				verified[id] = true
			}
		}
	}
	for i := range report.Claims {
		add(report.Claims[i].EvidenceIDs)
	}
	add(report.RootCause.EvidenceIDs)
	for i := range report.Hypotheses {
		h := report.Hypotheses[i]
		switch {
		case agentloop.IsSurvivingHypothesisStatus(h.Status):
			add(h.EvidenceIDs)
		case agentloop.IsEliminatedHypothesisStatus(h.Status):
			add(h.EliminatedBy)
		}
	}
	return verified
}

// applyStatementClaimGrounding — review finding (AK-4): statement o príčine
// musí byť podložený KEPT claimom, ktorý cituje gate-verified dôkaz, ktorý NIE
// je seed/meta a zároveň je v root_cause.evidence_ids (vlastná báza
// statementu). Beží po survivor recompute a len pri PROVEN — nižší verdikt
// nemá čo degradovať. Degradácia ide cez jediný DowngradeRootCause
// (PROVEN→UNPROVEN podľa: statement bez claim-level podloženia nie
// je dôkaz o príčine, ale ostáva cenný nález). Fail-closed: nedostupná seed
// klasifikácia = degradácia + gate_unavailable, nikdy tichý PROVEN.
func (a *reportSinkAdapter) applyStatementClaimGrounding(investigationID string, report *agentloop.FinalReport, verified map[string]bool, absence eliminationAbsence) {
	if report.RootCause.Status != agentloop.StatusProven {
		return
	}
	if !absence.ok {
		report.StatementGrounding = []agentloop.StatementGroundingDiagnostic{{
			ClaimIndex: -1,
			Reason:     statementGroundingInputUnavailable,
		}}
		markGateUnavailable(report, gateIDStatementGrounding)
		a.degradeStatementClaimGrounding(investigationID, statementGroundingInputUnavailable, report)
		return
	}
	if !statementGroundingMissing(report.Claims, verified, absence.seeds, report.RootCause.EvidenceIDs) {
		report.StatementGrounding = nil
		return
	}
	report.StatementGrounding = statementGroundingDiagnostics(report.Claims, verified)
	if len(report.StatementGrounding) == 0 {
		report.StatementGrounding = []agentloop.StatementGroundingDiagnostic{{
			ClaimIndex: -1,
			Reason:     agentloop.ReasonNoNonSeedGroundingClaim,
		}}
	}
	a.degradeStatementClaimGrounding(investigationID, agentloop.ReasonNoNonSeedGroundingClaim, report)
}

// statementGroundingMissing — AK-4 predikát (pure, bez I/O): true keď žiadny
// KEPT claim (Drop=false; demotované claimy sú v report.RejectedClaims, teda
// mimo claims[]) nemá evidence_id, ktoré je (a) gate-verified, (b) NIE
// seed/meta a (c) zároveň v root_cause.evidence_ids — vlastná báza statementu.
// Prázdne claims → true (fail-closed: PROVEN bez claim-level opory neobstojí).
func statementGroundingMissing(claims []agentloop.Claim, verified map[string]bool, seeds map[string]struct{}, rootCauseIDs []string) bool {
	basis := make(map[string]struct{}, len(rootCauseIDs))
	for _, id := range rootCauseIDs {
		if id != "" {
			basis[id] = struct{}{}
		}
	}
	for i := range claims {
		if claims[i].Drop {
			continue
		}
		if claimCitesNonSeedBasis(claims[i].EvidenceIDs, verified, seeds, basis) {
			return false
		}
	}
	return true
}

// claimCitesNonSeedBasis — pomôcka predikátu (S3776: plochý cyklus, bez
// vnorených blokov).
func claimCitesNonSeedBasis(ids []string, verified map[string]bool, seeds map[string]struct{}, basis map[string]struct{}) bool {
	for _, id := range ids {
		if id == "" || !verified[id] {
			continue
		}
		if _, isSeed := seeds[id]; isSeed {
			continue
		}
		if _, inBasis := basis[id]; !inBasis {
			continue
		}
		return true
	}
	return false
}

// statementGroundingDiagnostics — per kept claim záznam: prvý gate-verified
// citovaný dôkaz (reprezentant) + stabilný reason marker. Claimy bez
// overeného dôkazu sa neevidujú (nemajú čo pomenovať).
func statementGroundingDiagnostics(claims []agentloop.Claim, verified map[string]bool) []agentloop.StatementGroundingDiagnostic {
	out := make([]agentloop.StatementGroundingDiagnostic, 0, len(claims))
	for i := range claims {
		if claims[i].Drop {
			continue
		}
		id, ok := firstVerifiedCitedID(claims[i].EvidenceIDs, verified)
		if !ok {
			continue
		}
		out = append(out, agentloop.StatementGroundingDiagnostic{
			ClaimIndex: i,
			EvidenceID: id,
			Reason:     agentloop.ReasonNoNonSeedGroundingClaim,
		})
	}
	return out
}

// firstVerifiedCitedID — prvý neprázdny gate-verified evidence ID claimu
// (deterministické poradie claims[].evidence_ids).
func firstVerifiedCitedID(ids []string, verified map[string]bool) (string, bool) {
	for _, id := range ids {
		if id != "" && verified[id] {
			return id, true
		}
	}
	return "", false
}

// degradeStatementClaimGrounding — jediná degradačná cesta AK-4:
// DowngradeRootCause (status + confidence penalty + verdict_reason segment) +
// WARN pre observability. Cieľ UNPROVEN podľa (statement bez
// claim-level podloženia je cenný nález, nie prázdny výsledok).
func (a *reportSinkAdapter) degradeStatementClaimGrounding(investigationID, reason string, report *agentloop.FinalReport) {
	agentloop.DowngradeRootCause(report, agentloop.StatusUnproven,
		"downgrade: statement has no non-seed claim-level grounding",
		fmt.Sprintf("statement claim grounding: PROVEN lowered to UNPROVEN (reason=%s)", reason))
	a.log.Warn("proven_downgraded_statement_claim_grounding", map[string]any{
		"investigation_id": investigationID,
		"reason":           reason,
		"to":               agentloop.StatusUnproven,
	})
}

// citationGateFailedCount — requirement: počet claim verdiktov s !Pass
// (N v segmente „verifier approved but citation gate rejected N claims").
// Deterministické, bez I/O; prázdne verdicts → 0.
func citationGateFailedCount(verdicts []citation.Verdict) int {
	n := 0
	for _, v := range verdicts {
		if !v.Pass {
			n++
		}
	}
	return n
}

// appendVerdictReasonSegment — Q7/B8: vloží segment na KONIEC
// report.VerdictReason (zrkadlí nepublikovaný agentloop.appendVerdictReason;
// repair/recompute segmenty sú append, layers-conflict ostáva prepend).
// Prázdny existujúci reťazec → segment sám; nil report alebo prázdny segment
// = no-op. Pure, bez I/O.
func appendVerdictReasonSegment(report *agentloop.FinalReport, segment string) {
	if report == nil || segment == "" {
		return
	}
	if report.VerdictReason == "" {
		report.VerdictReason = segment
		return
	}
	report.VerdictReason += "; " + segment
}

// prependVerdictReason — requirement: vloží segment na ZAČIATOK
// report.VerdictReason (appendVerdictReason/appendCitationGateVerdictReasons
// pridávajú na koniec; layers-conflict segment je prvý). Prázdny existujúci
// reťazec → segment sám; nil report alebo prázdny segment = no-op (zrkadlo
// agentloop.appendVerdictReason, protocol.go:483). Pure, bez I/O.
func prependVerdictReason(report *agentloop.FinalReport, segment string) {
	if report == nil || segment == "" {
		return
	}
	if report.VerdictReason == "" {
		report.VerdictReason = segment
		return
	}
	report.VerdictReason = segment + "; " + report.VerdictReason
}

// verdictReasonClaimText — stručná, jednotková podoba claim textu pre
// verdict_reason segment (S2): LLM claim text môže byť dlhý a
// viacrádkový, preto normalizujeme bielu (Fields/Join) a orežeme na
// maxClaimTextRunes znakov s "…" suffixom pri skrátení. Deterministické,
// bez I/O; prázdny vstup → prázdny výstup.
func verdictReasonClaimText(text string) string {
	const maxClaimTextRunes = 80
	norm := strings.Join(strings.Fields(text), " ")
	r := []rune(norm)
	if len(r) <= maxClaimTextRunes {
		return norm
	}
	return string(r[:maxClaimTextRunes]) + "…"
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
