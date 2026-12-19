// memory_context — per-turn injekcia pamäte investigácie do LLM requestu
// (review finding S3, P2: „pamäť sa vkladá do kontextu každého ďalšieho
// turnu"; AK-2: fakt z ~3. kroku je v kontexte ~20. kroku).
//
// Transient request-copy: runLeadTurn appendne JEDEN user blok do kópie
// request messages (toChatMessages vyrába čerstvý slice), transcript *msgs sa
// NIKDY nemení — blok sa neakumuluje, nepodlieha compactOldResults a po turne
// zmizne. Prázdna pamäť / nil writer / read error → žiadny append → request
// byte-identický s behom bez pamäte (no-op guarantee).
//
// Bounded: najnovších N faktov (default 10) + byte cap (default 4096).
// Hypotéza-viazaný výber: VERIFIKOVANÉ v S3, že beh nemá in-run hypothesis
// akcie s evidence_ids (hypotheses[] nesie až final_report; katalóg nemá
// hypotéza nástroj) → simplifikácia newest-N only, bez overlap priority.
// Keď pribudne in-run hypotéza akcia, selektor sa rozšíri tu.
package agentloop

import (
	"context"
	"fmt"
	"strings"
)

const (
	// defaultMemoryContextFacts — koľko najnovších faktov ide do bloku, keď
	// Config.MemoryContextFacts == 0 (writer prítomný).
	defaultMemoryContextFacts = 10
	// defaultMemoryContextMaxBytes — byte strop bloku, keď
	// Config.MemoryContextMaxBytes == 0 (writer prítomný).
	defaultMemoryContextMaxBytes = 4096
	// memoryContextHeader — hlavička bloku (explicitne hovorí, odkiaľ fakty sú).
	memoryContextHeader = "Pamäť investigácie (fakty z memory_write):"
)

// resolveMemoryContextLimits — defaulty + off prepínač (rovnaký vzor ako
// ostatné Config defaulty: 0 → default, keď je writer prítomný; záporná
// hodnota = injekcia vypnutá; nil writer = vypnutá bez ohľadu na čísla).
func resolveMemoryContextLimits(enabled bool, facts, maxBytes int) (int, int) {
	if !enabled || facts < 0 || maxBytes < 0 {
		return 0, 0
	}
	if facts == 0 {
		facts = defaultMemoryContextFacts
	}
	if maxBytes == 0 {
		maxBytes = defaultMemoryContextMaxBytes
	}
	return facts, maxBytes
}

// memoryContextBlock — per-turn read + bounded render. Read error NIKDY
// nezhodí turn: zaloguje sa a vráti "" (request bez bloku). Nil writer /
// vypnutá injekcia → "" bez volania portu.
func (l *AgentLoop) memoryContextBlock(ctx context.Context, investigationID string) string {
	if l.mem == nil || l.memCtxFacts <= 0 || l.memCtxMaxBytes <= 0 {
		return ""
	}
	facts, err := l.mem.ListFacts(ctx, investigationID)
	if err != nil {
		l.log.Warn("memory_context_read_failed", map[string]any{
			"investigation_id": investigationID, "err": err.Error(),
		})
		return ""
	}
	return buildMemoryContextBlock(facts, l.memCtxFacts, l.memCtxMaxBytes)
}

// buildMemoryContextBlock — čistý builder: výber najnovších maxFacts (dedup
// podľa turn+fact — port nenesie id) → render chronologicky ASC → byte cap.
// Cap sa aplikuje od NAJNOVŠIEHO faktu: každý fakt sa pridá len ak sa celý
// zmestí (nikdy rez uprostred faktu); keď sa nezmestí, skúsi sa starší.
// Prázdny výsledok = "" (žiadny blok, žiadny prázdny user message).
func buildMemoryContextBlock(facts []MemoryFact, maxFacts, maxBytes int) string {
	if maxFacts <= 0 || maxBytes <= 0 {
		return ""
	}
	chosen := selectNewestMemoryFacts(facts, maxFacts)
	lines := make([]string, len(chosen))
	for i, f := range chosen {
		lines[i] = renderMemoryFactLine(f)
	}
	keep := make([]bool, len(lines))
	used := len(memoryContextHeader)
	kept := 0
	// Najnovšie → najstaršie: nový fakt má prednosť pred starým.
	for i := len(lines) - 1; i >= 0; i-- {
		lineBytes := len(lines[i]) + 1 // "\n" + riadok
		if used+lineBytes > maxBytes {
			continue
		}
		used += lineBytes
		keep[i] = true
		kept++
	}
	if kept == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(used)
	b.WriteString(memoryContextHeader)
	for i, line := range lines {
		if !keep[i] {
			continue
		}
		b.WriteString("\n")
		b.WriteString(line)
	}
	return b.String()
}

// selectNewestMemoryFacts — posledných maxFacts faktov vstupu (vstup je
// chronologický ASC zo store) mínus duplicity (turn+fact) a prázdne texty.
// Výsledok ostáva ASC, aby blok čítal ako časová os behu.
func selectNewestMemoryFacts(facts []MemoryFact, maxFacts int) []MemoryFact {
	seen := make(map[string]struct{}, maxFacts)
	rev := make([]MemoryFact, 0, maxFacts)
	for i := len(facts) - 1; i >= 0 && len(rev) < maxFacts; i-- {
		f := MemoryFact{
			Turn:        facts[i].Turn,
			Fact:        strings.TrimSpace(facts[i].Fact),
			EvidenceIDs: facts[i].EvidenceIDs,
		}
		if f.Fact == "" {
			continue
		}
		key := fmt.Sprintf("%d|%s", f.Turn, f.Fact)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		rev = append(rev, f)
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// renderMemoryFactLine — jeden riadok bloku: turn pečiatka + fakt + dôkazy.
// Evidence id sa renderujú v tvare, v akom ich model vidí v tool výsledkoch
// (`evidence_id=<id>`, sub_agent_result evidence_ids=[…]) — holé id bez
// prefixu (reálne UUID; testovacie fake ids sú "ev-N").
func renderMemoryFactLine(f MemoryFact) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- [t%d] %s", f.Turn, f.Fact)
	if len(f.EvidenceIDs) > 0 {
		b.WriteString(" (dôkazy: ")
		b.WriteString(strings.Join(f.EvidenceIDs, ", "))
		b.WriteString(")")
	}
	return b.String()
}

// Generated/modified by AI Kilo, used model deepseek-v4.1-flash
