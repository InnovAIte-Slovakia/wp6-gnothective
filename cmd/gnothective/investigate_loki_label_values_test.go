package main

// requirement S3: loki_label_values handler mcpToolsRunnera — routing
// (GET /loki/api/v1/label/<name>/values cez zdieľaný lokiObs klient), nil-seam
// honest error, arg kontrakt (label required non-empty), prázdna množina →
// citovateľná prázdna forma "label <L> has no values" (requirement S-C
// trieda V), tool_call event {tool, ok, investigation_id}. Offline (httptest
// fake Loki, žiadna sieť).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// TestMCPToolsRunnerLokiLabelValuesRoutes — loki_label_values →
// LokiQueryClient.LabelValues (httptest fake Loki; presná cesta + obálka
// {"status","data"}) + tool_call event.
func TestMCPToolsRunnerLokiLabelValuesRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/loki/api/v1/label/service_name/values" {
			t.Fatalf("loki path = %q, očakávam /loki/api/v1/label/service_name/values", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":["litellm","gitaly","ethical-monitor"]}`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-llv",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}

	result, err := r.Run(context.Background(), toolLokiLabelValues, map[string]any{"label": "service_name"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	for _, want := range []string{"litellm", "gitaly", "ethical-monitor"} {
		if !strings.Contains(result, want) {
			t.Fatalf("result = %q, očakávam hodnotu %q", result, want)
		}
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre loki_label_values")
	}
	if e.kv["tool"] != toolLokiLabelValues || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-llv" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-llv", e.kv, toolLokiLabelValues)
	}
}

// TestMCPToolsRunnerLokiLabelValuesEmptyCitableForm — prázdna množina hodnôt
// (Loki "null"/[]) je legitímny stav → od S-C (requirement, trieda V)
// citovateľná prázdna forma {"text":"label <L> has no values","empty":true}
// (nie holé prázdno); neprázdny výstup ostáva plain zoznamom bez obálky.
func TestMCPToolsRunnerLokiLabelValuesEmptyCitableForm(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-empty",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}

	result, err := r.Run(context.Background(), toolLokiLabelValues, map[string]any{"label": "namespace"})
	if err != nil {
		t.Fatalf("prázdna množina musí byť prázdny výsledok, nie chyba: %v", err)
	}
	const want = `{"text":"label namespace has no values","empty":true}`
	if result != want {
		t.Fatalf("result = %q, očakávam citovateľnú formu %q", result, want)
	}
	if !citation.IsCitableEmpty([]byte(result)) {
		t.Fatal("forma musí byť citovateľná (IsCitableEmpty, S-C trieda V)")
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v, očakávam ok=true", e.kv)
	}

	// Neprázdny negatív: hodnoty ostávajú plain zoznamom (žiadna obálka) —
	// pokrýva ho routing test vyššie; tu explicitne kontrolujeme tvar.
	srvNE := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":["litellm"]}`))
	}))
	defer srvNE.Close()
	rne := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-ne",
		lokiObs: ingest.NewLokiQueryClient(srvNE.URL, nil)}
	out, err := rne.Run(context.Background(), toolLokiLabelValues, map[string]any{"label": "service_name"})
	if err != nil {
		t.Fatalf("Run (neprázdny): %v", err)
	}
	if out != "litellm" || citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("neprázdny výstup = %q, očakávam plain zoznam bez obálky", out)
	}
}

// TestMCPToolsRunnerLokiLabelValuesArgs — label required non-empty; chyba
// menuje key (honest error, house idiom), pred akýmkoľvek HTTP callom.
func TestMCPToolsRunnerLokiLabelValuesArgs(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-llv-args",
		lokiObs: ingest.NewLokiQueryClient("http://127.0.0.1:1", nil)}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"missing label", map[string]any{}},
		{"empty label", map[string]any{"label": "   "}},
		{"non-string label", map[string]any{"label": float64(7)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.Run(context.Background(), toolLokiLabelValues, tc.args); err == nil {
				t.Fatalf("očakávam chybu pre %s", tc.name)
			} else if !strings.Contains(err.Error(), "label") {
				t.Fatalf("err = %q, očakávam obsahovať \"label\"", err.Error())
			}
		})
	}
}

// TestMCPToolsRunnerLokiLabelValuesErrorPassthrough — HTTP 500 → honest chyba
// (nezmenená z ingest vrstvy, tvar runObsQuery — žiadne tiché spolknutie) +
// tool_call event ok=false.
func TestMCPToolsRunnerLokiLabelValuesErrorPassthrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-llv-err",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}

	if _, err := r.Run(context.Background(), toolLokiLabelValues, map[string]any{"label": "service_name"}); err == nil {
		t.Fatal("HTTP 500 → očakávam honest error")
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != false {
		t.Fatalf("tool_call kv = %v, očakávam ok=false", e.kv)
	}
}

// TestMCPToolsRunnerLokiLabelValuesNilClientHonestError — nil loki klient →
// honest nil-seam error (parita s loki_query/prom_query/tempo), NIE panic.
func TestMCPToolsRunnerLokiLabelValuesNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-llv-nil"}
	_, err := r.Run(context.Background(), toolLokiLabelValues, map[string]any{"label": "service_name"})
	if err == nil {
		t.Fatal("nil klient → očakávam honest error")
	}
	want := "observability source not configured (nil client); loki_label_values"
	if err.Error() != want {
		t.Fatalf("nil err = %q, očakávam %q", err.Error(), want)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
