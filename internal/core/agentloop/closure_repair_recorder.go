package agentloop

// Closure repair metrický seam (S1; S3 ho napojí na metriky)
// efekt closing checklistu je bez metriky nemerateľný — A/B cieľ #334 stojí na
// troch counteroch (closure_repair_rounds_total,
// hypotheses_undecided_at_final_total, closure_repair_success_total).
// agentloop nesmie importovať telemetry (vrstvenie §4.5) — cmd adaptér
// napojí rozhranie na gnothective_* countery (rovnaká kultúra ako
// CitationRepairRecorder v citation_repair_recorder.go a
// ToolEmptyResultRecorder v tool_empty_recorder.go).
//
// Všetky vetvy (nil check, prepis parametrov) držia nil-safe free helpers nižšie;
// metódy na *AgentLoop (S2/S3) len delegujú — jediný zdroj branching politiky.

import "context"

// ClosureRepairRecorder — tri observácie closing checklistu (§2.8 kardinalita:
// žiadne free-text labely, len počty):
//   - RecordClosureRepairRound — +1 za JEDEN odoslaný didaktický turn (nesie
//     počet nerozhodnutých hypotéz, ktoré ho vyvolali),
//   - RecordClosureRepairSuccess — +1 keď report po korekcii nemá nerozhodnutých
//     rivalov (kolo zabralo),
//   - RecordHypothesesUndecidedAtFinal — histogram/počet nerozhodnutých hypotéz
//     v PRIJATOM reporte (posledné slovo: koľko rivalov verdikt reálne drží).
//
// nil seam = no-op (nil-seam kultúra): beh bez metriky je byte-identický a
// repair sémantika na recorderi nezávisí.
type ClosureRepairRecorder interface {
	RecordClosureRepairRound(ctx context.Context, undecidedCount int)
	RecordClosureRepairSuccess(ctx context.Context)
	RecordHypothesesUndecidedAtFinal(ctx context.Context, count int)
}

// recordClosureRepairRound — nil-safe most na recorder (round counter).
func recordClosureRepairRound(ctx context.Context, rec ClosureRepairRecorder, undecidedCount int) {
	if rec == nil {
		return
	}
	rec.RecordClosureRepairRound(ctx, undecidedCount)
}

// recordClosureRepairSuccess — nil-safe most na recorder (success counter).
func recordClosureRepairSuccess(ctx context.Context, rec ClosureRepairRecorder) {
	if rec == nil {
		return
	}
	rec.RecordClosureRepairSuccess(ctx)
}

// recordHypothesesUndecidedAtFinal — nil-safe most na recorder (posledný stav
// hypotéz prijatého reportu; volá sa nanajvýš raz za beh).
func recordHypothesesUndecidedAtFinal(ctx context.Context, rec ClosureRepairRecorder, count int) {
	if rec == nil {
		return
	}
	rec.RecordHypothesesUndecidedAtFinal(ctx, count)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
