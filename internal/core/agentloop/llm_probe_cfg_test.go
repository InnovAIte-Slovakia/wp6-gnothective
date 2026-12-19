// Per-model probe config testy (frozen-spec v1.3, follow-up). httptest
// servery (žiadne živé LLM): overujú SUROVÉ bajty probe POST tela priamym čítaním
// r.Body (decode do structu by omitempty polia preskočil) — pre každý model:
//   - glm-5.3             → "max_tokens":16 + "reasoning_effort":"low"
//   - mimo-2.6-flash      → "max_tokens":32 + "reasoning_effort":"low" (#194 drop-in, kalibrácia prebratá)
//   - deepseek-v4.1-flash → "max_tokens":32 + "reasoning_effort":"low" (#149, zrkadlilo sunsetnutý v4-flash)
//   - neznámy model       → "max_tokens":256 (v1.2 default) + žiadny reasoning_effort
//
// probeHealthy predicate zostáva v1.2 (nezmenený) — regresné testy v
// llm_fallback_test.go (TestProbe_Healthy/Garbage/V1_2_*).
package agentloop

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestProbe_PerModelOverride — BINDING per-model override (frozen-spec v1.3,
// živá matica 09-11, #149): raw body sondy nesie správne max_tokens +
// reasoning_effort pre glm-5.3/mimo-2.6-flash/deepseek-v4.1-flash
// (effort=low) a neznámy model (v1.2 fallback 256 bez knobu). omitempty overený
// explicitne (absence reasoning_effort kľúča pre neznámy model).
func TestProbe_PerModelOverride(t *testing.T) {
	cases := []struct {
		model      string
		wantTokens string // serialized, e.g. `"max_tokens":16`
		wantEffort string // "" = reasoning_effort kľúč musí chýbať (omitempty)
	}{
		{"glm-5.3", `"max_tokens":16`, `"reasoning_effort":"low"`},
		{"mimo-2.6-flash", `"max_tokens":32`, `"reasoning_effort":"low"`},
		{"deepseek-v4.1-flash", `"max_tokens":32`, `"reasoning_effort":"low"`},
		{"test-model-unknown", `"max_tokens":256`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			var bodyBytes []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bodyBytes, _ = io.ReadAll(r.Body)
				// healthy odpoveď, aby Probe prešlo a telo sa skutočne odoslalo.
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"4"},"finish_reason":"stop"}]}`)
			}))
			defer srv.Close()
			c := NewLiteLLMClient(srv.URL, "gnot-agent", testKey)
			if err := c.Probe(context.Background(), tc.model); err != nil {
				t.Fatalf("Probe(%s) = %v", tc.model, err)
			}
			body := string(bodyBytes)
			if !strings.Contains(body, tc.wantTokens) {
				t.Fatalf("probe telo pre %s neobsahuje %s: %s", tc.model, tc.wantTokens, body)
			}
			if tc.wantEffort == "" {
				if strings.Contains(body, "reasoning_effort") {
					t.Fatalf("probe telo pre %s má reasoning_effort kľúč (očakávaný omitempty=absent): %s", tc.model, body)
				}
			} else if !strings.Contains(body, tc.wantEffort) {
				t.Fatalf("probe telo pre %s neobsahuje %s: %s", tc.model, tc.wantEffort, body)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
