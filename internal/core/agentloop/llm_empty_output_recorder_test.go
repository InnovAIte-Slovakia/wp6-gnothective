// review finding F4b + AK-5 (class rozmer) — gnothective_llm_empty_output_total
// {model,role,class} seam testy. httptest servery (žiadne živé LLM): overujú, že
// klasifikácia prázdneho výstupu emituje PRESNE jednu observáciu na klasifikačnom
// choke pointe (escalateWithConfig) s bounded labelmi model+role+class, že
// 3-triedna taxonómia sedí (E-stop = stop+prázdny content s ľubovoľným
// reasoningom, E-length = length+prázdny content, E-transport = timeout/5xx na
// walk site), že iné triedy (length+garbage, garbled stop) a happy path
// NEemitujú nič, že chýbajúci seam je no-op (nil-seam kultúra) a že role label
// sa normalizuje na "unknown". Wire request NESMIE obsahovať role pole (Role je
// len metrický label, nie súčasť requestu).
package agentloop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// fakeLLMEmptyOutputRecorder — capture RecordLLMEmptyOutput volaní
// seam je one-way; testy overujú počet + label trojice).
type fakeLLMEmptyOutputRecorder struct {
	calls []llmEmptyCall
}

type llmEmptyCall struct {
	model string
	role  string
	class string
}

func (f *fakeLLMEmptyOutputRecorder) RecordLLMEmptyOutput(_ context.Context, model, role, class string) {
	f.calls = append(f.calls, llmEmptyCall{model: model, role: role, class: class})
}

// escRespUsage — JSON odpoveď completion s usage.completion_tokens_details.
// reasoning_tokens (E-length signature: reasoning_tokens>0 pri prázdnom contente
// + finish_reason=length; review finding D1).
func escRespUsage(content, finishReason string, pt, ct, rt int) string {
	return fmt.Sprintf(`{"choices":[{"message":{"content":%q},"finish_reason":%q}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"completion_tokens_details":{"reasoning_tokens":%d}}}`,
		content, finishReason, pt, ct, rt)
}

// TestEmptyOutputClass_Taxonomy — pure klasifikátor (D1): bounded trieda pre
// prázdny content (vrátane whitespace-only), nezávislá od reasoning_content
// (E-stop "ANY reasoning_content") a od reasoning_tokens (E-length signature sa
// loguje, negatuje). Non-empty garbage ostáva escLengthGarbage (walk/escalation
// flow nezmenený, žiadna empty-output observácia).
func TestEmptyOutputClass_Taxonomy(t *testing.T) {
	cases := []struct {
		name     string
		resp     LLMResponse
		wantCLS  string
		wantOK   bool
		wantEsc  escalationClass
		wantEscO bool
	}{
		{"stop empty (reasoning present)", LLMResponse{Content: "", FinishReason: "stop"}, EmptyOutputClassStop, true, escStopEmpty, true},
		{"stop empty (zero reasoning)", LLMResponse{Content: "", FinishReason: "stop"}, EmptyOutputClassStop, true, escStopEmpty, true},
		{"stop whitespace-only", LLMResponse{Content: "   \n\t", FinishReason: "stop"}, EmptyOutputClassStop, true, escStopEmpty, true},
		{"length empty (reasoning_tokens>0)", LLMResponse{Content: "", FinishReason: "length", CompletionTokens: 800, ReasoningTokens: 700}, EmptyOutputClassLength, true, escLengthGarbage, true},
		{"length whitespace-only", LLMResponse{Content: "  ", FinishReason: "length"}, EmptyOutputClassLength, true, escLengthGarbage, true},
		{"length garbage non-empty", LLMResponse{Content: "... ---", FinishReason: "length"}, "", false, escLengthGarbage, true},
		{"garbled stop non-empty", LLMResponse{Content: "!!!", FinishReason: "stop"}, "", false, 0, false},
		{"sane content", LLMResponse{Content: "GOOD", FinishReason: "stop"}, "", false, 0, false},
		{"unknown finish_reason empty", LLMResponse{Content: "", FinishReason: ""}, "", false, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls, ok := emptyOutputClass(tc.resp)
			if cls != tc.wantCLS || ok != tc.wantOK {
				t.Fatalf("emptyOutputClass = (%q,%v), čakám (%q,%v)", cls, ok, tc.wantCLS, tc.wantOK)
			}
			esc, escOK := escalationReason(tc.resp)
			if esc != tc.wantEsc || escOK != tc.wantEscO {
				t.Fatalf("escalationReason = (%v,%v), čakám (%v,%v) — eskalation flow sa NESMIE zmeniť",
					esc, escOK, tc.wantEsc, tc.wantEscO)
			}
		})
	}
}

// TestRecordLLMEmptyOutput_EmptyStopIncrementsOnce — empty-stop (content="" +
// finish_reason=stop) → presne 1 observácia s class=E-stop, model = model, ktorý
// vrátil prázdny výstup, role = rola requestu. Reasoning prítomný AJ prázdny —
// obe sú E-stop (AK-5 interpretácia: ANY reasoning_content).
func TestRecordLLMEmptyOutput_EmptyStopIncrementsOnce(t *testing.T) {
	cases := []struct {
		name string
		resp string
	}{
		{"reasoning-heavy", escRespReasoning("", "model premýšľal celý budget", "stop", 10, 5)},
		{"zero-reasoning", escRespReasoning("", "", "stop", 10, 5)},
		{"whitespace-content", escRespReasoning("   ", "x", "stop", 10, 5)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var bodies []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(raw))
				_, _ = io.WriteString(w, tc.resp)
			}))
			defer srv.Close()
			c := NewLiteLLMClient(srv.URL, "lead", testKey)
			rec := &fakeLLMEmptyOutputRecorder{}

			_, err := c.CompleteWithEscalation(context.Background(), "glm", LLMRequest{
				Messages:    []ChatMessage{{Content: "q"}},
				Role:        string(modelconfig.RoleLead),
				llmEmptyRec: rec,
			})
			if err == nil {
				t.Fatal("empty-stop má vrátiť honest error")
			}
			if len(rec.calls) != 1 {
				t.Fatalf("observácií=%d (%+v), čakám 1 (empty-stop event)", len(rec.calls), rec.calls)
			}
			got := rec.calls[0]
			if got.model != "glm" || got.role != "lead" || got.class != EmptyOutputClassStop {
				t.Fatalf("labely=%+v, čakám model=glm role=lead class=%s", got, EmptyOutputClassStop)
			}
			// Role je metrický label, NIE wire pole.
			if len(bodies) != 1 {
				t.Fatalf("HTTP callov=%d, čakám 1 (S1: žiadny retry)", len(bodies))
			}
			var wire map[string]any
			if err := json.Unmarshal([]byte(bodies[0]), &wire); err != nil {
				t.Fatalf("wire telo nie je JSON: %v", err)
			}
			if _, ok := wire["Role"]; ok {
				t.Fatalf("wire telo obsahuje Role pole (musí byť len metrický label): %s", bodies[0])
			}
		})
	}
}

// TestRecordLLMEmptyOutput_LengthEmptyFirstAttempt — finish_reason=length +
// prázdny content (reasoning_tokens>0) → class=E-length; eskalation flow ostáva
// NEZMENENÝ (re-try prebehne a uspeje), takže event = práve 1.
func TestRecordLLMEmptyOutput_LengthEmptyFirstAttempt(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {escRespUsage("", "length", 10, 800, 700), escResp("GOOD", "stop", 20, 10)},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	rec := &fakeLLMEmptyOutputRecorder{}

	resp, err := c.CompleteWithEscalation(context.Background(), "glm", LLMRequest{
		Messages:    []ChatMessage{{Content: "q"}},
		Role:        string(modelconfig.RoleLead),
		llmEmptyRec: rec,
	})
	if err != nil {
		t.Fatalf("E-length má pokračovať existujúcou eskaláciou a uspieť: %v", err)
	}
	if resp.Content != "GOOD" {
		t.Fatalf("content=%q, čakám GOOD (eskalácia zachovaná)", resp.Content)
	}
	if len(rec.calls) != 1 || rec.calls[0].class != EmptyOutputClassLength {
		t.Fatalf("observácie=%+v, čakám 1× class=%s", rec.calls, EmptyOutputClassLength)
	}
	if rec.calls[0].model != "glm" || rec.calls[0].role != "lead" {
		t.Fatalf("labely=%+v, čakám model=glm role=lead", rec.calls[0])
	}
}

// TestRecordLLMEmptyOutput_EscalationPathRecordsLength — re-klasifikácia v
// eskalation slučke (prvý pokus length+garbage bez eventu → eskalácia vráti
// length+prázdny content) emituje E-length; ďalšia eskalácia uspeje. Celkovo 1.
func TestRecordLLMEmptyOutput_EscalationPathRecordsLength(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {escLenGarbage, escRespUsage("", "length", 10, 900, 800), escResp("GOOD", "stop", 20, 10)},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	rec := &fakeLLMEmptyOutputRecorder{}

	_, err := c.CompleteWithEscalation(context.Background(), "glm", LLMRequest{
		Messages:    []ChatMessage{{Content: "q"}},
		Role:        string(modelconfig.RoleSearch),
		llmEmptyRec: rec,
	})
	if err != nil {
		t.Fatalf("eskalácia má uspieť na 2. re-try: %v", err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("observácií=%d (%+v), čakám 1 (E-length z re-klasifikácie)", len(rec.calls), rec.calls)
	}
	if rec.calls[0].class != EmptyOutputClassLength || rec.calls[0].role != "search" {
		t.Fatalf("labely=%+v, čakám class=%s role=search", rec.calls[0], EmptyOutputClassLength)
	}
}

// TestRecordLLMEmptyOutput_TransportWalk5xx — 5xx člena reťaze → class=
// E-transport s modelom zlyhaného člena (walk site, D2); fallback na ďalší člen
// uspeje (sémantika walku nezmenená).
func TestRecordLLMEmptyOutput_TransportWalk5xx(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"good": {escResp("GOOD", "stop", 20, 10)},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	rec := &fakeLLMEmptyOutputRecorder{}

	_, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"bad", "good"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: string(modelconfig.RoleAnalyze), llmEmptyRec: rec},
		nil)
	if err != nil || used != "good" {
		t.Fatalf("used=%q err=%v, čakám fallback na good", used, err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("observácií=%d (%+v), čakám 1 (transportný člen)", len(rec.calls), rec.calls)
	}
	if got := rec.calls[0]; got.model != "bad" || got.role != "analyze" || got.class != EmptyOutputClassTransport {
		t.Fatalf("labely=%+v, čakám model=bad role=analyze class=%s", got, EmptyOutputClassTransport)
	}
}

// TestRecordLLMEmptyOutput_TransportWalkTimeout — timeout člena reťaze
// (context deadline) → class=E-transport; člen, ktorý uspeje, sa NEMERIA.
func TestRecordLLMEmptyOutput_TransportWalkTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "slow" {
			time.Sleep(200 * time.Millisecond)
			_, _ = io.WriteString(w, escResp("", "stop", 1, 1))
			return
		}
		_, _ = io.WriteString(w, escResp("GOOD", "stop", 20, 10))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithTimeout(20*time.Millisecond))
	rec := &fakeLLMEmptyOutputRecorder{}

	_, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"slow", "fast"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: string(modelconfig.RoleLead), llmEmptyRec: rec},
		nil)
	if err != nil || used != "fast" {
		t.Fatalf("used=%q err=%v, čakám fallback na fast po timeoute", used, err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("observácií=%d (%+v), čakám 1 (timeout člen)", len(rec.calls), rec.calls)
	}
	if got := rec.calls[0]; got.model != "slow" || got.class != EmptyOutputClassTransport {
		t.Fatalf("labely=%+v, čakám model=slow class=%s", got, EmptyOutputClassTransport)
	}
}

// TestRecordLLMEmptyOutput_NoIncrementOtherOutcomes — iné triedy a happy path
// NESMÚ inkrementovať: sane content, garbled stop (non-empty garbage),
// length+garbage (retry trieda, non-empty content).
func TestRecordLLMEmptyOutput_NoIncrementOtherOutcomes(t *testing.T) {
	cases := []struct {
		name string
		resp string
	}{
		{"sane content", escResp("GOOD", "stop", 20, 10)},
		{"garbled stop", escResp("!!!", "stop", 1, 1)},
		{"length garbage", escLenGarbage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.resp)
			}))
			defer srv.Close()
			c := NewLiteLLMClient(srv.URL, "lead", testKey)
			rec := &fakeLLMEmptyOutputRecorder{}

			_, _ = c.CompleteWithEscalation(context.Background(), "glm", LLMRequest{
				Messages:    []ChatMessage{{Content: "q"}},
				Role:        string(modelconfig.RoleLead),
				llmEmptyRec: rec,
			})
			if len(rec.calls) != 0 {
				t.Fatalf("%s: observácií=%d (%+v), čakám 0 (nie prázdny výstup)", tc.name, len(rec.calls), rec.calls)
			}
		})
	}
}

// TestRecordLLMEmptyOutput_NilSeamNoOp — nil recorder = no-op (nil-seam
// kultúra): empty-stop prejde normálnym honest-error chodom bez paniky.
func TestRecordLLMEmptyOutput_NilSeamNoOp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, escResp("", "stop", 10, 5))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	if _, err := c.CompleteWithEscalation(context.Background(), "glm", LLMRequest{
		Messages: []ChatMessage{{Content: "q"}},
	}); err == nil {
		t.Fatal("empty-stop má vrátiť honest error (nil seam nemení správanie)")
	}
}

// TestRecordLLMEmptyOutput_UnknownRoleNormalized — request bez Role (priame
// volania mimo chatWithSlot) → bounded label role="unknown" (žiadny prázdny
// label, §2.8 kardinalita).
func TestRecordLLMEmptyOutput_UnknownRoleNormalized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, escResp("", "stop", 10, 5))
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	rec := &fakeLLMEmptyOutputRecorder{}

	_, _ = c.CompleteWithEscalation(context.Background(), "glm", LLMRequest{
		Messages:    []ChatMessage{{Content: "q"}},
		llmEmptyRec: rec,
	})
	if len(rec.calls) != 1 || rec.calls[0].role != roleLabelUnknown {
		t.Fatalf("observácie=%+v, čakám 1× role=%q", rec.calls, roleLabelUnknown)
	}
	if rec.calls[0].class != EmptyOutputClassStop {
		t.Fatalf("class=%q, čakám %q", rec.calls[0].class, EmptyOutputClassStop)
	}
}

// TestRecordLLMEmptyOutput_PlumbingViaChatWithSlot — seam je prepojená z
// Config.LLMEmptyOutputRecorder cez chatWithSlot do requestu (rovnaká per-request
// kópia ako soEnvRec), takže empty-stop na produkčnej ceste (chain vetva) emituje
// observáciu s rolou z requestu.
func TestRecordLLMEmptyOutput_PlumbingViaChatWithSlot(t *testing.T) {
	srv := escalationServer(t, map[string][]string{
		"glm": {escResp("", "stop", 10, 5)},
	})
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	rec := &fakeLLMEmptyOutputRecorder{}
	loop := NewAgentLoop(Config{LLMClient: c, LLMEmptyOutputRecorder: rec})

	_, _, _ = loop.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Role: string(modelconfig.RoleLead)},
		[]string{"glm"})
	if len(rec.calls) != 1 {
		t.Fatalf("observácií=%d (%+v), čakám 1 cez chatWithSlot plumbing", len(rec.calls), rec.calls)
	}
	if got := rec.calls[0]; got.model != "glm" || got.role != "lead" || got.class != EmptyOutputClassStop {
		t.Fatalf("labely=%+v, čakám model=glm role=lead class=%s", got, EmptyOutputClassStop)
	}
}

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding AK-5/D1: per-class testy — E-stop s reasoningom aj bez, E-stop whitespace boundary, E-length prvý pokus + re-klasifikácia v eskalácii, E-transport 5xx + timeout na walk site, length+garbage ostáva escLengthGarbage; fake recorder nesie class).
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
