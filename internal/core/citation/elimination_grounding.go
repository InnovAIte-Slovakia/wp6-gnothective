package citation

// review finding — elimination_reason musí byť GROUNDED v eliminated_by
// dôkaze, inak eliminácia nesmie byť COUNTER.
//
// Problém: adjudikátor (#265) berie rolu COUNTER ako „dôkaz overený gate-om
// a citovaný ako counter". Gate však overuje quote-support iba pre claims[];
// elimination_reason sa neoveruje vôbec. Model teda môže vyvrátiť rivala
// citovaním ľubovoľného pozitívneho riadku a adjudikátor to prijme ako
// protidôkaz → false PROVEN bez toho, aby ho ktorýkoľvek existujúci gate
// zachytil.
//
// Fix: pre každú eliminated hypotézu sa elimination_reason porovná s jej
// eliminated_by dôkazom ROVNAKÝM deterministickým mechanizmom, akým sa overuje
// claims[] — entitná (anchor) zhoda, číselná zhoda a obsahový token overlap
// (rovnaké helpery ako quote-support check, review finding). Grounded ⇔ aspoň jedna
// zložka sa zhoduje: sharedAnchors > 0 ∨ sharedNumbers > 0 ∨ tokenOverlap ≥
// minQuoteSupportTokenOverlap. Prázdny/whitespace-only reason = NOT grounded
// (fail-closed: eliminácia bez textual justification nemá textual oporu).
//
// D5 (layering): čistá core funkcia nad portom EvidenceStore; klasifikáciu
// robí cmd adaptér (agentloop nesmie importovať citation) a výsledok odovzdá
// adjudikátoru ako DÁTA (AdjudicationInput.UngroundedEliminations).
//
// Decision (dokumentované): grounding sa meria len voči GATE-VERIFIED
// eliminated_by ID — neverifikované ID nie je dôkaz (existujúca #204/#265
// sémantika). Ak eliminated_by nemá ani jedno gate-verified ID, eliminácia je
// nepodložená a rieši ju existujúci Q7 repair pass — tento check ju
// neklasifikuje (žiadny druhý výklad backingu).

import (
	"context"
	"fmt"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
)

// EliminationGroundingFailure — jedna eliminated hypotéza, ktorej
// elimination_reason nie je grounded v jej gate-verified eliminated_by dôkaze.
// Reason nesie diagnostické počty (rovnaký formát ako QuoteSupportFlag.Reason).
type EliminationGroundingFailure struct {
	// HypothesisIndex — index do report.Hypotheses.
	HypothesisIndex int
	// HypothesisID — hypotheses[i].id (forenzná stopa).
	HypothesisID string
	// EvidenceIDs — gate-verified eliminated_by ID použité ako porovnávacia
	// báza (deterministické poradie vstupu).
	EvidenceIDs []string
	// Reason — diagnostika počtov: sharedAnchors / sharedNumbers / tokenOverlap.
	Reason string
}

// EliminationReasonGrounded — čistý predikát: je elimination_reason podložený
// textom protidôkazu? Prázdny reason alebo prázdna báza = NOT grounded
// (fail-closed). Porovnávacia báza = zjednotenie textov gate-verified
// eliminated_by dôkazov (Raw ∪ SourceQuery — zdrojová identita je súčasť
// dôkazu, rovnaká zmluva ako entitná báza claim gate-u).
func EliminationReasonGrounded(reason string, evidenceTexts []string) bool {
	if strings.TrimSpace(reason) == "" || len(evidenceTexts) == 0 {
		return false
	}
	sharedAnchors, sharedNumbers, overlap := eliminationGroundingCounts(reason, strings.Join(evidenceTexts, "\n"))
	return sharedAnchors > 0 || sharedNumbers > 0 || overlap >= minQuoteSupportTokenOverlap
}

// eliminationGroundingCounts — tri zložky deterministického grounding checku
// (entita / číslo / obsahový token overlap). Reuse helperov quote-support
// checku: jedna implementácia porovnania text↔dôkaz v balíku, nie druhá.
func eliminationGroundingCounts(reason, basis string) (int, int, int) {
	anchors := anchorextract.Anchors(reason)
	numbers := numericTokens(reason)
	tokens := quoteSupportContentTokens(reason)
	return quoteSupportSharedAnchors(anchors, basis),
		quoteSupportSharedNumbers(numbers, basis),
		quoteSupportTokenOverlap(tokens, quoteSupportContentTokens(basis))
}

// GateEliminationGrounding — prejde eliminated hypotézy reportu a vráti tie,
// ktorých elimination_reason nie je grounded v ich eliminated_by dôkaze.
// Determinické poradie (poradie hypotéz). Store chyba = error (grounding sa
// nesmie aplikovať naslepo — volajúci ju premietne do fail-closed signálu).
func GateEliminationGrounding(ctx context.Context, report agentloop.FinalReport, store EvidenceStore, verified map[string]bool) ([]EliminationGroundingFailure, error) {
	var failures []EliminationGroundingFailure
	for i := range report.Hypotheses {
		failure, err := eliminationGroundingFor(ctx, store, i, report.Hypotheses[i], verified)
		if err != nil {
			return nil, err
		}
		if failure != nil {
			failures = append(failures, *failure)
		}
	}
	return failures, nil
}

// eliminationGroundingFor — vyhodnotí jednu hypotézu; nil = grounded alebo
// mimo rozsah checku (nie eliminated / prázdne eliminated_by / žiadny
// gate-verified protidôkaz → existujúci repair pass).
func eliminationGroundingFor(ctx context.Context, store EvidenceStore, index int, h agentloop.Hypothesis, verified map[string]bool) (*EliminationGroundingFailure, error) {
	if !agentloop.IsEliminatedHypothesisStatus(h.Status) || len(h.EliminatedBy) == 0 {
		return nil, nil
	}
	texts, ids, unprovable, err := eliminationCounterEvidenceTexts(ctx, store, h.EliminatedBy, verified)
	if err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		// Žiadny gate-verified protidôkaz = nepodložená eliminácia — Q7 repair
		// pass (existujúca cesta), nie grounding failure.
		return nil, nil
	}
	if EliminationReasonGrounded(h.EliminationReason, texts) {
		return nil, nil
	}
	if unprovable {
		// DS-08 head-obálka: chýbajúci token je NEDOKÁZATEĽNÝ — fail-open smer
		// (rovnaká zmluva ako D13 statement grounding, review finding #216).
		return nil, nil
	}
	sharedAnchors, sharedNumbers, overlap := eliminationGroundingCounts(h.EliminationReason, strings.Join(texts, "\n"))
	return &EliminationGroundingFailure{
		HypothesisIndex: index,
		HypothesisID:    h.ID,
		EvidenceIDs:     ids,
		Reason:          fmt.Sprintf("sharedAnchors=%d sharedNumbers=%d tokenOverlap=%d", sharedAnchors, sharedNumbers, overlap),
	}, nil
}

// eliminationCounterEvidenceTexts — porovnávacia báza: texty gate-verified
// eliminated_by dôkazov (Raw ∪ SourceQuery). Neexistujúce/neverifikované ID sa
// preskakujú (dôkaz neexistuje — nesmie byť bázou). Vráti aj použité ID
// (forenzná stopa), deterministické poradie vstupu.
//
// Truncated view (D13 precedens, review finding #216): ak Get vráti orezaný view
// (Material.Truncated), báza sa rozšíri na PLNÉ uložené raw cez
// GetGroundingRaw — token mimo view nie je dôkaz jeho neprítomnosti. Ak je
// uložené raw samo DS-08 head-obálka (storageTruncated), chýbajúci token je
// NEDOKÁZATEĽNÝ → unprovable=true (volajúci nesmie vyhlásiť ungrounded).
func eliminationCounterEvidenceTexts(ctx context.Context, store EvidenceStore, ids []string, verified map[string]bool) ([]string, []string, bool, error) {
	texts := make([]string, 0, len(ids))
	used := make([]string, 0, len(ids))
	unprovable := false
	for _, id := range ids {
		var err error
		texts, used, unprovable, err = eliminationCounterEvidenceAppend(ctx, store, id, verified, texts, used, unprovable)
		if err != nil {
			return nil, nil, false, err
		}
	}
	return texts, used, unprovable, nil
}

// eliminationCounterEvidenceAppend — jeden gate-verified eliminated_by dôkaz do
// porovnávacej bázy (Get + truncated-view expanzia + SourceQuery). Rozklad
// (go:S3776) — správanie identické s pôvodným telom slučky.
func eliminationCounterEvidenceAppend(ctx context.Context, store EvidenceStore, id string, verified map[string]bool, texts, used []string, unprovable bool) ([]string, []string, bool, error) {
	if id == "" || !verified[id] {
		return texts, used, unprovable, nil
	}
	mat, found, err := store.Get(ctx, id)
	if err != nil {
		return nil, nil, false, fmt.Errorf("citation: elimination grounding store unavailable: %w", err)
	}
	if !found {
		return texts, used, unprovable, nil
	}
	raw, storageTruncated, ok, err := eliminationGroundingRaw(ctx, store, id, mat)
	if err != nil {
		return nil, nil, false, err
	}
	if !ok {
		return texts, used, unprovable, nil
	}
	texts = append(texts, string(raw))
	if query := strings.TrimSpace(mat.SourceQuery); query != "" {
		texts = append(texts, query)
	}
	used = append(used, id)
	if mat.StorageTruncated || storageTruncated {
		unprovable = true
	}
	return texts, used, unprovable, nil
}

// eliminationGroundingRaw — plné uložené raw, keď view je orezaný; inak view
// (netruncovaný view == plný obsah, žiadne druhé čítanie). GetGroundingRaw
// chyba = grounding sa nesmie aplikovať naslepo.
func eliminationGroundingRaw(ctx context.Context, store EvidenceStore, id string, mat Material) ([]byte, bool, bool, error) {
	if !mat.Truncated {
		return mat.Raw, false, true, nil
	}
	raw, storageTruncated, found, err := store.GetGroundingRaw(ctx, id)
	if err != nil {
		return nil, false, false, fmt.Errorf("citation: elimination grounding store unavailable: %w", err)
	}
	if !found {
		return nil, false, false, nil
	}
	return raw, storageTruncated, true, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
