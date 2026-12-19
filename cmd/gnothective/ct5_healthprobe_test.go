package main

// ct5_healthprobe_test.go — requirement D6: leadLLMHealthProbe first-healthy-wins nad
// lead reťazou (investigate.go:558-572). Čisto in-memory httptest (žiadny živý
// LLM); žiadna ťažká cmd infraštruktúra (bez TestMain/DB) — prvok sa testuje
// priamo ako func() bool nad agentloop.LiteLLMClient + modelconfig.Chain.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// probeServer: healthy odpoveď (finish_reason=stop + "4") pre modely z
// healthyModels, inak 500 (unhealthy). Rozhoduje podľa model mena v tele
// požiadavky (marshalCompletionRequest serializuje Model do JSON tela).
func probeServer(healthyModels ...string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		for _, m := range healthyModels {
			if strings.Contains(string(raw), m) {
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"sure 2+2=4"},"finish_reason":"stop"}]}`)
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
}

// TestLeadLLMHealthProbe_FirstHealthyWins: lead reťaz [dead, live] → probe
// preskočí mŕtvy model (500) a vráti true na prvom zdravom (first-healthy-wins).
func TestLeadLLMHealthProbe_FirstHealthyWins(t *testing.T) {
	srv := probeServer("live-model")
	defer srv.Close()
	llm := agentloop.NewLiteLLMClient(srv.URL, "lead", "test-key")
	probe := leadLLMHealthProbe(llm, modelconfig.Chain{"dead-model", "live-model"})
	if !probe() {
		t.Fatal("čakám true: druhý člen reťaze je zdravý (first-healthy-wins)")
	}
}

// TestLeadLLMHealthProbe_AllUnhealthy: celá lead reťaz unhealthy → false
// (gate-level ekvivalent ErrLLMUnavailable, all-fail).
func TestLeadLLMHealthProbe_AllUnhealthy(t *testing.T) {
	srv := probeServer() // žiadny zdravý model
	defer srv.Close()
	llm := agentloop.NewLiteLLMClient(srv.URL, "lead", "test-key")
	probe := leadLLMHealthProbe(llm, modelconfig.Chain{"m1", "m2"})
	if probe() {
		t.Fatal("čakám false: všetci členovia reťaze unhealthy")
	}
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
