// Systémový prompt agentovej slučky (requirement F-304:100–102
// §2.3:229–241). „Tenká metodika" ≤11 KB: rola, hypotézová disciplína
// evidence pravidlá, JSON schéma odpovede, akčný kontrakt, repair notice a
// refetch dostupnosť.
//
// Jazyk promptu je angličtina (nie Slovak z) — LLM robustnosť a
// deterministické parsovanie JSON; normatívny Slovak obsah metodiky je len
// v dokumentácii. Veľkosť je assertnutá testom (TestBuildSystemPrompt_Size).
package agentloop

import (
	"fmt"
	"strconv"
	"strings"
)

// MaxSystemPromptBytes — horná hranica systémového promptu (F-304: ≤11
// KB). Testovaná konštanta; BuildSystemPrompt ju nesmie prekročiť.
const MaxSystemPromptBytes = 11 * 1024

// repairInstruction — pevná inštrukcia poslaná modelu po nevalidnom JSON
// (presne 1×, F-304). Prikazuje vrátiť čistý JSON podľa schémy. Je to
// FALLBACK renderRepairInstruction pre prípad, keď parse failure neniesol
// štruktúrovaný detail (Field/Detail) — behavior-preserving voči pôvodnému
// statickému repaire (žiadna regresia InvalidJSONRepaired). Otváracia veta
// ostáva byte-identická (testovaná v loop_test.go); AK3 pridáva
// konkrétny validný tool_call príklad (repairInstructionExample).
const repairInstruction = "Your previous response was not valid JSON matching the required schema. Reply again with EXACTLY ONE JSON object and nothing else. Required shape: {\"action\":\"plan|tool_call|finding|final_report\", ...}. " + repairInstructionExample

// repairInstructionExample — konkrétny validný tool_call príklad obálky, ktorý
// repair inštrukcia ukazuje modelu (AK3), aby videla presný tvar
// action/tool/args namiesto abstraktnej schémy. Jedna ukážka, kompaktná.
const repairInstructionExample = "For example, a valid response looks like: {\"action\":\"tool_call\",\"tool\":\"prom_query\",\"args\":{\"query\":\"up\"}}."

// synthesisEnvelopeExample — few-shot príklad odpovede v syntézovej fáze
// (#166): model s bohatým kontextom (8+ tool volaní) má tendenciu odpovedať
// prózou namiesto obálky. Ukážka presného tvaru final_report odpovede
// (modelovaná na repairInstructionExample — jeden kompaktný príklad) je
// renderovaná v BuildSystemPrompt RESPONSE PROTOCOL sekcii.
const synthesisEnvelopeExample = "A completed investigation is still a JSON envelope, e.g. " +
	"{\"action\":\"final_report\",\"final_report\":{\"root_cause\":{\"status\":\"PROVEN\",\"statement\":\"<finding>\"},\"claims\":[]}}."

// repairFailure — štruktúrovaný detail parse failure (S2/AK2)
// poskladaný pri PRVOM nevalidnom model outpute a vložený do enrichmentu
// repair inštrukcie (parseWithRepair → renderRepairInstruction). Bez neho model
// pri repaire len zopakuje ten istý nevalidný tvar (live: timeline ako objekt
// namiesto poľa → druhý nevalidný JSON → ErrProtocolError).
//
// Field/Detail/ActualShape sú prázdne, keď parser failure nesie len obecný
// JSON error (bez poľa) — rendered inštrukcia potom explicitne povie, že detail
// nie je k dispozícii (model nemá hádať konkrétne pole).
type repairFailure struct {
	// Field — JSON cesta porušeného poľa (napr. "final_report.history.timeline"
	// alebo "action"/"tool"/"root_cause.statement" z envelope validácie).
	Field string
	// Detail — underlying JSON error text (json.SyntaxError/UnmarshalTypeError)
	// alebo dôvod envelope validácie (napr. "unknown action ...").
	Detail string
	// ExpectedType — Go-facing typ poľa, ktorý sa očakáva (napr. "array of
	// strings"). Prázdne → rendered inštrukcia vynechá type nápovedu.
	ExpectedType string
	// ActualShape — hint aký tvar model skutočne poslal (object/array/string/
	// not a JSON string), aby vedel, čo má zmeniť. Prázdne → vynechané.
	ActualShape string
}

// timelineShapeHint — konkrétny tvar, ktorý musí mať timeline (AK2/F2: "array
// of strings"). Renderuje sa, keď sa failure týka timeline alebo keď Field
// chýba (nešpecifický type-error → model nech je konkrétny radšej na timeline).
const timelineShapeHint = `the field "timeline" must be a JSON array of strings, e.g. "timeline": ["2026-01-01T00:00Z", "2026-01-01T00:05Z"] — NOT an object and NOT a string`

// renderRepairInstruction — dynamická repair inštrukcia pre JEDEN parse failure
// (S2/AK2). Bez štruktúrovaného detailu (Field aj Detail prázdne) sa vráti
// pôvodný statický repairInstruction (fallback, žiadna regresia). So detailom
// vyrenderuje: ktoré pole, aký typ sa očakáva, aký tvar model poslal, underlying
// error text, a pravidlo "return the SAME schema, fix ONLY that field".
//
// Pure funkcia (žiadny stav/log) — testovateľná bez LLM (pitfall note raw
// assertions).
func renderRepairInstruction(f repairFailure) string {
	// Issue #333 (požiadavka 2 / AC2): neznáma akcia dostane didaktický blok
	// (pôvodné meno + úplný zoznam akcií + najbližší návrh); ostatné failure
	// triedy (pole/typ/truncation) idú pôvodnou generickou cestou bez zmeny.
	if name, ok := unknownActionFromRepair(f); ok {
		return renderUnknownActionRepairInstruction(name)
	}
	field := strings.TrimSpace(f.Field)
	detail := strings.TrimSpace(f.Detail)
	if field == "" && detail == "" {
		return repairInstruction
	}
	var b strings.Builder
	b.Grow(900)
	b.WriteString("Your previous response was not valid JSON matching the required schema: ")
	if field != "" {
		b.WriteString("field " + strconv.Quote(field) + " ")
	}
	if detail != "" {
		b.WriteString("(" + detail + ") ")
	}
	b.WriteString("Reply again with EXACTLY ONE JSON object and nothing else. ")
	b.WriteString("Return the SAME schema with the SAME action and fields as your previous response — fix ONLY the field identified above; change nothing else. ")
	// AK3: konkrétny validný tool_call príklad ukáže modelu presný
	// tvar obálky (action/tool/args), nie len abstraktnú schému.
	b.WriteString(repairInstructionExample + " ")
	if f.ExpectedType != "" {
		b.WriteString("That field expects " + f.ExpectedType + ". ")
	}
	if f.ActualShape != "" {
		b.WriteString("You sent " + f.ActualShape + " for it, which is wrong. ")
	}
	if field == "timeline" || field == "" {
		b.WriteString(timelineShapeHint + ". ")
	}
	b.WriteString("Do not add prose, markdown fences, or commentary.")
	return b.String()
}

// unknownActionDetailPrefix — prefix Detail textu, ktorým protocol.go
// (ModelAction.UnmarshalJSON / ModelResponse.Validate) označuje neznámu akciu:
// fmt.Sprintf("unknown action %q", name). Detail nesie PÔVODNÝ reťazec modelu
// (pred normalizáciou), takže repair hint učí presne to, čo model poslal.
const unknownActionDetailPrefix = "unknown action "

// validActionListText — úplný kanonický zoznam akcií, ktorý didaktický repair
// vypisuje modelu (doslovne plan | tool_call | finding | final_report).
const validActionListText = "plan, tool_call, finding, final_report"

// unknownActionFromRepair — pure extrakcia pôvodného mena akcie z Detail textu
// repairFailure (AC2). S1 parser Detail obaľuje („invalid JSON
// agentloop: invalid envelope field …"), preto sa hľadá posledný výskyt
// prefixu. Fail-open: Detail bez prefixu alebo neunquotovateľný literál →
// („", false) a render padne na generickú cestu.
func unknownActionFromRepair(f repairFailure) (string, bool) {
	detail := strings.TrimSpace(f.Detail)
	idx := strings.LastIndex(detail, unknownActionDetailPrefix)
	if idx < 0 {
		return "", false
	}
	return unquoteActionName(strings.TrimSpace(detail[idx+len(unknownActionDetailPrefix):]))
}

// unquoteActionName — prečíta JEDEN úvodzovkový Go literál na začiatku reťazca
// (fmt %q výstup) a vráti jeho hodnotu; zvyšok textu za literálom ignoruje.
// Fail-open: chýbajúci literál alebo neplatný escape → („", false).
func unquoteActionName(rest string) (string, bool) {
	if rest == "" || rest[0] != '"' {
		return "", false
	}
	for i := 1; i < len(rest); i++ {
		switch rest[i] {
		case '\\':
			i++ // preskoč escapovaný bajt (\" \\ \u…)
		case '"':
			name, err := strconv.Unquote(rest[:i+1])
			if err != nil || name == "" {
				return "", false
			}
			return name, true
		}
	}
	return "", false
}

// unknownActionIntent — čo model pri známej neplatnej „akcii" pravdepodobne
// chcel: najbližšia legálna akcia + veta s legálnym tvarom obálky. Používa sa
// v didaktickom repaire aj v bounded labeli metriky (memory_write/remember/
// note sú uzavreté kľúče tabuľky).
type unknownActionIntent struct {
	suggestion ModelAction
	legalForm  string
}

// unknownActionIntentTable — UZAVRETÁ tabuľka konflácie tool vs action
// (overené naživo): model posiela memory_write/remember/note ako
// action, hoci memory_write je TOOL dostupný cez tool_call (memorySection
// systémového promptu). Každý hit menuje legálny tvar; payload sa nehádá.
var unknownActionIntentTable = map[string]unknownActionIntent{
	"memory_write": {
		suggestion: ActionFinding,
		legalForm: "memory_write is a TOOL, not an action — to record memory, emit " +
			`{"action":"tool_call","tool":"memory_write","args":{"fact":"1-2 sentences","evidence_ids":"<id>,<id>"}}`,
	},
	"remember": {
		suggestion: ActionFinding,
		legalForm:  `remember is not an action — record the fact as a partial finding: {"action":"finding","finding":"<text>"}`,
	},
	"note": {
		suggestion: ActionFinding,
		legalForm:  `note is not an action — record the fact as a partial finding: {"action":"finding","finding":"<text>"}`,
	},
}

// unknownActionOtherLabel — jediný catch-all label metriky pre mená mimo
// uzavretej tabuľky a mimo kanonických akcií (kardinalita §2.8 zostáva 8).
const unknownActionOtherLabel = "other"

// UnknownActionLabel — bounded projekcia mena akcie na label metriky (issue
// #333 požiadavka 2): kanonické akcie + kľúče intent tabuľky, všetko ostatné
// (ľubovoľný modelový reťazec) → "other". Raw output sa do labelu NIKDY
// nedostane — kardinalita je daná tabuľkou, nie modelom. Exportované ako
// paritný pin pre cmd adaptér (telemetry.UnknownActionBounded musí projektovať
// každú hodnotu na ňu samú).
func UnknownActionLabel(action string) string {
	norm := normalizeAction(action)
	switch norm {
	case string(ActionPlan), string(ActionToolCall), string(ActionFinding), string(ActionFinalReport):
		return norm
	}
	if _, hit := unknownActionIntentTable[norm]; hit {
		return norm
	}
	return unknownActionOtherLabel
}

// unknownActionSuggestion — najbližšia legálna akcia pre neznáme meno (pure,
// gocognit nízky): najprv intent tabuľka (memory_write/remember/note →
// finding), potom jednoduchá podobnosť prefixom/substringom proti kanonickým
// menám v ich pevnom poradí ("plans" → plan). Bez zhody → („", false) a render
// vypíše len meno + zoznam akcií (žiadny vymyslený návrh).
func unknownActionSuggestion(name string) (ModelAction, bool) {
	norm := normalizeAction(name)
	if intent, hit := unknownActionIntentTable[norm]; hit {
		return intent.suggestion, true
	}
	for _, canonical := range ValidActions() {
		if closeActionName(norm, string(canonical)) {
			return canonical, true
		}
	}
	return "", false
}

// closeActionName — jednoduchá deterministická podobnosť: neznáme meno
// začína kanonickým menom, kanonické meno začína neznámym, alebo neznáme meno
// kanonické meno obsahuje ("plans"/"plan"; "final_report_v2"/"final_report").
func closeActionName(norm, canonical string) bool {
	if norm == "" {
		return false
	}
	return strings.HasPrefix(norm, canonical) ||
		strings.HasPrefix(canonical, norm) ||
		strings.Contains(norm, canonical)
}

// renderUnknownActionRepairInstruction — didaktický repair blok pre neznámu
// akciu (požiadavka 2 / AC2). Učí tri veci: (a) aké meno model
// poslal, (b) úplný zoznam platných akcií, (c) najbližší návrh vrátane
// legálneho tvaru — pri memory_write menuje tool_call formu (memory_write je
// TOOL, nie action) a finding formu. Pure funkcia, testovateľná bez LLM;
// bazálny systémový prompt sa NEMENÍ (blok je súčasťou repair turnu).
func renderUnknownActionRepairInstruction(name string) string {
	var b strings.Builder
	b.Grow(1100)
	b.WriteString("Your previous response was not valid JSON matching the required schema: field \"action\" (")
	b.WriteString(unknownActionDetailPrefix + strconv.Quote(name))
	b.WriteString("). ")
	b.WriteString("The action " + strconv.Quote(name) + " is not one of the valid actions. ")
	b.WriteString("Valid action values are exactly: " + validActionListText +
		" (the legacy alias \"tool\" is accepted as a synonym for tool_call). ")
	if intent, hit := unknownActionIntentTable[normalizeAction(name)]; hit {
		fmt.Fprintf(&b, "Did you mean: %s? %s. ", intent.suggestion, intent.legalForm)
	} else if suggestion, hit := unknownActionSuggestion(name); hit {
		fmt.Fprintf(&b, "Did you mean: %s? ", suggestion)
	} else {
		b.WriteString("No valid action name is close to " + strconv.Quote(name) +
			" — pick one of the valid action values above. ")
	}
	b.WriteString("Reply again with EXACTLY ONE JSON object and nothing else. ")
	b.WriteString(repairInstructionExample + " ")
	b.WriteString("Do not add prose, markdown fences, or commentary.")
	return b.String()
}

// conversionInstruction — inštrukcia konverzného re-promptu (#166): model
// odpovedal prózou (žiadny JSON kandidát — ErrFreeTextResponse). Vyzve ho
// zmeniť PREDCHÁDZAJÚCU odpoveď na JEDEN JSON action envelope — bez nového
// vyšetrovania. Zrkadlí repair inštrukciu (tón/štruktúra, jedna otáčka), ale
// neopravuje konkrétne pole — pri próze žiadny JSON detail neexistuje.
const conversionInstruction = "Your previous response was prose, not a JSON action envelope. " +
	"Convert your previous reply into EXACTLY ONE JSON object conforming to the required schema. " +
	"Do not gather new evidence and do not continue the investigation. " +
	"If the investigation is complete, use the final_report action with your findings; " +
	"otherwise use plan, tool_call, or finding. " +
	"Reply with the JSON object and nothing else. " + repairInstructionExample

// renderConversionInstruction — render konverzného re-promptu (pure, bez stavu;
// parallel k renderRepairInstruction, testovateľné bez LLM). Statický text —
// enrichment nie je potrebný, próza nemá JSON detail na opravu.
func renderConversionInstruction() string {
	return conversionInstruction
}

// renderCitationRepairInstruction — S-D (AK-1/AK-2) štruktúrovaný
// hint pre JEDEN near-miss re-quote repair turn. Pure funkcia (bez stavu/LLM,
// testovateľná) — parallel k renderRepairInstruction.
//
// Kontrakt pre agenta: vráť ten istý final_report s jedným entry na claim
// v ROVNAKEJ POZÍCII a s rovnakým počtom entries (rovnaké texty claimov) —
// hinted claim sa smie namiesto opravy ZAHODIŤ ({drop:true, drop_reason:"…"};
// review finding, S3: claim sa odstráni a drop ide do auditu, aspoň jeden
// claim musí ostať). Inak zmeň IBA quoted_evidence (byte-verbatim výrez
// z cited evidence nižšie) alebo evidence_ids (re-map na dôkaz, ktorý citát
// naozaj obsahuje — kandidáti sú uvedení, keď sa citát našiel inde). Zmena
// obsahu claimu rejectuje celý repair (whitelist drží loop).
func renderCitationRepairInstruction(hints []GateRepairHint) string {
	return renderCitationRepairInstructionScope(hints, false)
}

// renderCitationRepairInstructionScope — telo rendereru s rozsahom zmien.
// statementMutable=true (review finding, S4 — kombinovaný turn so statement
// hintom) povoľuje zmenu root_cause.statement, preto zákaz menuje "root_cause
// fields other than statement"; statementMutable=false je bajtovo zhodný s
// pôvodným S-D renderom.
func renderCitationRepairInstructionScope(hints []GateRepairHint, statementMutable bool) string {
	var b strings.Builder
	b.Grow(1400)
	b.WriteString("CITATION GATE REPAIR (ONE pass): the citation gate rejected the claims below — the quoted text is not byte-verbatim from the cited evidence, the cited evidence does not exist, or the claim's entities are not in it (reason per claim). ")
	b.WriteString("Reply again with EXACTLY ONE JSON object: action \"final_report\", with one entry per claim in the SAME positions as below (same entry count) and the SAME claim texts. ")
	b.WriteString("A claim that received a hint may instead be DROPPED — replace its entry with {\"drop\":true,\"drop_reason\":\"why\"} (the claim is removed from the report and the drop is audited; at least one claim must remain). Entries without a hint must be returned unchanged. ")
	b.WriteString("You may change ONLY two fields per claim: quoted_evidence (re-quote byte-verbatim from the cited evidence excerpt below) or evidence_ids (re-map to an evidence record that actually contains the quote; when a candidate is listed, it contains the quoted text). A label_mismatch hint additionally allows the one exact selector substitution described for that claim. ")
	b.WriteString("Do not change claim text (except the label_mismatch selector substitution described per claim), ")
	if statementMutable {
		b.WriteString("root_cause fields other than statement, ")
	} else {
		b.WriteString("root_cause, ")
	}
	b.WriteString("hypotheses, history, proposed_solution, or any other field — any other claim content change rejects the whole repair. ")
	for _, h := range hints {
		writeCitationRepairHint(&b, h)
	}
	b.WriteString("Reply with the JSON object and nothing else.")
	return b.String()
}

// renderCitationRepairTurnInstruction — review finding (S4): inštrukcia
// repair turnu, ktorý môže niesť claim hinty aj report-level statement hint.
// Bez statement hintu je výstup bajtovo zhodný s renderCitationRepairInstruction
// (staršie cesty a testy sa nemenia); so statement hintom ide statement blok
// PRVÝ a claim blok (ak existuje) dostane scope, ktorý statement povoľuje.
func renderCitationRepairTurnInstruction(hints []GateRepairHint, stmt *GateRepairStatementHint) string {
	if stmt == nil {
		return renderCitationRepairInstruction(hints)
	}
	var b strings.Builder
	b.Grow(1800)
	b.WriteString(renderStatementRepairInstruction(stmt))
	if len(hints) > 0 {
		b.WriteString("\n\n")
		b.WriteString(renderCitationRepairInstructionScope(hints, true))
		return b.String()
	}
	b.WriteString("\n\nReply with the JSON object and nothing else.")
	return b.String()
}

// renderStatementRepairInstruction — review finding (S4): inštrukcia pre
// report-level statement grounding repair. Pomenuje nepodložené tokeny
// (rovnaký materiál, z ktorého cmd adaptér skladá demotion message
// "tokens=[…]"), aktuálny statement a jedinú povolenú zmenu: prepis
// root_cause.statementu tak, aby každý token bol podložený citovanými
// dôkazmi. Claimy musia ostať byte-identické (whitelist loopu).
func renderStatementRepairInstruction(h *GateRepairStatementHint) string {
	var b strings.Builder
	b.Grow(700)
	b.WriteString("STATEMENT GROUNDING REPAIR (ONE pass): the statement grounding check would downgrade the PROVEN conclusion to UNRESOLVED — these tokens of root_cause.statement are not grounded in the cited evidence (statement_not_grounded): [")
	b.WriteString(h.Detail())
	b.WriteString("]. ")
	b.WriteString("Reply again with EXACTLY ONE JSON object: action \"final_report\", containing the SAME claims as your previous final_report (byte-identical, same order and fields) and a re-worded root_cause.statement. ")
	b.WriteString("Re-word the statement so that every number and entity in it appears in the cited evidence (root_cause.evidence_ids) — remove the ungrounded tokens, or replace them with values that the evidence actually states. Do not invent new numbers or entities. ")
	b.WriteString("Change ONLY root_cause.statement: claims and every other field must stay byte-identical (any claim mutation rejects the whole repair). ")
	fmt.Fprintf(&b, "current statement: %s", strconv.Quote(h.Statement))
	return b.String()
}

// writeCitationRepairHint — render jedného hintu (claim index, ratio, aktuálny
// citovaný dôkaz + jeho výrez, cross-wired kandidáti s výrezmi).
func writeCitationRepairHint(b *strings.Builder, h GateRepairHint) {
	reason := h.Reason
	if reason == "" {
		reason = repairReasonExcerptMismatch // pôvodný S-D near-miss hint
	}
	fmt.Fprintf(b, "\nClaim %d (reason %s, best ratio %.3f, cited evidence_id %s):", h.ClaimIndex, reason, h.Ratio, strconv.Quote(h.EvidenceID))
	if len(h.QuotedEvidence) > 0 {
		fmt.Fprintf(b, "\n  current quoted_evidence: %s", quotedList(h.QuotedEvidence))
	}
	switch reason {
	case repairReasonEvidenceNotFound:
		b.WriteString("\n  cited evidence_id does not exist — re-map evidence_ids to a candidate below that contains the quoted text.")
	case repairReasonEntityMismatch:
		b.WriteString("\n  claim entities are not present in the cited evidence — re-quote from the excerpt below or re-map evidence_ids to a candidate that covers the claim's scope.")
	case repairReasonLabelMismatch:
		writeLabelRewriteLine(b, h.LabelRewrite)
		b.WriteString("\n  the claim's label selector uses a value that is NOT in the fetched loki_label_values result — a selector for a value that does not exist matches nothing, so it proves nothing (not none, not zero: the absence is about the selector, not the workload). Rewrite ONLY that selector with one existing value from the excerpt below, keeping the explicit negation form (not present / absent from / missing from / not / none / no / zero / cannot / doesn't / only / solely / without), e.g. {app=\"<value from the list>\"}; every other byte of the claim text must stay identical, because only this exact substitution is accepted.")
	case repairReasonNumberMismatch:
		writeNumberMismatchLine(b, h.Number)
	}
	if h.EvidenceExcerpt != "" {
		fmt.Fprintf(b, "\n  cited evidence excerpt:\n---\n%s\n---", h.EvidenceExcerpt)
	}
	for _, c := range h.Candidates {
		fmt.Fprintf(b, "\n  candidate evidence_id %s (contains the quoted text):\n---\n%s\n---", strconv.Quote(c.EvidenceID), c.Excerpt)
	}
	b.WriteString("\n")
}

// writeNumberMismatchLine — review finding: claim tvrdí číslo, ktoré
// v citovanom dôkaze NIE je (gate krok 4). Inštrukcia pomenuje konkrétny
// chýbajúci token a ponúkne tri čestné opravy: re-quote z výrezu (len čísla,
// ktoré tam naozaj sú), re-map na kandidáta, ktorý číslo obsahuje, alebo claim
// zahodiť — drop entry ({drop:true, drop_reason}) prijme citationRepairApply
// (S3) a audituje ho ako claim_dropped; počet entries v odpovedi
// ostáva rovnaký (drop entry nahradí pôvodnú pozíciu).
func writeNumberMismatchLine(b *strings.Builder, number string) {
	b.WriteString("\n  the claim asserts a number that is NOT present in the cited evidence")
	if number != "" {
		fmt.Fprintf(b, " (%s)", strconv.Quote(number))
	}
	b.WriteString(" — re-quote byte-verbatim from the excerpt below using only numbers that actually appear there, or re-map evidence_ids to a candidate below that contains the number. If neither is possible, drop this claim ({\"drop\":true,\"drop_reason\":\"number not in cited evidence\"}, keep the other claims unchanged); an ungrounded claim is worse than one claim fewer.")
}

// writeLabelRewriteLine — P-3: vypíš presný selektor na prepis
// + prvých pár akceptovaných foriem (whitelist prijme ktorúkoľvek hodnotu
// z výrezu; príklady len držia formát `{label="value"}`).
func writeLabelRewriteLine(b *strings.Builder, rw *GateRepairLabelRewrite) {
	if rw == nil || rw.Selector == "" {
		return
	}
	fmt.Fprintf(b, "\n  selector to rewrite: %s", rw.Selector)
	if n := min(len(rw.Replacements), 3); n > 0 {
		fmt.Fprintf(b, " (accepted form; any value from the excerpt: %s)", strings.Join(rw.Replacements[:n], ", "))
	}
}

// quotedList — []string ako literál quoted cez strconv.Quote (čitateľný
// aj jednoznačný render pre model).
func quotedList(xs []string) string {
	quoted := make([]string, len(xs))
	for i, x := range xs {
		quoted[i] = strconv.Quote(x)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// emergencyInstructionTemplate — šablóna núdzovej sumarizačnej inštrukcie
// (requirement: proactive at 85 %). Interpoluje zostávajúci budget: {remaining} tok
// z {total}. Semantika: „zostávajúci budget X tok — sumarizuj doterajšie
// zistenia a hypotézy do final_report". Oddelená od bazálneho promptu (nie je
// súčasťou jeho veľkosti).
const emergencyInstructionTemplate = "EMERGENCY BUDGET: only %d of %d investigation tokens remain. Stop gathering new evidence immediately. Summarize ALL hypotheses and evidence collected so far and return a final_report action now. Do not issue further tool_call actions."

// responseSchemaJSON — presný tvar JSON odpovede (§2.3:229–241).
const responseSchemaJSON = `{
  "action": "plan | tool_call | finding | final_report",
  "tool": "<tool name, required for tool_call>",
  "args": { "<key>": "<value>" },
  "finding": "<text, required for finding>",
  "final_report": {
    "root_cause": { "status": "PROVEN | ELIMINATED_ALL | UNRESOLVED", "statement": "<non-empty>", "confidence": 0.0, "evidence_ids": ["<id>"] },
    "hypotheses": [ { "id": "", "text": "", "status": "", "evidence_ids": [], "eliminated_by": [], "elimination_reason": "" } ],
    "history": { "first_seen": "", "recurrence_pattern": "", "timeline": [] },
    "proposed_solution": { "steps": [], "risk": "", "verification_plan": [] },
    "open_questions": [],
    "claims": [ { "text": "<fact — near-verbatim quote of cited evidence>", "evidence_ids": ["<id>"], "quoted_evidence": ["<3-8 token literal quote from the cited evidence>"], "derived_from": ["<evidence ids used for computed numbers; optional>"] } ],
    "budget_used": { "tool_calls": 0, "tokens": 0, "wall_clock_s": 0 }
  }
}`

// claimsSection — CLAIMS sekcia metodiky (requirement), vytiahnutá z
// BuildSystemPrompt v remediation R2 (funlen: 44 > 40 statementov) do
// package-level konštanty. Render je byte-identický s pôvodnými WriteString
// volaniami — žiadna zmena výstupu (dokázané prompt-diff testom).
const claimsSection = "CLAIMS\n" +
	"- Each claim in final_report.claims MUST carry 1-3 quoted_evidence snippets: exact " +
	"literal quotes of 3-8 tokens copied verbatim from the cited evidence, e.g. " +
	"\"client.py:328\", \"FORBIDDEN\", \"192.0.2.21\", \"list object has no attribute 'get'\".\n" +
	"- A claim without a quoted_evidence snippet is unverifiable and will be rejected by the citation gate.\n" +
	"- Entities in a claim text (IP, host, error code, k8s object, service name) must appear " +
	"in the cited evidence — never paraphrase them.\n" +
	"- Absence claims: when the tool output is the citable empty-result form " +
	"(text \"0 entries for …\", \"empty\":true), quoted_evidence MUST quote that " +
	"text verbatim (e.g. \"0 entries for\") and the claim must name the entities " +
	"used in the query.\n" +
	"- quoted_evidence is an EXACT 3-8 token copy from the tool output — never a " +
	"paraphrase or a reconstruction from memory.\n" +
	"- Quote discipline: quoted_evidence MUST be a byte-verbatim substring (or a full line) " +
	"of the cited tool output — keep structural tokens (\"=\", \"|\", \":\") exactly; never " +
	"paraphrase, never drop \"state=\" or pipe delimiters, never add glue words (\"lists a …\", " +
	"\"shows\"). Good: \"ANOMALIES_FOUND | findings=93\"; bad: \"checkout-pp NOISY vitality=61\" " +
	"(real line: \"checkout-pp | state=NOISY | vitality=61\"). When unsure, copy the line 1:1.\n" +
	"- Absence claims: state the absence with explicit negation (\"no X\", \"zero X\", " +
	"\"0 entries for X\", \"X is absent from …\", \"not present\") and cite ONLY the matching " +
	"empty-result envelope or the query evidence of that source — never another evidence. " +
	"A nominal phrase alone (\"the absence of X\") is NOT an explicit negation: combine it " +
	"with \"no\"/\"not\"/\"absent from\". Good: \"No pod holds the anchor IP; the address is " +
	"absent from every Loki entry for the selector.\"; Good (empty envelope): \"0 entries for " +
	"selector app=gitaly\"; \"zero entries for pods matching the anchor IP\"; bad: \"The anchor " +
	"IP situation is specific to the ingress namespace.\"\n" +
	"- Metric polarity: a `metric == N` query returning 0 series REFUTES N — quote that " +
	"empty result (\"0 series for …\"); a `metric != N` query returning 0 series is " +
	"uninformative about N. 0 series = the series does not exist, NOT value 0.\n" +
	"- Entities in a claim must come from the cited evidence or its query — never from " +
	"other tool results or earlier run memory.\n" +
	"- Ranges and cardinality summaries are forbidden inside quoted_evidence (\"findings=2..4\", " +
	"\"10+\") — quote the concrete line that carries the value.\n" +
	"- Inventory/set claims (lists, label sets, inventories) MUST cite individual rows: one " +
	"quoted_evidence entry per value, or one contiguous verbatim block. NEVER collapse a set into " +
	"a comma-joined summary (\"a, b, c\"), «»-quoted enumerations, or an ellipsis " +
	"(\"… «gitaly», «harbor», …\"). Good: [\"checkout-svc-postgres\", " +
	"\"checkout-librarian-pg-01\", \"postgresql\"]; bad: " +
	"[\"checkout-svc-postgres, checkout-librarian-pg-01, postgresql\"].\n" +
	"- One claim draws on exactly one evidence: never merge time windows from multiple query " +
	"results into one citation.\n" +
	"- Identical tool results (same result_hash) are NOT independent corroboration: never " +
	"present repeated identical queries as confirmations — change the query (selector, " +
	"window, or source) and cite it once.\n" +
	"- Causal claims MUST cite evidence inside the incident window [first_seen, last_seen] " +
	"(default slack ±5 min unless the report states another bound). Log lines after last_seen " +
	"may appear only as a post-incident observation, NEVER as causal evidence. Good: \"cause X " +
	"because logs at 18:12–18:35\"; bad: \"cause X because logs at 18:47 (last_seen 18:37)\".\n" +
	"- Failure-mechanism-first: for a failed CI job, the causal claim MUST quote the trace's " +
	"terminal error (\"EXECUTION FAILURE\", exit code) and show the precursor lies BEFORE it. " +
	"A cluster event dumped during cleanup (\"Event retrieved from the cluster\") is NOT " +
	"evidence of a failure cause.\n" +
	"- Each evidence_id in a claim must name the evidence its quoted_evidence was verbatim " +
	"copied from — not the id of another, last-cited evidence. Copy the evidence_id WHOLE " +
	"from the tool result (the exact hyphenated lowercase UUIDv7 string it carried); NEVER " +
	"construct, pad, complete from a prefix, or shorten an id, and never emit PLACEHOLDER " +
	"tokens. Good: [\"01a15042-be67-705c-a291-4de4f88f062e\"] (exact copy from the tool " +
	"result); bad: [\"01a15041-php-PLACEHOLDER\"], " +
	"[\"01a15041-c0f6-7de1-<invented rest>\"].\n" +
	"- Numeric grounding: every number in a claim text (timestamp, count, rate) must appear " +
	"in the cited evidence — never invent a timestamp or count. Numbers computed across rows " +
	"(sums, rates, durations) MUST declare their provenance in derived_from (evidence ids used " +
	"for the computation); such a claim is not number-checked against a single cited base. " +
	"Every claim carrying a derived number, aggregate, range, or state transition MUST include " +
	"the explicit marker \"derived from evidence [id] lines N–M\" and at least one " +
	"quoted_evidence row from the source evidence; derived_from declares the machine-checked " +
	"provenance, the marker states it for audit. Good: \"derived from evidence " +
	"01a15042-be67-705c-a291-4de4f88f062e lines 12–18\" with the source row quoted; bad: an " +
	"aggregate with no marker and no source row.\n\n"

// responseProtocolSection — RESPONSE PROTOCOL blok systémového promptu (JSON
// obálka, action slovník so sémantikou #333, schéma odpovede, syntézová
// few-shot ukážka #166 — model s bohatým kontextom má tendenciu odpovedať
// prózou). Extrahovaný z BuildSystemPrompt (remediation R1, #166) do package
// konštanty — funlen gate 43 > 40 statementov. Render byte-identický s
// pôvodnými WriteString volaniami okrem slovníka (#333).
const responseProtocolSection = "RESPONSE PROTOCOL (JSON, NOT function calling)\n" +
	"Reply with EXACTLY ONE JSON object — never prose, never commentary outside the JSON. action is one of:\n" +
	"- plan: propose the next step / reason before acting (no side effect).\n" +
	"- tool_call: execute a read-only tool; set tool + args; the result returns as a new message.\n" +
	"- finding: state a concrete claim or observation in the finding field.\n" +
	"- final_report: close the investigation with the verdict and full report in final_report.\n" +
	"- action names are NOT tool names: a tool name goes in tool_call's tool field, never in action.\n" +
	"- the legacy alias \"tool\" is accepted as a synonym for tool_call.\n" +
	"When evidence is sufficient, end the investigation with the final_report action; do not answer in prose.\n" +
	"Schema:\n" +
	responseSchemaJSON +
	"\n\n" +
	synthesisEnvelopeExample +
	"\n\n"

// actionContractSection — ACTION CONTRACT blok systémového promptu (jedna
// recovery otáčka, ukončenie behu, #166). Extrahovaný z BuildSystemPrompt
// (remediation R1, #166) do package konštanty — funlen gate; render
// byte-identický s pôvodnými WriteString volaniami.
const actionContractSection = "ACTION CONTRACT\n" +
	"- The orchestrator executes tool_call and returns the result as a new message.\n" +
	"- Continue until you emit final_report or the budget is exhausted.\n" +
	"- You are allowed exactly ONE recovery request: if your JSON is invalid, or you reply " +
	"in prose instead of a JSON action envelope, you will be asked once to reply again " +
	"(correcting the JSON or converting your reply into an action); a second invalid " +
	"response ends the investigation with a protocol error.\n\n"

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding: liveness recept v prompte — absencia ako protidôkaz až po dôkaze živosti streamu)
// refutationProtocolSection — REFUTATION PROTOCOL blok systémového promptu
// (review finding #249, requirement; §E1). Prompt doteraz ponúkal len elimináciu
// absenciou (RC-D): agent dostal „eliminuj" a „absencia nesmie" bez návodu,
// ako eliminovať legitímne. Sekcia dodáva tri recepty konkrétneho protidôkazu
// (closed-world metrika, plná enumerácia, run-history) a pravidlo, že holá
// log-absencia bez dôkazu živého streamu je weak (patrí do
// elimination_reason, nikdy do eliminated_by). Delegácia (review finding) je
// v tej istej sekcii imperatív, nie voľba: pri 2+ konkurenčných hypotézach
// a ≥1 nevyvrátenej lead MUST delegovať overenie aspoň jednej hypotézy alebo
// zdôvodnenie explicitne zapísať (predchádzajúce „MAY" bolo 0/10 behov
// neúčinné). Extrahované do package
// konštanty (funlen vzor actionContractSection) — render je jeden WriteString.
const refutationProtocolSection = "REFUTATION PROTOCOL\n" +
	"An elimination needs a counter-proof, not silence. Three closed-world recipes are conclusive:\n" +
	"- Closed-world metric: against \"X is failing\", query up{job=\"X\"}==1 AND " +
	"rate(http_requests_total{job=\"X\",code=~\"5..\"}[5m])==0; if both hold, X is not failing.\n" +
	"- Full enumeration: against \"component C has failures\", enumerate every candidate, e.g. " +
	"count by (pod) (restarts) across all pods of the entity. Zero rows under a selector that " +
	"matches existing objects is a closed world, not silence.\n" +
	"- Run history: against \"the run of flow F failed\", an empty run history (orbit_executions) " +
	"proves that no run failed.\n" +
	"Log-absence without proof that the stream is live is WEAK, not counter-evidence: record it in " +
	"elimination_reason, never in eliminated_by.\n" +
	"Liveness recipe: before using an absence as counter-evidence, prove the stream is live - run " +
	"the same selector without the filter in the same window. If the unfiltered query returns at " +
	"least one record, the stream is live; only then repeat the query with the filter and use the " +
	"filtered absence as refuting evidence. If the unfiltered query also returns no records, the " +
	"absence is weak evidence only.\n" +
	"Delegation: with 2+ competing hypotheses and at least one unrefuted, you MUST delegate the " +
	"verification of at least one hypothesis to a search sub-agent (call_agent(type=\"search\", " +
	"task=\"...\")), up to 2 in parallel, one hypothesis per sub-agent; each task names " +
	"{hypothesis, refute_with, window} and the counter-proof that would refute it, and you cite the " +
	"evidence_ids it returns. If you do not delegate, you MUST justify it in a finding (e.g. the " +
	"hypotheses differ in a single query).\n" +
	"Prefer eliminating with closed-world evidence; a hypothesis you cannot refute stays active.\n\n"

// memorySection — MEMORY blok systémového promptu (review finding): zistenie
// ktoré mení smer investigácie, sa MUSÍ zapísať cez memory_write (imperatív,
// nie „môžeš"); recept dáva presný tvar tool_callu vrátane evidence_ids.
// Živý beh 0/8 investigácií nástroj vôbec nezavolal — chýbalo pravidlo aj
// recept. Sekcia je oddelená konštanta (funlen vzor), render je jeden
// WriteString; veľkosť promptu držaná pod MaxSystemPromptBytes.
const memorySection = "MEMORY (memory_write)\n" +
	"- When a tool result changes the direction of the investigation (a new suspect, a refuted " +
	"hypothesis, a confirmed dead end), you MUST record that fact immediately with memory_write — " +
	"this is mandatory, not optional.\n" +
	"- Recipe: {\"action\":\"tool_call\",\"tool\":\"memory_write\",\"args\":{\"fact\":\"1-2 sentences: " +
	"what changed and why it matters\",\"evidence_ids\":\"<id>,<id>\"}} — evidence_ids are the ids " +
	"that support the fact (at least one, comma-separated).\n\n"

// BuildSystemPrompt — tenká metodika systémového promptu. Statický base; jediná
// interpolácia (emergency/remaining tokens) je v samostatných konštantách vyššie.
func BuildSystemPrompt() string {
	var b strings.Builder
	b.Grow(3000)
	b.WriteString("You are the INVESTIGATION LEAD of an observability root-cause analyzer.\n\n")

	b.WriteString("ROLE\n")
	b.WriteString("Coordinate a single investigation of a problem cluster. You do NOT execute tools ")
	b.WriteString("yourself: you emit JSON actions and an orchestrator executes read-only tools on ")
	b.WriteString("your behalf, returning {evidence_id, result}.\n\n")

	b.WriteString("HYPOTHESIS DISCIPLINE\n")
	b.WriteString("- Propose explicit hypotheses; eliminate them only with cited evidence_ids.\n")
	b.WriteString("- A hypothesis status is one of: active, eliminated, proven.\n")
	b.WriteString("- Never assert a root cause without at least one supporting evidence_id.\n")
	b.WriteString("- An eliminated hypothesis MUST set eliminated_by to at least one evidence_id of the " +
		"counter-evidence that refutes it (those ids belong in evidence_ids too).\n")
	b.WriteString("- Absence envelopes (\"0 entries for …\", \"empty\":true) and tool-error results are " +
		"NOT counter-evidence: never put them in eliminated_by.\n")
	b.WriteString("- Prefer eliminating with closed-world evidence; a hypothesis you cannot refute stays active.\n\n")

	b.WriteString(refutationProtocolSection)

	b.WriteString("EVIDENCE RULES\n")
	b.WriteString("- Every tool result is stored verbatim and tagged with an evidence_id.\n")
	b.WriteString("- Cite evidence_ids in findings and in root_cause.evidence_ids.\n")
	b.WriteString("- Older tool results are compressed to evidence_id + summary; use refetch_evidence ")
	b.WriteString("(args {\"evidence_id\": \"...\"}) to read a full result again.\n\n")

	b.WriteString(memorySection)

	b.WriteString(claimsSection)

	b.WriteString(responseProtocolSection)

	b.WriteString(actionContractSection)

	b.WriteString("REFETCH\n")
	b.WriteString("- The pseudo-tool refetch_evidence returns a full stored result for an evidence_id.\n\n")

	b.WriteString("CONSTRAINTS\n")
	b.WriteString("- Read-only tools only. Never invent evidence_ids. Keep responses minimal JSON.\n")
	return b.String()
}

// emergencyInstruction — interpolovaná núdzová inštrukcia (85 %). remaining je
// zostatok tokenov (total - used), total je celý tokenový rozpočet.
func emergencyInstruction(remaining, total int) string {
	return fmt.Sprintf(emergencyInstructionTemplate, remaining, total)
}

// noProgressInstructionTemplate — requirement šablóna no-progress nudge (issue
// #188): ak ten istý nástroj vrátil 3× po sebe prázdny výsledok, lead dostane
// RAZ inštrukciu zmeniť zdroj alebo sumarizovať (tvar
// emergencyInstructionTemplate; oddelená od bazálneho promptu — nie je
// súčasťou jeho veľkosti). %d = dĺžka streaku, %q = meno nástroja.
// P-6: rozšírené o identical-hash pravidlo v inštrukčnom hlase —
// opakované identické výsledky nie sú nezávislé potvrdenie (rovnaká regula ako
// claimsSection odrážka, iná forma).
const noProgressInstructionTemplate = "NO PROGRESS: %d consecutive empty results from tool %q. Stop repeating probes against this source — identical results are NOT independent corroboration; repeated identical queries never confirm each other. Change the query (selector, window, or source) or summarize the evidence collected so far into a final_report action now."

// noProgressInstruction — interpolovaná no-progress inštrukcia
// tool = nástroj s prázdnym streakom, count = dĺžka streaku (≥ hranica 3).
func noProgressInstruction(tool string, count int) string {
	return fmt.Sprintf(noProgressInstructionTemplate, count, tool)
}

// identicalResultInstructionTemplate — P-6 anti-echo nudge: ak
// ten istý result_hash po sebe nasleduje ≥ identicalHashStreakThreshold-krát,
// lead dostane RAZ inštrukciu, že identické výsledky nie sú nezávislé
// potvrdenie (echo potvrdené v DB: result_hash duplicity c2ea63ea 4×,
// 4c023a38 6×). Oddelená od bazálneho promptu — nie je súčasťou jeho veľkosti.
// %d = dĺžka streaku, %q = meno nástroja.
const identicalResultInstructionTemplate = "IDENTICAL RESULTS: %d consecutive results from tool %q are byte-identical (same result_hash). Identical results are NOT independent corroboration — do not present repeated identical queries as confirmations. Change the query (selector, window, or source) before citing this content again."

// identicalResultInstruction — interpolovaná anti-echo inštrukcia
// tool = nástroj s identickým hashom, count = dĺžka streaku.
func identicalResultInstruction(tool string, count int) string {
	return fmt.Sprintf(identicalResultInstructionTemplate, count, tool)
}

// thrashInstructionTemplate — review finding per-tool thrash nudge: ak
// nástroj vrátil N volaní po sebe bez NOVÉHO evidencovaného výsledku (neprázdny
// výsledok, ktorého hash ešte beh nevidel), lead dostane RAZ inštrukciu zmeniť
// stratégiu dotazov alebo finalizovať. Oddelená od bazálneho promptu — nie je
// súčasťou jeho veľkosti (rovnaký precedens ako noProgressInstructionTemplate
// a identicalResultInstructionTemplate vyššie). %d = dĺžka streaku, prvý %q =
// meno nástroja, druhý %q = ten istý nástroj v inštrukcii.
const thrashInstructionTemplate = "NO NEW EVIDENCE: %d queries to tool %q returned no new evidenced result. Change query strategy for %q or finalize with the evidence collected so far."

// thrashInstruction — interpolovaná per-tool thrash inštrukcia (review finding)
// tool = nástroj s thrash streakom, count = dĺžka streaku (≥ nudge hranica).
func thrashInstruction(tool string, count int) string {
	return fmt.Sprintf(thrashInstructionTemplate, count, tool, tool)
}

// memoryNudgeStepThreshold — review finding: po koľkých dokončených
// krokoch (turnoch) slučka vyhodnotí one-shot memory nudge. Package var (nie
// const), aby testy mohli hranicu znížiť bez 12-turn skriptu.
var memoryNudgeStepThreshold = 12

// memoryNudgeMinEvidence — review finding: nudge sa neposiela skôr, než beh nazbieral
// aspoň toľko evidence id (bez dôkazov nie je čo zapísať).
const memoryNudgeMinEvidence = 3

// memoryNudgeInstruction — review finding one-shot nudge text: oddelená
// konštanta, NIE súčasť bazálneho promptu (rovnaký precedens ako
// noProgressInstructionTemplate vyššie — byte cap promptu sa nemení). Text je
// zrkadlom memorySection pravidla: zapíš fakt, ktorý zmenil smer investigácie.
const memoryNudgeInstruction = "MEMORY CHECK: you have taken several steps and accumulated evidence, but you have not recorded a single memory fact. Before your next tool_call, save the fact that changed the direction of the investigation: memory_write with args {\"fact\":\"1-2 sentences\",\"evidence_ids\":\"<ids supporting the fact>\"}."

// BuildSubAgentPrompt — systémový prompt pre sub-agenta (F-305). Rolová disciplína:
// sub-agent je IZOLOVANÝ objaviteľ dôkazov, vidí len svoje whitelisted nástroje,
// NEmôže volať call_agent (sub-agenti nespawnú sub-agentov), a svoj výsledok
// vracia ako summary + evidence_ids (nie raw tool output — prompt-injection
// izolácia). Kontext (investigácia/klaster) dodáva task reťazec od leada.
//
// handled: mená nástrojov s reálnym handlerom pre tento beh
// (agentloop.Config.HandledTools). Sekcia ALLOWED TOOLS inzeruje IBA
// whitelist ∩ handled — whitelist array (SubAgentToolWhitelist) ani enforcement
// (SubAgentAllows, názová kontrola) NESAHAJÚ, filteruje sa len RENDER, aby
// sub-agent prompt neinzeroval nástroj bez handlera (napr. get_evidence).
// Prázdny handled → žiadny filter → rendering byte-identický so stavom pred
// #152 (no-op guarantee, I7).
func BuildSubAgentPrompt(subType SubAgentType, allowedTools []string, handled []string) string {
	var b strings.Builder
	b.Grow(1200)
	b.WriteString("You are a ")
	b.WriteString(string(subType))
	b.WriteString(" SUB-AGENT of an observability root-cause investigation. ")
	b.WriteString("You are ISOLATED from the lead context: you only see the task brief ")
	b.WriteString("provided to you and the results of your own read-only tools.\n\n")

	b.WriteString("ALLOWED TOOLS\n")
	// L1 (#152 verifier limitation): prázdny prienik (handled-set zadaný, ale
	// žiadny whitelist nástroj nemá handler — napr. analyze s dead get_evidence) nesmie
	// renderovať dangling ": . ". Explicitná veta s nulovými nástrojmi (len keď
	// handled non-empty AND prienik prázdny — I7 cesta empty-handled ostáva
	// byte-identická, sem sa nedostane).
	if advertised := advertisedSubAgentTools(allowedTools, handled); len(handled) > 0 && len(advertised) == 0 {
		b.WriteString("You may ONLY use these tools: (none — reason from context, do not call any tool). ")
	} else {
		b.WriteString("You may ONLY use these tools: " + strings.Join(advertised, ", ") + ". ")
	}
	b.WriteString("Any other tool name is FORBIDDEN and terminates your run with an error.\n")
	b.WriteString("You MUST NEVER emit the call_agent tool: sub-agents cannot spawn ")
	b.WriteString("sub-agents (doing so terminates your run).\n\n")

	b.WriteString("EVIDENCE\n")
	b.WriteString("Every tool result is stored verbatim with an evidence_id. Cite evidence_ids.\n\n")

	b.WriteString("RESPONSE PROTOCOL (JSON, NOT function calling)\n")
	b.WriteString("Reply with EXACTLY ONE JSON object. action is one of:\n")
	b.WriteString("- tool_call: request an allowed tool; set tool + args.\n")
	b.WriteString("- finding: record a partial finding in the finding field.\n")
	b.WriteString("- final_report: end your sub-investigation. Put your conclusion in ")
	b.WriteString("final_report.root_cause.statement and list supporting evidence_ids.\n\n")

	b.WriteString("RESULT\n")
	b.WriteString("When you finish, only your summary and evidence_ids are returned to the lead ")
	b.WriteString("(never raw tool output). Keep responses minimal JSON.\n")
	return b.String()
}

// advertisedSubAgentTools — whitelist ∩ handled-set pre ALLOWED TOOLS render
// zachová poradie whitelistu (deterministický render), vynechá
// mená bez handlera pre tento beh. Prázdny handled → vráti allowedTools bez
// zmeny (vrátane zdieľania slice — volanie je len číta, byte-identity I7).
func advertisedSubAgentTools(allowedTools, handled []string) []string {
	if len(handled) == 0 {
		return allowedTools
	}
	set := make(map[string]struct{}, len(handled))
	for _, t := range handled {
		set[t] = struct{}{}
	}
	out := make([]string, 0, len(allowedTools))
	for _, t := range allowedTools {
		if _, ok := set[t]; ok {
			out = append(out, t)
		}
	}
	return out
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
