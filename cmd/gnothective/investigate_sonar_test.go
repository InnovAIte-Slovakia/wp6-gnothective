package main

// requirement: sonarqube_api handler mcpToolsRunnera — routing na
// ingest.SonarClient (GET /api/qualitygates/project_status?projectKey=
// gnothective; Bearer-only), nil-seam honest error ("sonar source not
// configured (nil client)"), env-gated advertisement (bez SONAR_HOST_URL +
// SONAR_TOKEN sa nástroj NEinzeruje a ostáva v unavailable note) a argless
// kontrakt (neznámy kľúč odmietne ValidateArgs ešte pred handlerom). Offline
// (httptest fake SonarQube, žiadna sieť).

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

const (
	// sonarTestTool — meno nástroja (S1192: literál na jednom mieste).
	sonarTestTool = "sonarqube_api"
	// sonarTestToken — dummy Bearer token pre handler testy (nikdy reálny).
	sonarTestToken = "sonar-token-dummy"
)

// sonarTestServer — httptest fake SonarQube: pinuje presnú cestu
// (qualitygates, bez podčiarknika), parameter projectKey=SonarProjectKey
// a Bearer hlavičku; odpoveď = gate ERROR s jednou zlyhávajúcou podmienkou.
func sonarTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/qualitygates/project_status" {
			t.Fatalf("path = %q, očakávam /api/qualitygates/project_status", r.URL.Path)
		}
		if got := r.URL.Query().Get("projectKey"); got != ingest.SonarProjectKey {
			t.Fatalf("projectKey = %q, očakávam %q", got, ingest.SonarProjectKey)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+sonarTestToken {
			t.Fatalf("Authorization = %q, očakávam Bearer token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"projectStatus":{"status":"ERROR","conditions":[{"status":"ERROR","metricKey":"new_violations","comparator":"GT","errorThreshold":"0","actualValue":"3"}],"ignoredConditions":false,"period":{"mode":"PREVIOUS_VERSION","parameter":"9c33df7"}},"caycStatus":"compliant"}`))
	}))
}

// sonarRunnerFor — runner s nakonfigurovaným sonar klientom (log nil =
// tool_call event sa neemituje; handler nesmie na nil log zlyhať).
func sonarRunnerFor(srv *httptest.Server) *mcpToolsRunner {
	return &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-sonar-d2",
		sonarObs: ingest.NewSonarClient(srv.URL, sonarTestToken, nil)}
}

// TestMCPToolsRunnerSonarQubeRouting — routing: Run(sonarqube_api) → klient
// GET quality gate s konštantným projectKey; výstup = stav gate, zlyhávajúca
// podmienka (metricKey/comparator/errorThreshold/actualValue) a perióda v
// kompaktnom bounded texte.
func TestMCPToolsRunnerSonarQubeRouting(t *testing.T) {
	srv := sonarTestServer(t)
	defer srv.Close()

	out, err := sonarRunnerFor(srv).Run(context.Background(), sonarTestTool, nil)
	if err != nil {
		t.Fatalf("Run(%s): %v", sonarTestTool, err)
	}
	for _, want := range []string{
		"gate=ERROR",
		"condition: metricKey=new_violations",
		"comparator=GT",
		"errorThreshold=0",
		"actualValue=3",
		"period: mode=PREVIOUS_VERSION",
		"parameter=9c33df7",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

// TestMCPToolsRunnerSonarQubeNilClient — bez klienta (SONAR_HOST_URL alebo
// SONAR_TOKEN nevyplnené) → honest nil-seam error, žiadny panic (AK-4).
func TestMCPToolsRunnerSonarQubeNilClient(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-sonar-nil"}
	out, err := r.Run(context.Background(), sonarTestTool, nil)
	if err == nil {
		t.Fatalf("nil klient → očakávam honest error, dostal výstup %q", out)
	}
	want := "sonar source not configured (nil client); " + sonarTestTool
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %q, očakávam %q", err.Error(), want)
	}
}

// sonarGatedExecutor — executor s plnou konfiguráciou klientov (parita
// s AK-5 setupom); sonar klient je jediný parameter (nil = env bez SONAR_*).
func sonarGatedExecutor(sonar *ingest.SonarClient) *investigationExecutor {
	return &investigationExecutor{
		lokiObs:          &ingest.LokiQueryClient{},
		promObs:          &ingest.PromQueryClient{},
		tempoObs:         &ingest.TempoClient{},
		orbitObs:         &ingest.OrbitClient{},
		litellmObs:       &ingest.LiteLLMClient{},
		harborObs:        &ingest.HarborClient{},
		argocdObs:        &ingest.ArgoCDClient{},
		gitlabObs:        &ingest.GitLabSearchClient{},
		zabbixObs:        &ingest.ZabbixClient{},
		sonarObs:         sonar,
		gitlabWriteReady: true,
	}
}

// TestSonarQubeEnvGatedAdvertisement — env-gating (pattern): bez
// sonar klienta sa nástroj NEinzeruje (surface bez neho, je v unavailable
// note); s klientom pribudne na koniec surface (registračné poradie catalogu).
func TestSonarQubeEnvGatedAdvertisement(t *testing.T) {
	reg := tools.NewCatalog()
	wantAll := []string{
		"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace",
		"tempo_search", "orbit_executions", "orbit_env_summary", "zabbix_api", "web_search",
		"web_fetch", "gitlab_code_search", "gitlab_create_issue", "dns_resolve", "argocd_api",
		"harbor_api", "litellm_api", "docs_query", sonarTestTool,
	}

	configured := sonarGatedExecutor(&ingest.SonarClient{}).envGatedToolClientsConfigured()
	withSonar := handledToolsForRun(reg, dummyBridge(), configured)
	if !slices.Equal(withSonar, wantAll) {
		t.Fatalf("handledToolsForRun (sonar nakonfigurovaný)=%v, čakám %v", withSonar, wantAll)
	}

	unconfigured := sonarGatedExecutor(nil).envGatedToolClientsConfigured()
	withoutSonar := handledToolsForRun(reg, dummyBridge(), unconfigured)
	if slices.Contains(withoutSonar, sonarTestTool) {
		t.Fatalf("bez klienta sa sonarqube_api nesmie inzerovať: %v", withoutSonar)
	}
	if !slices.Equal(withoutSonar, wantAll[:len(wantAll)-1]) {
		t.Fatalf("handledToolsForRun (bez sonar)=%v, čakám %v", withoutSonar, wantAll[:len(wantAll)-1])
	}
	if note := unavailableToolsNote(reg, unconfigured); !strings.Contains(note, sonarTestTool) {
		t.Fatalf("unavailable note neobsahuje %s:\n%s", sonarTestTool, note)
	}
}

// TestSonarQubeArgsContract — argless kontrakt: katalóg nedeklaruje žiadne
// argumenty (projectKey je CONST v klientovi) a hocijaký kľúč je hard error
// ("supported: none") ešte pred handlerom (agentloop ValidateArgs boundary).
func TestSonarQubeArgsContract(t *testing.T) {
	spec, ok := tools.NewCatalog().Lookup(sonarTestTool)
	if !ok {
		t.Fatalf("%s: nie je v katalógu", sonarTestTool)
	}
	if len(spec.Args) != 0 {
		t.Fatalf("Args = %+v, očakávam žiadne (projectKey je CONST v klientovi)", spec.Args)
	}
	err := tools.ValidateArgs(spec, map[string]any{"projectKey": "gnothective:gnothective"})
	if err == nil || !strings.Contains(err.Error(), "supported: none") {
		t.Fatalf("args err = %v, očakávam unknown argument + supported: none", err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
