package main

// (review finding D3): loki_label_names handler — introspekcia MEN label
// kľúčov z GET /loki/api/v1/labels (existing LokiQueryClient.Labels, žiadny
// nový klientský kód). Deterministický sorted render; prázdna množina →
// citovateľná prázdna obálka {"text":"0 label names","empty":true}. Offline
// (httptest fake Loki).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// TestMCPToolsRunnerLokiLabelNames_AK3 — AK-3: fake Loki vráti label kľúče
// (nezoradené, s medzerami) → tool vráti neprázdny SORTED zoznam, každý kľúč
// prítomný; tool_call event ok=true.
func TestMCPToolsRunnerLokiLabelNames_AK3(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/loki/api/v1/labels" {
			t.Fatalf("loki path = %q, očakávam /loki/api/v1/labels", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":["pod","app"," namespace "]}`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-label-names",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}

	out, err := r.Run(context.Background(), toolLokiLabelNames, map[string]any{})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	for _, want := range []string{"app", "namespace", "pod"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje kľúč %q:\n%s", want, out)
		}
	}
	ia, in, ip := strings.Index(out, "app"), strings.Index(out, "namespace"), strings.Index(out, "pod")
	if ia >= in || in >= ip {
		t.Fatalf("výstup nie je zoradený (app<namespace<pod):\n%s", out)
	}
	if strings.Contains(out, " namespace ") {
		t.Fatalf("kľúč nebol trimnutý:\n%s", out)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok || e.kv["tool"] != toolLokiLabelNames || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true", e.kv, toolLokiLabelNames)
	}
}

// TestMCPToolsRunnerLokiLabelNames_EmptyCitable — prázdna množina → presná
// citovateľná prázdna obálka (nie prázdny reťazec, nie chyba).
func TestMCPToolsRunnerLokiLabelNames_EmptyCitable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
	}))
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-label-names-empty",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}

	out, err := r.Run(context.Background(), toolLokiLabelNames, map[string]any{})
	if err != nil {
		t.Fatalf("prázdny set nesmie byť chyba: %v", err)
	}
	const want = `{"text":"0 label names","empty":true}`
	if out != want {
		t.Fatalf("empty envelope = %q, očakávam %q", out, want)
	}
}

// TestMCPToolsRunnerLokiLabelNames_LokiError — 500 → honest error (nie tiché
// prázdno).
func TestMCPToolsRunnerLokiLabelNames_LokiError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`boom`))
	}))
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-label-names-err",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}

	if _, err := r.Run(context.Background(), toolLokiLabelNames, map[string]any{}); err == nil {
		t.Fatal("500 → očakávam honest error")
	}
}

// TestMCPToolsRunnerLokiLabelNames_NilClientHonestError — nil klient → honest
// nil-seam error (parita s loki_label_values).
func TestMCPToolsRunnerLokiLabelNames_NilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-label-names-nil"}
	_, err := r.Run(context.Background(), toolLokiLabelNames, map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "observability source not configured") {
		t.Fatalf("nil err = %v, očakávam nil-seam honest error", err)
	}
}

// TestLokiLabelNames_NoArgsContract — args: none: hocijaký kľúč je unknown
// argument s "supported: none" (S1 hard error machinery).
func TestLokiLabelNames_NoArgsContract(t *testing.T) {
	s, ok := tools.NewCatalog().Lookup(toolLokiLabelNames)
	if !ok {
		t.Fatal("loki_label_names: nie je v katalógu")
	}
	if s.Args == nil || len(s.Args) != 0 {
		t.Fatalf("Args = %+v, čakám explicitne prázdne (args: none)", s.Args)
	}
	err := tools.ValidateArgs(s, map[string]any{"label": "app"})
	if err == nil || !strings.Contains(err.Error(), `unknown argument "label"`) || !strings.Contains(err.Error(), "supported: none") {
		t.Fatalf("err = %v, čakám unknown argument + supported: none", err)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
