package main

// Closure repair metrický adaptér (S3, AC5): napája agentloop seam
// ClosureRepairRecorder na tri kontraktové countery — odoslané repair kolá
// (gnothective_closure_repair_rounds_total), nerozhodnuté hypotézy v prijatom
// reporte (gnothective_hypotheses_undecided_at_final_total) a úspech korekcie
// (gnothective_closure_repair_success_total). Efekt closing checklistu je bez
// metriky nemerateľný — A/B cieľ #334 stojí na týchto troch počtoch.
//
// Žiadne labely: §2.8 kardinalita — repair slučka posiela len počty, žiadne
// investigation/cluster ID ani free-text. Rovnaká kultúra ako
// citationRepairMetric (citation_repair_adapter.go) a protocolParseMetric
// (protocol_parse_metric.go): nil Metrics = no-op (nil-seam kultúra), beh bez
// metriky je byte-identický a repair sémantika na recorderi nezávisí.

import (
	"context"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// closureRepairMetric — adaptér agentloop.ClosureRepairRecorder: tri
// observácie closing checklistu do kontraktových counterov (jeden adaptér =
// všetky tri countery, rovnaký zdroj pravdy o repair ceste).
type closureRepairMetric struct{ m *telemetry.Metrics }

// newClosureRepairMetric — konštruktor pre cmd wiring (vzor
// newCitationRepairMetric/newProtocolParseMetric).
func newClosureRepairMetric(m *telemetry.Metrics) closureRepairMetric {
	return closureRepairMetric{m: m}
}

// RecordClosureRepairRound — +1 do gnothective_closure_repair_rounds_total za
// JEDEN odoslaný didaktický turn. Počet nerozhodnutých hypotéz, ktoré turn
// vyvolali, je vstupná diagnóza (round counter je objem signál); veľkosť
// disciplinárneho dlhu po repair kolách nesie RecordHypothesesUndecidedAtFinal.
func (r closureRepairMetric) RecordClosureRepairRound(ctx context.Context, undecidedCount int) {
	if r.m == nil {
		return
	}
	r.m.ClosureRepairRoundsTotal.Add(ctx, 1)
}

// RecordClosureRepairSuccess — +1 do gnothective_closure_repair_success_total:
// report po korekcii nemá nerozhodnutých rivalov (kolo zabralo). Success
// counter bez labelov; podiel = PromQL ratio k rounds_total (§2.8).
func (r closureRepairMetric) RecordClosureRepairSuccess(ctx context.Context) {
	if r.m == nil {
		return
	}
	r.m.ClosureRepairSuccessTotal.Add(ctx, 1)
}

// RecordHypothesesUndecidedAtFinal — +count do
// gnothective_hypotheses_undecided_at_final_total: koľko nerozhodnutých
// hypotéz drží PRIJATÝ report (volané nanajvýš raz za beh). Counter, nie
// histogram — per-beh posledný stav sčítač na jednom mieste ukáže, či slučka
// dlh reálne znižuje (rovnaká kultúra ako ostatné bezlabelové countery).
func (r closureRepairMetric) RecordHypothesesUndecidedAtFinal(ctx context.Context, count int) {
	if r.m == nil {
		return
	}
	r.m.HypothesesUndecidedAtFinalTotal.Add(ctx, int64(count))
}

// Compile-time conformance pin: seam sa musí naplniť celý (rovnaký pin ako
// protocol_parse_metric.go / citation_repair_adapter.go).
var _ agentloop.ClosureRepairRecorder = closureRepairMetric{}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
