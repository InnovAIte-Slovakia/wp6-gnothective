// requirement deliverable 4 — wiring tokenovej spotreby modelu do metriky.
// wiring-only test (rovnaký vzor ako TestVerifierVerdictMetricCountsPerVerdict):
// adaptér tokenUsageMetric (agentloop.TokenUsageRecorder nad framework counterom
// gen_ai_client_token_usage_total) emitne na každý úspešný LLM call DVE inkrementy
// — token_type=input a token_type=output; labely model + token_type sú bounded
// (§2.8 kardinalita: modelconfig reťazce × {input,output}, žiadne cluster ID).
package main

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestTokenUsageMetricCountsPerModelAndType — framework counter
// gen_ai_client_token_usage_total je kontraktový (GenAI semconv, requirement D4) a
// MUSÍ mať labely model + token_type ∈ {input,output} (bounded). Každý call →
// dve série (input + output); model je identita modelu reportovaná LLM klientom.
// Sčítanie po labeloch: dva modely × dva typy sa nelíšia do jednej série (žiadna
// cluster-kardinalita, §2.8; telemetry nesmie importovať agentloop — one-way seam).
func TestTokenUsageMetricCountsPerModelAndType(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	m, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	rec := newTokenUsageMetric(m)

	// glm-4.5: dva call → input 100+100=200, output 50+50=100. deepseek-v3:
	// iný model → vlastné série (nie zliate s glm, §2.8 kardinalita).
	rec.RecordTokens(t.Context(), "glm-4.5", 100, 50)
	rec.RecordTokens(t.Context(), "glm-4.5", 100, 50)
	rec.RecordTokens(t.Context(), "deepseek-v3", 7, 3)

	ex := parseExposition(t, tgt.scrape(t))
	if typ, ok := ex.familyType(telemetry.MetricGenAITokenUsageTotal); !ok {
		t.Fatalf("chýba framework counter, scrape obsahuje %v", ex.familyNames())
	} else if typ != "counter" {
		t.Errorf("druh family = %q, chcem counter", typ)
	}
	in := map[string]float64{}
	out := map[string]float64{}
	for _, s := range ex.samplesNamed(telemetry.MetricGenAITokenUsageTotal) {
		switch s.labels["token_type"] {
		case "input":
			in[s.labels["model"]] += s.value
		case "output":
			out[s.labels["model"]] += s.value
		}
	}
	if in["glm-4.5"] != 200 || out["glm-4.5"] != 100 {
		t.Errorf("glm-4.5: input=%v output=%v, chcem input=200 output=100", in["glm-4.5"], out["glm-4.5"])
	}
	if in["deepseek-v3"] != 7 || out["deepseek-v3"] != 3 {
		t.Errorf("deepseek-v3: input=%v output=%v, chcem input=7 output=3", in["deepseek-v3"], out["deepseek-v3"])
	}

	// nil metrika = TICHO, nie panic: agentloop musí bežať aj keď metrika nie je
	// zainštalovaná (nil-seam kultúra; LLM volania ostávajú behavior-preserving).
	newTokenUsageMetric(nil).RecordTokens(t.Context(), "glm-4.5", 1, 1)
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
