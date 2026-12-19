// truncation_header_per_tool_test.go — AK-4 (review finding): golden tabuľka
// truncation headeru per bounded renderer. Pre každý nástroj (render vetva)
// platí JEDNA zmluva: pri overflow (viac riadkov než limit) raw obsahuje
// textutil.TailKeepMarkerPrefix; pri under-cap (menej/rovnako) ho NEobsahuje.
// review finding D3: každá bounded vetva nesie aj JSON príznak orezania
// (textutil.TruncationFlagLinePrefix) — pri overflow za hlavičkou, pri
// kompletnom renderi prvý s truncated=false. Uložený dôkaz (limit <= 0) je
// PLNÝ a nesie žiadny z týchto markerov (S5 — loki/prom plný render).
//
// Test je TESTOVÝ only — žiadny nový emitter, žiadna zmena rendererov.
// Vstupom sú deterministické syntetické riadky; každý riadok volá konkrétnu
// render vetvu (alebo jej helper) z produkčného kódu, takže budúci drift
// (napr. renderer prestane používať textutil) test zachytí.
package ingest

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// truncationHeaderRenderer — jedna bounded render vetva: dostane limit a vráti
// presne to, čo ide do raw_result (hlavička + JSON príznak + riadky).
type truncationHeaderRenderer struct {
	tool string
	// source — produkčný call-site (komentár pre audit mapy R4).
	source string
	render func(limit int) string
}

// truncationLines — n deterministických riadkov (obsah nie je predmetom testu).
func truncationLines(prefix string, n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, prefix+"-"+strconv.Itoa(i+1))
	}
	return out
}

// truncationHeaderRenderers — mapovanie AK-4 (research report R4): každý
// bounded renderer, ktorý reálne emituje tail-keep hlavičku.
func truncationHeaderRenderers() []truncationHeaderRenderer {
	return []truncationHeaderRenderer{
		{
			tool:   "loki_query",
			source: "obsquery.go:132 lokiEnvelopeToText (limit > 0) → obsRenderBounded",
			render: func(limit int) string {
				rows := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					rows = append(rows, fmt.Sprintf(`["%d","line-%d"]`, 1725290478000000000+i, i+1))
				}
				raw := `{"status":"success","data":{"result":[{"stream":{},"values":[` + strings.Join(rows, ",") + `]}]}}`
				var env lokiEnvelope
				if err := json.Unmarshal([]byte(raw), &env); err != nil {
					panic(err)
				}
				return lokiEnvelopeToText(env, limit)
			},
		},
		{
			tool:   "prom_query",
			source: "obsquery.go:404 promMatrixToText (limit > 0) → obsRenderBounded",
			render: func(limit int) string {
				rows := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					rows = append(rows, fmt.Sprintf(`[%d,"%d"]`, 1725290478+i, i+1))
				}
				raw := `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"app":"x"},"values":[` + strings.Join(rows, ",") + `]}]}}`
				var env promMatrixEnvelope
				if err := json.Unmarshal([]byte(raw), &env); err != nil {
					panic(err)
				}
				return promMatrixToText(env, limit)
			},
		},
		{
			tool:   "tempo_tags",
			source: "tempo.go:128 TempoClient.Tags → obsRenderBounded",
			// Render vetva je priamo tail-keep nad tagNames (žiadny per-riadok
			// formatter); test volá ten istý helper s tým istým vstupom.
			render: func(limit int) string { return obsRenderBounded(truncationLines("tag", 4), limit) },
		},
		{
			tool:   "tempo_tag_values",
			source: "tempo.go:159 TempoClient.TagValues → obsRenderBounded",
			render: func(limit int) string { return obsRenderBounded(truncationLines("value", 4), limit) },
		},
		{
			tool:   "tempo_trace",
			source: "tempo.go:248 tempoTraceToText → obsRenderBounded",
			render: func(limit int) string {
				spans := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					spans = append(spans, fmt.Sprintf(`{"name":"span-%d","spanId":"%032d","startTimeUnixNano":"%d","endTimeUnixNano":"%d"}`, i+1, i+1, 1725290478000000000+i, 1725290479000000000+i))
				}
				raw := `{"batches":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"svc"}}]},"scopeSpans":[{"spans":[` + strings.Join(spans, ",") + `]}]}]}`
				out, err := tempoTraceToText([]byte(raw), limit)
				if err != nil {
					panic(err)
				}
				return out
			},
		},
		{
			tool:   "tempo_search",
			source: "tempo.go:306 tempoSearchToText → obsRenderBounded",
			render: func(limit int) string {
				traces := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					traces = append(traces, fmt.Sprintf(`{"traceID":"%032d","rootServiceName":"svc","rootTraceName":"trace-%d","startTimeUnixNano":"%d","durationMs":12}`, i+1, i+1, 1725290478000000000+i))
				}
				raw := `{"traces":[` + strings.Join(traces, ",") + `]}`
				out, err := tempoSearchToText([]byte(raw), limit)
				if err != nil {
					panic(err)
				}
				return out
			},
		},
		{
			tool:   "litellm_deployment_health",
			source: "litellm.go:756 liteLLMDeploymentHealthText → RenderBoundedTailFlagJSON (limit > 0)",
			render: func(limit int) string {
				aggs := make(map[liteLLMDeploymentKey]*liteLLMDeploymentAgg, 4)
				for i := 0; i < 4; i++ {
					n := strconv.Itoa(i + 1)
					aggs[liteLLMDeploymentKey{apiBase: "https://dep-" + n + ".example/v1", model: "model-" + n}] = &liteLLMDeploymentAgg{}
				}
				return liteLLMDeploymentHealthText(aggs, "", "", limit)
			},
		},
		{
			tool:   "zabbix_api",
			source: "zabbix.go:455/472 zabbixRenderRows → obsRenderBounded",
			render: func(limit int) string {
				rows := make([]map[string]any, 0, 4)
				for i := 0; i < 4; i++ {
					rows = append(rows, map[string]any{"eventid": strconv.Itoa(i + 1), "name": "problem-" + strconv.Itoa(i+1)})
				}
				return zabbixRenderRows(rows, limit)
			},
		},
		{
			tool:   "gitlab_code_search",
			source: "gitlab.go:197/224/284 → obsRenderBounded",
			render: func(limit int) string {
				lines := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					lines = append(lines, gitLabBlobRow(gitLabBlob{Path: "file-" + strconv.Itoa(i+1) + ".go", Data: "data"}))
				}
				return obsRenderBounded(lines, limit)
			},
		},
		{
			tool:   "harbor_api",
			source: "harbor.go:125/148/171 → obsRenderBounded",
			render: func(limit int) string {
				lines := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					lines = append(lines, harborProjectRow(harborProject{Name: "project-" + strconv.Itoa(i+1), ProjectID: int64(i + 1)}))
				}
				return obsRenderBounded(lines, limit)
			},
		},
		{
			tool:   "argocd_api",
			source: "argocd.go:111 Applications → obsRenderBounded",
			render: func(limit int) string {
				lines := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					lines = append(lines, argoCDAppRow(argoCDApp{Metadata: argoCDMetadata{Name: "app-" + strconv.Itoa(i+1)}}))
				}
				return obsRenderBounded(lines, limit)
			},
		},
		{
			tool:   "litellm_models",
			source: "litellm.go:110 Models → obsRenderBounded",
			render: func(limit int) string {
				lines := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					lines = append(lines, "model-"+strconv.Itoa(i+1))
				}
				return obsRenderBounded(lines, limit)
			},
		},
		{
			tool:   "litellm_logs",
			source: "litellm.go:233 Logs → obsRenderBounded",
			render: func(limit int) string {
				lines := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					lines = append(lines, liteLLMSpendLogLine(liteLLMSpendLog{RequestID: "req-" + strconv.Itoa(i+1), Model: "m"}))
				}
				return obsRenderBounded(lines, limit)
			},
		},
		{
			tool:   "litellm_model_info",
			source: "litellm.go:256 ModelInfo → obsRenderBounded",
			render: func(limit int) string {
				lines := make([]string, 0, 4)
				for i := 0; i < 4; i++ {
					lines = append(lines, liteLLMModelInfoLine(liteLLMModelInfo{ModelName: "model-" + strconv.Itoa(i+1)}))
				}
				return obsRenderBounded(lines, limit)
			},
		},
	}
}

// TestTruncationHeaderPerTool — AK-4: header IFF overflow. Overflow = 4 riadky
// pri limite 2 (hlavička + posledné 2); under-cap = 4 riadky pri limite 10
// (žiadna hlavička). Test pokrýva všetky bounded render vetvy R4 mapy okrem
// cmd adaptérov (tie pokrýva cmd/gnothective/truncation_header_per_tool_test.go).
func TestTruncationHeaderPerTool(t *testing.T) {
	for _, tc := range truncationHeaderRenderers() {
		t.Run(tc.tool, func(t *testing.T) {
			overflow := tc.render(2)
			if !strings.HasPrefix(overflow, textutil.TailKeepMarkerPrefix) {
				t.Fatalf("%s (%s): overflow raw nemá tail-keep hlavičku:\n%s", tc.tool, tc.source, overflow)
			}
			if !textutil.TailKeepTruncated(overflow) {
				t.Fatalf("%s: TailKeepTruncated=false pri overflow", tc.tool)
			}
			if !strings.Contains(overflow, textutil.TruncationFlagLinePrefix) {
				t.Fatalf("%s (%s): bounded vetva nemá JSON príznak orezania (issue #253 D3):\n%s", tc.tool, tc.source, overflow)
			}
			under := tc.render(10)
			if strings.HasPrefix(under, textutil.TailKeepMarkerPrefix) {
				t.Fatalf("%s (%s): under-cap raw nesmie mať hlavičku:\n%s", tc.tool, tc.source, under)
			}
			if textutil.TailKeepTruncated(under) {
				t.Fatalf("%s: TailKeepTruncated=true pri under-cap", tc.tool)
			}
			if !strings.Contains(under, textutil.TruncationFlagLinePrefix) {
				t.Fatalf("%s: kompletný bounded render nemá príznak (truncated=false):\n%s", tc.tool, under)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
