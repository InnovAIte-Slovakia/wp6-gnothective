package main

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// llmEmptyOutputMetric — agentloop.LLMEmptyOutputRecorder adaptér
// review finding, AK-3/AK-5): každý prázdny LLM výstup klasifikovaný do bounded
// 3-triednej taxonómie (E-stop/E-length/E-transport) pripočíta 1 do
// kontraktového counteru gnothective_llm_empty_output_total{model,role,class}.
// Všetky label hodnoty sú BOUNDED (§2.8 kardinalita): model = modelconfig
// reťazce, role ∈ {lead,search,analyze,verify,unknown}, class ∈ {E-stop,
// E-length,E-transport} — žiadne investigation/cluster ID. One-way seam
// (telemetry nesmie importovať agentloop — rovnaká kultúra ako toolEmptyMetric/
// soEnvelopeMetric/verdictMetricsRecorder). nil Metrics = no-op (nil-seam
// kultúra): empty-output fallback sémantika ostáva byte-identická.
type llmEmptyOutputMetric struct{ m *telemetry.Metrics }

func newLLMEmptyOutputMetric(m *telemetry.Metrics) llmEmptyOutputMetric {
	return llmEmptyOutputMetric{m: m}
}

func (r llmEmptyOutputMetric) RecordLLMEmptyOutput(ctx context.Context, model, role, class string) {
	if r.m == nil {
		return
	}
	r.m.LLMEmptyOutputTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("model", model),
		attribute.String("role", role),
		attribute.String("class", class),
	))
}

var _ agentloop.LLMEmptyOutputRecorder = llmEmptyOutputMetric{}

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding AK-5/D2: class label — 3-triedna taxonómia E-stop/E-length/E-transport, bounded trojica §2.8)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
