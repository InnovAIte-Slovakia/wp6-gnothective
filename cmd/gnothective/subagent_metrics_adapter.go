package main

// Sub-agent run metrický adaptér (review finding, E4, §E4.5 + §8 D4)
// napája agentloop seam SubAgentRunRecorder na kontraktové inštrumenty
//   - gnothective_subagent_calls_total{type,outcome}  (jeden záznam per beh),
//   - gnothective_subagent_evidence_cited_total        (súčet citovaných ids),
//   - gnothective_subagent_steps_used                  (Int64Histogram, per beh),
//   - gnothective_subagent_tokens                      (Int64Histogram, per beh).
//
// Meranie je PODMIENKOU zvýšenia capu na 20 (D4 majiteľa): bez krokov/tokenov
// by nebolo z čoho rozhodnúť návrat na 12. Rovnaká kultúra ako
// eliminationRepairMetric (elimination_repair_adapter.go) a
// citationRepairMetric: nil Metrics = no-op (nil-seam kultúra), labely bounded
// projekciou v telemetrii (SubAgentCallTypeBounded/SubAgentCallOutcomeBounded),
// takže žiadny free-text z modelu ani nový typ bez updatu kontraktu nemôže
// rozbiť kardinalitu §2.8.
//
// Histrogramy sa zapisujú AJ pre behy s 0 krokmi/tokenmi (napr. beh zrušený
// ctx pred prvým krokom): distribúcia tak ostáva úplná a operátor ju filtruje
// v PromQL podľa labelu outcome (napr. {outcome!="error"}), nie adaptér.

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// subAgentRunMetric — adaptér agentloop.SubAgentRunRecorder.
type subAgentRunMetric struct{ m *telemetry.Metrics }

// newSubAgentRunMetric — konštruktor pre cmd wiring (vzor
// newEliminationRepairMetric).
func newSubAgentRunMetric(m *telemetry.Metrics) subAgentRunMetric {
	return subAgentRunMetric{m: m}
}

// RecordSubAgentRun — jeden sub-agentný beh: +1 {type,outcome}, súčet
// citovaných evidence_ids a per-beh miery krokov/tokenov. Všetky label hodnoty
// prechádzajú bounded projekciou (neznáma → "unknown"), takže kardinalita
// ostáva fixná.
func (r subAgentRunMetric) RecordSubAgentRun(ctx context.Context, taskType, outcome string, steps, tokens, evidenceCited int) {
	if r.m == nil {
		return
	}
	r.m.SubAgentCallsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("type", telemetry.SubAgentCallTypeBounded(taskType)),
		attribute.String("outcome", telemetry.SubAgentCallOutcomeBounded(outcome))))
	r.m.SubAgentEvidenceCitedTotal.Add(ctx, int64(evidenceCited))
	r.m.SubAgentStepsUsed.Record(ctx, int64(steps))
	r.m.SubAgentTokens.Record(ctx, int64(tokens))
}

var _ agentloop.SubAgentRunRecorder = subAgentRunMetric{}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
