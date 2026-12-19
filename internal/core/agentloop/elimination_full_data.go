// elimination_full_data — P3 „as-least-once plné dáta" kontrola pri final_report
// (review finding S4, AK-4).
//
// Problém: model môže eliminovať hypotézu dôkazom, ktorý nikdy nevidel v plnej
// uloženej forme (bounded/orezaný render alebo ho vôbec nenačítal). Eliminačný
// gate (review finding) rieši PODLOŽENOSŤ protidôkazu, nie ÚPLNOSŤ dát — preto P3
// vyžaduje aspoň jeden explicitný pokus dostať plné dáta.
//
// Riešenie: pri final_report sa z `hypotheses[].eliminated_by` zoberú všetky
// evidence id a cez port InvestigationMemoryWriter.EvidenceFullBacked sa
// overí predikát Complete || FullLoaded. Ak niektoré id plne podložené nie je,
// appendne sa JEDNA inštrukcia do transkriptu a slučka pokračuje štandardným
// lead turnom — model tak MÔŽE reálne zavolať refetch_evidence (doRefetch
// nastaví full_loaded_at) alebo elimináciu upraviť, a potom znovu poslať
// final_report. One-shot recovery turn by tool call nevedel vykonať, preto
// inštrukcia ide do hlavnej slučky (rovnaký „append instruction + re-send"
// efekt ako parseWithRepair, bez vlastného chatWithSlot).
//
// Capy (mirror maxEliminationRepairsPerHypothesis): max 1 doplnenie na beh —
// druhý final_report je prijatý BEZ podmienok (žiadna demigrácia, žiadny
// druhý turn; AK-4: verdikt sa nesmie zmeniť). Nil writer = feature off
// (žiadny dotaz, žiadna správa → requesty bajtovo identické ako pred S4).
// Flagy plne-podloženosti sa zapisujú do report.json additive memory_summary
// (plní cmd adaptér pri Save; D5 — core store nepozná).
package agentloop

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// maxEliminationFullDataRepairs — 1 doplnenie plných dát na beh (anti-loop;
// rovnaká kultúra ako maxEliminationRepairsPerHypothesis v elimination_repair.go).
const maxEliminationFullDataRepairs = 1

// eliminationFullDataInstructionLead — pevná úvodná veta inštrukcie (testy
// overujú ňu namiesto presnej rovnosti celého bloku).
const eliminationFullDataInstructionLead = "ELIMINATION FULL-EVIDENCE CHECK"

// eliminationFullDataMaxListedIDs — strop menovaných id v inštrukcii (bounded
// prompt; zvyšok sa zbalí do "... and N more").
const eliminationFullDataMaxListedIDs = 20

// eliminationFullDataCheck — P3 pre-check pred spracovaním final_report.
// Vracia true, keď bola do transkriptu pridaná opravná inštrukcia — volajúci
// (dispatchAction) vtedy beh NEukončí a nechá slučku pokračovať. False =
// žiadna zmena správania (nil writer, prázdne eliminácie, všetko plne
// podložené, cap vyčerpaný alebo store chyba).
func (l *AgentLoop) eliminationFullDataCheck(ctx context.Context, t leadTurnVars) bool {
	if l.mem == nil || t.parsed == nil || t.parsed.FinalReport == nil {
		return false
	}
	if l.elimFullDataRepairs >= maxEliminationFullDataRepairs {
		return false
	}
	ids := eliminatedBackingIDs(t.parsed.FinalReport)
	if len(ids) == 0 {
		return false
	}
	backed, err := l.mem.EvidenceFullBacked(ctx, t.in.InvestigationID, ids)
	if err != nil {
		// Store nedostupný: doplnenie sa NEVYNÚTI (cap sa nespotrebuje) a
		// report pokračuje dnešnou cestou — P3 je audit, nie blokátor.
		l.log.Warn("elimination_full_data_check_failed", map[string]any{
			"investigation_id": t.in.InvestigationID, "err": err.Error(),
		})
		return false
	}
	missing := missingFullBackedIDs(ids, backed)
	if len(missing) == 0 {
		return false
	}
	l.elimFullDataRepairs++
	instruction := renderEliminationFullDataInstruction(t.parsed.FinalReport, missing)
	*t.msgs = append(*t.msgs, message{role: roleUser, content: instruction})
	l.log.Info("elimination_full_data_repair_hint", map[string]any{
		"investigation_id":  t.in.InvestigationID,
		"missing_ids":       missing,
		"instruction_chars": len(instruction),
	})
	return true
}

// eliminatedBackingIDs — unikátne evidence id z eliminated_by všetkých
// hypotéz návrhu (poradie prvého výskytu, prázdne id sa ignorujú).
func eliminatedBackingIDs(report *FinalReport) []string {
	if report == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, h := range report.Hypotheses {
		for _, raw := range h.EliminatedBy {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

// missingFullBackedIDs — id, ktoré port neoznačil ako plne podložené
// (neznáme/cudzie id = false; nikdy ticho "backed").
func missingFullBackedIDs(ids []string, backed map[string]bool) []string {
	var out []string
	for _, id := range ids {
		if !backed[id] {
			out = append(out, id)
		}
	}
	return out
}

// renderEliminationFullDataInstruction — štruktúrovaná inštrukcia (styl
// elimination_repair.go): čo je nepodložené, dva legálne pohyby (refetch alebo
// úprava eliminácie), explicitné „verdikt sa nemení" a cap 1/beh.
func renderEliminationFullDataInstruction(report *FinalReport, missing []string) string {
	var b strings.Builder
	b.WriteString(eliminationFullDataInstructionLead + " — one correction turn.\n")
	b.WriteString("Your final_report eliminates hypotheses using evidence that was never loaded in full")
	b.WriteString(" (stored form is not complete and there is no full-load audit).\n\n")
	for i, id := range missing {
		if i >= eliminationFullDataMaxListedIDs {
			fmt.Fprintf(&b, "  ... and %d more\n", len(missing)-i)
			break
		}
		fmt.Fprintf(&b, "  - %s", id)
		if refs := eliminationFullDataRefs(report, id); len(refs) > 0 {
			b.WriteString(" (" + strings.Join(refs, "; ") + ")")
		}
		b.WriteString("\n")
	}
	b.WriteString("\nlegal moves (pick one):\n")
	b.WriteString("  a) call refetch_evidence for the ids above (loads the full stored form), then re-emit final_report\n")
	b.WriteString("  b) adjust the eliminations that are not backed by full data, then re-emit final_report\n")
	b.WriteString("\nEliminations are always accepted (this check never changes the verdict) and it runs at most once per investigation.\n")
	b.WriteString("Respond with a final_report action (same schema) once the eliminations are consistent with the evidence you have seen in full.\n")
	return b.String()
}

// eliminationFullDataRefs — ktoré hypotézy eliminujú dané id (index + bounded
// text), aby model videl kontext eliminácie.
func eliminationFullDataRefs(report *FinalReport, id string) []string {
	var refs []string
	for i, h := range report.Hypotheses {
		if !slices.Contains(h.EliminatedBy, id) {
			continue
		}
		refs = append(refs, fmt.Sprintf("hypothesis[%d] %q", i, truncateChars(h.Text, 160)))
	}
	return refs
}

// Generated/modified by AI Kilo, used model deepseek-v4.1-flash
