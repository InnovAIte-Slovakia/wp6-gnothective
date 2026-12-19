package main

// toolResultAuditMetric — agentloop.ToolResultAuditRecorder adaptér
// IA audit 2026-11-26): jeden orez tool výsledku nad GNOT_TOOL_RESULT_MAX_BYTES
// → gnothective_tool_result_truncated_total{tool} + Info log s číslami;
// jeden get_chunk request → gnothective_tool_result_chunk_requests_total
// {outcome}. Refill rate je tak merateľný pomer (PromQL) v ďalšom IA audite.
//
// Kardinalita (§2.8): label tool je BOUNDED registrovanými nástrojmi (rovnaká
// kultúra ako toolEmptyMetric/tool_errors_total — žiadne query/evidence ID),
// label outcome je BOUNDED {served,complete,error} a neznáma hodnota sa
// projektuje na "unknown" (rovnaká projekcia ako evidenceRenderSurfaceBounded).
// Čísla (total_bytes/returned_bytes) idú LEN do logu a transcript markeru,
// nikdy do labelov. nil metrics = no-op (nil-seam kultúra); nil logger =
// len metriky bez Info logu (behavior-preserving pre testovacie wiringy).

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// toolResultAuditMetric — nulová hodnota je použiteľná (nil m aj nil log =
// no-op).
type toolResultAuditMetric struct {
	m   *telemetry.Metrics
	log agentloop.Logger
}

// newToolResultAuditMetric — konštruktor pre agentloop.Config seam.
func newToolResultAuditMetric(m *telemetry.Metrics, log agentloop.Logger) toolResultAuditMetric {
	return toolResultAuditMetric{m: m, log: log}
}

// RecordToolResultTruncated — jeden orez: counter s bounded tool labelom +
// Info log s plnou a doručenou veľkosťou (audit stopa mimo transkriptu).
func (r toolResultAuditMetric) RecordToolResultTruncated(ctx context.Context, tool string, totalBytes, returnedBytes int) {
	if r.m != nil {
		r.m.ToolResultTruncatedTotal.Add(ctx, 1,
			metric.WithAttributes(attribute.String("tool", tool)))
	}
	if r.log != nil {
		r.log.Info("tool_result_truncated", map[string]any{
			"tool":           tool,
			"total_bytes":    totalBytes,
			"returned_bytes": returnedBytes,
		})
	}
}

// RecordToolResultChunkRequest — jeden get_chunk request; outcome sa najprv
// projektuje na bounded slovník (telemetry.ToolChunkOutcome*).
func (r toolResultAuditMetric) RecordToolResultChunkRequest(ctx context.Context, outcome string) {
	if r.m == nil {
		return
	}
	r.m.ToolResultChunkRequestsTotal.Add(ctx, 1,
		metric.WithAttributes(attribute.String("outcome", toolChunkOutcomeBounded(outcome))))
}

// toolChunkOutcomeBounded — projekcia outcome na bounded slovník (neznáma
// hodnota → telemetry.SubAgentLabelUnknown, rovnaká kultúra ako
// evidenceRenderSurfaceBounded).
func toolChunkOutcomeBounded(outcome string) string {
	switch outcome {
	case telemetry.ToolChunkOutcomeServed,
		telemetry.ToolChunkOutcomeComplete,
		telemetry.ToolChunkOutcomeError:
		return outcome
	default:
		return telemetry.SubAgentLabelUnknown
	}
}

var _ agentloop.ToolResultAuditRecorder = toolResultAuditMetric{}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
