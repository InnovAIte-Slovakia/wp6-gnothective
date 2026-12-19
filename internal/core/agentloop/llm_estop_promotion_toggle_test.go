// review finding S4 — AK-7 A/B promotion toggle.
//
// Produkčný kontrakt: E-stop recovery (promoteStopEmptyToolCall) je AKTÍVNA
// bez akejkoľvek voľby. Jediný spôsob, ako ju vypnúť, je test-only
// WithEStopPromotionDisabled — používa ho manuálny A/B harness
// (cmd/gnothective/er39_ak7_ab_test.go, build tag ak1repro) na baseline
// rameno (správanie PRED D4-fixom). Tento test je NON-tagged, takže beží v
// default `go test ./internal/core/agentloop/` a zamyká default, aby ho
// harness nemohol potichu zmeniť.
package agentloop

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestEStopPromotionToggle_DefaultActiveOptionDisables — dve vetvy:
//   - default klient (žiadna voľba) MUSÍ povýšiť tool_call z reasoning_content
//     a nesmie vyprodukovať empty-output event (promotion je produkčný default),
//   - klient s WithEStopPromotionDisabled MUSÍ nechať E-stop → honest error →
//     empty-output event class E-stop (presne pre-fix správanie baseline ramena).
func TestEStopPromotionToggle_DefaultActiveOptionDisables(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, escRespReasoningUsage("", validToolCallReasoning, "stop", 11, 7, 3))
	}))
	defer srv.Close()

	t.Run("default promotes", func(t *testing.T) {
		c := NewLiteLLMClient(srv.URL, "lead", testKey)
		rec := &fakeLLMEmptyOutputRecorder{}

		resp, used, err := c.CompleteWithFallback(context.Background(),
			[]string{"glm"},
			LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: "lead", llmEmptyRec: rec},
			nil)
		if err != nil || used != "glm" {
			t.Fatalf("used=%q err=%v — default MUSÍ povýšiť (žiadny walk)", used, err)
		}
		if resp.Content != validToolCallReasoning {
			t.Fatalf("Content=%q — default promotion nie je aktívna", resp.Content)
		}
		if len(rec.calls) != 0 {
			t.Fatalf("observácie=%+v — povýšenie NIE je empty-output event", rec.calls)
		}
	})

	t.Run("option disables", func(t *testing.T) {
		c := NewLiteLLMClient(srv.URL, "lead", testKey, WithEStopPromotionDisabled())
		rec := &fakeLLMEmptyOutputRecorder{}

		resp, used, err := c.CompleteWithFallback(context.Background(),
			[]string{"glm"},
			LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: "lead", llmEmptyRec: rec},
			nil)
		if err == nil || used != "" {
			t.Fatalf("used=%q err=%v — vypnutá promotion MUSÍ vrátiť honest error", used, err)
		}
		if strings.TrimSpace(resp.Content) != "" {
			t.Fatalf("Content=%q — vypnutá promotion NESMIE povýšiť", resp.Content)
		}
		if len(rec.calls) != 1 || rec.calls[0].class != EmptyOutputClassStop {
			t.Fatalf("observácie=%+v — čakám 1× class=%s", rec.calls, EmptyOutputClassStop)
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
