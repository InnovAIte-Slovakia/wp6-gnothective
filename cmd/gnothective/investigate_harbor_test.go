package main

// requirement S4a: harbor_api handler mcpToolsRunnera — routing na
// ingest.HarborClient (reálne cesty /api/v2.0/projects[/{name}/repositories,
// /api/v2.0/repositories/{repo}/artifacts?with_scan_overview=true],
// robot token = HTTP Basic, anonymný read bez tokenu), nil-seam honest error
// ("harbor source not configured (nil client)"), arg kontrakt (action
// required; project pre repositories; repo pre artifacts), env-gated
// advertisement (nil klient → nástroj sa NEinzeruje, AK-7) a tool_call event
// {tool, ok, investigation_id}. Offline (httptest fake Harbor, žiadna sieť).

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// harborHandlerProjectsJSON — live-shape projekty (probe 2026-10-13).
const harborHandlerProjectsJSON = `[
  {"name":"ashlin","project_id":3,"repo_count":29,"creation_time":"2025-10-29T12:35:06.732Z","metadata":{"public":"true"}}
]`

// TestMCPToolsRunnerHarborProjectsRoutes — harbor_api action=projects →
// /api/v2.0/projects s Basic auth (token nakonfigurovaný), page_size,
// kompaktný bounded výstup + tool_call event.
func TestMCPToolsRunnerHarborProjectsRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2.0/projects" {
			t.Fatalf("harbor path = %q, očakávam /api/v2.0/projects", r.URL.Path)
		}
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte("robot$demo:sekret-dummy"))
		if got := r.Header.Get("Authorization"); got != want {
			t.Fatalf("Authorization = %q, očakávam Basic base64(token)", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(harborHandlerProjectsJSON))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-harbor",
		harborObs: ingest.NewHarborClient(srv.URL, "robot$demo:sekret-dummy", nil)}

	result, err := r.Run(context.Background(), toolHarborApi, map[string]any{"action": "projects"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "ashlin | id=3 | repos=29 | public=true") {
		t.Fatalf("result neobsahuje očakávaný riadok:\n%s", result)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre harbor_api")
	}
	if e.kv["tool"] != toolHarborApi || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-harbor" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-harbor", e.kv, toolHarborApi)
	}
}

// TestMCPToolsRunnerHarborArtifactsRoutes — action=artifacts → dvojito
// enkódované repo meno v ceste + with_scan_overview=true; scan severity
// v riadku.
func TestMCPToolsRunnerHarborArtifactsRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/api/v2.0/repositories/ashlin%252Fdemo/artifacts" {
			t.Fatalf("escaped path = %q, očakávam ashlin%%252Fdemo", r.URL.EscapedPath())
		}
		if r.URL.Query().Get("with_scan_overview") != "true" {
			t.Fatalf("with_scan_overview chýba (issue #174 cesta)")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
		  {"digest":"sha256:aaaa","size":42,"push_time":"2025-10-30T09:00:00Z",
		   "tags":[{"name":"latest"}],
		   "scan_overview":{"application/vnd.security.vulnerability.report; version=1.1":{"scan_status":"Success","severity":"Critical"}}}
		]`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-hart",
		harborObs: ingest.NewHarborClient(srv.URL, "", nil)}

	result, err := r.Run(context.Background(), toolHarborApi, map[string]any{"action": "artifacts", "repo": "ashlin/demo"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "sha256:aaaa | tags=latest | size=42") || !strings.Contains(result, "scan=Critical") {
		t.Fatalf("result neobsahuje očakávané polia:\n%s", result)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerHarborArgs — arg kontrakt pred akýmkoľvek HTTP callom:
// action required (neznáma akcia = invalid), project pre repositories, repo
// pre artifacts; chyby menujú key.
func TestMCPToolsRunnerHarborArgs(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-hargs",
		harborObs: ingest.NewHarborClient("http://127.0.0.1:1", "", nil)}
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing action", map[string]any{}, "action"},
		{"empty action", map[string]any{"action": "   "}, "action"},
		{"unknown action", map[string]any{"action": "sync"}, "action"},
		{"repositories without project", map[string]any{"action": "repositories"}, "project"},
		{"artifacts without repo", map[string]any{"action": "artifacts"}, "repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.Run(context.Background(), toolHarborApi, tc.args); err == nil {
				t.Fatalf("očakávam chybu pre %s", tc.name)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), tc.want)
			}
		})
	}
}

// TestMCPToolsRunnerHarborNilClientHonestError — nil harbor klient → honest
// nil-seam error per-tool pinned tvarom ("harbor source not configured"), NIE
// panic (parita s loki/prom/tempo/orbit; samostatný text).
func TestMCPToolsRunnerHarborNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-hnil"}
	_, err := r.Run(context.Background(), toolHarborApi, map[string]any{"action": "projects"})
	if err == nil {
		t.Fatal("nil klient → očakávam honest error")
	}
	const want = "harbor source not configured (nil client); harbor_api"
	if err.Error() != want {
		t.Fatalf("nil err = %q, očakávam %q", err.Error(), want)
	}
}

// TestHarborForEmptyNil — prázdna/blank HARBOR_BASE_URL → nil klient
// (nil-seam + env-gated advertisement parita s loki/tempo/orbit ctormi);
// neprázdna → klient (token je nepovinný).
func TestHarborForEmptyNil(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		if got := harborFor(blank, ""); got != nil {
			t.Fatalf("harborFor(%q) = %v, očakávam nil", blank, got)
		}
	}
	if got := harborFor("http://harbor.example.com", ""); got == nil {
		t.Fatal("neprázdna baseURL → očakávam klienta")
	}
}

// TestEnvGatedToolClientsConfigured_Harbor — AK-7 wiring: executor bez
// harbor klienta → prázdna množina (env-gated nástroje sa NEinzerujú, prompt
// parita); s harbor klientom → presne harbor_api v množine (handled filter aj
// unavailable note ju dostanú — nástroj sa inzeruje a z note vypadne).
func TestEnvGatedToolClientsConfigured_Harbor(t *testing.T) {
	e := &investigationExecutor{}
	if got := e.envGatedToolClientsConfigured(); len(got) != 0 {
		t.Fatalf("bez klientov = %v, čakám prázdnu množinu", got)
	}
	e.harborObs = ingest.NewHarborClient("http://harbor.test", "", nil)
	got := e.envGatedToolClientsConfigured()
	if len(got) != 1 || !got[toolHarborApi] {
		t.Fatalf("s harbor klientom = %v, čakám presne {%s:true}", got, toolHarborApi)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
