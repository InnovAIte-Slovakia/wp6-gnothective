package main

import (
	"context"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// soEnvelopeMetric — agentloop.SOEnvelopeDisabledRecorder adaptér (requirement
// AK-3b): každé potlačenie response_format obálky (model bez
// structured outputs, modelconfig.SupportsStructuredOutputs = false)
// pripočíta 1 do kontraktového counteru gnothective_so_envelope_disabled_total
// (bez labelov — kardinalita §2.8: žiadne per-model labely, žiadne cluster
// ID; one-way seam, telemetry nesmie importovať agentloop — rovnaká kultúra
// ako verdictMetricsRecorder/tokenUsageMetric). nil Metrics = no-op (nil-seam
// kultúra): rozhodovanie o obálke ostáva byte-identické.
type soEnvelopeMetric struct{ m *telemetry.Metrics }

func newSOEnvelopeMetric(m *telemetry.Metrics) soEnvelopeMetric {
	return soEnvelopeMetric{m: m}
}

func (r soEnvelopeMetric) RecordSOEnvelopeDisabled(ctx context.Context) {
	if r.m == nil {
		return
	}
	r.m.SOEnvelopeDisabledTotal.Add(ctx, 1)
}

var _ agentloop.SOEnvelopeDisabledRecorder = soEnvelopeMetric{}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
