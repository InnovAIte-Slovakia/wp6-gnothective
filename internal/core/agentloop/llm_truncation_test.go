// requirement F1 (AK1) truncation-escalation testy (frozen-spec F1). httptest
// servery (žiadne živé LLM): overujú, že odrezaný mid-JSON output (parse zlyhá,
// zátvorky nevybalansované alebo canonical "unexpected end of JSON input") ide na
// eskaláciu (+2048 tok, max 2×) namiesto okamžitého ErrProtocolError; že type-error
// (balanced JSON) NIE je eskalácia (repair path downstream); že zmiešané odpovede
// rešpektujú SPOLOČNÝ eskalation budget maxEscalations=2; a že po vyčerpaní je
// downstream správanie nezmenené (ErrLLMUnavailable).
package agentloop

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// truncJSON (content pre escResp) — odrezaný mid-JSON output: parse zlyhá a
// zátvorky sú nevybalansované (posledný objekt nie je uzavretý).
const truncJSON = `{"action":"tool_call","tool":"loki"`

// TestIsTruncatedJSON_Pure — pure predikát tabuľka: truncation signály (unbalanced
// alebo canonical "unexpected end") → true; validný JSON (aj s type-errorom) a
// prázdny/punctuation garbage → false (garbage je separátna trieda eskalácie).
func TestIsTruncatedJSON_Pure(t *testing.T) {
	longString := `{"action":"finding","finding":"` + strings.Repeat("x", 200)
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"truncated object", truncJSON, true},
		{"truncated string value", longString, true},
		{"unbalanced triple brace", "=== {", true},
		{"valid JSON", `{"action":"plan"}`, false},
		{"valid JSON type-error (timeline as object)", `{"action":"finding","finding":"x","final_report":{"history":{"timeline":{"t":"x"}}}}`, false},
		// Trailing-extra `}` je NEVALIDNÝ JSON s unbalanced signálom → eskalácia
		// (akceptované: re-try dáva šancu na validný output; nie je to "úspěch").
		{"invalid extra close brace", `{"action":"plan"}}`, true},
		{"valid JSON unknown action", `{"action":"frobnicate"}`, false},
		// Prázdny vstup: canonical "unexpected end" → truncation signál pravdivý na
		// PURE úrovni; reálne sa sem nedostane (isGarbage ho klasifikuje skôr v
		// escalationReason) — dokumentačné zachytenie poradia klasifikácie.
		{"empty garbage", "", true},
		{"punctuation garbage", "... --- !!!", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTruncatedJSON(tc.in); got != tc.want {
				t.Fatalf("isTruncatedJSON(%q)=%v, čakám %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestEscalationReason_Classification — klasifikačná tabuľka: obe eskalovateľné
// triedy (length+garbage, truncated JSON) → ok; type-error validného JSON,
// non-JSON-garbage a sane content → nie eskalácia (repair/walk downstream).
func TestEscalationReason_Classification(t *testing.T) {
	cases := []struct {
		name string
		resp LLMResponse
		want escalationClass
		ok   bool
	}{
		{"length + garbage", LLMResponse{Content: "... ---", FinishReason: "length"}, escLengthGarbage, true},
		{"stop + garbage", LLMResponse{Content: "... ---", FinishReason: "stop"}, 0, false},
		{"length + truncated JSON", LLMResponse{Content: truncJSON, FinishReason: "length"}, escTruncatedJSON, true},
		{"stop + truncated JSON", LLMResponse{Content: truncJSON, FinishReason: "stop"}, escTruncatedJSON, true},
		{"stop + valid JSON type-error", LLMResponse{Content: `{"action":"finding","final_report":{"history":{"timeline":{"t":"x"}}}}`, FinishReason: "stop"}, 0, false},
		{"stop + valid JSON", LLMResponse{Content: `{"action":"plan"}`, FinishReason: "stop"}, 0, false},
		{"empty content", LLMResponse{Content: "", FinishReason: "length"}, escLengthGarbage, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := escalationReason(tc.resp)
			if ok != tc.ok {
				t.Fatalf("escalationReason ok=%v, čakám %v", ok, tc.ok)
			}
			if got != tc.want {
				t.Fatalf("escalationReason class=%v, čakám %v", got, tc.want)
			}
		})
	}
}

// TestCompleteWithFallback_TruncationEscalatesFirstRetry — odrezaný mid-JSON na
// 1. pokuse → eskalácia (+2048) → 1. re-try validný JSON → úspech (content z
// re-try). Počet HTTP callov = 2 (prvý + 1 eskalácia). AC1: truncation ide na
// eskaláciu, NIE okamžitý protocol_error.
func TestCompleteWithFallback_TruncationEscalatesFirstRetry(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {
			escResp(truncJSON, "stop", 10, 5), // odrezaný output
			escResp(`{"action":"final_report","final_report":{"root_cause":{"statement":"s"}}}`, "stop", 20, 10),
		},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (truncation eskalácia má uspieť)", err)
	}
	if used != "glm" {
		t.Fatalf("used=%q, čakám glm", used)
	}
	if !strings.Contains(resp.Content, "final_report") {
		t.Fatalf("content=%q, čakám validný JSON z 1. eskalácie", resp.Content)
	}
	// Kumulatívne tokeny: 10+20 in, 5+10 out (budget integrita prvý+eskalácia).
	if resp.TokensIn != 30 || resp.TokensOut != 15 {
		t.Fatalf("tokens=%d/%d, čakám 30/15 (prvý pokus + eskalácia)", resp.TokensIn, resp.TokensOut)
	}
}

// TestCompleteWithFallback_TruncationEscalatesSecondRetry — odrezaný aj na 1.
// pokuse AJ 1. eskalácii → 2. eskalácia validná → úspech (max 2 eskalácie).
func TestCompleteWithFallback_TruncationEscalatesSecondRetry(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {
			escResp(truncJSON, "stop", 10, 5),
			escResp(truncJSON, "stop", 11, 6),
			escResp(`{"action":"plan"}`, "stop", 20, 10),
		},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (2. eskalácia má uspieť)", err)
	}
	if used != "glm" || resp.Content != `{"action":"plan"}` {
		t.Fatalf("used=%q content=%q, čakám glm + plan (z 2. eskalácie)", used, resp.Content)
	}
}

// TestCompleteWithFallback_TruncationExhausted — odrezaný output na 1. pokuse +
// oboch eskaláciách → vyčerpaný budget → reťaz vyčerpaná → ErrLLMUnavailable
// (downstream správanie nezmenené; honest reason "truncated JSON output").
func TestCompleteWithFallback_TruncationExhausted(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {
			escResp(truncJSON, "stop", 10, 5),
			escResp(truncJSON, "stop", 10, 5),
			escResp(truncJSON, "stop", 10, 5),
		},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err == nil {
		t.Fatal("čakám chybu po vyčerpaní truncation eskalácií")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("err=%v, čakám ErrLLMUnavailable (llm_unavailable intact)", err)
	}
	if used != "" {
		t.Fatalf("used=%q, čakám \"\" (člen neuspel)", used)
	}
	if !strings.Contains(err.Error(), "truncated JSON output") {
		t.Fatalf("err=%v, čakám 'truncated JSON output' honest reason", err)
	}
}

// TestCompleteWithFallback_TruncationWalkToNextMember — primár (glm) vyčerpá
// truncation eskalácie → honest error → walk na druhý člen (good2), ktorý uspeje;
// onSwitch reason = "truncated json" (konkrétny dôvod, nie generic protocol error).
func TestCompleteWithFallback_TruncationWalkToNextMember(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {
			escResp(truncJSON, "stop", 10, 5),
			escResp(truncJSON, "stop", 10, 5),
			escResp(truncJSON, "stop", 10, 5),
		},
		"good2": {escResp(`{"action":"plan"}`, "stop", 20, 10)},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	var switches []string
	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm", "good2"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		func(from, to, reason string) { switches = append(switches, from+"→"+to+":"+reason) })
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (good2 má uspieť po truncation walk)", err)
	}
	if used != "good2" || resp.Content != `{"action":"plan"}` {
		t.Fatalf("used=%q content=%q, čakám good2 + plan", used, resp.Content)
	}
	if len(switches) != 1 || !strings.Contains(switches[0], "glm→good2") {
		t.Fatalf("switches=%v, čakám 1× glm→good2", switches)
	}
	if !strings.Contains(switches[0], "truncated json") {
		t.Fatalf("switch=%q, čakám reason 'truncated json'", switches[0])
	}
}

// TestCompleteWithFallback_MixedEscalationBudget — garbage+length (requirement) na 1.
// pokuse a truncated JSON (requirement) na oboch eskaláciách → SPOLOČNÝ budget: presne
// 3 HTTP cally (pokus 1 + 2 eskalácie), žiadny 4. pokus naprieč triedami; po
// vyčerpaní honest error poslednej triedy (truncated JSON) → walk →
// ErrLLMUnavailable. Overuje, že triedy NEmajú oddelené budgety (garbage nezje
// vlastné 2 a truncated ďalšie 2).
func TestCompleteWithFallback_MixedEscalationBudget(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			_, _ = io.WriteString(w, escLenGarbage) // pokus 1: length+garbage → eskalácia
			return
		}
		// eskalácia 1 AJ 2: truncated JSON → obe eskalovateľné, budget sa minie.
		_, _ = io.WriteString(w, escResp(truncJSON, "stop", 10, 5))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err == nil {
		t.Fatal("čakám vyčerpanie SPOLOČNÉHO escalation budgetu (max 2 re-try)")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("err=%v, čakám ErrLLMUnavailable", err)
	}
	if used != "" {
		t.Fatalf("used=%q, čakám \"\" (budget vyčerpaný pred valid odpoveďou)", used)
	}
	if calls != 3 {
		t.Fatalf("HTTP callov=%d, čakám 3 (pokus 1 + 2 eskalácie; žiadny 4. pokus)", calls)
	}
	// Posledná trieda = truncated JSON → honest reason nesie truncated text.
	if !strings.Contains(err.Error(), "truncated JSON output") {
		t.Fatalf("err=%v, čakám honest reason poslednej triedy (truncated JSON)", err)
	}
}

// TestCompleteWithFallback_TypeErrorNotEscalated — NEGATÍVNY GUARD: balanced JSON
// s type-errorom (timeline ako objekt — live prípad AK2) NIE je truncation
// eskalácia. completeWithEscalation vráti content (úspech na tejto vrstve); opravu
// robí repair path downstream (parseWithRepair). Presne 1 HTTP call (žiadny re-try).
func TestCompleteWithFallback_TypeErrorNotEscalated(t *testing.T) {
	typeErrContent := `{"action":"final_report","final_report":{"history":{"timeline":{"t":"x"}}}}`
	srv := escalationServer(t, map[string][]string{
		"glm": {
			escResp(typeErrContent, "stop", 10, 5),
			escGoodStop, // NEMÁ byť dosiahnuté (žiadna eskalácia)
		},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (type-error nie je LLM chyba)", err)
	}
	if used != "glm" {
		t.Fatalf("used=%q, čakám glm", used)
	}
	if resp.Content != typeErrContent {
		t.Fatalf("content=%q, čakám PÔVODNÝ type-error output (žiadny re-try)", resp.Content)
	}
	if resp.TokensIn != 10 || resp.TokensOut != 5 {
		t.Fatalf("tokens=%d/%d, čakám 10/5 (presne 1 pokus)", resp.TokensIn, resp.TokensOut)
	}
}

// TestCompleteWithFallback_ErrorStringDriftStillEscalates — error-string drift:
// odrezaný JSON so stop finish_reason a nevybalansovanými zátvorkami → eskalácia
// cez brace heuristiku (nie cez canonical error text). Hedge proti Go-version
// string driftu (frozen spec F1).
func TestCompleteWithFallback_ErrorStringDriftStillEscalates(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {
			escResp(`{"action":"finding","finding":"`, "stop", 10, 5), // unbalanced, stop
			escResp(`{"action":"plan"}`, "stop", 20, 10),
		},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v (brace heuristika má eskalovať)", err)
	}
	if used != "glm" || resp.Content != `{"action":"plan"}` {
		t.Fatalf("used=%q content=%q, čakám glm + plan", used, resp.Content)
	}
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
