package agentloop

// LLM empty-output metrický seam (review finding, AK-3/AK-5): prázdny výstup
// klasifikovaný do bounded 3-triednej taxonómie (E-stop/E-length/E-transport)
// je jediný signál, ktorý v produkcii chýbal — incident review finding mal 9× empty
// output za beh bez jedinej metriky (grep `llm_empty_output` = 0 hits pred
// týmto MR). agentloop nesmie importovať telemetry (vrstvenie §4.5) —
// cmd adaptér napojí rozhranie na kontraktový counter
// gnothective_llm_empty_output_total{model,role,class} (rovnaká kultúra ako
// SOEnvelopeDisabledRecorder / ToolEmptyResultRecorder / VerifierVerdictRecorder).

import "context"

// roleLabelUnknown — bounded fallback pre role label, keď request neprešiel cez
// chatWithSlot (priame Complete/CompleteWithEscalation volania, testy, health
// sonda). Kardinalita ostáva bounded (jeden fixný token, §2.8).
const roleLabelUnknown = "unknown"

// Bounded class hodnoty empty-output metriky (review finding, AK-5; D1).
// PRESNE tri hodnoty (owner tokeny) — kardinalita §2.8 ostáva fixná:
//   - E-stop: finish_reason=stop ∧ content="" (ANY reasoning_content —
//     dokumentovaná interpretácia; owner literál reasoning_content="" je
//     v rozpore so všetkými repro 9237/9359/10267),
//   - E-length: finish_reason=length ∧ content="" (reasoning_tokens>0 je
//     observovaný signature, nesie sa v logoch D4, ale NEgatuje klasifikáciu —
//     provideri bez completion_tokens_details by inak vypadli z merania),
//   - E-transport: transportná trieda (timeout/5xx/conn reset) na walk site.
const (
	EmptyOutputClassStop      = "E-stop"
	EmptyOutputClassLength    = "E-length"
	EmptyOutputClassTransport = "E-transport"
)

// LLMEmptyOutputRecorder — jedna observácia prázdneho LLM výstupu s identitou
// model + role + bounded class (review finding, AK-3/AK-5). Všetky label
// hodnoty sú bounded: model pochádza z modelconfig reťazcov, role z
// modelconfig.Role* (lead/search/analyze/verify) alebo roleLabelUnknown,
// class z EmptyOutputClass* (3 hodnoty).
type LLMEmptyOutputRecorder interface {
	// RecordLLMEmptyOutput — +1 pre JEDEN empty-output klasifikačný event
	// (jeden pokus modelu, ktorý vrátil prázdny content s finish_reason
	// stop/length, alebo transportnú chybu na walk site).
	RecordLLMEmptyOutput(ctx context.Context, model, role, class string)
}

// recordLLMEmptyOutput — nil-safe most z request-scoped seamu na recorder
// (review finding, AK-3/AK-5). Volá sa na klasifikačnom choke pointe
// (escalateWithConfig) a na transport-error walk site (CompleteWithFallback).
// nil seam = no-op (nil-seam kultúra): beh bez metriky je byte-identický.
func (c *LiteLLMClient) recordLLMEmptyOutput(ctx context.Context, attempt LLMRequest, model, class string) {
	if attempt.llmEmptyRec == nil {
		return
	}
	attempt.llmEmptyRec.RecordLLMEmptyOutput(ctx, model, emptyOutputRole(attempt.Role), class)
}

// recordEmptyOutputClass — ak je odpoveď prázdny výstup (E-stop/E-length),
// zapíše ju do metrického seamu s bounded class labelom (review finding
// AK-5). Jediné miesto rozhodnutia "je to empty-output event triedy X" pre
// klasifikačné choke pointy (prvý pokus + re-klasifikácia v eskalácii).
func (c *LiteLLMClient) recordEmptyOutputClass(ctx context.Context, attempt LLMRequest, model string, resp LLMResponse) {
	class, ok := emptyOutputClass(resp)
	if !ok {
		return
	}
	c.recordLLMEmptyOutput(ctx, attempt, model, class)
}

// emptyOutputRole — bounded role label: prázdna rola (priame volania mimo
// chatWithSlot) → roleLabelUnknown, inak rola requestu (§2.8 kardinalita).
func emptyOutputRole(role string) string {
	if role == "" {
		return roleLabelUnknown
	}
	return role
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding AK-5/D1: class rozmer — EmptyOutputClass* bounded trojica E-stop/E-length/E-transport, seam signature +class, recordEmptyOutputClass choke point, emptyOutputRole normalizácia).
