package agentloop

// Citation repair metrický seam (review finding, S5): efekt repair cesty
// (turny + dropy claimov) bez metriky nemerateľný — A/B cieľ review finding stojí na
// dvoch kontraktových counteroch. agentloop nesmie importovať telemetry
// (vrstvenie §4.5) — cmd adaptér (cmd/gnothective/citation_repair_
// adapter.go) napojí rozhranie na gnothective_citation_repair_total
// {outcome,reason} a gnothective_citation_claim_dropped_total{reason}
// (rovnaká kultúra ako ToolEmptyResultRecorder v tool_empty_recorder.go,
// LLMEmptyOutputRecorder v llm_empty_output_recorder.go a
// VerifierVerdictRecorder v quorum.go).

import "context"

// Menovky outcome repair turnu — BOUNDED slovník (§2.8 kardinalita; hodnoty
// musia byť zhodné s telemetry.CitationRepairOutcome* — pin v teste):
//   - applied  = turn prijatý (zmeny aplikované, re-gate nasleduje),
//   - rejected = apply-guard odmietol odpoveď (whitelist/počet/rozsah/
//     all-dropped/zmena textu),
//   - failed   = turn zlyhal (marshal / LLM / parse — trieda
//     citation_repair_failed logu),
//   - skipped  = turn sa NEskúsil, hoci bolo čo repairovať (cap vyčerpaný).
const (
	citationRepairOutcomeApplied  = "applied"
	citationRepairOutcomeRejected = "rejected"
	citationRepairOutcomeFailed   = "failed"
	citationRepairOutcomeSkipped  = "skipped"
)

// CitationRepairRecorder — dve observácie repair cesty (review finding, S5)
// jeden turn outcome (per TURN, nie per claim) a jeden claim drop (per
// ZAHODENÝ claim). Obe label hodnoty sú bounded — reason NIKDY nesie model
// free-text (Claim.DropReason patrí VÝHRADNE do auditu History.Timeline, nie
// do labelu; §2.8 kardinalita). nil seam = no-op (nil-seam kultúra): beh bez
// metriky je byte-identický, repair sémantika na recorderi nezávisí.
type CitationRepairRecorder interface {
	// RecordRepairOutcome — +1 za JEDEN repair turn (jeden LLM request
	// repair fázy), outcome ∈ {applied, rejected, failed, skipped}.
	RecordRepairOutcome(ctx context.Context, outcome, reason string)
	// RecordClaimDrop — +1 za JEDEN aplikovaný drop claimu (repair turn smie
	// zahodiť viac claimov — counter meria jednotlivé dropy, nie turny).
	RecordClaimDrop(ctx context.Context, reason string)
}

// recordCitationRepairOutcome — nil-safe most na recorder (rovnaká kultúra ako
// recordToolEmptyResult/recordSOEnvelopeDisabled).
func (l *AgentLoop) recordCitationRepairOutcome(ctx context.Context, outcome, reason string) {
	if l.repairRec == nil {
		return
	}
	l.repairRec.RecordRepairOutcome(ctx, outcome, reason)
}

// recordCitationClaimDrop — nil-safe most pre drop counter; volá sa per
// aplikovaný drop (zdroj pravdy = claimDropIndexes + cap predikát, rovnaký
// ako applyClaimDrops — žiadny drop sa nepočíta dvakrát ani nezabudne).
func (l *AgentLoop) recordCitationClaimDrop(ctx context.Context, reason string) {
	if l.repairRec == nil {
		return
	}
	l.repairRec.RecordClaimDrop(ctx, reason)
}

// boundedRepairReason — normalizuj failure class na bounded slovník (review finding S5).
// Povolené sú IBA menovky repairReason* (zrkadlá citation.Reason*, D5 pin v
// teste); prázdny/neznámy reason (legacy hint bez Reason) padá na
// excerpt_mismatch — rovnaký fallback ako renderer a describeClaimDrop, takže
// label nikdy neprejde na voľný text (§2.8 kardinalita).
func boundedRepairReason(reason string) string {
	switch reason {
	case repairReasonExcerptMismatch, repairReasonNumberMismatch,
		repairReasonEntityMismatch, repairReasonEvidenceNotFound,
		repairReasonLabelMismatch, repairReasonStatementNotGrounded:
		return reason
	default:
		return repairReasonExcerptMismatch
	}
}

// citationRepairTurnReason — failure class, ktorá turn reprezentuje. Claim
// hinty majú prednosť (turn s claim aj statement časťou nesie claim triedu —
// statement časť je report-level doplnok, nie dôvod turnu); statement-only
// turn nesie statement_not_grounded (pin S5: statement turny majú vlastnú
// menovku). Turn bez hintov (štrukturálne nemožný pre claim časť — turn sa
// bez hintu nezačína) padá na excerpt_mismatch fallback.
func citationRepairTurnReason(hints []GateRepairHint, stmt *GateRepairStatementHint) string {
	if len(hints) > 0 {
		return boundedRepairReason(hints[0].Reason)
	}
	if stmt != nil {
		return repairReasonStatementNotGrounded
	}
	return repairReasonExcerptMismatch
}

// claimDropFailureClass — failure class claimu, ktorý repair turn zahadzuje
// (index → hint reason, bounded). Mimo hintu (štrukturálne vylúčené —
// claimDropIndexes drop mimo hintu rejectuje) padá na excerpt_mismatch.
func claimDropFailureClass(i int, hints []GateRepairHint) string {
	for _, h := range hints {
		if h.ClaimIndex == i {
			return boundedRepairReason(h.Reason)
		}
	}
	return repairReasonExcerptMismatch
}

// claimDroppable — AK-1 drop cap predikát (jediný zdroj pravdy pre apply AJ
// metriku): cap vyčerpaný = claim ostáva v reporte a drop sa NEPOČÍTA.
func claimDroppable(counts map[int]int, i, max int) bool {
	return counts[i] < max
}

// recordCitationRepairSkip — skipped = turn sa NEskúsil, hoci bolo čo
// repairovať (cap vyčerpaný). Volá sa z early-return vetvy
// runCitationRepairPass, teda nanajvýš raz za report (jeden pass/report) —
// žiadne dvojité počítanie.
//
// Gate FAIL bez hintov sa ZÁMERNE nepočíta: loop v tej chvíli nemá bounded
// failure class (hinty stavba eligibility zahodila) a "gate nedostupný" je od
// "žiadny hint" nerozlíšiteľný — label by musel niesť voľný text alebo klamať
// (§2.8 kardinalita). Tie prípady ostávajú pozorovateľné cez
// citation_gate_claim_failed WARN + report.verdict_reason.
func (l *AgentLoop) recordCitationRepairSkip(ctx context.Context, hints []GateRepairHint, stmt *GateRepairStatementHint, gatePassed bool) {
	claimCapped := !gatePassed && len(hints) > 0 && l.citationRepairUsed
	stmtCapped := stmt != nil && l.statementRepairUsed
	if !claimCapped && !stmtCapped {
		return
	}
	reason := repairReasonStatementNotGrounded
	if claimCapped {
		reason = boundedRepairReason(hints[0].Reason)
	}
	l.recordCitationRepairOutcome(ctx, citationRepairOutcomeSkipped, reason)
}

// recordCitationClaimDrops — +1 za KAŽDÝ aplikovaný drop repair turnu (drop
// counter meria jednotlivé claimy, nie turny). Volá sa PRED inkrementom
// claimRepairCounts v attemptCitationRepair: cap predikát tak vidí rovnaký stav
// ako applyClaimDrops (inak by sa práve aplikovaný drop prestal počítať).
// Neprijatý repair (ok=false) sem nikdy nedorazí — drop sa neaplikoval.
func (l *AgentLoop) recordCitationClaimDrops(ctx context.Context, parsed *ModelResponse, hints []GateRepairHint) {
	if l.repairRec == nil || parsed == nil || parsed.FinalReport == nil {
		return
	}
	dropIdx, _ := claimDropIndexes(parsed.FinalReport.Claims, hints)
	for _, i := range dropIdx {
		if !claimDroppable(l.claimRepairCounts, i, l.maxClaimRepairs) {
			continue
		}
		l.recordCitationClaimDrop(ctx, claimDropFailureClass(i, hints))
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
