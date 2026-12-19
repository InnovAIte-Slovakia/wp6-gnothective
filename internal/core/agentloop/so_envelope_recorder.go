package agentloop

// SO envelope metrický seam (requirement, AK-3b): potlačenie
// response_format obálky (structured outputs) pre model bez SO podpory.
// agentloop nesmie importovať telemetry (vrstvenie §4.5) — cmd
// adaptér napojí rozhranie na kontraktový counter
// gnothective_so_envelope_disabled_total (rovnaká kultúra ako
// VerifierVerdictRecorder v quorum.go a FallbackRecorder v llm_fallback.go).

import "context"

// SOEnvelopeDisabledRecorder — zaznamená potlačenie response_format obálky
// (structured outputs) pre model bez SO podpory (requirement, AK-3b)
// tam, kde agentloop NEmá priamy prístup k telemetry counteru: pure one-way
// seam (agentloop nesmie importovať telemetry, vrstvenie §4.5
// rovnaká kultúra ako FallbackRecorder/VerifierVerdictRecorder). cmd adaptér
// (cmd/gnothective/so_envelope_adapter.go) napojí rozhranie na kontraktový
// counter gnothective_so_envelope_disabled_total; agentloop len volá
// recordSOEnvelopeDisabled v mieste rozhodnutia o obálke (model bez
// structured outputs → request bez response_format). nil seam = no-op
// (nil-seam kultúra): keď metrika nie je zainštalovaná, správanie slučky
// ostáva identické.
type SOEnvelopeDisabledRecorder interface {
	// RecordSOEnvelopeDisabled — jedna observácia potlačenia obálky.
	RecordSOEnvelopeDisabled(ctx context.Context)
}

// recordSOEnvelopeDisabled — jedna metrická observácia potlačenia obálky
// (requirement, AK-3b): request pre model bez structured outputs ide
// bez response_format. nil seam = no-op (behavior-preserving pre behy bez
// metriky).
func (l *AgentLoop) recordSOEnvelopeDisabled(ctx context.Context) {
	if l.soEnvRec == nil {
		return
	}
	l.soEnvRec.RecordSOEnvelopeDisabled(ctx)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
