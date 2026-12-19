// (D3) — cmd adaptér protocolParseMetric wiring test. Overuje, že
// agentloop.ProtocolParseRecorder adaptér pripočíta do kontraktových counterov
// gnothective_protocol_parse_failed_total{model,role,class} a
// gnothective_protocol_xml_converted_total{model,role} s bounded labelmi, že
// neznáma class sa projektuje na malformed_json (kardinalita §2.8) a že nil
// Metrics = tichý no-op (nil-seam kultúra). Issue #332 (AC2) pridáva
// gnothective_protocol_dsml_converted_total{model,role} (mirror XML).
// Rovnaký vzor ako llm_empty_output_adapter_test.go / so_envelope_adapter_test.go.
package main

import (
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestProtocolParseMetricCountsBoundedLabels — tri failure observácie (dve
// prirodzené class + jedna neznáma → bounded malformed_json) a dve XML
// konverzie; série nesú presne bounded labely, žiadne investigation ID.
func TestProtocolParseMetricCountsBoundedLabels(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("issue330-protocol-metric-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	rec := newProtocolParseMetric(m)

	rec.RecordParseFailed(t.Context(), "deepseek-v4.1-flash", "lead", agentloop.ProtocolParseClassFreeText)
	rec.RecordParseFailed(t.Context(), "deepseek-v4.1-flash", "lead", agentloop.ProtocolParseClassTruncated)
	// Neznáma class z emitenta NESMIE rozšíriť kardinalitu — projekcia na
	// bounded malformed_json.
	rec.RecordParseFailed(t.Context(), "deepseek-v4.1-flash", "lead", "novel_free_text_class")

	rec.RecordXMLConverted(t.Context(), "deepseek-v4.1-flash", "lead")
	rec.RecordXMLConverted(t.Context(), "deepseek-v4.1-flash", "lead")

	// (AC2): DSML→envelope konverzia — success counter s bounded
	// model+role labelmi (bez class), nezávislý od XML counteru.
	rec.RecordDSMLConverted(t.Context(), "deepseek-v4.1-flash", "search")

	// (AC3): alias resolve pred validáciou — bounded label alias
	// (uzavretá štvorica invoke|call|call_tool|tool). Neznáma hodnota sa
	// zahodí (žiadna nová séria — §2.8 kardinalita).
	rec.RecordAliasHit(telemetry.ProtocolAliasInvoke)
	rec.RecordAliasHit(telemetry.ProtocolAliasCallTool)
	rec.RecordAliasHit("novel_alias")

	// (požiadavka 2 / AC2): neznáma akcia s didaktickým repair
	// turnom — bounded label memory_write, catch-all "other" pre ľubovoľné iné
	// (aj prázdne) meno; didactic-success counter je bez labelov.
	rec.RecordUnknownAction(telemetry.UnknownActionMemoryWrite)
	rec.RecordUnknownAction("florb")
	rec.RecordUnknownAction("")
	rec.RecordDidacticRepairSuccess()
	rec.RecordDidacticRepairSuccess()

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	wantClasses := map[string]bool{"free_text": true, "truncated": true, "malformed_json": true}
	wantAliases := map[string]bool{telemetry.ProtocolAliasInvoke: true, telemetry.ProtocolAliasCallTool: true}
	wantUnknown := map[string]bool{telemetry.UnknownActionMemoryWrite: true, telemetry.UnknownActionOther: true}
	seenFailed := 0
	seenConverted := 0
	seenDSML := 0
	seenAlias := 0
	seenUnknown := 0
	seenDidactic := 0
	var failedTotal, convertedTotal, dsmlTotal, aliasTotal, unknownTotal, didacticTotal int64
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			switch met.Name {
			case telemetry.MetricProtocolParseFailedTotal:
				sum, ok := met.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("%s dátový typ %T, očakávam Sum[int64] (counter)", met.Name, met.Data)
				}
				if len(sum.DataPoints) != 3 {
					t.Fatalf("%s: %d sérií, čakám 3 (free_text, truncated, bounded malformed_json)", met.Name, len(sum.DataPoints))
				}
				for _, dp := range sum.DataPoints {
					if n := dp.Attributes.Len(); n != 3 {
						t.Fatalf("%s: %d atribútov, čakám 3 (model,role,class) — §2.8 kardinalita", met.Name, n)
					}
					mv, ok := dp.Attributes.Value(attribute.Key("model"))
					if !ok || mv.AsString() != "deepseek-v4.1-flash" {
						t.Fatalf("%s: model label = %q", met.Name, mv.AsString())
					}
					rv, ok := dp.Attributes.Value(attribute.Key("role"))
					if !ok || rv.AsString() != "lead" {
						t.Fatalf("%s: role label = %q", met.Name, rv.AsString())
					}
					cv, ok := dp.Attributes.Value(attribute.Key("class"))
					if !ok {
						t.Fatalf("%s: chýba label class", met.Name)
					}
					cls := cv.AsString()
					if !wantClasses[cls] {
						t.Fatalf("%s: class = %q mimo bounded trojice {free_text,malformed_json,truncated}", met.Name, cls)
					}
					delete(wantClasses, cls)
					failedTotal += dp.Value
					seenFailed++
				}
			case telemetry.MetricProtocolXMLConvertedTotal:
				sum, ok := met.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("%s dátový typ %T, očakávam Sum[int64] (counter)", met.Name, met.Data)
				}
				if len(sum.DataPoints) != 1 {
					t.Fatalf("%s: %d sérií, čakám práve 1 (rovnaké labely)", met.Name, len(sum.DataPoints))
				}
				if n := sum.DataPoints[0].Attributes.Len(); n != 2 {
					t.Fatalf("%s: %d atribútov, čakám 2 (model,role) — XML konverzia nemá class", met.Name, n)
				}
				convertedTotal += sum.DataPoints[0].Value
				seenConverted++
			case telemetry.MetricProtocolDSMLConvertedTotal:
				sum, ok := met.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("%s dátový typ %T, očakávam Sum[int64] (counter)", met.Name, met.Data)
				}
				if len(sum.DataPoints) != 1 {
					t.Fatalf("%s: %d sérií, čakám práve 1 (rovnaké labely)", met.Name, len(sum.DataPoints))
				}
				if n := sum.DataPoints[0].Attributes.Len(); n != 2 {
					t.Fatalf("%s: %d atribútov, čakám 2 (model,role) — DSML konverzia nemá class", met.Name, n)
				}
				dsmlTotal += sum.DataPoints[0].Value
				seenDSML++
			case telemetry.MetricProtocolAliasHitTotal:
				sum, ok := met.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("%s dátový typ %T, očakávam Sum[int64] (counter)", met.Name, met.Data)
				}
				if len(sum.DataPoints) != 2 {
					t.Fatalf("%s: %d sérií, čakám 2 (invoke, call_tool; novel_alias zahodený)", met.Name, len(sum.DataPoints))
				}
				for _, dp := range sum.DataPoints {
					if n := dp.Attributes.Len(); n != 1 {
						t.Fatalf("%s: %d atribútov, čakám 1 (alias) — §2.8 kardinalita", met.Name, n)
					}
					av, ok := dp.Attributes.Value(attribute.Key("alias"))
					if !ok {
						t.Fatalf("%s: chýba label alias", met.Name)
					}
					alias := av.AsString()
					if alias != telemetry.ProtocolAliasInvoke && alias != telemetry.ProtocolAliasCallTool {
						t.Fatalf("%s: alias = %q mimo bounded štvorice {invoke,call,call_tool,tool}", met.Name, alias)
					}
					delete(wantAliases, alias)
					aliasTotal += dp.Value
					seenAlias++
				}
			case telemetry.MetricProtocolUnknownActionTotal:
				sum, ok := met.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("%s dátový typ %T, očakávam Sum[int64] (counter)", met.Name, met.Data)
				}
				if len(sum.DataPoints) != 2 {
					t.Fatalf("%s: %d sérií, čakám 2 (memory_write, other; florb aj prázdne meno → other)", met.Name, len(sum.DataPoints))
				}
				for _, dp := range sum.DataPoints {
					if n := dp.Attributes.Len(); n != 1 {
						t.Fatalf("%s: %d atribútov, čakám 1 (action) — §2.8 kardinalita", met.Name, n)
					}
					av, ok := dp.Attributes.Value(attribute.Key("action"))
					if !ok {
						t.Fatalf("%s: chýba label action", met.Name)
					}
					action := av.AsString()
					if action != telemetry.UnknownActionMemoryWrite && action != telemetry.UnknownActionOther {
						t.Fatalf("%s: action = %q mimo bounded množine {memory_write,remember,note,other,+kanonické}", met.Name, action)
					}
					delete(wantUnknown, action)
					unknownTotal += dp.Value
					seenUnknown++
				}
			case telemetry.MetricProtocolDidacticRepairSuccessTotal:
				sum, ok := met.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("%s dátový typ %T, očakávam Sum[int64] (counter)", met.Name, met.Data)
				}
				if len(sum.DataPoints) != 1 {
					t.Fatalf("%s: %d sérií, čakám práve 1 (success counter bez labelov)", met.Name, len(sum.DataPoints))
				}
				if n := sum.DataPoints[0].Attributes.Len(); n != 0 {
					t.Fatalf("%s: %d atribútov, čakám 0 (bez labelov)", met.Name, n)
				}
				didacticTotal += sum.DataPoints[0].Value
				seenDidactic++
			}
		}
	}
	if failedTotal != 3 {
		t.Fatalf("protocol_parse_failed_total = %v, očakávam 3", failedTotal)
	}
	if convertedTotal != 2 {
		t.Fatalf("protocol_xml_converted_total = %v, očakávam 2", convertedTotal)
	}
	if seenFailed != 3 || len(wantClasses) != 0 {
		t.Fatalf("parse_failed série = %d, chýbajúce class = %v", seenFailed, wantClasses)
	}
	if seenConverted != 1 {
		t.Fatalf("xml_converted série = %d, čakám 1", seenConverted)
	}
	if dsmlTotal != 1 {
		t.Fatalf("protocol_dsml_converted_total = %v, očakávam 1 (#332 AC2)", dsmlTotal)
	}
	if seenDSML != 1 {
		t.Fatalf("dsml_converted série = %d, čakám 1", seenDSML)
	}
	if aliasTotal != 2 || seenAlias != 2 || len(wantAliases) != 0 {
		t.Fatalf("protocol_alias_hit_total = %v (série %d, chýbajúce %v), čakám 2 (#333 AC3)",
			aliasTotal, seenAlias, wantAliases)
	}
	if unknownTotal != 3 || seenUnknown != 2 || len(wantUnknown) != 0 {
		t.Fatalf("protocol_unknown_action_total = %v (série %d, chýbajúce %v), čakám 3 (#333 požiadavka 2)",
			unknownTotal, seenUnknown, wantUnknown)
	}
	if didacticTotal != 2 || seenDidactic != 1 {
		t.Fatalf("protocol_didactic_repair_success_total = %v (série %d), čakám 2 (#333 požiadavka 2)",
			didacticTotal, seenDidactic)
	}

	// nil metrika = TICHO, nie panic (nil-seam kultúra).
	protocolParseMetric{}.RecordParseFailed(t.Context(), "m", "lead", agentloop.ProtocolParseClassFreeText)
	protocolParseMetric{}.RecordXMLConverted(t.Context(), "m", "lead")
	protocolParseMetric{}.RecordDSMLConverted(t.Context(), "m", "lead")
	protocolParseMetric{}.RecordAliasHit(telemetry.ProtocolAliasInvoke)
	protocolParseMetric{}.RecordUnknownAction(telemetry.UnknownActionMemoryWrite)
	protocolParseMetric{}.RecordDidacticRepairSuccess()
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
