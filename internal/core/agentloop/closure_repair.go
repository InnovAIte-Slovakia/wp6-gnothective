// closure_repair — closing checklist pred final_report.
//
// Problém: 58 % uzavretých investigácií (kohorta 74, build 3a390ddd) má PROVEN
// hypotézu, ale verdikt držia nerozhodnutí rivali — hypotézy so statusom mimo
// {PROVEN, ELIMINATED, ACTIVE}. Survivor aritmetika ich počíta ako effective
// survivors, takže poctivo dokázaný záver sa downgraduje na UNRESOLVED/UNPROVEN.
// Budget nie je príčina (max 2,09M/3M tokenov) — chýba disciplína eliminácií.
//
// Riešenie: keď model pošle final_report s nerozhodnutými hypotézami, harness
// pošle JEDEN didaktický repair turn (rovnaká mechanika rodina ako #328 citation
// repair a P3 eliminationFullDataCheck): čo ostalo nerozhodnuté (payload rivali
// aj nálezy deklarované počas behu a chýbajúce v reporte) + dva legálne pohyby
// (eliminate s eliminated_by, merge do dokázanej hypotézy) + resubmit
// final_report. Issue #335: rival = ACTIVE alebo nerozpoznaný status, a to IBA
// keď payload nesie PROVEN hypotézu; promote na ACTIVE už nie je legálny pohyb
// (ACTIVE rival drží downgrade, kým ho model neuzavrie). Didaktika ide VÝHRADNE
// do TURN správy — nikdy do system promptu (prompt ratchet má vlastný budget).
// Survivor gate sa NEMENÍ:
// po vyčerpaní GNOT_CLOSURE_REPAIR_MAX je report prijatý tak ako je a verdikt
// ostáva poctivo downgradovaný (žiadna gumička, žiadny tichý upgrade).
package agentloop

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// EnvClosureRepairMax — deployment knob: max počet closure repair kôl na beh
// Symetria s EnvClaimRepairMax (#328): fail-safe parser —
// garbage/prázdny/0/negatívny → default + WARN, nikdy nepadá štart.
const EnvClosureRepairMax = "GNOT_CLOSURE_REPAIR_MAX"

// defaultClosureRepairMax — default 3 kolá: jedna oprava nestačí, keď report
// nesie viac nerozhodnutých rivalov (cohorta #334 má bežne 2–4), a viac ako 3
// kolá už nemajú čo naučiť (model opakuje ten istý final_report).
const defaultClosureRepairMax = 3

// closureRepairMaxEnvLookup — inject seam (unit testy); produkcia = os.LookupEnv.
var closureRepairMaxEnvLookup = os.LookupEnv

// closureRepairMaxFromEnv — efektívny cap z env (identická semantika ako
// claimRepairMaxFromEnv, #328). (0,false) = UNSET (default platí); (0,true) =
// SET ale nevalidný (garbage/prázdny/0/negatívny) → volajúci nechá default a
// zaloguje WARN; (v>0,true) = platný override.
func closureRepairMaxFromEnv() (int, bool) {
	raw, ok := closureRepairMaxEnvLookup(EnvClosureRepairMax)
	if !ok {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return 0, true
	}
	return v, true
}

// resolveClosureRepairMax — efektívny cap vrátane WARN politiky (drží ju na
// jednom mieste, aby S2 vetva v applyEnvLimits nemala vlastný výklad defaultu).
// nil logger = tichý default (testy/diagnostika bez loggera).
func resolveClosureRepairMax(log investigate.Logger) int {
	v, set := closureRepairMaxFromEnv()
	if !set {
		return defaultClosureRepairMax
	}
	if v > 0 {
		return v
	}
	if log != nil {
		log.Warn("closure_repair_max_invalid", map[string]any{
			"default": defaultClosureRepairMax,
		})
	}
	return defaultClosureRepairMax
}

// closureRepairInstructionLead — pevná úvodná veta inštrukcie (testy overujú ňu
// namiesto presnej rovnosti celého bloku; vzor eliminationFullDataInstructionLead).
const closureRepairInstructionLead = "CLOSURE CHECK"

// closureRepairMaxListedHypotheses — strop menovaných hypotéz v inštrukcii
// (bounded prompt; zvyšok sa zbalí do "... and N more").
const closureRepairMaxListedHypotheses = 20

// closureRepairTextChars — koľko znakov textu hypotézy nesie inštrukcia
// (rovnaký strop ako P3 render; plný text model pozná z vlastného draftu).
const closureRepairTextChars = 160

// undecidedHypotheses — hypotézy bez uzatvoreného rozhodnutia podľa semantiky
// (closureHypothesisUndecided s hasProven z toho istého payloadu).
// Normalizácia je tá istá, ktorú používa survivor aritmetika
// (normalizeHypothesisStatusCore), takže detektor a downgrade nemôžu mať dva
// rôzne výklady slovníka ("survived" = ACTIVE, off-vocab = UNRESOLVED).
// Poradie reportu a všetky polia sa zachovávajú.
func undecidedHypotheses(hyps []Hypothesis) []Hypothesis {
	hasProven := closurePayloadHasProven(hyps)
	var out []Hypothesis
	for _, h := range hyps {
		if closureHypothesisUndecided(h.Status, hasProven) {
			out = append(out, h)
		}
	}
	return out
}

// closureHypothesisUndecided — nerozhodnutý rival: ACTIVE alebo
// nerozpoznaný/prázdny status (normalizeHypothesisStatusCore known=false) — a to
// IBA keď payload nesie aspoň jednu PROVEN hypotézu. Explicitné non-survivor
// statusy (UNRESOLVED/ABANDONED/REJECTED_CLAIM) sú rozhodnuté, PROVEN a
// ELIMINATED tiež; bez PROVEN je report poctivo UNPROVEN a checklist nemá čo
// opravovať (#334 AC4).
func closureHypothesisUndecided(status string, hasProven bool) bool {
	if !hasProven {
		return false
	}
	norm, known := normalizeHypothesisStatusCore(status)
	return norm == StatusActive || !known
}

// closurePayloadHasProven — payload nesie aspoň jednu PROVEN hypotézu
// (normalizovane, case-insensitive); brána celého detektora (D3: bez PROVEN
// žiadne rival entry, success-rec vetva ostáva nedotknutá).
func closurePayloadHasProven(hyps []Hypothesis) bool {
	for _, h := range hyps {
		if norm, _ := normalizeHypothesisStatusCore(h.Status); norm == StatusProven {
			return true
		}
	}
	return false
}

// closureRepairEntry — nerozhodnutá hypotéza + PÔVODNÝ index v reporte.
// Inštrukcia musí menovať index reportu (hypotheses[i]), inak by didaktický
// turn mieril na inú hypotézu, než ktorú má model uzavrieť (report má bežne
// PROVEN hypotézu pred rivalmi). DeclaredOnly = nález z behu (ActionFinding),
// ktorý v hypotheses[] chýba: nemá index ani status, renderuje sa odlišne.
type closureRepairEntry struct {
	Index        int
	Hypothesis   Hypothesis
	DeclaredOnly bool
}

// undecidedHypothesisEntries — index-carrying varianta undecidedHypotheses pre
// renderer (jediný zdroj filtračnej politiky — obe funkcie volajú ten istý
// predikát).
func undecidedHypothesisEntries(hyps []Hypothesis) []closureRepairEntry {
	hasProven := closurePayloadHasProven(hyps)
	var out []closureRepairEntry
	for i, h := range hyps {
		if closureHypothesisUndecided(h.Status, hasProven) {
			out = append(out, closureRepairEntry{Index: i, Hypothesis: h})
		}
	}
	return out
}

// closureRepairRivals — zjednotenie rivalov (C2/D2): payload entry
// (s pôvodným indexom) + run-state nálezy z *t.findings, ktoré v payloade
// chýbajú. Dedup podľa normalizovaného textu (trim + lowercase) — nálezy nemajú
// id ani status, takže text je jediný stabilný kľúč. findings môže byť nil
// alebo ukazovať na prázdny slice (nil-safe). Bez PROVEN v payloade = žiadne
// entry (D3: success-rec vetva v closureRepairCheck ostáva nedotknutá).
func closureRepairRivals(hyps []Hypothesis, findings *[]string) []closureRepairEntry {
	hasProven := closurePayloadHasProven(hyps)
	entries := make([]closureRepairEntry, 0, len(hyps))
	seen := make(map[string]bool, len(hyps))
	for i, h := range hyps {
		seen[closureNormalizedText(h.Text)] = true
		if closureHypothesisUndecided(h.Status, hasProven) {
			entries = append(entries, closureRepairEntry{Index: i, Hypothesis: h})
		}
	}
	if !hasProven {
		return entries
	}
	return append(entries, closureDeclaredOnlyEntries(findings, seen)...)
}

// closureDeclaredOnlyEntries — run-state nálezy mimo payloadu ako declaredOnly
// rivali (bez indexu/statusu/id); text sa dedupuje voči payloadu aj voči sebe.
func closureDeclaredOnlyEntries(findings *[]string, seen map[string]bool) []closureRepairEntry {
	if findings == nil {
		return nil
	}
	var out []closureRepairEntry
	for _, f := range *findings {
		key := closureNormalizedText(f)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, closureRepairEntry{
			Hypothesis:   Hypothesis{Text: f},
			DeclaredOnly: true,
		})
	}
	return out
}

// closureNormalizedText — dedup kľúč rivalov (payload text vs run-state nález).
func closureNormalizedText(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// renderClosureRepairInstruction — štruktúrovaná inštrukcia pre už vyfiltrovaný
// zoznam; položky sa číslujú pozíciou v tomto zozname (volateľ, ktorý má po
// ruke celý report, použije renderClosureRepairEntries s pôvodnými indexami).
func renderClosureRepairInstruction(undecided []Hypothesis) string {
	entries := make([]closureRepairEntry, 0, len(undecided))
	for i, h := range undecided {
		entries = append(entries, closureRepairEntry{Index: i, Hypothesis: h})
	}
	return renderClosureRepairEntries(entries)
}

// closureRepairDeclaredOnlyMarker — marker triedy declaredOnly
// model musí vidieť, že rival bol deklarovaný počas behu a v jeho finálnom
// reporte chýba — nie je to preklep ani hypotéza z payloadu.
const closureRepairDeclaredOnlyMarker = "declared during the run but absent from your final report"

// renderClosureRepairEntries — telo inštrukcie (styl elimination_repair.go):
// lead s počtom, payload rivali s pôvodnými indexami a RAW statusom, run-state
// rivali chýbajúci v reporte, dva legálne pohyby (eliminate s verifiable
// counter-evidence alebo merge do dokázanej hypotézy), presná status klauzula,
// resubmit final_report a honesty klauzula (po vyčerpaní kôl sa report prijme
// tak ako je — poctivý downgrade, nie gumička).
func renderClosureRepairEntries(entries []closureRepairEntry) string {
	payload, declared := splitClosureRepairEntries(entries)
	var b strings.Builder
	fmt.Fprintf(&b, "%s — one correction turn.\n", closureRepairInstructionLead)
	fmt.Fprintf(&b, "You are about to submit a final_report, but %d hypothesis(es) have no closing decision.\n", len(entries))
	b.WriteString("A rival left ACTIVE, or filed with an empty or unrecognized status, still counts as a live rival")
	b.WriteString(" when the verdict is computed, so the report would be downgraded to UNRESOLVED/UNPROVEN")
	b.WriteString(" instead of reflecting what you actually proved.\n\n")
	writeClosureRepairPayloadRivals(&b, payload)
	writeClosureDeclaredOnlyRivals(&b, declared)
	writeClosureRepairMoves(&b)
	b.WriteString("\nThis check runs a limited number of times per investigation. When the rounds are exhausted the report is accepted as-is, and undecided rivals keep the verdict honestly downgraded (UNRESOLVED/UNPROVEN).\n")
	return b.String()
}

// splitClosureRepairEntries — oddelí payload rivalov od run-state (declaredOnly)
// rivalov; poradie v rámci oboch skupín sa zachováva.
func splitClosureRepairEntries(entries []closureRepairEntry) (payload, declared []closureRepairEntry) {
	for _, e := range entries {
		if e.DeclaredOnly {
			declared = append(declared, e)
			continue
		}
		payload = append(payload, e)
	}
	return payload, declared
}

// writeClosureRepairPayloadRivals — sekcia payload rivalov (index + RAW status);
// prázdna sekcia sa vynechá (report mohol vynechať rivalov úplne).
func writeClosureRepairPayloadRivals(b *strings.Builder, payload []closureRepairEntry) {
	if len(payload) == 0 {
		return
	}
	b.WriteString("undecided hypotheses:\n")
	writeClosureRepairEntries(b, payload)
	b.WriteString("\n")
}

// writeClosureDeclaredOnlyRivals — sekcia run-state rivalov: text nálezu +
// marker "deklarované počas behu, chýba v reporte" (bez indexu/statusu/id).
func writeClosureDeclaredOnlyRivals(b *strings.Builder, declared []closureRepairEntry) {
	if len(declared) == 0 {
		return
	}
	b.WriteString("rivals you left out of your final report:\n")
	writeClosureRepairEntries(b, declared)
	b.WriteString("\n")
}

// writeClosureRepairMoves — dva legálne pohyby (#335 C3: promote na ACTIVE
// zrušený) + presná status klauzula + resubmit. Pomenovanie statusov nesie
// zoznam, ktorý rivala naozaj uzatvára, aby model nehádal.
func writeClosureRepairMoves(b *strings.Builder) {
	b.WriteString("legal moves (pick one per hypothesis):\n")
	b.WriteString(`  a) eliminate it — set status "eliminated", cite the verifiable counter-evidence ids in eliminated_by (evidence ids from tool results you actually saw, or this hypothesis' own evidence_ids) and write elimination_reason` + "\n")
	b.WriteString("  b) merge into the proven hypothesis — fold its claim into the PROVEN entry, name which one, and drop the merged entry\n")
	b.WriteString("An empty or unrecognized status is not a decision: the rival stays live and this check re-triggers. A recognized non-survivor status (unresolved, abandoned, rejected_claim) closes the rival.\n")
	b.WriteString("Then resubmit final_report with the updated hypotheses[] (same schema). The verdict is recomputed from your hypothesis statuses; nothing is rubber-stamped.\n")
}

// writeClosureRepairEntries — bounded zoznam položiek (strop + "... and N more");
// vyčlenené z renderClosureRepairEntries (gocognit).
func writeClosureRepairEntries(b *strings.Builder, entries []closureRepairEntry) {
	for i, e := range entries {
		if i >= closureRepairMaxListedHypotheses {
			fmt.Fprintf(b, "  ... and %d more\n", len(entries)-i)
			return
		}
		fmt.Fprintf(b, "  - %s\n", closureRepairEntryLine(e))
	}
}

// closureRepairEntryLine — jeden riadok zoznamu: pôvodný index, bounded text,
// RAW status (model musí vidieť, čo poslal — aj off-vocab hodnotu) a id, ak ho
// hypotéza má. DeclaredOnly (= nález z behu mimo payloadu) nemá index ani
// status — nesie len bounded text a marker chýbajúceho uzavretia.
func closureRepairEntryLine(e closureRepairEntry) string {
	if e.DeclaredOnly {
		return fmt.Sprintf("%q — %s", truncateChars(e.Hypothesis.Text, closureRepairTextChars), closureRepairDeclaredOnlyMarker)
	}
	h := e.Hypothesis
	line := fmt.Sprintf("hypotheses[%d] %q", e.Index, truncateChars(h.Text, closureRepairTextChars))
	fields := []string{"status: " + closureRepairStatusLabel(h.Status)}
	if id := strings.TrimSpace(h.ID); id != "" {
		fields = append(fields, "id: "+id)
	}
	return line + " (" + strings.Join(fields, ", ") + ")"
}

// closureRepairStatusLabel — RAW status do inštrukcie; prázdny status sa
// pomenuje explicitne (model nesmie hádať, či pole vyplnil).
func closureRepairStatusLabel(status string) string {
	if strings.TrimSpace(status) == "" {
		return "<none>"
	}
	return strconv.Quote(status)
}

// ClosureRepairState — per-run stav closing checklistu (S2 ho drží v AgentLoop,
// reset pri každom behu): rounds < max = repair povolený. Cap je anti-loop:
// ten istý final_report po max kolách už žiadne kolo nedostane.
type ClosureRepairState struct {
	rounds int
	max    int
}

// newClosureRepairState — stav s efektívnym capom (env alebo default).
func newClosureRepairState(max int) ClosureRepairState {
	return ClosureRepairState{max: max}
}

// canRepair — ďalšie didaktické kolo je povolené (rounds < max); max <= 0 =
// knob vypnutý.
func (s *ClosureRepairState) canRepair() bool {
	return s.rounds < s.max
}

// recordRound — spotrebuj jedno kolo (volá sa pri odoslaní repair turnu, nie
// pri úspechu — kolo je minuté aj keď model odpovie rovnako).
func (s *ClosureRepairState) recordRound() {
	s.rounds++
}

// closureRepairCheck — closing checklist hook volaný z dispatchAction pri
// final_report (S2). Vracia true, keď bol do transkriptu pridaný
// didaktický repair turn — volajúci (dispatchAction) vtedy beh NEukončí a nechá
// slučku pokračovať (rovnaký kontrakt ako P3 eliminationFullDataCheck). False =
// report sa akceptuje dnešnou cestou (žiadni nerozhodnutí rivali, cap vyčerpaný
// alebo knob vypnutý) — verdikt ostáva poctivo downgradovaný, žiadny upgrade.
//
// Poradie vetiev je záväzné: success sa počíta len v behu, ktorý repair turn
// naozaj dostal (rounds > 0), a undecided metrika sa zapíše na KAŽDOM
// final_report s nerozhodnutými rivalmi (repair fired AJ exhausted) — inak by
// histogram meral len prvý pokus namiesto stavu, ktorý verdikt naozaj drží.
func (l *AgentLoop) closureRepairCheck(ctx context.Context, t leadTurnVars) bool {
	if t.parsed == nil || t.parsed.FinalReport == nil {
		return false
	}
	entries := closureRepairRivals(t.parsed.FinalReport.Hypotheses, t.findings)
	if len(entries) == 0 {
		if l.closureState.rounds > 0 {
			recordClosureRepairSuccess(ctx, l.closureRec)
		}
		return false
	}
	recordHypothesesUndecidedAtFinal(ctx, l.closureRec, len(entries))
	if !l.closureState.canRepair() {
		return false
	}
	l.closureState.recordRound()
	recordClosureRepairRound(ctx, l.closureRec, len(entries))
	instruction := renderClosureRepairEntries(entries)
	*t.msgs = append(*t.msgs, message{role: roleUser, content: instruction})
	l.log.Info("closure_repair_hint", map[string]any{
		"investigation_id":  t.in.InvestigationID,
		"undecided_count":   len(entries),
		"instruction_chars": len(instruction),
	})
	return true
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
