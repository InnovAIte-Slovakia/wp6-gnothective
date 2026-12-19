// review finding F4a (AK-1) — bounded reasoning_content diagnostika.httptest
// servery (žiadne živé LLM): reasoning-heavy empty-stop (content="" +
// finish_reason=stop + dlhý reasoning_content) MUSÍ byť v produkčných logoch
// odlíšiteľný od provider quirku (prázdny reasoning). Overuje: (1) bound sa
// aplikuje na parse site (≤200 znakov prefix + plná byte dĺžka), (2) empty-stop
// detection/exhaust WARN v escalateWithConfig nesie reasoning diagnostiku,
// (3) chain-walk ("llm_fallback") aj chain-exhaust ("llm_fallback_exhausted")
// WARN v CompleteWithFallback nesú tú istú diagnostiku, (4) prázdny reasoning
// je viditeľný ako reasoning_len=0, (5) happy path (sane content) NELOGUJE
// žiadny reasoning WARN (žiadny log spam). S1 sémantika (empty-stop → okamžitý
// fallback) musí zostať zachovaná.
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

// escRespReasoning — JSON odpoveď completion s message.reasoning_content
// (reasoning modely; #219 AK-1 diagnostika) + explicit finish_reason.
func escRespReasoning(content, reasoning, finishReason string, pt, ct int) string {
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q,"reasoning_content":%q},"finish_reason":%q}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`,
		content, reasoning, finishReason, pt, ct)
}

// reasoningPrefixBody — prefix bez truncateChars markera ("... [excerpt truncated]"),
// aby sa dal overiť ako skutočný prefix pôvodného reasoningu.
func reasoningPrefixBody(prefix string) string {
	return strings.TrimSuffix(prefix, "... [excerpt truncated]")
}

// TestComplete_BoundsReasoningDiagnostic — bound je na PARSE SITE: plná dĺžka
// (900 B) ide do ReasoningBytes, prefix je zúžený na ≤200 znakov — plná hodnota
// sa systémom neposiela.
func TestComplete_BoundsReasoningDiagnostic(t *testing.T) {
	long := strings.Repeat("y", 900)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, escRespReasoning("", long, "stop", 1, 0))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if err != nil {
		t.Fatalf("Complete = %v", err)
	}
	if resp.ReasoningBytes != len(long) {
		t.Fatalf("ReasoningBytes=%d, čakám %d (plná byte dĺžka)", resp.ReasoningBytes, len(long))
	}
	body := reasoningPrefixBody(resp.ReasoningPrefix)
	if body == "" || !strings.HasPrefix(long, body) {
		t.Fatalf("ReasoningPrefix=%q nie je prefix reasoningu", resp.ReasoningPrefix)
	}
	if n := len([]rune(body)); n > reasoningDiagnosticPrefixChars {
		t.Fatalf("ReasoningPrefix nie je bounded: %d rune > %d", n, reasoningDiagnosticPrefixChars)
	}
}

// TestCompleteWithFallback_EmptyStopLogsBoundedReasoning — reasoning-heavy
// empty-stop: S1 okamžitý fallback (good2 uspeje) + bounded reasoning na OBOCI
// log sites: (1) member empty-stop/exhaust WARN v escalateWithConfig, (2)
// chain-walk "llm_fallback" WARN. reasoning_len = plná dĺžka, prefix = začiatok.
func TestCompleteWithFallback_EmptyStopLogsBoundedReasoning(t *testing.T) {
	long := strings.Repeat("r", 500)
	srv := escalationServer(t, map[string][]string{
		"glm":   {escRespReasoning("", long, "stop", 10, 5)},
		"good2": {escResp("GOOD", "stop", 20, 10)},
	})
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm", "good2"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (S1: fallback má uspieť po 1. empty outpute)", err)
	}
	if used != "good2" || resp.Content != "GOOD" {
		t.Fatalf("used=%q content=%q, čakám good2/GOOD (S1 sémantika)", used, resp.Content)
	}

	member := cap.findWarn("llm_fallback_exhausted")
	if member == nil {
		t.Fatal("chýba member empty-stop/exhaust WARN (detection site)")
	}
	if got := member.fields["reasoning_len"]; got != len(long) {
		t.Fatalf("member reasoning_len=%v, čakám %d", got, len(long))
	}
	memberPrefix, _ := member.fields["reasoning_prefix"].(string)
	if body := reasoningPrefixBody(memberPrefix); body == "" || !strings.HasPrefix(long, body) {
		t.Fatalf("member reasoning_prefix=%q nie je prefix reasoningu", memberPrefix)
	}
	if got := member.fields["finish_reason"]; got != "stop" {
		t.Fatalf("member finish_reason=%v, čakám stop", got)
	}

	walk := cap.findWarn("llm_fallback")
	if walk == nil {
		t.Fatal("chýba chain-walk llm_fallback WARN (switch site)")
	}
	if got := walk.fields["reasoning_len"]; got != len(long) {
		t.Fatalf("walk reasoning_len=%v, čakám %d", got, len(long))
	}
	walkPrefix, _ := walk.fields["reasoning_prefix"].(string)
	if body := reasoningPrefixBody(walkPrefix); body == "" || !strings.HasPrefix(long, body) {
		t.Fatalf("walk reasoning_prefix=%q nie je prefix reasoningu", walkPrefix)
	}
}

// TestCompleteWithFallback_EmptyStopLogsZeroReasoning — H3-distinguishing case:
// prázdny reasoning + prázdny content + stop → log MUSÍ ukázať reasoning_len=0
// (member aj chain-exhaust site), aby bol quirk odlíšiteľný od H1 starvation.
func TestCompleteWithFallback_EmptyStopLogsZeroReasoning(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {escRespReasoning("", "", "stop", 10, 5)},
	})
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))

	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err == nil {
		t.Fatal("empty-stop bez reasoningu má vyčerpať reťaz (ErrLLMUnavailable)")
	}

	member := cap.findWarn("llm_fallback_exhausted")
	if member == nil {
		t.Fatal("chýba member empty-stop/exhaust WARN")
	}
	if got := member.fields["reasoning_len"]; got != 0 {
		t.Fatalf("member reasoning_len=%v, čakám 0 (prázdny reasoning = H3 quirk)", got)
	}
	if got := member.fields["reasoning_prefix"]; got != "" {
		t.Fatalf("member reasoning_prefix=%q, čakám \"\"", got)
	}

	chain := cap.lastWarn("llm_fallback_exhausted")
	if chain == nil || chain == member {
		t.Fatal("chýba chain-level llm_fallback_exhausted WARN")
	}
	if got := chain.fields["reasoning_len"]; got != 0 {
		t.Fatalf("chain reasoning_len=%v, čakám 0", got)
	}
}

// TestCompleteWithFallback_SaneContentNoReasoningLog — happy path: sane content
// (aj s neprázdnym reasoningom) → úspech na 1. pokuse a ŽIADNY WARN (žiadny
// reasoning log spam mimo empty-stop/exhaust ciest).
func TestCompleteWithFallback_SaneContentNoReasoningLog(t *testing.T) {
	long := strings.Repeat("r", 500)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, escRespReasoning("GOOD", long, "stop", 20, 10))
	}))
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if used != "glm" || resp.Content != "GOOD" {
		t.Fatalf("used=%q content=%q, čakám glm/GOOD", used, resp.Content)
	}
	if len(cap.warns) != 0 {
		t.Fatalf("happy path nesmie logovať WARN, dostal %d: %+v", len(cap.warns), cap.warns)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
