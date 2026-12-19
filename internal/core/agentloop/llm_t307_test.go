// requirement (#29) eskalačné + per-model generation-config wire testy (frozen-spec
// v1.1, F-307, §2.3b:166–172). httptest servery (žiadne živé LLM)
// overujú eskaláciu finish_reason=length AND garbage content (úspech na 1./2.
// re-try, honest error po 2 eskaláciách, walk na ďalší člen po vyčerpaní),
// kumulatívne tokenové účtovanie všetkých pokusov, config-wins precedence na wire
// (palette vs. neznámy passthrough) a regresiu — ŽIADNY enable_thinking kľúč na
// žiadnom wire tele.
package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// escResp — JSON odpoveď completion s explicit finish_reason + tokenmi (usage:
// prompt_tokens=pt, completion_tokens=ct, reasoning_tokens=0).
func escResp(content, finishReason string, pt, ct int) string {
	return fmt.Sprintf(`{"choices":[{"message":{"content":%q},"finish_reason":%q}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`,
		content, finishReason, pt, ct)
}

var (
	escLenGarbage = escResp("... ---", "length", 10, 5) // truncate + garbage
	escGoodStop   = escResp("GOOD", "stop", 20, 10)     // sane → úspech
)

// escalationServer — per-model skript odpovedí: N-té volanie modelu vráti N-tú
// položku (posledná sa opakuje ak script skončí). Na eskaláčné testy (requirement)
// kde ten istý model potrebuje rôzne odpovede pre 1. pokus + eskalácie.
func escalationServer(_ *testing.T, scripts map[string][]string) *httptest.Server {
	counts := map[string]int{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		m := body.Model
		n := counts[m]
		counts[m]++
		s := scripts[m]
		if len(s) == 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		resp := s[len(s)-1]
		if n < len(s) {
			resp = s[n]
		}
		_, _ = io.WriteString(w, resp)
	}))
}

// TestCompleteWithFallback_EscalationSuccessFirstRetry — finish_reason=length +
// garbage na 1. pokuse → eskalácia (+2048) → 1. re-try sane → úspech (content
// z re-try, nie z truncate pokusu).
func TestCompleteWithFallback_EscalationSuccessFirstRetry(t *testing.T) {
	srv := escalationServer(t, map[string][]string{"glm": {escLenGarbage, escGoodStop}})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (1. eskalácia má uspieť)", err)
	}
	if used != "glm" {
		t.Fatalf("used=%q, čakám glm", used)
	}
	if resp.Content != "GOOD" {
		t.Fatalf("content=%q, čakám GOOD (z 1. eskalácie)", resp.Content)
	}
}

// TestCompleteWithFallback_EscalationSuccessSecondRetry — length+garbage na 1.
// pokuse AJ 1. eskalácii → 2. eskalácia sane → úspech (max 2 eskalácie).
func TestCompleteWithFallback_EscalationSuccessSecondRetry(t *testing.T) {
	srv := escalationServer(t, map[string][]string{"glm": {escLenGarbage, escLenGarbage, escGoodStop}})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (2. eskalácia má uspieť)", err)
	}
	if used != "glm" {
		t.Fatalf("used=%q, čakám glm", used)
	}
	if resp.Content != "GOOD" {
		t.Fatalf("content=%q, čakám GOOD (z 2. eskalácie)", resp.Content)
	}
}

// TestCompleteWithFallback_EscalationExhausted — length+garbage na 1. pokuse +
// oboch eskaláciách → honest error (finish_reason=length reason) → reťaz vyčerpaná
// → ErrLLMUnavailable (llm_unavailable sentinel intact, walk nemal kam ísť).
func TestCompleteWithFallback_EscalationExhausted(t *testing.T) {
	srv := escalationServer(t, map[string][]string{"glm": {escLenGarbage, escLenGarbage, escLenGarbage}})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err == nil {
		t.Fatal("čakám chybu po vyčerpaní eskalácií")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("err=%v, čakám ErrLLMUnavailable (llm_unavailable intact po eskalácii)", err)
	}
	if used != "" {
		t.Fatalf("used=%q, čakám \"\" (člen neuspel)", used)
	}
	if !strings.Contains(err.Error(), "finish_reason=length") {
		t.Fatalf("err=%v, čakám escalation reason s finish_reason=length", err)
	}
}

// TestCompleteWithFallback_EscalationWalkToNextMember — primár (glm) vyčerpá
// eskalácie (length+garbage x3) → honest error → walk na druhý člen (good2),
// ktorý uspeje (sane stop). content z good2, used=good2.
func TestCompleteWithFallback_EscalationWalkToNextMember(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm":   {escLenGarbage, escLenGarbage, escLenGarbage},
		"good2": {escGoodStop},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	var switches []string
	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm", "good2"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		func(from, to, reason string) { switches = append(switches, from+"→"+to+":"+reason) })
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (good2 má uspieť po eskaláčnom walk)", err)
	}
	if used != "good2" {
		t.Fatalf("used=%q, čakám good2 (walk po vyčerpaní eskalácií primáru)", used)
	}
	if resp.Content != "GOOD" {
		t.Fatalf("content=%q, čakám GOOD (z good2)", resp.Content)
	}
	// aspoň jeden fallback prepín primár→good2 po eskaláčnom vyčerpaní.
	if len(switches) != 1 || !strings.Contains(switches[0], "glm→good2") {
		t.Fatalf("switches=%v, čakám 1× glm→good2", switches)
	}
}

// TestCompleteWithFallback_CumulativeTokens — tokeny PRVÉHO pokusu + eskalácií
// sa kumulujú do vráteného LLMResponse (budget integrita): length+garbage
// (10/5) + eskalácia GOOD (20/10) → TokensIn=30, TokensOut=15.
func TestCompleteWithFallback_CumulativeTokens(t *testing.T) {
	srv := escalationServer(t, map[string][]string{"glm": {escLenGarbage, escGoodStop}})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if resp.TokensIn != 30 {
		t.Fatalf("TokensIn=%d, čakám 30 (10 z truncate + 20 z eskalácie)", resp.TokensIn)
	}
	if resp.TokensOut != 15 {
		t.Fatalf("TokensOut=%d, čakám 15 (5 z truncate + 10 z eskalácie)", resp.TokensOut)
	}
}

// TestCompleteWithFallback_ConfigWinsWire — per-model generation config vyhráva
// nad req na wire: glm-5.3 (palette) s req.MaxTokens=4096/ReasoningEffort="" →
// wire max_tokens=16384 (S1 AK-85-1: 8192→16384) +
// reasoning_effort="medium" (config wins, nie req).
func TestCompleteWithFallback_ConfigWinsWire(t *testing.T) {
	var firstBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if firstBody == "" {
			firstBody = string(raw) // prvé telo = primárny glm-5.3 (hneď uspeje)
		}
		_, _ = io.WriteString(w, escGoodStop)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	// req dáva 4096/"" — config (16384/medium) musí vyhrať na wire.
	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm-5.3"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, MaxTokens: 4096, ReasoningEffort: ""},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if !strings.Contains(firstBody, `"max_tokens":16384`) {
		t.Fatalf("wire nemá config max_tokens=16384 (config wins): %s", firstBody)
	}
	if !strings.Contains(firstBody, `"reasoning_effort":"medium"`) {
		t.Fatalf("wire nemá config reasoning_effort=medium (config wins): %s", firstBody)
	}
	if strings.Contains(firstBody, `"max_tokens":4096`) {
		t.Fatalf("wire má req max_tokens=4096 (config musel vyhrať): %s", firstBody)
	}
}

// TestCompleteWithFallback_UnknownPassthroughWire — neznámy model: req passthrough
// (behavior-preserving), wire = req.MaxTokens/ReasoningEffort (1234/"low"), žiadny
// per-model override.
func TestCompleteWithFallback_UnknownPassthroughWire(t *testing.T) {
	var firstBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if firstBody == "" {
			firstBody = string(raw)
		}
		_, _ = io.WriteString(w, escGoodStop)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"nejaky-neznamey-model"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, MaxTokens: 1234, ReasoningEffort: "low"},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if !strings.Contains(firstBody, `"max_tokens":1234`) {
		t.Fatalf("wire nemá req passthrough max_tokens=1234 (neznámy model): %s", firstBody)
	}
	if !strings.Contains(firstBody, `"reasoning_effort":"low"`) {
		t.Fatalf("wire nemá req passthrough reasoning_effort=low: %s", firstBody)
	}
}

// TestCompleteWithFallback_NoEnableThinking — regresia (U6): žiadne wire telo
// (palette + neznáme modely, vrátane escalation pokusov) nikdy neobsahuje kľúč
// "enable_thinking". Garbage-stop content → všetci členovia prejdu walk (všetky
// telá odoslané), žiadny enable_thinking.
func TestCompleteWithFallback_NoEnableThinking(t *testing.T) {
	// garbage (bez alnum) + finish_reason=stop → nie length → žiadna eskalácia,
	// walk cez všetkých členov (každé telo sa skontroluje).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "enable_thinking") {
			t.Errorf("wire telo obsahuje enable_thinking (regresia U6): %s", string(raw))
		}
		_, _ = io.WriteString(w, escResp("... ---", "stop", 1, 1))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm-5.3", "mimo-2.6-flash", "ornith-1.5", "neznamey"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, MaxTokens: 4096, ReasoningEffort: "low"},
		nil)
	if err == nil {
		t.Fatal("čakám vyčerpanie reťaze samých garbage-outputov (všetci členovia prejdu)")
	}
}

// Generated/modified by AI Ornith Agent v1.0, used model gti-litellm/ornith-1.0
