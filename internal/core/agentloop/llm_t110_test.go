// empty-stop klasifikácia + review finding NEretryable sémantika
// (finish_reason=stop + prázdny content).httptest servery (žiadne živé LLM):
// empty-stop sa od #219 NEretry-uje — je to deterministický formátový defekt
// (ten istý seed aj max_tokens → bajt-identická prázdna odpoveď), takže po PRVOM
// prázdnom výstupe nasleduje honest error → walk na fallback model a počet
// same-model eskalácií pre túto triedu = 0 (AK-2). Ostatné escalation triedy
// (length+garbage, truncated JSON) si retry držia (llm_t307_test.go,
// llm_truncation_test.go). Garbled non-empty garbage NIE je táto trieda
// (okamžitý walk bez retry) a single-model cesta (CompleteWithEscalation,
// chatWithSlot empty-chain) má identickú sémantiku ako reťazová cesta.
package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCompleteWithFallback_EmptyStopImmediateFallback — review finding (AK-2)
// prázdny stop na 1. pokuse primáru → ŽIADNY same-model retry → okamžitý walk na
// fallback model, ktorý uspeje (content z fallbacku, used=fallback).
func TestCompleteWithFallback_EmptyStopImmediateFallback(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm":   {escResp("", "stop", 10, 5)},
		"good2": {escResp("GOOD", "stop", 20, 10)},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm", "good2"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (fallback model má uspieť po 1. empty outpute)", err)
	}
	if used != "good2" {
		t.Fatalf("used=%q, čakám good2 (empty-stop → okamžitý fallback, žiadny retry primáru)", used)
	}
	if resp.Content != "GOOD" {
		t.Fatalf("content=%q, čakám GOOD (z fallback modelu)", resp.Content)
	}
}

// TestCompleteWithFallback_EmptyStopZeroEscalations_Issue219 — AK-2 (review finding)
// prvý prázdny výstup → 0 same-model eskalácií. Merané na wire: primárny model
// dostane PRESNE 1 call (pred #219 to boli 3 — pokus + 2 deterministické retry),
// fallback model presne 1 call, spolu 2 HTTP cally.
func TestCompleteWithFallback_EmptyStopZeroEscalations_Issue219(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls = append(calls, body.Model)
		if body.Model == "glm" {
			_, _ = io.WriteString(w, escResp("", "stop", 10, 5))
			return
		}
		_, _ = io.WriteString(w, escResp("GOOD", "stop", 20, 10))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm", "good2"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if used != "good2" || resp.Content != "GOOD" {
		t.Fatalf("used=%q content=%q, čakám good2/GOOD", used, resp.Content)
	}
	primaryCalls := 0
	for _, m := range calls {
		if m == "glm" {
			primaryCalls++
		}
	}
	if primaryCalls != 1 {
		t.Fatalf("primárny model volaný %d× (%v), čakám 1 — 0 empty-stop eskalácií (AK-2)", primaryCalls, calls)
	}
	if len(calls) != 2 {
		t.Fatalf("HTTP callov=%d (%v), čakám 2 (1 primár + 1 fallback)", len(calls), calls)
	}
}

// TestCompleteWithFallback_EmptyStopExhausted — empty-stop na 1. pokuse → hneď
// honest error (žiadny retry) → reťaz vyčerpaná (jednočlenná) → ErrLLMUnavailable
// (llm_unavailable sentinel intact, žiadny tichý garbage-success, AK2). Chyba
// nesie "empty output" dôvod (nie generic protocol error) a primár je volaný
// presne RAZ.
func TestCompleteWithFallback_EmptyStopExhausted(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, escResp("", "stop", 10, 5))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err == nil {
		t.Fatal("čakám vyčerpanie empty-stop (žiadny tichý success)")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("err=%v, čakám ErrLLMUnavailable (llm_unavailable intact po eskalácii)", err)
	}
	if used != "" {
		t.Fatalf("used=%q, čakám \"\" (člen neuspel)", used)
	}
	if !strings.Contains(err.Error(), "empty output") {
		t.Fatalf("err=%v, čakám empty-stop reason (\"empty output (finish_reason=stop)\")", err)
	}
	if calls != 1 {
		t.Fatalf("HTTP callov=%d, čakám 1 (empty-stop sa NEretry-uje — #219)", calls)
	}
}

// TestCompleteWithFallback_EmptyStopNoMaxTokensBump — review finding: empty-stop
// neeskaluje max_tokens (žiadny re-try → žiadny +2048 pokus). Neznáme modely →
// req passthrough: primár aj fallback dostanú TEN ISTÝ max_tokens=4096; tretie
// volanie (eskalačný re-try s 6144) NESMIE nastať.
func TestCompleteWithFallback_EmptyStopNoMaxTokensBump(t *testing.T) {
	var maxTokens []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		maxTokens = append(maxTokens, body.MaxTokens)
		if body.Model == "unknown-empty-stop-model" {
			_, _ = io.WriteString(w, escResp("", "stop", 10, 5))
			return
		}
		_, _ = io.WriteString(w, escResp("GOOD", "stop", 20, 10))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"unknown-empty-stop-model", "unknown-fallback-model"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, MaxTokens: 4096},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (fallback model má uspieť)", err)
	}
	if len(maxTokens) != 2 {
		t.Fatalf("očakávam 2 HTTP volania (primár + fallback), dostal %d: %v", len(maxTokens), maxTokens)
	}
	if maxTokens[0] != 4096 || maxTokens[1] != 4096 {
		t.Fatalf("empty-stop nesmie eskalovať max_tokens (+2048): volania=%v", maxTokens)
	}
}

// TestCompleteWithFallback_GarbledStopNotRetried — stop + non-empty garbage ("!!!")
// NIE je escStopEmpty (nie je empty) → okamžitý honest garbage error → walk, BEZ
// retry (len 1 HTTP volanie). Rozdiel oproti empty-stop: prázdny vs. garbled content.
func TestCompleteWithFallback_GarbledStopNotRetried(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, escResp("!!!", "stop", 1, 1))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"unknown-garbled-model"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err == nil {
		t.Fatal("garbled stop (non-empty garbage) sa NEmá stať success")
	}
	if calls != 1 {
		t.Fatalf("garbled stop: očakávam 1 HTTP volanie (žiadna empty-stop retry), dostal %d", calls)
	}
	if !strings.Contains(err.Error(), "garbage output") {
		t.Fatalf("err=%v, čakám garbage output reason (nie empty output)", err)
	}
}

// TestCompleteWithFallback_EmptyStopCumulativeTokens — budget integrita pri
// review finding sémantike: empty-stop člen zlyhá hneď (honest error → prázdny
// LLMResponse, tokeny zlyhaného člena sa NEPROPAGUJÚ — existujúce správanie
// error-vetvy, #219 ho nemení), fallback GOOD (20/10) uspeje → výsledok nesie
// PRESNE tokeny úspešného člena: TokensIn=20, TokensOut=10 (žiadne dvojité
// započítanie empty-stop pokusu).
func TestCompleteWithFallback_EmptyStopCumulativeTokens(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm":   {escResp("", "stop", 10, 5)},
		"good2": {escResp("GOOD", "stop", 20, 10)},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm", "good2"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if resp.TokensIn != 20 {
		t.Fatalf("TokensIn=%d, čakám 20 (tokeny úspešného fallback člena)", resp.TokensIn)
	}
	if resp.TokensOut != 10 {
		t.Fatalf("TokensOut=%d, čakám 10 (tokeny úspešného fallback člena)", resp.TokensOut)
	}
}

// TestCompleteWithEscalation_EmptyStopNoRetryParity — single-model cesta
// (CompleteWithEscalation, chatWithSlot empty-chain, AK-85-2) má IDENTICKÚ
// review finding sémantiku ako reťazová cesta: empty-stop → ŽIADNY re-try (1 HTTP
// call) → honest protocol error s "empty output" dôvodom (parita oboch brán).
func TestCompleteWithEscalation_EmptyStopNoRetryParity(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, escResp("", "stop", 10, 5))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, err := c.CompleteWithEscalation(context.Background(), "glm",
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if err == nil {
		t.Fatal("empty-stop má vrátiť honest error (žiadny tichý success)")
	}
	if !errors.Is(err, ErrProtocolError) {
		t.Fatalf("err=%v, čakám ErrProtocolError (honest error vetva)", err)
	}
	if !strings.Contains(err.Error(), "empty output") {
		t.Fatalf("err=%v, čakám empty output reason", err)
	}
	if calls != 1 {
		t.Fatalf("HTTP callov=%d, čakám 1 (single-model parita: 0 empty-stop eskalácií)", calls)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding: empty-stop NERETRYABLE — testy pre 0 same-model eskalácií, okamžitý fallback, honest-error text bez "po 2 eskaláciách").
