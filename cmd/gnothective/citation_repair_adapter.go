package main

// Citation repair metrický adaptér (review finding, S5): napája agentloop
// seam CitationRepairRecorder na dva kontraktové countery — repair turny
// (gnothective_citation_repair_total{outcome,reason}) a zahodené claimy
// (gnothective_citation_claim_dropped_total{reason}). Hodnoty labelov dodáva
// agentloop z bounded konštánt (outcome slovník + failure class zrkadliaci
// citation.Reason*); model free-text Claim.DropReason sa sem NIKDY nedostane —
// jeho jediný povrch je audit History.Timeline. Rovnaká kultúra ako
// toolEmptyMetric (tool_empty_adapter.go) a llmEmptyOutputMetric
// (llm_empty_output_adapter.go): nil Metrics = no-op (nil-seam kultúra).

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// citationRepairMetric — adaptér agentloop.CitationRepairRecorder: repair turn
// outcome a claim drop do kontraktových counterov. Obe metódy sú povinné
// (jeden adaptér = oba countery, rovnaký zdroj pravdy o repair ceste).
type citationRepairMetric struct{ m *telemetry.Metrics }

// newCitationRepairMetric — konštruktor pre cmd wiring (vzor
// newToolEmptyMetric/newLLMEmptyOutputMetric).
func newCitationRepairMetric(m *telemetry.Metrics) citationRepairMetric {
	return citationRepairMetric{m: m}
}

// RecordRepairOutcome — +1 do gnothective_citation_repair_total{outcome,reason}.
// Labely prichádzajú z agentloop bounded konštánt (§2.8 kardinalita).
func (r citationRepairMetric) RecordRepairOutcome(ctx context.Context, outcome, reason string) {
	if r.m == nil {
		return
	}
	r.m.CitationRepairTotal.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("outcome", outcome),
			attribute.String("reason", reason),
		))
}

// RecordClaimDrop — +1 do gnothective_citation_claim_dropped_total{reason}
// (per aplikovaný drop, nie per turn).
func (r citationRepairMetric) RecordClaimDrop(ctx context.Context, reason string) {
	if r.m == nil {
		return
	}
	r.m.CitationClaimDroppedTotal.Add(ctx, 1,
		metric.WithAttributes(attribute.String("reason", reason)))
}

var _ agentloop.CitationRepairRecorder = citationRepairMetric{}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
