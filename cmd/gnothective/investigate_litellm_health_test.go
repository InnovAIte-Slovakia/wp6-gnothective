package main

// (requirement): resource=deployment_health handler testy — routing na
// /metrics/ (trailing slash), pass-through filtrov api_base/model do klienta,
// limit tail-keep, tool_call event ok=true. Offline (httptest fake LiteLLM).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// litellmDeploymentHealthFixture — dva deploymenty, worker pid séria +
// compacted agregát (success) a state gauge.
const litellmDeploymentHealthFixture = `litellm_deployment_success_responses_total{api_base="https://a.example/v1",litellm_model_name="glm-5.3-flash",model_id="",pid="111"} 3
litellm_deployment_success_responses_total{api_base="https://a.example/v1",litellm_model_name="glm-5.3-flash",model_id="",pid="compacted"} 7
litellm_deployment_success_responses_total{api_base="https://b.example/v1",litellm_model_name="deepseek-v4.1-flash",model_id="",pid="111"} 5
litellm_deployment_state{api_base="https://a.example/v1",litellm_model_name="glm-5.3-flash",model_id=""} 0
litellm_deployment_state{api_base="https://b.example/v1",litellm_model_name="deepseek-v4.1-flash",model_id=""} 2
`

// litellmDeploymentHealthServer — stub servujúci exposition text na /metrics/
// (iná cesta = test failure: trailing slash je súčasť kontraktu).
func litellmDeploymentHealthServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics/" {
			t.Errorf("neočakávaná litellm cesta %q (čakám /metrics/)", r.URL.Path)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(litellmDeploymentHealthFixture))
	}))
}

// TestMCPToolsRunnerLiteLLMDeploymentHealthRoutes — resource=deployment_health
// → /metrics/ agregát; filter api_base obmedzí výstup, tool_call ok=true.
func TestMCPToolsRunnerLiteLLMDeploymentHealthRoutes(t *testing.T) {
	srv := litellmDeploymentHealthServer(t)
	defer srv.Close()
	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-litellm-dh",
		litellmObs: ingest.NewLiteLLMClient(srv.URL, "sk-dummy", nil)}

	out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{
		"resource": "deployment_health",
		"api_base": "https://a.example/v1",
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	want := "glm-5.3-flash | api_base=https://a.example/v1 | state=0 | success=7 | failure=0 | cooled_down=0"
	if out != want {
		t.Fatalf("výstup = %q, čakám %q", out, want)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true || e.kv["tool"] != toolLiteLLMApi {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true", e.kv, toolLiteLLMApi)
	}
}

// TestMCPToolsRunnerLiteLLMDeploymentHealthLimitIgnoredAtStorage —
// D2/S4: limit arg sa validuje, ale dôkaz pri zbere sa NEORIEZA (kladný limit
// neoreže deploymenty; bounded vetva klienta je vyhradená pre prompt/render
// s vlastným stropom). Limit=1 preto vráti OBE deploymenty bez tail-keep
// hlavičky a bez JSON príznaku.
func TestMCPToolsRunnerLiteLLMDeploymentHealthLimitIgnoredAtStorage(t *testing.T) {
	srv := litellmDeploymentHealthServer(t)
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-litellm-dh-limit",
		litellmObs: ingest.NewLiteLLMClient(srv.URL, "", nil)}

	out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{
		"resource": "deployment_health", "limit": 1,
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	for _, want := range []string{"glm-5.3-flash", "deepseek-v4.1-flash"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stored render stratil deployment %q (limit sa nesmie uplatniť pri zbere):\n%s", want, out)
		}
	}
	for _, forbidden := range []string{textutil.TailKeepMarkerPrefix, textutil.TruncationFlagLinePrefix} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("stored render nesie %q (orezanie patrí promptu):\n%s", forbidden, out)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
