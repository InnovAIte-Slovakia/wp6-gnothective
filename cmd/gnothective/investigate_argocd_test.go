package main

// requirement S4a: argocd_api handler mcpToolsRunnera — routing na
// ingest.ArgoCDClient (reálne cesty /api/v1/applications[/{name}], direct
// Bearer token per frozen-spec v2 #6 — ŽIADNY session POST), nil-seam honest
// error ("argocd source not configured (nil client)"), arg kontrakt (voliteľný
// application; prítomný → detail), env-gated advertisement (nil klient →
// nástroj sa NEinzeruje, AK-7) a tool_call event {tool, ok, investigation_id}.
// Offline (httptest fake ArgoCD, žiadna sieť).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// argoCDHandlerApplicationsJSON — live-shape list odpoveď (items obálka).
const argoCDHandlerApplicationsJSON = `{
  "metadata": {"resourceVersion": "1"},
  "items": [
    {"metadata": {"name": "ashlin-gnothective"},
     "status": {"sync": {"status": "Synced", "revision": "abc1234"},
                "health": {"status": "Healthy"}}}
  ]
}`

// TestMCPToolsRunnerArgoCDApplicationsRoutes — argocd_api bez application →
// GET /api/v1/applications s Bearer tokenom, kompaktný bounded výstup +
// tool_call event.
func TestMCPToolsRunnerArgoCDApplicationsRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/applications" {
			t.Fatalf("argocd path = %q, očakávam /api/v1/applications", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok-dummy" {
			t.Fatalf("Authorization = %q, očakávam Bearer tok-dummy (direct token)", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(argoCDHandlerApplicationsJSON))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-argo",
		argocdObs: ingest.NewArgoCDClient(srv.URL, "tok-dummy", nil)}

	result, err := r.Run(context.Background(), toolArgoCDApi, map[string]any{})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "ashlin-gnothective | sync=Synced | health=Healthy | rev=abc1234") {
		t.Fatalf("result neobsahuje očakávaný riadok:\n%s", result)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre argocd_api")
	}
	if e.kv["tool"] != toolArgoCDApi || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-argo" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-argo", e.kv, toolArgoCDApi)
	}
}

// TestMCPToolsRunnerArgoCDApplicationDetailRoutes — application (non-empty) →
// detail GET /api/v1/applications/{name}; detail odpoveď je single objekt.
func TestMCPToolsRunnerArgoCDApplicationDetailRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/applications/ashlin-gnothective" {
			t.Fatalf("argocd path = %q, očakávam /api/v1/applications/ashlin-gnothective", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
		  "metadata": {"name": "ashlin-gnothective"},
		  "status": {"sync": {"status": "OutOfSync", "revision": "def5678"},
		             "health": {"status": "Degraded"}}
		}`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-argod",
		argocdObs: ingest.NewArgoCDClient(srv.URL, "tok-dummy", nil)}

	result, err := r.Run(context.Background(), toolArgoCDApi, map[string]any{"application": "ashlin-gnothective"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "ashlin-gnothective | sync=OutOfSync | health=Degraded | rev=def5678") {
		t.Fatalf("result neobsahuje očakávaný detail riadok:\n%s", result)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerArgoCDArgs — arg kontrakt pred akýmkoľvek HTTP callom:
// nečíselný application typ = invalid (menuje key); chýbajúci application je
// validný (list mód).
func TestMCPToolsRunnerArgoCDArgs(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-argoargs",
		argocdObs: ingest.NewArgoCDClient("http://127.0.0.1:1", "", nil)}
	_, err := r.Run(context.Background(), toolArgoCDApi, map[string]any{"application": 42})
	if err == nil {
		t.Fatal("nečíselný application → očakávam chybu")
	}
	if !strings.Contains(err.Error(), "application") {
		t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), "application")
	}
}

// TestMCPToolsRunnerArgoCDNilClientHonestError — nil argocd klient → honest
// nil-seam error per-tool pinned tvarom ("argocd source not configured"), NIE
// panic (parita s loki/prom/tempo/orbit/harbor; samostatný text).
func TestMCPToolsRunnerArgoCDNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-argonil"}
	_, err := r.Run(context.Background(), toolArgoCDApi, map[string]any{})
	if err == nil {
		t.Fatal("nil klient → očakávam honest error")
	}
	const want = "argocd source not configured (nil client); argocd_api"
	if err.Error() != want {
		t.Fatalf("nil err = %q, očakávam %q", err.Error(), want)
	}
}

// TestArgoCDForEmptyNil — prázdna/blank ARGOCD_BASE_URL → nil klient
// (nil-seam + env-gated advertisement parita s harbor/loki/tempo/orbit ctormi);
// neprázdna → klient (token je nepovinný na transporte).
func TestArgoCDForEmptyNil(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		if got := argocdFor(blank, ""); got != nil {
			t.Fatalf("argocdFor(%q) = %v, očakávam nil", blank, got)
		}
	}
	if got := argocdFor("https://argocd.example.com", "tok"); got == nil {
		t.Fatal("neprázdna baseURL → očakávam klienta")
	}
}

// TestEnvGatedToolClientsConfigured_ArgoCD — AK-7 wiring: argocd-only → presne
// {argocd_api}; harbor+argocd → obe mená (množina je build-all-present, nie
// single-entry — S4b/S5 pribudnú v ďalších krokoch).
func TestEnvGatedToolClientsConfigured_ArgoCD(t *testing.T) {
	e := &investigationExecutor{}
	e.argocdObs = ingest.NewArgoCDClient("http://argocd.test", "", nil)
	got := e.envGatedToolClientsConfigured()
	if len(got) != 1 || !got[toolArgoCDApi] {
		t.Fatalf("s argocd klientom = %v, čakám presne {%s:true}", got, toolArgoCDApi)
	}
	e.harborObs = ingest.NewHarborClient("http://harbor.test", "", nil)
	got = e.envGatedToolClientsConfigured()
	if len(got) != 2 || !got[toolArgoCDApi] || !got[toolHarborApi] {
		t.Fatalf("s harbor+argocd klientmi = %v, čakám presne {%s:true, %s:true}", got, toolArgoCDApi, toolHarborApi)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
