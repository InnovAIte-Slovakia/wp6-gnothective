package main

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// toolEmptyMetric — agentloop.ToolEmptyResultRecorder adaptér
// review finding, AK-4): každý prázdny úspešný tool výsledok pripočíta 1 do
// kontraktového counteru gnothective_tool_empty_results_total{tool}. Label
// tool je BOUNDED registrovanými nástrojmi (rovnaká kardinalita ako
// gnothective_tool_errors_total{tool}, §2.8 — žiadne query, žiadne cluster
// ID; one-way seam, telemetry nesmie importovať agentloop — rovnaká kultúra
// ako soEnvelopeMetric/verdictMetricsRecorder). nil Metrics = no-op
// (nil-seam kultúra): guard, dedupe skip aj nudge ostávajú byte-identické.
type toolEmptyMetric struct{ m *telemetry.Metrics }

func newToolEmptyMetric(m *telemetry.Metrics) toolEmptyMetric {
	return toolEmptyMetric{m: m}
}

func (r toolEmptyMetric) RecordEmptyToolResult(ctx context.Context, tool string) {
	if r.m == nil {
		return
	}
	r.m.ToolEmptyResultsTotal.Add(ctx, 1, metric.WithAttributes(attribute.String("tool", tool)))
}

var _ agentloop.ToolEmptyResultRecorder = toolEmptyMetric{}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
