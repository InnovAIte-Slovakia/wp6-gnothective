// requirement AK coverage matrix — doplnenie chýbajúcich test-meno riadkov (S7).
// Overené výlučne mock/httptest servermi (žiadny živý LLM; testKey je dummy
// hodnota z llm_client_test.go, nikdy nie reálna). Dva doteraz chýbajúce riadky:
//  1. fallback switch logging — S2b FallbackRecorder seam (fallback_used + dôvod)
//     dostane from/to/reason pri prepíne reťaze (doteraz testované len cez
//     priamy onSwitch callback v CompleteWithFallback, nie cez agentloop seam).
//  2. exhaustion → ErrLLMUnavailable → stall ostáva llm_unavailable (end-to-end:
//     vyčerpaná reťaz → out.Err → DefaultStallClassifier klasifikuje retryable
//     llm_unavailable, NIE neuznaná chyba = priamy failed bez retry).
package agentloop

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// fakeFallbackRecorder — capture RecordFallback volania (role/from/to/reason).
// review finding (#218 nález 4/AK-4): role je súčasť záznamu (fallback_used agent_role).
type fakeFallbackRecorder struct{ calls [][4]string }

func (f *fakeFallbackRecorder) RecordFallback(_ context.Context, role, from, to, reason string) {
	f.calls = append(f.calls, [4]string{role, from, to, reason})
}

// TestFallbackRecorder_RecordsSwitchReason — S2b: FallbackRecorder (fallback_used
// + dôvod) dostane from/to/reason pri prepíne primary(garbage)→fallback(OK).
// Cesta: chatWithSlot → CompleteWithFallback → l.onFallback(ctx) closure →
// rec.RecordFallback (nie priamy onSwitch callback). Overuje že agentloop seam
// forwardne prepín do investigate eventov (requirement D4 fallback_used).
func TestFallbackRecorder_RecordsSwitchReason(t *testing.T) {
	// bad-model → garbage output (200 bez alnum), good-model → "GOOD".
	srv := modelServer(t, "bad-model", "")
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	fbr := &fakeFallbackRecorder{}
	loop := NewAgentLoop(Config{
		LLMClient: c,
		ModelChains: map[modelconfig.Role]modelconfig.Chain{
			modelconfig.RoleLead: {"bad-model", "good-model"},
		},
		FallbackRecorder: fbr,
	})

	resp, used, err := loop.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: string(modelconfig.RoleLead)},
		loop.chainFor(modelconfig.RoleLead))
	if err != nil {
		t.Fatalf("chatWithSlot = %v (primary garbage → fallback by mal uspieť)", err)
	}
	if resp.Content != "GOOD" {
		t.Fatalf("content=%q, čakám GOOD (fallback)", resp.Content)
	}
	if used != "good-model" {
		t.Fatalf("used=%q, čakám good-model (fallback člen reťaze)", used)
	}
	if len(fbr.calls) != 1 {
		t.Fatalf("RecordFallback volaný %d×, čakám presne 1 (jeden prepín): %v", len(fbr.calls), fbr.calls)
	}
	// review finding (#218 nález 4/AK-4): agent_role sa forwarduje z req.Role (lead).
	if fbr.calls[0][0] != string(modelconfig.RoleLead) {
		t.Fatalf("role=%q, čakám %q (req.Role → RecordFallback)", fbr.calls[0][0], modelconfig.RoleLead)
	}
	if fbr.calls[0][1] != "bad-model" || fbr.calls[0][2] != "good-model" {
		t.Fatalf("from/to=%q/%q, čakám bad-model→good-model", fbr.calls[0][1], fbr.calls[0][2])
	}
	if !strings.Contains(fbr.calls[0][3], "garbage output") {
		t.Fatalf("reason=%q, čakám 'garbage output' (S2b dôvod prepínu)", fbr.calls[0][3])
	}
}

// TestChainExhausted_ClassifiesAsLLMUnavailable — celá reťaz vyčerpaná (oba
// modely 500) → out.Err klasifikovaný ako llm_unavailable (retryable stall),
// NIE neuznaná chyba. End-to-end cez Run + skutočný LiteLLMClient + httptest
// (žiadny živý LLM): overuje že requirement fallback walk zachováva llm_unavailable
// klasifikáciu pre requirement auto-restart (DEP-04), nie priamy failed.
func TestChainExhausted_ClassifiesAsLLMUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError) // non-2xx → llm_unavailable
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	loop := NewAgentLoop(Config{
		LLMClient: c,
		ModelChains: map[modelconfig.Role]modelconfig.Chain{
			modelconfig.RoleLead: {"m1", "m2"}, // oba 500 → reťaz vyčerpaná
		},
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err == nil {
		t.Fatal("čakám chybu pri vyčerpaní reťaze (oba modely 500)")
	}
	// errors.Is ErrLLMUnavailable (sentinel zachovaný).
	if !errors.Is(out.Err, ErrLLMUnavailable) {
		t.Fatalf("out.Err=%v, čakám ErrLLMUnavailable (llm_unavailable sentinel)", out.Err)
	}
	// StallReasoner → llm_unavailable (retryable), nie neuznaná chyba.
	reason, ok := investigate.DefaultStallClassifier{}.Classify(out.Err)
	if !ok {
		t.Fatalf("DefaultStallClassifier neuznal chybu: %v → bol by priamy failed bez retry (DEP-04 stratený)", out.Err)
	}
	if reason != investigate.StallReasonLLMUnavailable {
		t.Fatalf("reason=%q, čakám llm_unavailable (stall klasifikácia intact po fallback walk)", reason)
	}
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
