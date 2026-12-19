package agentloop

// Per-tool empty-rate metrický seam (review finding, AK-4): prázdny
// úspešný tool výsledok (isEmptyToolResult) ako menovateľ "ktorý nástroj
// žerie budget". agentloop nesmie importovať telemetry (vrstvenie
// §4.5) — cmd adaptér napojí rozhranie na kontraktový counter
// gnothective_tool_empty_results_total{tool} (rovnaká kultúra ako
// SOEnvelopeDisabledRecorder v so_envelope_recorder.go a
// VerifierVerdictRecorder v quorum.go).

import "context"

// ToolEmptyResultRecorder — zaznamená jeden prázdny úspešný výsledok nástroja
// (review finding, AK-4) tam, kde agentloop NEmá priamy prístup k telemetry
// counteru: pure one-way seam (agentloop nesmie importovať telemetry,
// vrstvenie §4.5, rovnaká kultúra ako SOEnvelopeDisabledRecorder).
// cmd adaptér (cmd/gnothective/tool_empty_adapter.go) napojí rozhranie na
// kontraktový counter gnothective_tool_empty_results_total{tool}; label tool
// je BOUNDED registrovanými nástrojmi (rovnaká kardinalita ako
// gnothective_tool_errors_total{tool}, §2.8 — žiadne query ani cluster ID).
// nil seam = no-op (nil-seam kultúra): keď metrika nie je zainštalovaná,
// správanie slučky (streak, dedupe skip, nudge) ostáva identické.
type ToolEmptyResultRecorder interface {
	// RecordEmptyToolResult — jedna observácia prázdneho výsledku nástroja.
	RecordEmptyToolResult(ctx context.Context, tool string)
}

// recordToolEmptyResult — jedna metrická observácia prázdneho výsledku
// (review finding, AK-4). Volané z recordToolResultContent v prázdnej
// vetve (rovnaké miesto ako toolEmptyStreak/toolEmptySame počítadlá, takže
// metrika a guard nikdy nerozídu). nil seam = no-op (behavior-preserving pre
// behy bez metriky).
func (l *AgentLoop) recordToolEmptyResult(ctx context.Context, tool string) {
	if l.emptyRec == nil {
		return
	}
	l.emptyRec.RecordEmptyToolResult(ctx, tool)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
