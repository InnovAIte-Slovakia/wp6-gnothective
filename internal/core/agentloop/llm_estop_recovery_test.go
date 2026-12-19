// review finding D4-fix — E-stop recovery (owner note 9237: „možno stačí čítať
// reasoning ako obsah pri tool-call odpovedi"). httptest servery (žiadne živé
// LLM): overujú, že prázdny content s finish_reason=stop, ktorého CELÝ tool_call
// je v reasoning_content, sa povýši na Content na OBoch klasifikačných choke
// pointoch escalateWithConfig (prvý pokus člena + re-klasifikácia v eskalácii) —
// bez empty-output eventu a bez fallback walku; že reasoning, ktorý NIE je validný
// tool_call (próza/prázdno), správanie NEMENÍ (E-stop → honest error → walk); že
// non-empty content a finish_reason=length sa NEPOVYŠUJÚ (E-length cesta z C1
// nedotknutá); a že plný reasoning sa retainuje na LLMResponse.Reasoning, kým
// logy nesú výlučne bounded reasoning_prefix/reasoning_len.
package agentloop

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// validToolCallReasoning — presne tvar, ktorý parsuje EXISTUJÚCI parser
// (parseModelResponseExt → validatedResponse; tool_call vyžaduje neprázdny tool).
// Rovnaký formát ako repairInstructionExample / testy parsera.
const validToolCallReasoning = `{"action":"tool_call","tool":"loki_query","args":{"query":"up"}}`

// escRespReasoningUsage — JSON odpoveď completion s reasoning_content + usage
// (completion_tokens aj completion_tokens_details.reasoning_tokens) — D4 log
// footprint polia musia byť v promotion WARN overiteľné.
func escRespReasoningUsage(content, reasoning, finishReason string, pt, ct, rt int) string {
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q,"reasoning_content":%q},"finish_reason":%q}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"completion_tokens_details":{"reasoning_tokens":%d}}}`,
		content, reasoning, finishReason, pt, ct, rt)
}

// TestEStopRecovery_PromotesToolCallReasoningFirstAttempt — choke point #1
// (prvý pokus člena): content="" + stop + reasoning=validný tool_call →
// Content = reasoning, úspech bez fallback walku (1 HTTP call), ŽIADNY E-stop
// event, promotion WARN s bounded poľami (D4 footprint + class context).
func TestEStopRecovery_PromotesToolCallReasoningFirstAttempt(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, escRespReasoningUsage("", validToolCallReasoning, "stop", 11, 7, 3))
	}))
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))
	rec := &fakeLLMEmptyOutputRecorder{}

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: "lead", llmEmptyRec: rec},
		nil)
	if err != nil {
		t.Fatalf("promovaný tool_call má uspieť (žiadny walk): %v", err)
	}
	if used != "glm" || calls != 1 {
		t.Fatalf("used=%q calls=%d, čakám glm/1 (žiadny fallback ani retry)", used, calls)
	}
	if resp.Content != validToolCallReasoning {
		t.Fatalf("Content=%q, čakám povýšený reasoning", resp.Content)
	}
	if len(rec.calls) != 0 {
		t.Fatalf("observácie=%+v, čakám 0 (povýšenie NIE je empty-output event)", rec.calls)
	}
	promo := cap.findWarn("llm_empty_output_promoted")
	if promo == nil {
		t.Fatal("chýba llm_empty_output_promoted WARN")
	}
	want := map[string]any{
		"model": "glm", "role": "lead", "class": EmptyOutputClassStop, "promoted": true,
		"finish_reason": "stop", "completion_tokens": 7, "reasoning_tokens": 3,
		"reasoning_len": len(validToolCallReasoning),
	}
	for k, v := range want {
		if promo.fields[k] != v {
			t.Fatalf("field %s=%v, čakám %v (%+v)", k, promo.fields[k], v, promo.fields)
		}
	}
	prefix, _ := promo.fields["reasoning_prefix"].(string)
	if body := reasoningPrefixBody(prefix); body == "" || !strings.HasPrefix(validToolCallReasoning, body) {
		t.Fatalf("reasoning_prefix=%q nie je prefix reasoningu", prefix)
	}
}

// TestEStopRecovery_ProseReasoningNotPromoted — reasoning bez tool-call tvaru
// (próza) → správanie NEZMENENÉ: E-stop event + honest error (walk), žiadny
// promotion WARN.
func TestEStopRecovery_ProseReasoningNotPromoted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, escRespReasoningUsage("", "model premýšľal celý budget a nič nevrátil", "stop", 10, 5, 4))
	}))
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))
	rec := &fakeLLMEmptyOutputRecorder{}

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: "lead", llmEmptyRec: rec},
		nil)
	if err == nil || used != "" {
		t.Fatalf("used=%q err=%v, čakám honest error bez walku (AK-2)", used, err)
	}
	if resp.Content != "" {
		t.Fatalf("Content=%q, čakám prázdny (nepovýšené)", resp.Content)
	}
	if len(rec.calls) != 1 || rec.calls[0].class != EmptyOutputClassStop {
		t.Fatalf("observácie=%+v, čakám 1× class=%s", rec.calls, EmptyOutputClassStop)
	}
	if cap.findWarn("llm_empty_output_promoted") != nil {
		t.Fatal("próza sa NESMIE povýšiť")
	}
}

// TestEStopRecovery_EmptyReasoningNotPromoted — prázdny reasoning → E-stop ako
// predtým (H3 quirk, žiadna zmena).
func TestEStopRecovery_EmptyReasoningNotPromoted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, escRespReasoningUsage("", "", "stop", 10, 5, 0))
	}))
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))
	rec := &fakeLLMEmptyOutputRecorder{}

	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: "lead", llmEmptyRec: rec},
		nil)
	if err == nil {
		t.Fatal("prázdny reasoning má vyčerpať člen (ErrProtocolError)")
	}
	if len(rec.calls) != 1 || rec.calls[0].class != EmptyOutputClassStop {
		t.Fatalf("observácie=%+v, čakám 1× class=%s", rec.calls, EmptyOutputClassStop)
	}
	if cap.findWarn("llm_empty_output_promoted") != nil {
		t.Fatal("prázdny reasoning sa NESMIE povýšiť")
	}
}

// TestEStopRecovery_NonEmptyContentUntouched — non-empty content (+ validný
// tool-call reasoning) → žiadny recovery pokus: Content ostáva pôvodný, žiadny
// event, žiadny promotion WARN.
func TestEStopRecovery_NonEmptyContentUntouched(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, escRespReasoningUsage("GOOD", validToolCallReasoning, "stop", 20, 10, 3))
	}))
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))
	rec := &fakeLLMEmptyOutputRecorder{}

	resp, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: "lead", llmEmptyRec: rec},
		nil)
	if err != nil {
		t.Fatalf("non-empty content má uspieť: %v", err)
	}
	if resp.Content != "GOOD" {
		t.Fatalf("Content=%q, čakám GOOD (žiadne prepísanie reasoningom)", resp.Content)
	}
	if len(rec.calls) != 0 {
		t.Fatalf("observácie=%+v, čakám 0", rec.calls)
	}
	if cap.findWarn("llm_empty_output_promoted") != nil {
		t.Fatal("non-empty content sa NESMIE povýšiť")
	}
}

// TestEStopRecovery_LengthNotPromoted — finish_reason=length + prázdny content +
// tool-call reasoning → E-length cesta z C1 ostáva nedotknutá: E-length event,
// eskalácia pokračuje a uspeje (žiadny promotion WARN).
func TestEStopRecovery_LengthNotPromoted(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {escRespReasoningUsage("", validToolCallReasoning, "length", 10, 800, 700), escResp("GOOD", "stop", 20, 10)},
	})
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))
	rec := &fakeLLMEmptyOutputRecorder{}

	resp, err := c.CompleteWithEscalation(context.Background(), "glm", LLMRequest{
		Messages:    []ChatMessage{{Content: "q"}},
		Role:        "lead",
		llmEmptyRec: rec,
	})
	if err != nil {
		t.Fatalf("E-length má pokračovať eskaláciou a uspieť: %v", err)
	}
	if resp.Content != "GOOD" {
		t.Fatalf("Content=%q, čakám GOOD (eskalácia zachovaná)", resp.Content)
	}
	if len(rec.calls) != 1 || rec.calls[0].class != EmptyOutputClassLength {
		t.Fatalf("observácie=%+v, čakám 1× class=%s", rec.calls, EmptyOutputClassLength)
	}
	if cap.findWarn("llm_empty_output_promoted") != nil {
		t.Fatal("finish_reason=length sa NESMIE povýšiť")
	}
}

// TestEStopRecovery_FullReasoningRetainedBoundedLog — plný reasoning (>200
// znakov, validný tool_call) sa retainuje na LLMResponse.Reasoning (plná
// hodnota), kým promotion WARN nesie LEN bounded reasoning_prefix (≤200 rune po
// odrezaní markera) + presnú plnú dĺžku v reasoning_len. Plná hodnota sa v logu
// nesmie objaviť v žiadnom poli.
func TestEStopRecovery_FullReasoningRetainedBoundedLog(t *testing.T) {
	longReasoning := fmt.Sprintf(`{"action":"tool_call","tool":"loki_query","args":{"query":%q}}`, strings.Repeat("q", 500))
	if len(longReasoning) <= reasoningDiagnosticPrefixChars {
		t.Fatalf("fixture musí byť dlhší ako prefix bound (%d)", reasoningDiagnosticPrefixChars)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, escRespReasoningUsage("", longReasoning, "stop", 10, 900, 800))
	}))
	defer srv.Close()

	// (1) parse site: plná hodnota na LLMResponse.Reasoning, bounded prefix zvlášť.
	bare := NewLiteLLMClient(srv.URL, "lead", testKey)
	full, err := bare.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if err != nil {
		t.Fatalf("Complete = %v", err)
	}
	if full.Reasoning != longReasoning {
		t.Fatalf("Reasoning je %d B, čakám plných %d B", len(full.Reasoning), len(longReasoning))
	}

	// (2) promotion log: bounded prefix, presná plná dĺžka, žiadny full text.
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))
	resp, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: "search"},
		nil)
	if err != nil {
		t.Fatalf("povýšený dlhý tool_call má uspieť: %v", err)
	}
	if resp.Reasoning != longReasoning || resp.Content != longReasoning {
		t.Fatalf("retention/povýšenie: Reasoning=%dB Content=%dB, čakám plných %dB",
			len(resp.Reasoning), len(resp.Content), len(longReasoning))
	}
	promo := cap.findWarn("llm_empty_output_promoted")
	if promo == nil {
		t.Fatal("chýba llm_empty_output_promoted WARN")
	}
	if got := promo.fields["reasoning_len"]; got != len(longReasoning) {
		t.Fatalf("reasoning_len=%v, čakám %d", got, len(longReasoning))
	}
	prefix, _ := promo.fields["reasoning_prefix"].(string)
	if prefix == longReasoning {
		t.Fatal("reasoning_prefix nesie PLNÝ reasoning (bound zlyhal)")
	}
	body := reasoningPrefixBody(prefix)
	if body == "" || !strings.HasPrefix(longReasoning, body) {
		t.Fatalf("reasoning_prefix=%q nie je prefix reasoningu", prefix)
	}
	if n := len([]rune(body)); n > reasoningDiagnosticPrefixChars {
		t.Fatalf("reasoning_prefix nie je bounded: %d rune > %d", n, reasoningDiagnosticPrefixChars)
	}
	for k, v := range promo.fields {
		if s, ok := v.(string); ok && s == longReasoning {
			t.Fatalf("pole %q nesie plný reasoning (NESMIE sa logovať)", k)
		}
	}
}

// TestEStopRecovery_EscalationReclassifyPromotes — choke point #2
// (re-klasifikácia v eskalácii): prvý pokus length+garbage (žiadny event) →
// eskalácia vráti content="" + stop + validný tool_call v reasoningu → povýšenie
// PRED klasifikáciou: úspech, žiadny E-stop event, žiadny E-length event.
func TestEStopRecovery_EscalationReclassifyPromotes(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {escLenGarbage, escRespReasoningUsage("", validToolCallReasoning, "stop", 20, 9, 5)},
	})
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))
	rec := &fakeLLMEmptyOutputRecorder{}

	resp, err := c.CompleteWithEscalation(context.Background(), "glm", LLMRequest{
		Messages:    []ChatMessage{{Content: "q"}},
		Role:        "search",
		llmEmptyRec: rec,
	})
	if err != nil {
		t.Fatalf("povýšenie v eskalácii má uspieť: %v", err)
	}
	if resp.Content != validToolCallReasoning {
		t.Fatalf("Content=%q, čakám povýšený reasoning z re-try", resp.Content)
	}
	if len(rec.calls) != 0 {
		t.Fatalf("observácie=%+v, čakám 0 (ani E-length, ani E-stop event)", rec.calls)
	}
	promo := cap.findWarn("llm_empty_output_promoted")
	if promo == nil {
		t.Fatal("chýba llm_empty_output_promoted WARN z re-klasifikácie")
	}
	if got := promo.fields["role"]; got != "search" {
		t.Fatalf("role=%v, čakám search", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
