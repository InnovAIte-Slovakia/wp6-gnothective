package main

// evidenceRenderTruncatedMetric — agentloop.EvidenceRenderTruncatedRecorder
// adaptér (review finding S6, owner addendum merateľnosť): orezaný render
// dôkazu do model kontextu → gnothective_evidence_truncated_renders_total
// {surface}. surface ∈ {lead,subagent,refetch} je BOUNDED množina — hodnota
// mimo slovníka sa projektuje na "unknown", takže kardinalita counteru ostáva
// fixná aj keby agentloop poslal nový surface (§2.8: žiadne investigation/
// evidence ID v labeloch). nil metrics (testovacie wiringy) → no-op.

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// evidenceRenderTruncatedMetric — nulová hodnota je použiteľná (nil m = no-op).
type evidenceRenderTruncatedMetric struct {
	m *telemetry.Metrics
}

// newEvidenceRenderTruncatedMetric — konštruktor pre agentloop.Config seam.
func newEvidenceRenderTruncatedMetric(m *telemetry.Metrics) evidenceRenderTruncatedMetric {
	return evidenceRenderTruncatedMetric{m: m}
}

// RecordEvidenceRenderTruncated — jeden záznam o orezanom rendere; surface sa
// najprv projektuje na bounded slovník (telemetry.EvidenceRenderSurface*).
func (r evidenceRenderTruncatedMetric) RecordEvidenceRenderTruncated(ctx context.Context, surface string) {
	if r.m == nil {
		return
	}
	r.m.EvidenceTruncatedRendersTotal.Add(ctx, 1,
		metric.WithAttributes(attribute.String("surface", evidenceRenderSurfaceBounded(surface))))
}

// evidenceRenderSurfaceBounded — projekcia surface na bounded slovník
// (neznáma hodnota → telemetry.SubAgentLabelUnknown, rovnaká kultúra ako
// SubAgentCallTypeBounded v telemetrii).
func evidenceRenderSurfaceBounded(surface string) string {
	switch surface {
	case telemetry.EvidenceRenderSurfaceLead,
		telemetry.EvidenceRenderSurfaceSubagent,
		telemetry.EvidenceRenderSurfaceRefetch:
		return surface
	default:
		return telemetry.SubAgentLabelUnknown
	}
}

var _ agentloop.EvidenceRenderTruncatedRecorder = evidenceRenderTruncatedMetric{}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
