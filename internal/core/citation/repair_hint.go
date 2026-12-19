// review finding — repair-hint politika patrí do citation balíka.
//
// PREČO: rozhodnutie „dostane tento FAIL verdikt štruktúrovaný repair hint
// a aký" je politika gate-u, nie adaptéra. Kým žila v cmd/gnothective, core ju
// netestoval — každá zmena poradia vetiev (label-mismatch prednosť, cross-hit
// pod near-miss pásmom, entity-mismatch eligibility) sa dala pokaziť bez
// jediného červeného core testu. Funkcia je čistá: I/O ide výhradne cez
// citation.EvidenceStore port a cez dva injektované seamy, ktoré potrebujú
// store typy mimo portu (label-mismatch sken nad loki_label_values riadkami)
// alebo cmd-private runner stav (cross-wired lookup nad ListByInvestigation).
package citation

import (
	"context"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// maxCitationHintExcerptChars — strop excerptu v hintu (cited evidence view).
const maxCitationHintExcerptChars = 4000

// RepairHintEnv — závislosti repair-hint politiky, ktoré drží adaptér.
// Store je port (Material view = rovnaká geometria, proti ktorej gate meria
// ratio — re-quote z excerptu štrukturálne passes re-gate). CrossWiredCandidates
// a LabelMismatch sú cmd seamy: prvý potrebuje zoznam evidence riadkov
// investigácie (ListByInvestigation) a druhý loki_label_values riadky — obe
// mimo read-only portu, preto sa do core injektujú ako funkcie.
type RepairHintEnv struct {
	// Store — read-only port na Evidence Store (nil = žiadny excerpt; hint
	// vzniká aj bez neho, presne ako keď port vráti chybu).
	Store EvidenceStore
	// Threshold — gate prah excerpt ratio (horná hranica near-miss pásma).
	Threshold float64
	// CrossWiredCandidates — evidence záznamy investigácie (iné než citovaný),
	// ktorých entity-view obsahuje quoted snippet byte-verbatim. Nil seam =
	// žiadni kandidáti.
	CrossWiredCandidates func(ctx context.Context, investigationID, citedID string, quotes []string) []agentloop.GateRepairCandidate
	// LabelMismatch — P-3 PREDPLNENÝ: claim používa v presnom selektore hodnotu,
	// ktorá nie je v loki_label_values (single-source riadok). Prvá vetva —
	// neexistujúca hodnota sa re-quotom neopraví. Nil seam = vetva sa preskočí.
	LabelMismatch func(ctx context.Context, investigationID string, cl agentloop.Claim, v Verdict) (agentloop.GateRepairHint, bool)
}

// RepairHintForVerdict — rozhodni, či verdikt dostane štruktúrovaný repair hint,
// a postav ho. Päť vetiev v PRESNOM poradí (poradie je sémantika):
//   - P-3 label_mismatch PREDPLNENÝ: claim používa v presnom
//     selektore hodnotu, ktorá nie je v loki_label_values (single-source);
//     má prednosť pred re-quote/re-map vetvami (neexistujúca hodnota sa
//     re-quotom neopraví) — claim sa vráti na prepis, NIE hard-reject,
//   - excerpt_mismatch s BYTE-VERBATIM quoteom v INEJ evidencii investigácie
//     (C, review finding) — cross-evidence re-map hint BEZ OHĽADU na
//     near-miss pásmo aj halucinačnú podlahu (verbatim cross-hit je
//     deterministický dôkaz mis-attribúcie, nie hádanie; S-6b precedens),
//   - excerpt_mismatch v near-miss bande (S-D, RepairEligible),
//   - number_mismatch nad anti-halucinačnou podlahou (review finding
//     RepairEligible): claim tvrdí číslo, ktoré v citovanom dôkaze nie je —
//     hint nesie výrez dôkazu, chýbajúci token (Verdict.Number) a inštrukciu
//     re-quote / re-map / drop claimu (drop prijíma repair apply od S3),
//   - entity_mismatch s absence cue + práve jednou chýbajúcou kotvou + scope
//     pokrytým bázou (S-6a, EntityMismatchRepairEligible; typicky orezaná
//     báza, ktorú absence override správne odmietol),
//   - evidence_not_found s quoted_evidence nájdeným v INEJ evidence (S-6b
//     reverse lookup — re-map hint; bez nálezu hint nevzniká, aby agent
//     nedostal prázdny „skús hádať" turn).
func RepairHintForVerdict(ctx context.Context, investigationID string, cl agentloop.Claim, v Verdict, env RepairHintEnv) (agentloop.GateRepairHint, bool) {
	if env.LabelMismatch != nil {
		if h, ok := env.LabelMismatch(ctx, investigationID, cl, v); ok {
			return h, true
		}
	}
	// C (review finding #215, AK-4): excerpt_mismatch, ktorý NIE je near-miss (ratio
	// mimo [0.8, threshold), teda aj pod halucinačnou podlahou 0.3) — ak sa
	// quoted snippet nájde byte-verbatim v INEJ evidencii toho istého behu,
	// claim netrpel slabým citátom, ale ZLE ZVOLENÝM evidence_id (prípad
	// 13c99bc7: 4/4 claims REJECTED na quote-selection, obsah reálny a
	// citovateľný). Verbatim cross-hit je rovnako deterministický dôkaz ako
	// S-6b existence reverse lookup — preto hint vzniká aj pod pásmom aj pod
	// podlahou; floor LOGIKA (RepairEligible) sa nemení, pásmo bez
	// cross-hitu sa správa presne ako doteraz (hint len v [0.8, threshold)).
	// Agent rozhoduje (AK-2 #193): hint je návrh re-mapu, nie auto-prepis.
	if v.Reason == ReasonExcerptMismatch && !RepairEligible(v, env.Threshold) {
		if candidates := crossWired(env, ctx, investigationID, v.EvidenceID, cl.QuotedEvidence); len(candidates) > 0 {
			return crossHitRepairHint(ctx, cl, v, env.Store, candidates), true
		}
	}
	if RepairEligible(v, env.Threshold) {
		// review finding: RepairEligible zahŕňa aj number_mismatch — vetva
		// nesie reason + chýbajúci číselný token; excerpt near-miss ostáva
		// bez zmeny správania (nearMissRepairHint bez Reason políčka).
		return eligibleRepairHint(ctx, investigationID, cl, v, env), true
	}

	switch v.Reason {
	case ReasonEntityMismatch:
		if !entityMismatchRepairEligible(ctx, cl, env.Store) {
			return agentloop.GateRepairHint{}, false
		}
		h := agentloop.GateRepairHint{
			ClaimIndex:     v.ClaimIndex,
			Ratio:          v.Ratio,
			EvidenceID:     v.EvidenceID,
			Reason:         v.Reason,
			QuotedEvidence: append([]string(nil), cl.QuotedEvidence...),
		}
		h.EvidenceExcerpt = citedExcerpt(ctx, env.Store, v.EvidenceID)
		h.Candidates = crossWired(env, ctx, investigationID, v.EvidenceID, cl.QuotedEvidence)
		return h, true
	case ReasonEvidenceNotFound:
		candidates := crossWired(env, ctx, investigationID, v.EvidenceID, cl.QuotedEvidence)
		if len(candidates) == 0 {
			return agentloop.GateRepairHint{}, false // text naozaj nikde — žiadny hint
		}
		return agentloop.GateRepairHint{
			ClaimIndex:     v.ClaimIndex,
			Ratio:          v.Ratio,
			EvidenceID:     v.EvidenceID,
			Reason:         v.Reason,
			QuotedEvidence: append([]string(nil), cl.QuotedEvidence...),
			Candidates:     candidates,
		}, true
	default:
		return agentloop.GateRepairHint{}, false
	}
}

// crossWired — seam wrapper: nil seam vracia nil (žiadni kandidáti), takže
// volajúci nemusí rozlišovať „seam chýba" od „lookup nič nenašiel".
func crossWired(env RepairHintEnv, ctx context.Context, investigationID, citedID string, quotes []string) []agentloop.GateRepairCandidate {
	if env.CrossWiredCandidates == nil {
		return nil
	}
	return env.CrossWiredCandidates(ctx, investigationID, citedID, quotes)
}

// citedExcerpt — entity-view citovaného dôkazu (ak je dostupný); chyba,
// neexistencia aj nil port = prázdny excerpt (hint je best-effort).
func citedExcerpt(ctx context.Context, store EvidenceStore, evidenceID string) string {
	if store == nil {
		return ""
	}
	mat, found, err := store.Get(ctx, evidenceID)
	if err != nil || !found {
		return ""
	}
	return BoundedExcerpt(string(mat.Raw))
}

// nearMissRepairHint — S-D near-miss vetva (excerpt near-miss band): cited
// evidence výrez (re-quote základ) + cross-wired kandidáti.
func nearMissRepairHint(ctx context.Context, investigationID string, cl agentloop.Claim, v Verdict, env RepairHintEnv) agentloop.GateRepairHint {
	h := agentloop.GateRepairHint{
		ClaimIndex:     v.ClaimIndex,
		Ratio:          v.Ratio,
		EvidenceID:     v.EvidenceID,
		QuotedEvidence: append([]string(nil), cl.QuotedEvidence...),
	}
	h.EvidenceExcerpt = citedExcerpt(ctx, env.Store, v.EvidenceID)
	h.Candidates = crossWired(env, ctx, investigationID, v.EvidenceID, cl.QuotedEvidence)
	return h
}

// eligibleRepairHint — vetva RepairEligible: dispatch podľa reasonu. Excerpt
// near-miss ostáva pôvodný hint (bez Reason → renderer label excerpt_mismatch,
// spätná kompatibilita); number_mismatch (review finding) nesie reason aj
// chýbajúci číselný token, aby model vedel, KTORÉ číslo v dôkaze nie je.
func eligibleRepairHint(ctx context.Context, investigationID string, cl agentloop.Claim, v Verdict, env RepairHintEnv) agentloop.GateRepairHint {
	if v.Reason == ReasonNumberMismatch {
		return numberMismatchRepairHint(ctx, investigationID, cl, v, env)
	}
	return nearMissRepairHint(ctx, investigationID, cl, v, env)
}

// numberMismatchRepairHint — review finding vetva: claim tvrdí číselný
// token, ktorý v citovanej evidencii nie je (gate krok 4). Mechanika je zhodná
// s excerpt hintom (výrez citovaného dôkazu = re-quote základ, cross-wired
// kandidáti = re-map základ) + Number = prvý chýbajúci token, aby inštrukcia
// pomenovala konkrétne číslo a model opravil práve to. Re-gate rozhoduje gate.
// review finding (AK-3): kandidáti prechádzajú numerickým filtrom — hint
// nesmie navrhnúť dôkaz, ktorý čísla claimu nemá (FP number_mismatch inak
// otrávil repair: model premapoval na blob bez čísla a re-gate padol znova).
func numberMismatchRepairHint(ctx context.Context, investigationID string, cl agentloop.Claim, v Verdict, env RepairHintEnv) agentloop.GateRepairHint {
	h := agentloop.GateRepairHint{
		ClaimIndex:     v.ClaimIndex,
		Ratio:          v.Ratio,
		EvidenceID:     v.EvidenceID,
		Reason:         v.Reason,
		Number:         v.Number,
		QuotedEvidence: append([]string(nil), cl.QuotedEvidence...),
	}
	h.EvidenceExcerpt = citedExcerpt(ctx, env.Store, v.EvidenceID)
	h.Candidates = candidatesPreservingClaimNumbers(cl.Text, crossWired(env, ctx, investigationID, v.EvidenceID, cl.QuotedEvidence))
	return h
}

// candidatesPreservingClaimNumbers — AK-3 (review finding): ponechaj iba
// re-map kandidátov, ktorých excerpt numericky pokrýva VŠETKY tokeny claimu
// (rovnaký výklad čísel ako gate krok 4: quantity exactne, timestamp/clock
// s fraction-prefix pravidlom — numericUniverse.contains). Claim bez čísel
// nemá čo filtrovať → kandidáti ostávajú bez zmeny. Pure (žiadne I/O).
func candidatesPreservingClaimNumbers(claimText string, candidates []agentloop.GateRepairCandidate) []agentloop.GateRepairCandidate {
	required := numericClaimTokens(claimText)
	if len(required) == 0 || len(candidates) == 0 {
		return candidates
	}
	kept := make([]agentloop.GateRepairCandidate, 0, len(candidates))
	for _, c := range candidates {
		u := newNumericUniverse([]cited{{raw: []byte(c.Excerpt)}})
		ok := true
		for _, tok := range required {
			if !u.contains(tok) {
				ok = false
				break
			}
		}
		if ok {
			kept = append(kept, c)
		}
	}
	return kept
}

// crossHitRepairHint — C (review finding #215, AK-4) vetva: excerpt_mismatch, ktorého
// quote sa našiel byte-verbatim v INEJ evidencii investigácie, hoci ratio je
// mimo near-miss pásma (aj pod halucinačnou podlahou). Hint nesie TEN ISTÝ
// reason (excerpt_mismatch — žiadna nová konštanta ani pole) a kandidátov
// s výrezmi; cited evidence excerpt ostáva pre audit „čo claim citoval".
// Re-gate po re-mape rozhoduje gate, nie tento hint.
func crossHitRepairHint(ctx context.Context, cl agentloop.Claim, v Verdict, store EvidenceStore, candidates []agentloop.GateRepairCandidate) agentloop.GateRepairHint {
	h := agentloop.GateRepairHint{
		ClaimIndex:     v.ClaimIndex,
		Ratio:          v.Ratio,
		EvidenceID:     v.EvidenceID,
		Reason:         v.Reason,
		QuotedEvidence: append([]string(nil), cl.QuotedEvidence...),
		Candidates:     candidates,
	}
	h.EvidenceExcerpt = citedExcerpt(ctx, store, v.EvidenceID)
	return h
}

// entityMismatchRepairEligible — S-6a: načítaj Material citovaných dôkazov
// claimu a nechaj eligibility rozhodnúť EntityMismatchRepairEligible. Chyba/
// neexistencia jednotlivého dôkazu sa preskakuje — hint je best-effort;
// existenciu už gate vyhodnotil.
func entityMismatchRepairEligible(ctx context.Context, cl agentloop.Claim, store EvidenceStore) bool {
	if store == nil {
		return EntityMismatchRepairEligible(cl.Text, nil)
	}
	mats := make([]Material, 0, len(cl.EvidenceIDs))
	for _, id := range cl.EvidenceIDs {
		if mat, found, err := store.Get(ctx, id); err == nil && found {
			mats = append(mats, mat)
		}
	}
	return EntityMismatchRepairEligible(cl.Text, mats)
}

// FirstContainedQuote — prvý quoted snippet, ktorý je byte-substring view;
// vráti (quote, index). Prázdne snippety sa preskakujú (neexaktné, keby
// existovali, by substring-matchovali všetko).
func FirstContainedQuote(view string, quotes []string) (string, int) {
	for _, q := range quotes {
		if q == "" {
			continue
		}
		if idx := strings.Index(view, q); idx >= 0 {
			return q, idx
		}
	}
	return "", -1
}

// LineWindowExcerpt — výrez view okolo [idx, idx+span): riadok obsahujúci
// match + jeden riadok kontextu pred (začiatočné hranice sú vždy platné
// rune-hranice, indexy pochádzajú z strings.Index nad stringom).
func LineWindowExcerpt(s string, idx, span int) string {
	start := idx
	for start > 0 && s[start-1] != '\n' {
		start--
	}
	end := idx + span
	for end < len(s) && s[end] != '\n' {
		end++
	}
	if start > 0 { // +1 riadok kontextu pred
		prev := start - 1
		for prev > 0 && s[prev-1] != '\n' {
			prev--
		}
		start = prev
	}
	if end < len(s) { // +1 riadok kontextu za
		next := end + 1
		for next < len(s) && s[next] != '\n' {
			next++
		}
		end = next
	}
	return BoundedExcerpt(s[start:end])
}

// BoundedExcerpt — head výrez po maxCitationHintExcerptChars (defenzívny strop
// hint excerptu; strop je jediný — parameter by bol mŕtvy, unparam).
func BoundedExcerpt(s string) string {
	if len(s) <= maxCitationHintExcerptChars {
		return s
	}
	return s[:maxCitationHintExcerptChars]
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
