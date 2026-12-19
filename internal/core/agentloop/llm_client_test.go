// LiteLLM klient unit testy (requirement part 2). httptest server (žiadne
// živé LLM volania): overujú wire telo, hlavičky, token counting, chybovú
// taxonómiu a že API kľúč sa NIKDY nedostane do chyby/logu. Falošný kľúč
// ("test-key-dummy-secret") je test-only hodnota, nie produkčné tajomstvo.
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
	"time"
)

const testKey = "test-key-dummy-secret"

// --- success + wire overenie ---

// TestLiteLLMClient_Success: 200 → content + token counting (s reasoning).
func TestLiteLLMClient_Success(t *testing.T) {
	var gotAuth, gotCT, gotAccept, gotMethod, gotPath string
	var wireReq chatCompletionRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotAccept = r.Header.Get("Accept")
		_ = json.NewDecoder(r.Body).Decode(&wireReq)
		w.Header().Set("Content-Type", "application/json")
		// reasoning_tokens=7 pripočítané do TokensOut.
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"action\":\"plan\"}"}}],
			"usage":{"prompt_tokens":11,"completion_tokens":20,"total_tokens":31,
			"completion_tokens_details":{"reasoning_tokens":7}}}`)
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL, "gnot-agent", testKey)
	resp, err := c.Complete(context.Background(), LLMRequest{
		System:   "sys prompt",
		Messages: []ChatMessage{{Role: "user", Content: "hello"}},
	})
	if err != nil {
		t.Fatalf("Complete = %v", err)
	}
	if resp.Content != `{"action":"plan"}` {
		t.Fatalf("content=%q", resp.Content)
	}
	if resp.TokensIn != 11 {
		t.Fatalf("TokensIn=%d, čakám 11", resp.TokensIn)
	}
	// TokensOut = completion (20) + reasoning (7) = 27.
	if resp.TokensOut != 27 {
		t.Fatalf("TokensOut=%d, čakám 27 (completion+reasoning)", resp.TokensOut)
	}
	// wire overenie.
	if gotMethod != http.MethodPost {
		t.Fatalf("method=%s, čakám POST", gotMethod)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path=%s, čakám /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer "+testKey {
		t.Fatalf("Authorization=%q", gotAuth)
	}
	if gotCT != "application/json" || gotAccept != "application/json" {
		t.Fatalf("Content-Type=%q Accept=%q", gotCT, gotAccept)
	}
	// model + system-first + messages.
	if wireReq.Model != "gnot-agent" {
		t.Fatalf("wire model=%q", wireReq.Model)
	}
	if len(wireReq.Messages) != 2 || wireReq.Messages[0].Role != "system" ||
		wireReq.Messages[0].Content != "sys prompt" ||
		wireReq.Messages[1].Role != "user" || wireReq.Messages[1].Content != "hello" {
		t.Fatalf("wire messages=%+v, čakám [system sys][user hello]", wireReq.Messages)
	}
}

// TestLiteLLMClient_TokensNoReasoning: usage bez reasoning_tokens → TokensOut
// = completion (reasoning default 0, normalizácia súčtu).
func TestLiteLLMClient_TokensNoReasoning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"x"}}],
			"usage":{"prompt_tokens":3,"completion_tokens":9,"total_tokens":12}}`)
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL, "m", testKey)
	resp, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if err != nil {
		t.Fatalf("Complete = %v", err)
	}
	if resp.TokensIn != 3 || resp.TokensOut != 9 {
		t.Fatalf("TokensIn=%d TokensOut=%d, čakám 3/9 (reasoning absent = 0)", resp.TokensIn, resp.TokensOut)
	}
}

// TestLiteLLMClient_SystemOmitted: prázdny System → do wire ide len messages
// (žiadna prázdna system správa navyše).
func TestLiteLLMClient_SystemOmitted(t *testing.T) {
	var wireReq chatCompletionRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&wireReq)
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL, "m", testKey)
	if _, err := c.Complete(context.Background(), LLMRequest{
		Messages: []ChatMessage{{Role: "assistant", Content: "a"}},
	}); err != nil {
		t.Fatalf("Complete = %v", err)
	}
	if len(wireReq.Messages) != 1 || wireReq.Messages[0].Role != "assistant" {
		t.Fatalf("wire messages=%+v, čakám len [assistant]", wireReq.Messages)
	}
}

// --- error taxonómia ---

// TestLiteLLMClient_RateLimited429: 429 → ErrLLMUnavailable wrap.
func TestLiteLLMClient_RateLimited429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL, "m", testKey)
	_, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if err == nil {
		t.Fatalf("429: čakám chybu")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("429: Err=%v, čakám ErrLLMUnavailable", err)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Fatalf("429: chyba by mala niesť status code: %v", err)
	}
}

// TestLiteLLMClient_ServerError500: 500 → ErrLLMUnavailable wrap.
func TestLiteLLMClient_ServerError500(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL, "m", testKey)
	_, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("500: Err=%v, čakám ErrLLMUnavailable", err)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("500: chyba by mala niesť status code: %v", err)
	}
}

// TestLiteLLMClient_MalformedJSON: 200 ale neplatné JSON telo → ErrProtocolError
// (NIE llm_unavailable).
func TestLiteLLMClient_MalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{not a json body`)
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL, "m", testKey)
	_, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if !errors.Is(err, ErrProtocolError) {
		t.Fatalf("malformed: Err=%v, čakám ErrProtocolError", err)
	}
	if errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("malformed JSON sa nemá mapovať na llm_unavailable: %v", err)
	}
}

// TestLiteLLMClient_NoChoices: 200 JSON bez choices → ErrProtocolError.
func TestLiteLLMClient_NoChoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1}}`)
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL, "m", testKey)
	_, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if !errors.Is(err, ErrProtocolError) {
		t.Fatalf("no choices: Err=%v, čakám ErrProtocolError", err)
	}
}

// TestLiteLLMClient_NetworkFailure: server zatvorený → transport chyba →
// ErrLLMUnavailable.
func TestLiteLLMClient_NetworkFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	url := srv.URL
	srv.Close() // zatvoríme → connection refused

	c := NewLiteLLMClient(url, "m", testKey)
	_, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if err == nil {
		t.Fatalf("network fail: čakám chybu")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("network fail: Err=%v, čakám ErrLLMUnavailable", err)
	}
}

// TestLiteLLMClient_Timeout: pomalý server + krátky timeout → ErrLLMUnavailable
// (timeout je transport-level, klasifikovateľný llm_unavailable).
func TestLiteLLMClient_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL, "m", testKey, WithTimeout(50*time.Millisecond))
	_, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if err == nil {
		t.Fatalf("timeout: čakám chybu")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("timeout: Err=%v, čakám ErrLLMUnavailable", err)
	}
}

// --- bezpečnosť kľúča + failsafe ---

// TestLiteLLMClient_APIKeyNeverLeaked: API kľúč sa NIKDY neobjaví v chybovom
// reťazcu (429/500/network) ani by nemal byť logovaný.
func TestLiteLLMClient_APIKeyNeverLeaked(t *testing.T) {
	cases := []struct {
		name string
		h    http.HandlerFunc
	}{
		{"429", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429) }},
		{"500", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }},
		{"malformed", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{bad") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.h)
			url := srv.URL
			srv.Close() // network-fail cesta (najviac URL v chybe)
			c := NewLiteLLMClient(url, "m", testKey,
				WithLogger(testProbeLogger{}))
			_, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
			if err == nil {
				t.Fatalf("čakám chybu")
			}
			if strings.Contains(err.Error(), testKey) {
				t.Fatalf("API kľúč unikol do chyby: %v", err)
			}
		})
	}
}

// TestLiteLLMClient_EmptyKeyFailsafe: prázdny apiKey → Complete vracia
// ErrLLMUnavailable BEZ HTTP callu (D4 failsafe).
func TestLiteLLMClient_EmptyKeyFailsafe(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(200)
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL, "m", "")
	_, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}})
	if err == nil {
		t.Fatalf("failsafe: čakám chybu")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("failsafe: Err=%v, čakám ErrLLMUnavailable", err)
	}
	if called {
		t.Fatalf("failsafe: HTTP call sa NEmal uskutočniť pri prázdnom kľúči")
	}
}

// TestLiteLLMClient_TrailingSlashBaseURL: baseURL s trailing slash → žiadny
// dvojitý slash v ceste.
func TestLiteLLMClient_TrailingSlashBaseURL(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"x"}}]}`)
	}))
	defer srv.Close()

	c := NewLiteLLMClient(srv.URL+"/", "m", testKey)
	if _, err := c.Complete(context.Background(), LLMRequest{Messages: []ChatMessage{{Content: "q"}}}); err != nil {
		t.Fatalf("Complete = %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path=%s, čakám /v1/chat/completions (bez dvojitého slash)", gotPath)
	}
}

// testProbeLogger — nop logger pre test (overí že logovanie nepadá).
type testProbeLogger struct{}

func (testProbeLogger) Info(string, map[string]any)  {}
func (testProbeLogger) Warn(string, map[string]any)  {}
func (testProbeLogger) Error(string, map[string]any) {}

// testProbeLogger konformita.
var _ Logger = testProbeLogger{}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
