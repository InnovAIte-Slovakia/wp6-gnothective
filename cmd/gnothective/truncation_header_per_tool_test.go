// truncation_header_per_tool_test.go — AK-4 (review finding)
// cmd-adaptérová časť golden tabuľky truncation headeru. Ingest bounded
// renderery pokrýva internal/core/ingest/truncation_header_per_tool_test.go;
// tu sú tri render vetvy, ktoré žijú v cmd adaptéri:
//   - litellm_api resource=metrics → renderLiteLLMMetrics,
//   - loki_label_values → textutil.RenderBoundedTail(values, 100),
//   - loki_label_names  → textutil.RenderBoundedTail(names, 100).
//
// Label nástroje idú cez REÁLNY mcpToolsRunner + fake Loki (httptest), takže
// test meria produkčnú cestu, nie kopiu výrazu. Test-only — žiadny nový
// emitter.
package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// truncationCmdValues — n jednoznačných hodnôt pre label render.
func truncationCmdValues(prefix string, n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, prefix+"-"+strconv.Itoa(i+1))
	}
	return out
}

// runLabelTool — spustí label handler proti fake Loki s n hodnotami
// (path = produkčná Loki discovery cesta).
func runLabelTool(t *testing.T, tool, path, prefix string, n int) string {
	t.Helper()
	vals := truncationCmdValues(prefix, n)
	quoted := make([]string, 0, len(vals))
	for _, v := range vals {
		quoted = append(quoted, strconv.Quote(v))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("loki path = %q, očakávam %q", r.URL.Path, path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":[` + strings.Join(quoted, ",") + `]}`))
	}))
	defer srv.Close()

	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-ak4-header",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}
	args := map[string]any{}
	if tool == toolLokiLabelValues {
		args["label"] = "pod"
	}
	out, err := r.Run(context.Background(), tool, args)
	if err != nil {
		t.Fatalf("%s Run: %v", tool, err)
	}
	return out
}

// TestTruncationHeaderPerToolCmdAdapters — AK-4: header IFF overflow pre
// cmd-adaptérové render vetvy. Overflow = 101 hodnôt pri cap 100; under-cap =
// 3 hodnoty. litellm metrics limit je parameter (2 vs 10).
func TestTruncationHeaderPerToolCmdAdapters(t *testing.T) {
	t.Run("litellm_api_metrics", func(t *testing.T) {
		raw := strings.Join(truncationCmdValues("metric", 4), "\n")
		overflow := renderLiteLLMMetrics(raw, 2)
		if !strings.HasPrefix(overflow, textutil.TailKeepMarkerPrefix) {
			t.Fatalf("metrics overflow nemá hlavičku:\n%s", overflow)
		}
		under := renderLiteLLMMetrics(raw, 10)
		if strings.HasPrefix(under, textutil.TailKeepMarkerPrefix) {
			t.Fatalf("metrics under-cap nesmie mať hlavičku:\n%s", under)
		}
	})

	for _, tc := range []struct {
		tool, path, prefix string
	}{
		{tool: toolLokiLabelValues, path: "/loki/api/v1/label/pod/values", prefix: "value"},
		{tool: toolLokiLabelNames, path: "/loki/api/v1/labels", prefix: "label"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			overflow := runLabelTool(t, tc.tool, tc.path, tc.prefix, obsQueryArgDefaultLimit+1)
			if !strings.HasPrefix(overflow, textutil.TailKeepMarkerPrefix) {
				t.Fatalf("%s overflow nemá hlavičku:\n%s", tc.tool, overflow)
			}
			if !textutil.TailKeepTruncated(overflow) {
				t.Fatalf("%s: TailKeepTruncated=false pri overflow", tc.tool)
			}
			under := runLabelTool(t, tc.tool, tc.path, tc.prefix, 3)
			if strings.HasPrefix(under, textutil.TailKeepMarkerPrefix) {
				t.Fatalf("%s under-cap nesmie mať hlavičku:\n%s", tc.tool, under)
			}
			if textutil.TailKeepTruncated(under) {
				t.Fatalf("%s: TailKeepTruncated=true pri under-cap", tc.tool)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
