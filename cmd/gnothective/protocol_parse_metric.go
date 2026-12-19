package main

// (D3) — gnothective_protocol_parse_failed_total{model,role,class} +
// gnothective_protocol_xml_converted_total{model,role} + AC2
// gnothective_protocol_dsml_converted_total{model,role} + AC3
// gnothective_protocol_alias_hit_total{alias} cmd adaptér.
//
// agentloop.ProtocolParseRecorder je one-way seam (agentloop nesmie importovať
// telemetry — vrstvenie §4.5); tento adaptér mapuje dve observácie na
// kontraktové countery. Všetky label hodnoty sú bounded: agentloop posiela
// modelconfig reťazce / usedModel, bounded role (lead/search/analyze/verify) a
// class z fixnej trojice {free_text, malformed_json, truncated} — class prejde
// cez telemetry.ProtocolParseClassBounded, takže neznáma hodnota nikdy
// nerozšíri kardinalitu (§2.8). XML konverzia nemá class label — je to success
// counter, nie failure trieda; DSML konverzia (#332 AC2) je success counter
// rovnakej kultúry (model/role, bez class). nil Metrics = no-op (nil-seam
// kultúra): beh bez metriky je byte-identický.

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// protocolParseMetric — agentloop.ProtocolParseRecorder adaptér
// D3), rovnaká kultúra ako llmEmptyOutputMetric / verdictMetricsRecorder.
type protocolParseMetric struct{ m *telemetry.Metrics }

func newProtocolParseMetric(m *telemetry.Metrics) protocolParseMetric {
	return protocolParseMetric{m: m}
}

// RecordParseFailed — +1 do gnothective_protocol_parse_failed_total s bounded
// trojicou labelov model+role+class (class projektovaný na bounded slovník).
func (r protocolParseMetric) RecordParseFailed(ctx context.Context, model, role, class string) {
	if r.m == nil {
		return
	}
	r.m.ProtocolParseFailedTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("model", model),
		attribute.String("role", role),
		attribute.String("class", telemetry.ProtocolParseClassBounded(class))))
}

// RecordXMLConverted — +1 do gnothective_protocol_xml_converted_total s
// bounded labelmi model+role (XML konverzia je success signál, bez class).
func (r protocolParseMetric) RecordXMLConverted(ctx context.Context, model, role string) {
	if r.m == nil {
		return
	}
	r.m.ProtocolXMLConvertedTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("model", model),
		attribute.String("role", role)))
}

// RecordDSMLConverted — +1 do gnothective_protocol_dsml_converted_total s
// bounded labelmi model+role (DSML konverzia je success signál, bez class;
// AC2, mirror RecordXMLConverted).
func (r protocolParseMetric) RecordDSMLConverted(ctx context.Context, model, role string) {
	if r.m == nil {
		return
	}
	r.m.ProtocolDSMLConvertedTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("model", model),
		attribute.String("role", role)))
}

// RecordAliasHit — +1 do gnothective_protocol_alias_hit_total{alias} (issue
// #333 AC3): model poslal akciu pod alias menom a parser ju pred validáciou
// resolvoval. Label alias je bounded uzavretá štvorica
// {invoke,call,call_tool,tool}; neznáma hodnota sa cez ProtocolAliasBounded
// projektuje na "" a observácia sa ZAHODÍ (žiadna nová séria — §2.8
// kardinalita). Metric nemá model/role rozmer (alias je jediná dimenzia).
func (r protocolParseMetric) RecordAliasHit(alias string) {
	if r.m == nil {
		return
	}
	alias = telemetry.ProtocolAliasBounded(alias)
	if alias == "" {
		return
	}
	r.m.ProtocolAliasHitTotal.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("alias", alias)))
}

// RecordUnknownAction — +1 do gnothective_protocol_unknown_action_total{action}
// (požiadavka 2): model poslal neznámu akciu a beh prešiel
// didaktickým repair turnom. Label action prechádza cez
// telemetry.UnknownActionBounded — neznáma hodnota sa projektuje na "other"
// (catch-all, kardinalita §2.8 zostáva 8; žiadny raw modelový reťazec v labeli).
func (r protocolParseMetric) RecordUnknownAction(action string) {
	if r.m == nil {
		return
	}
	r.m.ProtocolUnknownActionTotal.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("action", telemetry.UnknownActionBounded(action))))
}

// RecordDidacticRepairSuccess — +1 do
// gnothective_protocol_didactic_repair_success_total (požiadavka 2)
// repair turn po neznámej akcii vrátil platnú obálku. Success counter bez
// labelov — ratio k unknown_action_total sa počíta v PromQL (§2.8).
func (r protocolParseMetric) RecordDidacticRepairSuccess() {
	if r.m == nil {
		return
	}
	r.m.ProtocolDidacticRepairSuccessTotal.Add(context.Background(), 1)
}

var _ agentloop.ProtocolParseRecorder = protocolParseMetric{}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
