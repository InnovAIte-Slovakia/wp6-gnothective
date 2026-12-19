// S-D — near-miss re-quote repair pass (AK-1/AK-2).
//
// Po gate FAIL na excerpt_mismatch s ratiom v near-miss bande dostane lead
// agent JEDEN štruktúrovaný repair turn: cited evidence raw výrez + inštrukcia
// „re-quote byte-verbatim from this evidence, or re-map evidence_id". Agent smie
// meniť IBA quoted_evidence / evidence_ids (whitelist je štrukturálna: z odpovede
// sa čítajú len tieto dve polia), potom sa gate re-runuje cez ten istý port.
//
// Capy (anti-loop, AK-1): max 1 repair pass/report (citationRepairUsed) a max
// 1 repair/claim (claimRepairCounts + maxCitationRepairsPerClaim). Druhý
// gate-FAIL po repaire už žiadny repair nedostane — report sa uloží s FAIL.
//
// D5 layering: agentloop NEsmiе importovať citation — eligibility (ratio band,
// anti-halucinačná podlaha) počíta cmd adaptér cez citation.RepairEligible a
// hint payload (výrezy dôkazov, cross-wired kandidáti) prichádza cez voliteľné
// rozšírenie ReportGate portu (ReportRepairGate). Tento súbor je čisto
// mechanika repair turnu + whitelist + audit.
package agentloop

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// maxCitationRepairsPerClaim — AK-1 default cap: 1 repair/claim (anti-loop).
// Po vyčerpaní sa ďalšie zmeny toho claimu z repair odpovede NEaplikujú.
// Issue #328 (wave note, owner-approved 2026-11-26): cap je od #328
// konfigurovateľný env GNOT_CLAIM_REPAIR_MAX; UNSET = táto konštanta = pôvodné
// správanie (byte-compat). Bezpečnosť sa NEMENÍ: repair stále vyžaduje
// whitelist apply + povinný re-gate (žiadna gumička).
const maxCitationRepairsPerClaim = 1

// EnvClaimRepairMax — deployment knob per-claim repair cap.
// Symetria s EnvMaxLLMTokens/EnvLLMTimeout (package-local knob, fail-safe
// parser: garbage/0/negatívna hodnota → default + WARN, nikdy nepadá štart).
const EnvClaimRepairMax = "GNOT_CLAIM_REPAIR_MAX"

// claimRepairMaxEnvLookup — inject seam (unit testy); produkcia = os.LookupEnv.
var claimRepairMaxEnvLookup = os.LookupEnv

// claimRepairMaxFromEnv — efektívny cap z env. (0,false) = UNSET (default
// platí); (0,true) = SET ale nevalidný (garbage/prázdny/0/negatívny) →
// volajúci nechá default a zaloguje WARN; (v>0,true) = platný override.
func claimRepairMaxFromEnv() (int, bool) {
	raw, ok := claimRepairMaxEnvLookup(EnvClaimRepairMax)
	if !ok {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return 0, true
	}
	return v, true
}

// Gate repair reason menovky (S-6/requirement) — agentloop neimportuje
// citation (D5), preto renderer pracuje s reťazcovými menovkami gate reasonov;
// hodnoty sú zhodné s citation.Reason* (piny v citation_repair_test.go).
const (
	repairReasonExcerptMismatch  = "excerpt_mismatch"
	repairReasonEntityMismatch   = "entity_mismatch"
	repairReasonEvidenceNotFound = "evidence_not_found"
	// repairReasonLabelMismatch — P-3: claim používa v PRESNOM
	// selektore `{label="value"}` hodnotu, ktorá nie je vo výsledku
	// loki_label_values(label) (deterministická enumerácia hodnôt). Hodnota
	// menovky je zhodná s menovkou, ktorú stavia cmd adaptér (D5: agentloop
	// neimportuje citation; pin v citation_repair_test.go).
	repairReasonLabelMismatch = "label_mismatch"
	// repairReasonNumberMismatch — review finding: claim tvrdí číselný
	// token (count/rate/timestamp), ktorý v citovanom dôkaze nie je (gate krok
	// 4). Hodnota je zhodná s citation.ReasonNumberMismatch (D5: agentloop
	// neimportuje citation; pin v citation_repair_test.go).
	repairReasonNumberMismatch = "number_mismatch"
	// repairReasonStatementNotGrounded — review finding (S4): report-level
	// D13 reason (RootCause.EliminationReason), pre ktorý vzniká statement
	// repair hint. Hodnota je zhodná s citation.ReasonStatementNotGrounded
	// (D5: agentloop neimportuje citation; pin v teste).
	repairReasonStatementNotGrounded = "statement_not_grounded"
)

// GateRepairCandidate — cross-wired kandidát (AK-2): evidence
// record (iný než claimom citovaný), ktorého raw obsahuje aktuálny quoted text.
// Hint ho agentovi SUGGESTUJE — rozhodnutie o re-mape zostáva na agentovi
// (reverse lookup je len konštrukcia hintu; excluded alternatíva bol agentless
// auto-repair bez auditu).
type GateRepairCandidate struct {
	EvidenceID string
	Excerpt    string
}

// GateRepairLabelRewrite — P-3 deterministický zdroj pravdy pre
// prepis selektora: Selector = presný `{label="value"}` z claimu (hodnota nie
// je vo výsledku loki_label_values), Replacements = presné selektory
// `{label="existujúca-hodnota"}` postavené z TOHO ISTÉHO výsledku
// (single-source). Whitelist prijme iba tieto substitúcie — voľný prepis
// claim textu ostáva reject (AK-1 garancia „bez zmeny obsahu").
type GateRepairLabelRewrite struct {
	Selector     string
	Replacements []string
}

// GateRepairHint — S-D štruktúrovaný hint pre JEDEN near-miss claim (D5:
// postavený cmd adaptérom, agentloop ho len nesie cez port a vyrenderuje).
// Eligibility (S-D excerpt_mismatch ratio band; S-6 entity_mismatch absence
// podmienka; S-6 existence re-map reverse lookup) je už vyhodnotená pri
// stavbe — prítomnosť hintu = claim smie dostať repair.
type GateRepairHint struct {
	ClaimIndex int
	Ratio      float64
	EvidenceID string // aktuálne citovaný (best-match) dôkaz claimu; pri existence FAIL chýbajúce id
	// Reason — S-6 (requirement): gate reason, pre ktorý hint vznikol
	// (excerpt_mismatch / entity_mismatch / evidence_not_found, od review finding aj
	// number_mismatch). Prázdne = pôvodný near-miss excerpt hint (spätná
	// kompatibilita renderu).
	Reason string
	// Number — review finding: prvý číselný token claimu, ktorý v citovanom
	// dôkaze chýba (vyplnené len pri reason number_mismatch). Renderer ho
	// pomenuje, aby model opravil práve to číslo (re-quote/re-map/drop).
	Number          string
	EvidenceExcerpt string   // raw výrez toho dôkazu (re-quote základ); pri existence FAIL prázdny
	QuotedEvidence  []string // aktuálne quoted_evidence claimu
	Candidates      []GateRepairCandidate
	// LabelRewrite — P-3: prítomné len pri reason
	// label_mismatch; jediný povolený kanál zmeny claim textu (presná
	// substitúcia selektora hodnotou z loki_label_values).
	LabelRewrite *GateRepairLabelRewrite
}

// ReportRepairGate — voliteľné rozšírenie ReportGate portu (S-D)
// gate nad draftom + štruktúrované repair hinty pre near-miss claims. Staré
// implementácie ReportGate zostávajú platné (loop ich o hinty nežiada).
type ReportRepairGate interface {
	GateWithRepair(ctx context.Context, investigationID string, report FinalReport) (gated FinalReport, passed bool, hints []GateRepairHint)
}

// GateRepairStatementHint — review finding (S4): hint pre report-level
// statement grounding repair. D13 demotion nie je claim verdikt, preto hint
// nenies ClaimIndex — nesie text statementu draftu a nepodložené tokeny
// (Grounding.Ungrounded; ten istý materiál, z ktorého cmd adaptér skladá
// demotion message "tokens=[…]"). Eligibility (PROVEN + enforce + grounding
// reálne bežal + skutočný flip) je vyhodnotená pri stavbe: prítomnosť hintu =
// report smie dostať JEDEN statement repair turn.
type GateRepairStatementHint struct {
	// Statement — aktuálny root_cause.statement draftu; prepis sa porovnáva
	// s ním (nezmenený statement = reject, turn nemá čo aplikovať).
	Statement string
	// Tokens — nepodložené tokeny (čísla a entity v poradí výskytu), presne
	// Grounding.Ungrounded. Renderer ich pomenuje; nič sa nedopočítava.
	Tokens []string
}

// Detail — tokeny vo formáte demotion message (tokens=[x, y]); rovnaký join
// ako citation.Grounding.Detail (D5: agentloop nesmie importovať citation).
func (h GateRepairStatementHint) Detail() string {
	return strings.Join(h.Tokens, ", ")
}

// ReportStatementRepairGate — voliteľné rozšírenie ReportRepairGate portu
// (review finding, S4): gate nad draftom + claim hinty + report-level
// statement hint. Implementácie ReportRepairGate zostávajú platné (loop ich
// o statement hint nežiada — behavior-preserving).
type ReportStatementRepairGate interface {
	GateWithStatementRepair(ctx context.Context, investigationID string, report FinalReport) (gated FinalReport, passed bool, hints []GateRepairHint, statementHint *GateRepairStatementHint)
}

// citationRepairVars — vstupné dáta S-D repair passu. go:S107 (Sonar,
// delivery): runCitationRepairPass drží ≤7 parametra — bundle
// rovnakým patternom ako recoveryTurnVars (runRecoveryTurn).
type citationRepairVars struct {
	in    investigate.ExecutionInput
	guard *investigate.BudgetGuard
	msgs  *[]message
	draft FinalReport // pôvodný draft (repair základ, nikdy gated mutácia)
	gated FinalReport // gate výstup (fallback report pri zlyhaní repairu)
	hints []GateRepairHint
	// statementHint — review finding (S4): report-level statement grounding
	// hint. Nil = turn nemá statement časť (claim-only).
	statementHint *GateRepairStatementHint
}

// runCitationRepairPass — S-D repair pass medzi gate FAIL a verifierom.
// Vracia (report, passed): bez repairu pôvodný gated report + gatePassed;
// s repair turnom re-gated report (ten istý port). Zlyhanie repair turnu alebo
// reject whitelistu NIE je chyba behu — report sa uloží s pôvodnými verdiktmi.
//
// review finding (S4): statement repair je report-level, takže môže bežať
// AJ pri gate-PASS (D13 demotion je mutácia reportu, nie claim FAIL). Turn sa
// preto rozhoduje per budget: claim vetva vyžaduje !gatePassed + voľný claim
// budget, statement vetva len voľný statement budget. Budgety sú ODDELENÉ
// (claim pass nespotrebúva statement budget a naopak) a každý sa míňa aj pri
// rejecte/parse failure (anti-loop).
func (l *AgentLoop) runCitationRepairPass(ctx context.Context, v citationRepairVars, gatePassed bool) (FinalReport, bool) {
	claimEligible := !gatePassed && !l.citationRepairUsed && len(v.hints) > 0
	stmtEligible := v.statementHint != nil && !l.statementRepairUsed
	if !claimEligible && !stmtEligible {
		// review finding (S5): cap vyčerpaný = turn sa NEskúsil, hoci bolo
		// čo repairovať — skipped outcome (metrika, nie sémantika: návrat
		// hodnôt je nezmenený).
		l.recordCitationRepairSkip(ctx, v.hints, v.statementHint, gatePassed)
		return v.gated, gatePassed
	}
	if claimEligible {
		l.citationRepairUsed = true
	} else {
		v.hints = nil
	}
	if stmtEligible {
		l.statementRepairUsed = true
	} else {
		v.statementHint = nil
	}
	repaired, changes, ok, failLine := l.attemptCitationRepair(ctx, v.in, v.guard, v.msgs, v.draft, v.hints, v.statementHint)
	if !ok {
		return withCitationRepairAudit(v.gated, failLine), gatePassed
	}
	// Re-gate cez BÁZOVÚ metódu portu (Gate, nie GateWithRepair): repair pass je
	// už spotrebovaný, takže hinty z re-gate by nikto nekonzumoval — zisťujú
	// sa zbytočne (ListByInvestigation + view computácia). Rovnaký port, rovnaké
	// pravidlo (gateDraft); nil gate je štrukturálne vylúčený (hints != nil
	// znamená GateWithRepair implementáciu pod l.gate), guard zostáva defenzívny.
	if l.gate == nil {
		return withCitationRepairAudit(repaired, "citation repair: applied; re-gate unavailable (nil gate)"), gatePassed
	}
	regated, passed := l.gate.Gate(ctx, v.in.InvestigationID, repaired)
	outcome := "FAIL"
	if passed {
		outcome = "PASS"
	}
	// Statement repair re-gate: D13 demotion je report-level (passed ostáva
	// true) — audit to musí pomenovať, inak by "re-gate PASS" zamlčal, že
	// statement ostal nepodložený a demotion sa zachoval.
	if v.statementHint != nil && regated.RootCause.EliminationReason == repairReasonStatementNotGrounded {
		outcome += " (statement still not grounded; demotion kept)"
	}
	l.log.Info("citation_repair_regated", map[string]any{
		"investigation_id": v.in.InvestigationID, "passed": passed,
	})
	return withCitationRepairAudit(regated, fmt.Sprintf("citation repair: %s; re-gate %s", strings.Join(changes, "; "), outcome)), passed
}

// attemptCitationRepair — repair turn + whitelist apply (S-D). Vracia
// (repaired, changes, ok, failLine): ok=false znamená best-effort zlyhanie
// (marshal / turn / parse / reject) s auditnou hláškou failLine, ktorú volateľ
// pripojí k pôvodnému gated reportu; zmeny claimRepairCounts prebehli len pri
// úspešnom apply.
func (l *AgentLoop) attemptCitationRepair(ctx context.Context, in investigate.ExecutionInput, guard *investigate.BudgetGuard, msgs *[]message, draft FinalReport, hints []GateRepairHint, stmt *GateRepairStatementHint) (FinalReport, []string, bool, string) {
	content, err := json.Marshal(draft)
	if err != nil {
		l.log.Warn("citation_repair_failed", map[string]any{
			"investigation_id": in.InvestigationID, "err": err.Error(),
		})
		// review finding (S5): turn zlyhal (serializácia draftu) — failed
		// outcome; reason = bounded failure class turnu.
		l.recordCitationRepairOutcome(ctx, citationRepairOutcomeFailed, citationRepairTurnReason(hints, stmt))
		return draft, nil, false, "citation repair failed: draft serialization — re-gate not run"
	}
	// Audit hint content (AK-2 „s auditom"): štruktúrovaný súhrn toho, čo agent
	// dostal (claim, ratio, cited evidence, cross-wired kandidáti) + prefix
	// renderovanej inštrukcie; plný text hintu je deterministicky rekonštruovateľný
	// z draftu (report.json) + E-05 raw dôkazov.
	instruction := renderCitationRepairTurnInstruction(hints, stmt)
	l.log.Info("citation_repair_hint", map[string]any{
		"investigation_id":  in.InvestigationID,
		"hints":             citationRepairHintSummaries(hints),
		"statement":         statementRepairHintSummary(stmt),
		"instruction_chars": len(instruction),
		"instruction":       truncateChars(instruction, 400),
	})
	parsed, raw, perr := l.runCitationRepairTurn(ctx, in, guard, msgs, string(content), instruction)
	if perr != nil {
		l.log.Warn("citation_repair_failed", map[string]any{
			"investigation_id": in.InvestigationID, "err": perr.Error(),
			"agent_response": truncateChars(raw, 400),
		})
		// review finding (S5): LLM/parse zlyhanie = trieda
		// citation_repair_failed — failed outcome.
		l.recordCitationRepairOutcome(ctx, citationRepairOutcomeFailed, citationRepairTurnReason(hints, stmt))
		return draft, nil, false, "citation repair failed: agent turn error — re-gate not run"
	}
	repaired, changes, ok, reason := citationRepairApplyTurn(draft, parsed, hints, stmt, l.claimRepairCounts, l.maxClaimRepairs)
	if !ok {
		l.log.Warn("citation_repair_rejected", map[string]any{
			"investigation_id": in.InvestigationID, "reason": reason,
			"agent_response": truncateChars(raw, 400),
		})
		// review finding (S5): apply-guard odmietol odpoveď — rejected
		// outcome (reason NESIE failure class turnu, nie reject detail).
		l.recordCitationRepairOutcome(ctx, citationRepairOutcomeRejected, citationRepairTurnReason(hints, stmt))
		return draft, nil, false, "citation repair rejected: " + reason + " — re-gate not run"
	}
	// review finding (S5): dropy sa počítajú PRED inkrementom capov (apply
	// ich už aplikoval s tým istým stavom counts) a turn outcome až po úspechu
	// — presne raz per turn/decision.
	l.recordCitationClaimDrops(ctx, parsed, hints)
	for _, h := range hints {
		l.claimRepairCounts[h.ClaimIndex]++
	}
	l.log.Info("citation_repair_applied", map[string]any{
		"investigation_id": in.InvestigationID, "changes": changes,
		"agent_response": truncateChars(raw, 400),
	})
	l.recordCitationRepairOutcome(ctx, citationRepairOutcomeApplied, citationRepairTurnReason(hints, stmt))
	return repaired, changes, true, ""
}

// citationRepairHintSummaries — štruktúrovaný audit hintov pre log: jeden
// záznam per hint (claim_index, ratio, cited evidence_id, kandidáti re-mapu).
// Excerpt texty sa nelogujú (veľkosť) — sú rekonštruovateľné z E-05 dôkazov.
func citationRepairHintSummaries(hints []GateRepairHint) []map[string]any {
	out := make([]map[string]any, 0, len(hints))
	for _, h := range hints {
		candidates := make([]string, 0, len(h.Candidates))
		for _, c := range h.Candidates {
			candidates = append(candidates, c.EvidenceID)
		}
		out = append(out, map[string]any{
			"claim_index": h.ClaimIndex, "ratio": h.Ratio,
			"evidence_id": h.EvidenceID, "candidates": candidates,
		})
	}
	return out
}

// statementRepairHintSummary — review finding (S4): audit hintu statement
// repairu (tokeny + dĺžka statementu; plný text je rekonštruovateľný z draftu/
// report.json). Nil = claim-only turn (log pole ostáva null).
func statementRepairHintSummary(h *GateRepairStatementHint) any {
	if h == nil {
		return nil
	}
	return map[string]any{
		"tokens": h.Tokens, "statement_chars": len([]rune(h.Statement)),
	}
}

// runCitationRepairTurn — JEDEN repair LLM request cez zdieľanú recovery
// machinery (append draft ako assistant + hint ako user, chatWithSlot, token
// accounting, parse). bestEffort=true: neúspech repairu beh neukončí (S-D).
// repairClass=true (S-6a): tokeny repair odpovede sa účtujú cez
// AccountTokensRepair — smú čerpať vyhradenú rezervu, takže repair nikdy
// nezlyhá na budget_tokens, kým investigation ešte beží.
func (l *AgentLoop) runCitationRepairTurn(ctx context.Context, in investigate.ExecutionInput, guard *investigate.BudgetGuard, msgs *[]message, content, instruction string) (*ModelResponse, string, error) {
	return l.runRecoveryTurn(recoveryTurnVars{
		ctx: ctx, in: in, guard: guard, msgs: msgs, content: content,
		chain: l.chainFor(modelconfig.RoleLead), instruction: instruction,
		failedKey: "citation_repair_failed", bestEffort: true, repairClass: true,
	})
}

// claimDropAuditTextChars — review finding (S3c): koľko znakov PÔVODNÉHO
// claim textu nesie audit dropu („pôvodný text skrátene"; zvyšok je
// rekonštruovateľný z draftu/report.json).
const claimDropAuditTextChars = 120

// citationRepairApply — whitelist aplikácia repair odpovede na PÔVODNÝ draft.
// Štrukturálna garancia: z odpovede sa čítajú IBA claims[i].quoted_evidence a
// claims[i].evidence_ids pre eligible claimy; všetko ostatné (claim text,
// root_cause, hypotheses, …) sa ignoruje. Ak sa zmenil claim text alebo počet
// claimov, celý repair sa REJECTuje (agent menil obsah — AK-1 „bez zmeny
// obsahu"). Pozičná integrita ostáva (1 entry per claim draftu); navyše smie
// entry HINTED claimu namiesto opravy claim ZAHODIŤ ({drop:true} + voliteľný
// drop_reason) — review finding (S3): nedoložiteľný claim je poctivý
// výsledok, ale nikdy ticho (audit claim_dropped) a nikdy prázdne claims[]
// (aspoň jeden claim musí ostať — inak reject). Vráti (repaired, changes, ok,
// rejectReason).
func citationRepairApply(draft FinalReport, parsed *ModelResponse, hints []GateRepairHint, counts map[int]int, max int) (FinalReport, []string, bool, string) {
	dropIdx, reject := citationRepairValidate(draft, parsed, hints)
	if reject != "" {
		return draft, nil, false, reject
	}
	repaired, changes := citationRepairApplyClaims(draft, parsed.FinalReport.Claims, hints, dropIdx, counts, max)
	if len(changes) == 0 {
		return draft, nil, false, "no quoted_evidence/evidence_ids change"
	}
	return repaired, changes, true, ""
}

// citationRepairValidate — whitelist validácia claim časti odpovede (obálka,
// počet claimov, drop scope, zmena claim textu). Extrahované z
// citationRepairApply (review finding S4: kombinovaný claim+statement apply zdieľa
// identickú validáciu). Vráti (dropIndexy, rejectReason); "" = OK.
func citationRepairValidate(draft FinalReport, parsed *ModelResponse, hints []GateRepairHint) ([]int, string) {
	if parsed == nil || parsed.Action != ActionFinalReport || parsed.FinalReport == nil {
		return nil, "repair response is not a final_report action"
	}
	response := parsed.FinalReport.Claims
	if len(response) != len(draft.Claims) {
		return nil, fmt.Sprintf("claim count changed (%d -> %d)", len(draft.Claims), len(response))
	}
	dropIdx, reject := claimDropIndexes(response, hints)
	if reject != "" {
		return nil, reject
	}
	if reject := citationRepairTextChangeReject(draft, response, hints); reject != "" {
		return nil, reject
	}
	return dropIdx, ""
}

// citationRepairApplyClaims — aplikuj claim časť repair odpovede na draft
// (hinted claimy: quote/evidence re-map, drop). Pozičná integrita a capy
// ostávajú v applyOneCitationRepair/applyClaimDrops; prázdny changes = žiadna
// aplikovaná zmena (volateľ rozhodne, či je to reject).
func citationRepairApplyClaims(draft FinalReport, response []Claim, hints []GateRepairHint, dropIdx []int, counts map[int]int, max int) (FinalReport, []string) {
	repaired := draft
	repaired.Claims = append([]Claim(nil), draft.Claims...)
	changes := make([]string, 0, len(hints))
	for _, h := range hints {
		if h.ClaimIndex >= 0 && h.ClaimIndex < len(response) && response[h.ClaimIndex].Drop {
			continue
		}
		if change := applyOneCitationRepair(&repaired, response, h, counts, max); change != "" {
			changes = append(changes, change)
		}
	}
	changes = append(changes, applyClaimDrops(&repaired, response, hints, dropIdx, counts, max)...)
	return repaired, changes
}

// citationRepairApplyTurn — review finding (S4): vstupný bod apply pre
// repair turn, ktorý môže niesť claim hinty aj statement hint (alebo len jeden
// z nich). Bez statement hintu je správanie zhodné s citationRepairApply.
func citationRepairApplyTurn(draft FinalReport, parsed *ModelResponse, hints []GateRepairHint, stmt *GateRepairStatementHint, counts map[int]int, max int) (FinalReport, []string, bool, string) {
	if stmt == nil {
		return citationRepairApply(draft, parsed, hints, counts, max)
	}
	return citationRepairApplyWithStatement(draft, parsed, hints, stmt, counts, max)
}

// citationRepairApplyWithStatement — whitelist apply kombinovaného turnu:
// claim časť podľa existujúcich pravidiel (meniť sa smú len hinted claimy),
// statement časť mení IBA root_cause.statement. Statement-only turn (žiadne
// claim hinty) je konzervatívnejší: claim entries musia byť BYTE-IDENTICKÉ —
// hocijaká mutácia claimu rejectuje celý repair (rovnaká konzervatívnosť ako
// claim whitelist). Aspoň jedna prijatá zmena je povinná.
func citationRepairApplyWithStatement(draft FinalReport, parsed *ModelResponse, hints []GateRepairHint, stmt *GateRepairStatementHint, counts map[int]int, max int) (FinalReport, []string, bool, string) {
	dropIdx, reject := citationRepairValidate(draft, parsed, hints)
	if reject != "" {
		return draft, nil, false, reject
	}
	if len(hints) == 0 {
		if reject := statementRepairClaimsUnchangedReject(draft.Claims, parsed.FinalReport.Claims); reject != "" {
			return draft, nil, false, reject
		}
	}
	repaired, changes := citationRepairApplyClaims(draft, parsed.FinalReport.Claims, hints, dropIdx, counts, max)
	repaired, change, reject := statementRepairApply(repaired, stmt, parsed)
	if reject != "" {
		return draft, nil, false, reject
	}
	changes = append(changes, change)
	return repaired, changes, true, ""
}

// statementRepairAuditTextChars — review finding (S4): koľko znakov STARÉHO
// aj NOVÉHO statementu nesie audit statement_repaired (zvyšok je
// rekonštruovateľný z draftu/report.json).
const statementRepairAuditTextChars = 120

// statementRepairApply — aplikuj prepis root_cause.statementu. Z odpovede sa
// číta IBA statement: status/confidence/evidence_ids sa NIKDY nekopírujú —
// model nesmie obísť grounding zmenou bázy ani sa sám demovať. Prázdny alebo
// nezmenený statement = reject (turn nemá čo aplikovať).
func statementRepairApply(repaired FinalReport, h *GateRepairStatementHint, parsed *ModelResponse) (FinalReport, string, string) {
	next := strings.TrimSpace(parsed.FinalReport.RootCause.Statement)
	if next == "" {
		return repaired, "", "statement repair returned an empty root_cause.statement"
	}
	if next == repaired.RootCause.Statement {
		return repaired, "", "statement repair did not change root_cause.statement"
	}
	change := describeStatementRepair(repaired.RootCause.Statement, next, h.Tokens)
	repaired.RootCause.Statement = next
	return repaired, change, ""
}

// describeStatementRepair — auditný záznam statement repairu („nikdy ticho"):
// starý aj nový text skrátene + nepodložené tokeny, ktoré repair riešil.
func describeStatementRepair(old, next string, tokens []string) string {
	return fmt.Sprintf("statement_repaired: old=%q new=%q tokens=[%s]",
		truncateChars(old, statementRepairAuditTextChars),
		truncateChars(next, statementRepairAuditTextChars),
		strings.Join(tokens, ", "))
}

// statementRepairClaimsUnchangedReject — statement-only turn: claimy musia byť
// byte-identické (text, evidence_ids, quoted_evidence, derived_from, drop
// príznaky). Inak reject celého responseu — statement repair nesmie meniť
// claim obsah (rovnaká konzervatívnosť ako claim whitelist).
func statementRepairClaimsUnchangedReject(draft, response []Claim) string {
	for i := range draft {
		if !claimUnchanged(draft[i], response[i]) {
			return fmt.Sprintf("claim[%d] changed; a statement repair may change ONLY root_cause.statement", i)
		}
	}
	return ""
}

// claimUnchanged — úplná zhoda claim entry (všetky protokolové polia claimu).
func claimUnchanged(a, b Claim) bool {
	return a.Text == b.Text &&
		a.Drop == b.Drop &&
		a.DropReason == b.DropReason &&
		a.LabelMismatchPass == b.LabelMismatchPass &&
		slices.Equal(a.EvidenceIDs, b.EvidenceIDs) &&
		slices.Equal(a.QuotedEvidence, b.QuotedEvidence) &&
		slices.Equal(a.DerivedFrom, b.DerivedFrom)
}

// citationRepairTextChangeReject — whitelist pravidlo pre NON-drop entries:
// claim text sa smie zmeniť IBA povolenou label_mismatch substitúciou
// (labelRewriteAllowed). Drop entry svoj text ignoruje (claim sa odstraňuje),
// preto sa textová kontrola naň nevzťahuje. Vráti rejectReason; "" = OK.
func citationRepairTextChangeReject(draft FinalReport, response []Claim, hints []GateRepairHint) string {
	for i := range draft.Claims {
		if response[i].Drop || response[i].Text == draft.Claims[i].Text {
			continue
		}
		if !labelRewriteAllowed(response[i].Text, draft.Claims[i].Text, hints, i) {
			return fmt.Sprintf("claim[%d] content changed; only quoted_evidence/evidence_ids are mutable", i)
		}
	}
	return ""
}

// applyClaimDrops — review finding (S3b): odstráň dropnuté claimy a vráť
// auditné záznamy claim_dropped. Mazanie beží DESCENDING až PO aplikácii
// repairov — applyOneCitationRepair pracuje s pôvodnými pozíciami draftu, a
// descending poradie drží pozíciu i nezmenenú (mažú sa len vyššie indexy),
// takže repaired.Claims[i] je v čase spracovania stále pôvodný claim.
// Cap max/claim platí aj pre drop (anti-loop: drop → re-hint → drop; default
// 1, env GNOT_CLAIM_REPAIR_MAX —); counts pre
// hintnutý index inkrementuje volateľ (attemptCitationRepair) pri úspešnom
// apply, takže drop hinted claimu cap spotrebuje.
func applyClaimDrops(repaired *FinalReport, response []Claim, hints []GateRepairHint, dropIdx []int, counts map[int]int, max int) []string {
	slices.Sort(dropIdx)
	slices.Reverse(dropIdx)
	changes := make([]string, 0, len(dropIdx))
	for _, i := range dropIdx {
		if !claimDroppable(counts, i, max) {
			continue // AK-1: cap vyčerpaný — claim ostáva v reporte
		}
		changes = append(changes, describeClaimDrop(i, repaired.Claims[i], response[i], hints))
		repaired.Claims = slices.Delete(repaired.Claims, i, i+1)
	}
	return changes
}

// claimDropIndexes — review finding (S3b): indexy entry, ktoré repair
// odpoveď explicitne zahadzuje ({drop:true}). Drop je povolený IBA pre claim,
// ktorý v tomto turnu dostal repair hint (inak mení rozsah repairu → reject
// celého responseu) a aspoň jeden claim musí ostať — prázdny claims[] nemôže
// byť PROVEN. Vráti (indexy, rejectReason); prázdny rejectReason = OK.
func claimDropIndexes(response []Claim, hints []GateRepairHint) ([]int, string) {
	hinted := make(map[int]struct{}, len(hints))
	for _, h := range hints {
		hinted[h.ClaimIndex] = struct{}{}
	}
	indexes := make([]int, 0, 1)
	for i := range response {
		if !response[i].Drop {
			continue
		}
		if _, ok := hinted[i]; !ok {
			return nil, fmt.Sprintf("claim[%d] drop rejected: claim is not in repair scope (no repair hint this turn)", i)
		}
		indexes = append(indexes, i)
	}
	if len(indexes) > 0 && len(indexes) == len(response) {
		return nil, "repair dropped all claims (an empty claim set cannot be PROVEN)"
	}
	return indexes, ""
}

// describeClaimDrop — review finding (S3c): auditný záznam zahodeného claimu
// („nikdy ticho"). Text = PÔVODNÝ claim text draftu skrátene
// reason = DropReason z odpovede, inak failure reason hintu claimu (legacy
// hint bez Reason → excerpt_mismatch, rovnaký fallback ako renderer).
func describeClaimDrop(i int, original, next Claim, hints []GateRepairHint) string {
	reason := strings.TrimSpace(next.DropReason)
	if reason == "" {
		// review finding (S5): fallback je TEN ISTÝ bounded failure class
		// ktorý nesie metrika dropu (claimDropFailureClass) — audit a counter
		// sa nemôžu rozísť.
		reason = claimDropFailureClass(i, hints)
	}
	return fmt.Sprintf("claim_dropped: index=%d text=%q reason=%s", i, truncateChars(original.Text, claimDropAuditTextChars), reason)
}

// labelRewriteAllowed — P-3: jediná povolená zmena claim textu v
// repaire je presná deterministická substitúcia selektora z label_mismatch
// hintu (`{label="neexistujúca"}` → `{label="existujúca"}` z výsledku
// loki_label_values). Iná zmena obsahu ostáva reject (AK-1 garancia).
func labelRewriteAllowed(next, cur string, hints []GateRepairHint, claim int) bool {
	for _, h := range hints {
		if h.ClaimIndex != claim || h.Reason != repairReasonLabelMismatch {
			continue
		}
		rw := h.LabelRewrite
		if rw == nil || rw.Selector == "" || !strings.Contains(cur, rw.Selector) {
			continue
		}
		for _, repl := range rw.Replacements {
			if repl != "" && next == strings.ReplaceAll(cur, rw.Selector, repl) {
				return true
			}
		}
	}
	return false
}

// applyOneCitationRepair — aplikuj repair jedného claimu (cap max/claim;
// default maxCitationRepairsPerClaim=1, env GNOT_CLAIM_REPAIR_MAX —).
// Prázdny string = claim sa neaplikoval (mimo rozsahu, cap vyčerpaný, alebo
// bez zmeny quote/evidence polí). Zmena claim textu sa sem dostane IBA po
// labelRewriteAllowed (label_mismatch substitúcia selektora).
func applyOneCitationRepair(repaired *FinalReport, response []Claim, h GateRepairHint, counts map[int]int, max int) string {
	i := h.ClaimIndex
	if i < 0 || i >= len(repaired.Claims) || i >= len(response) {
		return ""
	}
	if counts[i] >= max {
		return "" // AK-1: per-claim repair sa neopakuje
	}
	cur, next := repaired.Claims[i], response[i]
	evChanged := !slices.Equal(cur.EvidenceIDs, next.EvidenceIDs)
	quoteChanged := !slices.Equal(cur.QuotedEvidence, next.QuotedEvidence)
	textChanged := next.Text != cur.Text
	if !evChanged && !quoteChanged && !textChanged {
		return ""
	}
	if textChanged {
		repaired.Claims[i].Text = next.Text
	}
	repaired.Claims[i].EvidenceIDs = append([]string(nil), next.EvidenceIDs...)
	repaired.Claims[i].QuotedEvidence = append([]string(nil), next.QuotedEvidence...)
	return describeCitationRepairChange(i, cur, next)
}

// describeCitationRepairChange — auditný popis zmien jedného claimu (do
// History.Timeline = run history reportu; AK-2 „re-map s auditom do history").
func describeCitationRepairChange(i int, old, next Claim) string {
	parts := make([]string, 0, 3)
	if old.Text != next.Text {
		parts = append(parts, "claim text label selector rewrite")
	}
	if !slices.Equal(old.EvidenceIDs, next.EvidenceIDs) {
		parts = append(parts, fmt.Sprintf("evidence_ids %v -> %v", old.EvidenceIDs, next.EvidenceIDs))
	}
	if !slices.Equal(old.QuotedEvidence, next.QuotedEvidence) {
		parts = append(parts, fmt.Sprintf("quoted_evidence %d -> %d snippet(s)", len(old.QuotedEvidence), len(next.QuotedEvidence)))
	}
	return fmt.Sprintf("claim[%d] %s", i, strings.Join(parts, ", "))
}

// withCitationRepairAudit — append auditný riadok repair akcie do
// report.History.Timeline (jediný perzistentný „history" povrch reportu;
// rovnaká cesta ako ostatné report-level záznamy). Kopíruje slice — žiadne
// zdieľanie s draftom.
func withCitationRepairAudit(report FinalReport, line string) FinalReport {
	timeline := append([]string(nil), report.History.Timeline...)
	timeline = append(timeline, line)
	report.History.Timeline = timeline
	return report
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
