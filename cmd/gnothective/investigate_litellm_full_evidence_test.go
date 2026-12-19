package main

// (review finding) S3 — litellm_api plný dôkaz (D2) + membership (D4)
//
//   - AK-3: model z tool args (JSON, ktorý plní agent) sa dostane do
//     evidence.Query (queryOf) a odtiaľ do Health(ctx, model) → membership
//     riadok healthy | unhealthy | not listed,
//   - AK-1: uložený health dôkaz nesie VŠETKÝCH 78 mien endpointov (fixture
//     inv-01a1a344 shape: 67 healthy + 11 unhealthy, mistral-small ∈ healthy),
//   - AK-4: claim „model X is healthy" prejde deterministickým citation
//     gate-om nad týmto dôkazom a nemá quote-support flag; na starej podobe
//     dôkazu (healthy zoznam chýbal) ten istý claim padá — presne stav, ktorý
//     issue opisuje ako quote_does_not_support,
//   - D2: stored render logs/model_info/metrics/deployment_health je PLNÝ aj
//     keď agent pošle limit (limit už neorezáva žiadny ukladaný litellm
//     dôkaz; bounded vetvy ostávajú len pre prompt/volajúceho s vlastným
//     stropom).
//
// Testy idú cez REÁLNY mcpToolsRunner (fake LiteLLM httptest) a reálny
// citation.GateReport — žiadna sieť, žiadna DB.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// litellmHealthFixturePath — AK-1 fixture zdieľaná s ingest testami (jediný
// zdroj pravdy pre 78-endpoint shape).
const litellmHealthFixturePath = "../../internal/core/ingest/testdata/litellm_health_78.json"

// litellmHealthEvidenceID — id dôkazu v gate fixture (tvar nie je predmetom
// testu; store je fake).
const litellmHealthEvidenceID = "ev-litellm-health-253"

// litellmHealthFixtureDoc — minimálna projekcia fixture (mená endpointov).
type litellmHealthFixtureDoc struct {
	HealthyEndpoints   []struct{ Model string } `json:"healthy_endpoints"`
	UnhealthyEndpoints []struct{ Model string } `json:"unhealthy_endpoints"`
	HealthyCount       int                      `json:"healthy_count"`
	UnhealthyCount     int                      `json:"unhealthy_count"`
}

// readLiteLLMHealthFixture — fixture bytes + parsovaná projekcia (counts
// asercia je súčasť AK-1: shape musí byť 67+11=78).
func readLiteLLMHealthFixture(t *testing.T) (string, litellmHealthFixtureDoc) {
	t.Helper()
	raw, err := os.ReadFile(litellmHealthFixturePath)
	if err != nil {
		t.Fatalf("fixture %s: %v", litellmHealthFixturePath, err)
	}
	var doc litellmHealthFixtureDoc
	if derr := json.Unmarshal(raw, &doc); derr != nil {
		t.Fatalf("fixture decode: %v", derr)
	}
	if len(doc.HealthyEndpoints) != 67 || len(doc.UnhealthyEndpoints) != 11 {
		t.Fatalf("fixture shape = %d healthy + %d unhealthy, očakávam 67+11",
			len(doc.HealthyEndpoints), len(doc.UnhealthyEndpoints))
	}
	return string(raw), doc
}

// litellmHealthFixtureServer — fake LiteLLM servujúci AK-1 fixture na /health.
func litellmHealthFixtureServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("neočakávaná litellm cesta %q (čakám /health)", r.URL.Path)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestMCPToolsRunnerLiteLLMHealthMembershipFromArgs — AK-3: model z args →
// membership riadok so správnym verdiktom; dôkaz zároveň nesie všetkých 78
// mien (AK-1 na produkčnej ceste runnera).
func TestMCPToolsRunnerLiteLLMHealthMembershipFromArgs(t *testing.T) {
	body, doc := readLiteLLMHealthFixture(t)
	srv := litellmHealthFixtureServer(t, body)
	r := litellmRunnerFor(srv)

	for _, tc := range []struct {
		name  string
		model string
		want  string
	}{
		{"healthy", "mistral-small", "membership: mistral-small = healthy"},
		{"unhealthy", "qwen3-235b-a22b-awq", "membership: qwen3-235b-a22b-awq = unhealthy"},
		{"not listed", "model-ktory-nie-je-v-proxy", "membership: model-ktory-nie-je-v-proxy = not listed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{
				"resource": "health",
				"model":    tc.model,
			})
			if err != nil {
				t.Fatalf("Run error: %v", err)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("dôkaz neobsahuje %q:\n%s", tc.want, out)
			}
			for _, ep := range doc.HealthyEndpoints {
				if !strings.Contains(out, ep.Model) {
					t.Fatalf("dôkaz stratil healthy endpoint %q", ep.Model)
				}
			}
			for _, ep := range doc.UnhealthyEndpoints {
				if !strings.Contains(out, ep.Model) {
					t.Fatalf("dôkaz stratil unhealthy endpoint %q", ep.Model)
				}
			}
			if !strings.Contains(out, "healthy=67 unhealthy=11") {
				t.Fatalf("counts riadok chýba:\n%s", out)
			}
		})
	}

	// Backward compat: bez modelu sa membership riadok neemituje.
	out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "health"})
	if err != nil {
		t.Fatalf("Run error (no model): %v", err)
	}
	if strings.Contains(out, "membership:") {
		t.Fatalf("bez modelu sa membership riadok nesmie emitovať:\n%s", out)
	}
}

// TestMCPToolsRunnerLiteLLMFullStoredRender — D2: dôkaz pri zbere je plný aj
// keď agent pošle limit=1 (logs/model_info/metrics/deployment_health); žiadna
// tail-keep hlavička, žiadny JSON príznak, žiadny stratený riadok/deployment.
func TestMCPToolsRunnerLiteLLMFullStoredRender(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("litellm_requests_total 1\n" +
				"litellm_failures_total 2\n" +
				"litellm_cooled_down_total 3\n" +
				"litellm_deployment_state 4\n" +
				"litellm_spend_total 5\n"))
		case "/metrics/":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("litellm_deployment_success_responses_total{api_base=\"https://dh-a.example/v1\",litellm_model_name=\"dh-model-a\",model_id=\"\",pid=\"compacted\"} 1\n" +
				"litellm_deployment_success_responses_total{api_base=\"https://dh-b.example/v1\",litellm_model_name=\"dh-model-b\",model_id=\"\",pid=\"compacted\"} 2\n" +
				"litellm_deployment_success_responses_total{api_base=\"https://dh-c.example/v1\",litellm_model_name=\"dh-model-c\",model_id=\"\",pid=\"compacted\"} 3\n"))
		case "/spend/logs/v2":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"request_id":"req-A","model":"a"},{"request_id":"req-B","model":"b"},{"request_id":"req-C","model":"c"}]`))
		case "/model/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"model_name":"m-1"},{"model_name":"m-2"},{"model_name":"m-3"}]}`))
		default:
			t.Errorf("neočakávaná litellm cesta %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	r := litellmRunnerFor(srv)

	for _, tc := range []struct {
		resource string
		want     []string
	}{
		{"metrics", []string{"litellm_requests_total 1", "litellm_failures_total 2", "litellm_cooled_down_total 3", "litellm_deployment_state 4", "litellm_spend_total 5"}},
		{"logs", []string{"req-A", "req-B", "req-C"}},
		{"model_info", []string{"m-1", "m-2", "m-3"}},
		{"deployment_health", []string{"dh-model-a", "dh-model-b", "dh-model-c"}},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{
				"resource": tc.resource,
				"limit":    1,
			})
			if err != nil {
				t.Fatalf("Run(%s) error: %v", tc.resource, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Fatalf("stored render %s stratil %q (limit sa nesmie uplatniť pri zbere):\n%s", tc.resource, want, out)
				}
			}
			for _, forbidden := range []string{textutil.TailKeepMarkerPrefix, textutil.TruncationFlagLinePrefix} {
				if strings.Contains(out, forbidden) {
					t.Fatalf("stored render %s nesie %q:\n%s", tc.resource, forbidden, out)
				}
			}
		})
	}
}

// litellmHealthEvidenceStore — citation.EvidenceStore nad JEDNÝM uloženým
// dôkazom (raw + query); material view sa stavia produkčnou cestou.
type litellmHealthEvidenceStore struct {
	raw   string
	query string
}

func (s litellmHealthEvidenceStore) Get(_ context.Context, evidenceID string) (citation.Material, bool, error) {
	if evidenceID != litellmHealthEvidenceID {
		return citation.Material{}, false, nil
	}
	return citation.BuildMaterial(s.raw, toolLiteLLMApi, s.query, 0), true, nil
}

func (s litellmHealthEvidenceStore) GetGroundingRaw(_ context.Context, evidenceID string) ([]byte, bool, bool, error) {
	if evidenceID != litellmHealthEvidenceID {
		return nil, false, false, nil
	}
	return []byte(s.raw), false, true, nil
}

// litellmHealthyClaimReport — jeden claim „model mistral-small is healthy"
// s citátom membership riadku (AK-4).
func litellmHealthyClaimReport(quote string) agentloop.FinalReport {
	return agentloop.FinalReport{
		Problem:   agentloop.Problem{ID: "prob-253-ak4"},
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnproven, Statement: "unresolved"},
		Claims: []agentloop.Claim{{
			Text:           "model mistral-small is healthy",
			EvidenceIDs:    []string{litellmHealthEvidenceID},
			QuotedEvidence: []string{quote},
		}},
	}
}

// TestLiteLLMHealthMembershipClaimVerification — AK-4: claim je overiteľný na
// uloženom dôkaze s membership riadkom (PASS, žiadny quote-support flag).
// Negatívna kontrola pinuje stav pred zmenou: keď healthy zoznam v dôkaze
// chýbal (counts + len mená unhealthy), ten istý citát neexistuje a claim
// padá na excerpt_mismatch — LLM verifier to videl ako quote_does_not_support.
func TestLiteLLMHealthMembershipClaimVerification(t *testing.T) {
	body, doc := readLiteLLMHealthFixture(t)
	srv := litellmHealthFixtureServer(t, body)
	r := litellmRunnerFor(srv)

	out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{
		"resource": "health",
		"model":    "mistral-small",
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	const quote = "membership: mistral-small = healthy"
	store := litellmHealthEvidenceStore{raw: out, query: `{"model":"mistral-small","resource":"health"}`}

	res, gerr := citation.GateReport(context.Background(), litellmHealthyClaimReport(quote), store, citation.DefaultThreshold)
	if gerr != nil {
		t.Fatalf("GateReport: %v", gerr)
	}
	if len(res.Claims) != 1 || !res.Claims[0].Pass {
		t.Fatalf("claim neprešiel gate-om: %+v", res.Claims)
	}
	if len(res.QuoteSupportFlags) != 0 {
		t.Fatalf("claim má quote-support flag (quote_does_not_support) aj napriek membership riadku: %+v", res.QuoteSupportFlags)
	}

	// Negatívna kontrola: POD ObA dôkazu pred zmenou (#253 opis) — healthy
	// zoznam sa nerenderoval, unhealthy bol orezaný na 10 mien + "…(+1)".
	oldHealthy := make([]string, 0, liteLLMUnhealthyNamesOldCap)
	for i := 0; i < liteLLMUnhealthyNamesOldCap && i < len(doc.UnhealthyEndpoints); i++ {
		oldHealthy = append(oldHealthy, doc.UnhealthyEndpoints[i].Model)
	}
	old := "healthy=67 unhealthy=11 | unhealthy=" + strings.Join(oldHealthy, ", ") + " …(+1)"
	oldStore := litellmHealthEvidenceStore{raw: old, query: `{"model":"mistral-small","resource":"health"}`}
	oldRes, oerr := citation.GateReport(context.Background(), litellmHealthyClaimReport(quote), oldStore, citation.DefaultThreshold)
	if oerr != nil {
		t.Fatalf("GateReport (old evidence): %v", oerr)
	}
	if oldRes.Claims[0].Pass {
		t.Fatalf("starý dôkaz (bez healthy zoznamu) nesmie claim podložiť: %+v", oldRes.Claims[0])
	}
	if oldRes.Claims[0].Reason != citation.ReasonExcerptMismatch {
		t.Fatalf("starý dôkaz reason = %q, očakávam %q", oldRes.Claims[0].Reason, citation.ReasonExcerptMismatch)
	}
}

// liteLLMUnhealthyNamesOldCap — historický strop menovaných unhealthy
// endpointov (liteLLMUnhealthyNamesMax, ho zrušil); v negatívnej
// kontrole rekonštruuje starý dôkaz.
const liteLLMUnhealthyNamesOldCap = 10

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
