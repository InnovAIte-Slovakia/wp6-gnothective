package main

// (review finding D2): litellm_api handler mcpToolsRunnera — resource enum
// {metrics,logs,model_info,health} (REQUIRED) + limit; starý action kontrakt
// (models|health|liveliness) je ZRUŠENÝ (issue enum WINS — action je odteraz
// unknown arg → hard error cez ValidateArgs, viď tools/args_test.go).
// Endpointy: /metrics (text), /spend/logs/v2 (JSON array, 24h okno),
// /model/info (JSON data[]), /health (existujúci single-shot). Offline
// (httptest fake LiteLLM, žiadna sieť).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// litellmResourceServer — httptest server s DISTINCT payloadom na každom
// resource endpointe (AK-2: 3 resource → 3 odlišné odpovede).
func litellmResourceServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("# HELP litellm_requests_total total\nlitellm_requests_total 42\n"))
		case "/spend/logs/v2":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"request_id":"req-A","model":"glm-5.3-flash","spend":0.5,"total_tokens":10,"startTime":"2026-10-19T04:00:00Z"}]`))
		case "/model/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"model_name":"glm-5.3-flash","model_info":{"id":"glm-5.3-flash","mode":"chat"}}]}`))
		case "/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"healthy_endpoints":[{"model":"glm-5.3-flash"}],"unhealthy_endpoints":[],"healthy_count":1,"unhealthy_count":0}`))
		default:
			t.Fatalf("neočakávaná litellm cesta %q", r.URL.Path)
		}
	}))
}

func litellmRunnerFor(srv *httptest.Server) *mcpToolsRunner {
	return &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-litellm-d2",
		litellmObs: ingest.NewLiteLLMClient(srv.URL, "sk-dummy", nil)}
}

// TestMCPToolsRunnerLiteLLMResourceDistinctResponses — AK-2 regresia: 3
// resource {metrics,logs,model_info} → 3 ODLIŠNÉ neprázdne odpovede; health
// je štvrtá odlišná (pairwise different).
func TestMCPToolsRunnerLiteLLMResourceDistinctResponses(t *testing.T) {
	srv := litellmResourceServer(t)
	defer srv.Close()
	r := litellmRunnerFor(srv)

	got := make(map[string]string, 4)
	for _, resource := range []string{"metrics", "logs", "model_info", "health"} {
		out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": resource})
		if err != nil {
			t.Fatalf("resource=%s: %v", resource, err)
		}
		if strings.TrimSpace(out) == "" {
			t.Fatalf("resource=%s: prázdny výstup", resource)
		}
		got[resource] = out
	}
	resources := []string{"metrics", "logs", "model_info", "health"}
	for i, a := range resources {
		for _, b := range resources[i+1:] {
			if got[a] == got[b] {
				t.Fatalf("resource %s a %s vrátili IDENTICKÚ odpoveď %q (AK-2 fail)", a, b, got[a])
			}
		}
	}
	// Obsahová kontrola (nie len vzájomná odlišnosť).
	for resource, want := range map[string]string{
		"metrics":    "litellm_requests_total 42",
		"logs":       "req-A",
		"model_info": "mode=chat",
		"health":     "healthy=1 unhealthy=0",
	} {
		if !strings.Contains(got[resource], want) {
			t.Fatalf("resource=%s výstup neobsahuje %q:\n%s", resource, want, got[resource])
		}
	}
}

// TestMCPToolsRunnerLiteLLMModelInfoRoutes — resource=model_info → GET
// /model/info s Bearer kľúčom + tool_call event.
func TestMCPToolsRunnerLiteLLMModelInfoRoutes(t *testing.T) {
	srv := litellmResourceServer(t)
	defer srv.Close()
	cl := &captureLogger{}
	r := litellmRunnerFor(srv)
	r.log = cl

	result, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "model_info"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "glm-5.3-flash") {
		t.Fatalf("result neobsahuje model_name:\n%s", result)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre litellm_api")
	}
	if e.kv["tool"] != toolLiteLLMApi || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-litellm-d2" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-litellm-d2", e.kv, toolLiteLLMApi)
	}
}

// TestMCPToolsRunnerLiteLLMHealthRoutes — resource=health → GET /health
// (counts + unhealthy endpoint mená v kompaktnom výstupe).
func TestMCPToolsRunnerLiteLLMHealthRoutes(t *testing.T) {
	srv := litellmResourceServer(t)
	defer srv.Close()
	cl := &captureLogger{}
	r := litellmRunnerFor(srv)
	r.log = cl

	result, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "health"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "healthy=1 unhealthy=0") {
		t.Fatalf("result neobsahuje counts:\n%s", result)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerLiteLLMResourceEnumRejectsUnknown — neznáma resource
// HODNOTA (vrátane starého liveliness) → enum error menujúci 4 hodnoty.
func TestMCPToolsRunnerLiteLLMResourceEnumRejectsUnknown(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-litellm-enum",
		litellmObs: ingest.NewLiteLLMClient("http://127.0.0.1:1", "", nil)}
	for _, bad := range []string{"bananas", "liveliness", "models"} {
		_, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": bad})
		if err == nil {
			t.Fatalf("resource=%q → očakávam enum chybu", bad)
		}
		for _, want := range []string{bad, "metrics|logs|model_info|health"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("resource=%q err = %q, očakávam obsahovať %q", bad, err.Error(), want)
			}
		}
	}
}

// TestMCPToolsRunnerLiteLLMResourceRequired — chýbajúci resource → required
// error pred akýmkoľvek HTTP callom.
func TestMCPToolsRunnerLiteLLMResourceRequired(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-litellm-req",
		litellmObs: ingest.NewLiteLLMClient("http://127.0.0.1:1", "", nil)}
	_, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{})
	if err == nil {
		t.Fatal("chýbajúci resource → očakávam chybu")
	}
	for _, want := range []string{"resource", "required"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestMCPToolsRunnerLiteLLMNilClientHonestError — nil litellm klient → honest
// nil-seam error per-tool pinned tvarom ("litellm source not configured"),
// NIE panic (nil check je pred handlerom, preto resource nehrá rolu).
func TestMCPToolsRunnerLiteLLMNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-litellmnil"}
	_, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "health"})
	if err == nil {
		t.Fatal("nil klient → očakávam honest error")
	}
	const want = "litellm source not configured (nil client); litellm_api"
	if err.Error() != want {
		t.Fatalf("nil err = %q, očakávam %q", err.Error(), want)
	}
}

// TestLiteLLMForEmptyNil — prázdna/blank baseURL → nil klient (nil-seam;
// LITELLM_BASE_URL má default, takže sa sem dostane len explicitným
// blank-nutím env); neprázdna → klient (kľúč je nepovinný na transporte).
func TestLiteLLMForEmptyNil(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		if got := litellmFor(blank, "sk"); got != nil {
			t.Fatalf("litellmFor(%q) = %v, očakávam nil", blank, got)
		}
	}
	if got := litellmFor("https://litellm.example.com", "sk-dummy"); got == nil {
		t.Fatal("neprázdna baseURL → očakávam klienta")
	}
}

// TestLiteLLMStaticAdvertisementNotEnvGated — S4b: litellm_api je
// STATICKY inzerovaný (LITELLM_BASE_URL má default → klient vzniká defaultne,
// parita s tempo/orbit), NIE env-gated — klient litellm v envGated množine
// nefiguruje (envGatedToolClientsConfigured s litellmObs ≠ nil → bez mien),
// a handledToolsForRun ho vracia aj s nil configuredEnvGated.
func TestLiteLLMStaticAdvertisementNotEnvGated(t *testing.T) {
	e := &investigationExecutor{}
	e.litellmObs = ingest.NewLiteLLMClient("http://litellm.test", "", nil)
	if got := e.envGatedToolClientsConfigured(); len(got) != 0 {
		t.Fatalf("litellm sa objavil v env-gated množine %v (má byť statický)", got)
	}
	got := handledToolsForRun(tools.NewCatalog(), nil, nil)
	if !slices.Contains(got, toolLiteLLMApi) {
		t.Fatalf("litellm_api chýba v handledToolsForRun s nil env-gated: %v", got)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
