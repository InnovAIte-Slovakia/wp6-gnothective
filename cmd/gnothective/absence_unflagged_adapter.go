package main

import (
	"context"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// absenceUnflaggedMetric — citation.AbsenceUnflaggedRecorder adaptér (review finding
// AK-4): každá detekcia kanonického absence textu BEZ príznaku
// empty=true pripočíta 1 do kontraktového counteru
// gnothective_absence_unflagged_total. Detekcia vzniká v D12 eliminated_by
// gate (citation.GateEvidenceIDs) — counter tak vidí obídenie kanonického
// write choke pointu (jsonbSafeEvidence) presne tam, kde mení verdikt.
// Bez labelov (§2.8 kardinalita — žiadne evidence/investigation ID; rovnaká
// kultúra ako soEnvelopeMetric/notifyDeadLetter counter). nil Metrics = no-op
// (nil-seam kultúra): verdikty, repair aj logy ostávajú byte-identické.
type absenceUnflaggedMetric struct{ m *telemetry.Metrics }

// newAbsenceUnflaggedMetric — konštruktor pre wiring aj testy (rovnaký vzor
// ako newToolEmptyMetric / newLLMEmptyOutputMetric).
func newAbsenceUnflaggedMetric(m *telemetry.Metrics) absenceUnflaggedMetric {
	return absenceUnflaggedMetric{m: m}
}

func (r absenceUnflaggedMetric) RecordAbsenceUnflagged(ctx context.Context) {
	if r.m == nil {
		return
	}
	r.m.AbsenceUnflaggedTotal.Add(ctx, 1)
}

var _ citation.AbsenceUnflaggedRecorder = absenceUnflaggedMetric{}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
