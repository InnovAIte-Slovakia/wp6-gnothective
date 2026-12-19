// Health probe + fallback walk unit testy (requirement #28, deliverables 3+4).
// httptest servery (žiadne živé LLM): overujú 2+2 sondu (contains "4"), garbage
// pravidlo, fallback prepiny (onSwitch + dôvod), vyčerpanie reťaze →
// ErrLLMUnavailable, a behavior-preserving single-Complete cestu bez reťaze.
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
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// --- Probe ---

// TestProbe_Healthy: 200 content "4" → nil (sonda prešla).
func TestProbe_Healthy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// v1.2: healthy vyžaduje finish_reason ∈ {stop,length} (tu stop) + "4".
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"sure, 2+2=4"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "gnot-agent", testKey)
	if err := c.Probe(context.Background(), "gnot-agent"); err != nil {
		t.Fatalf("Probe healthy = %v", err)
	}
}

// TestProbe_Garbage: 200 content bez "4" → chyba (unhealthy).
func TestProbe_Garbage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// v1.2 garbage case: HTTP 200 + finish_reason=stop + content bez "4"
		// a nie length → unhealthy (endpoint skipped).
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"xyz waffle"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "m", testKey)
	if err := c.Probe(context.Background(), "m"); err == nil {
		t.Fatalf("Probe garbage: čakám chybu (content bez 4)")
	}
}

// TestProbe_EmptyNoChoices: 200 bez choices → chyba.
func TestProbe_EmptyNoChoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1}}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "m", testKey)
	if err := c.Probe(context.Background(), "m"); err == nil {
		t.Fatalf("Probe no-choices: čakám chybu")
	}
}

// TestProbe_Non2xx: 500 → chyba (unhealthy).
func TestProbe_Non2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "m", testKey)
	if err := c.Probe(context.Background(), "m"); err == nil {
		t.Fatalf("Probe 500: čakám chybu")
	}
}

// TestProbe_V1_2_Semantics — frozen spec v1.2 (D7) health pravidlo: healthy iff
// HTTP 200 AND finish_reason ∈ {stop,length} AND (content/reasoning obsahuje "4"
// OR finish_reason=length + concat alnum = sane-but-truncated). Tabuľka pokrýva
// všetky v1.2 case-y: reasoning-only "4" (stop), sane-truncated (length, bez "4"),
// garbage "!!!" (stop) → unhealthy, prázdne telo → unhealthy.
func TestProbe_V1_2_Semantics(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		healthy bool
	}{
		{"reasoning_only_4_stop", 200, `{"choices":[{"message":{"content":null,"reasoning_content":"uvažujem...4"},"finish_reason":"stop"}]}`, true},
		{"sane_truncated_length_no4", 200, `{"choices":[{"message":{"content":null,"reasoning_content":"2+2 je príklad"},"finish_reason":"length"}]}`, true},
		{"garbage_bang_stop", 200, `{"choices":[{"message":{"content":"!!!","reasoning_content":""},"finish_reason":"stop"}]}`, false},
		{"garbage_length_empty", 200, `{"choices":[{"message":{"content":"","reasoning_content":""},"finish_reason":"length"}]}`, false},
		{"content_4_stop", 200, `{"choices":[{"message":{"content":"sure 4"},"finish_reason":"stop"}]}`, true},
		{"unknown_finish_reason", 200, `{"choices":[{"message":{"content":"4"},"finish_reason":"weird"}]}`, false},
		{"non200", 500, ``, false},
		{"empty_body", 200, `{}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c := NewLiteLLMClient(srv.URL, "m", testKey)
			err := c.Probe(context.Background(), "m")
			if tc.healthy && err != nil {
				t.Fatalf("%s: čakám healthy, Probe=%v (body=%s)", tc.name, err, tc.body)
			}
			if !tc.healthy && err == nil {
				t.Fatalf("%s: čakám unhealthy, Probe=nil (body=%s)", tc.name, tc.body)
			}
		})
	}
}

// --- isGarbage ---

// TestIsGarbage: prázdny/punctuation → garbage; alnum → nie.
func TestIsGarbage(t *testing.T) {
	cases := map[string]bool{
		"":              true,
		"   \n\t":       true,
		"... --- ()":    true,
		"4":             false,
		"ok":            false,
		"reasoning: 42": false,
	}
	for in, want := range cases {
		if got := isGarbage(in); got != want {
			t.Fatalf("isGarbage(%q)=%v, čakám %v", in, got, want)
		}
	}
}

// --- CompleteWithFallback ---

// modelServer: vracia garbage (200 "xyz") pre garbageModel, inak OK content.
// pre errModel vracia non-2xx.
func modelServer(t *testing.T, garbageModel, errModel string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == errModel {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if body.Model == garbageModel {
			// garbage = content BEZ alfanumerických run (rozbitý deployment).
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"... ---"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"GOOD"}}]}`)
	}))
}

// TestCompleteWithFallback_SwitchOnGarbage: primary garbage → fallback (GOOD),
// onSwitch volaný raz s reason "garbage output", usedModel=fallback.
func TestCompleteWithFallback_SwitchOnGarbage(t *testing.T) {
	srv := modelServer(t, "bad-model", "")
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	var switches []string
	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"bad-model", "good-model"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		func(from, to, reason string) { switches = append(switches, from+"→"+to+":"+reason) })
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if resp.Content != "GOOD" {
		t.Fatalf("content=%q, čakám GOOD (fallback)", resp.Content)
	}
	if used != "good-model" {
		t.Fatalf("used=%q, čakám good-model", used)
	}
	if len(switches) != 1 || !strings.Contains(switches[0], "garbage output") {
		t.Fatalf("switches=%v, čakám 1× garbage output", switches)
	}
	if !strings.Contains(switches[0], "bad-model→good-model") {
		t.Fatalf("switch=%q, čakám bad-model→good-model", switches[0])
	}
}

// TestCompleteWithFallback_SwitchOnHTTPError: primary 500 → fallback OK,
// onSwitch reason "http error".
func TestCompleteWithFallback_SwitchOnHTTPError(t *testing.T) {
	srv := modelServer(t, "", "bad-model")
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	var switches []string
	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"bad-model", "good-model"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		func(from, to, reason string) { switches = append(switches, from+"→"+to+":"+reason) })
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if resp.Content != "GOOD" || used != "good-model" {
		t.Fatalf("content=%q used=%q", resp.Content, used)
	}
	if len(switches) != 1 || !strings.Contains(switches[0], "http error") {
		t.Fatalf("switches=%v, čakám 1× http error", switches)
	}
}

// TestCompleteWithFallback_Exhausted: celá reťaz garbage/500 → ErrLLMUnavailable
// (zachovaná llm_unavailable klasifikácia).
func TestCompleteWithFallback_Exhausted(t *testing.T) {
	srv := modelServer(t, "bad1", "bad2")
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"bad1", "bad2"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err == nil {
		t.Fatalf("čakám chybu pri vyčerpaní reťaze")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("err=%v, čakám ErrLLMUnavailable (llm_unavailable intact)", err)
	}
	if used != "" {
		t.Fatalf("used=%q, čakám \"\"", used)
	}
}

// TestCompleteWithFallback_AllGarbageExhausts — D4: reťazec ktorého VŠETKY
// členy vrátia HTTP 200 + garbage output (bez alfanumerického runu) sa tiež
// vyčerpá na ErrLLMUnavailable (nie je potrebný hard-fail/HTTP chyba). Overuje
// že garbage-output je dôvod na switch a po poslednom garbage člene niet kam
// prepnúť → exhaustion (llm_unavailable intact).
func TestCompleteWithFallback_AllGarbageExhausts(t *testing.T) {
	// garbage pre KAŽDÝ model (200, content bez alnum).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"... --- !!!"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	_, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"g1", "g2"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil)
	if err == nil {
		t.Fatalf("čakám vyčerpanie reťaze samých garbage-outputov")
	}
	if !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("err=%v, čakám ErrLLMUnavailable (all-garbage exhaustion, llm_unavailable intact)", err)
	}
	if used != "" {
		t.Fatalf("used=%q, čakám \"\" (žiadny člen neuspel)", used)
	}
}

// TestCompleteWithFallback_Timeout: primary timeout → fallback OK.
func TestCompleteWithFallback_Timeout(t *testing.T) {
	// primary: pomalý (timeout), fallback: okamžitý GOOD.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "slow" {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"GOOD"}}]}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithTimeout(100*time.Millisecond))

	var switches []string
	resp, used, err := c.CompleteWithFallback(context.Background(),
		[]string{"slow", "fast"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		func(from, to, reason string) { switches = append(switches, from+"→"+to+":"+reason) })
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if resp.Content != "GOOD" || used != "fast" {
		t.Fatalf("content=%q used=%q", resp.Content, used)
	}
	if len(switches) != 1 || !strings.Contains(switches[0], "timeout") {
		t.Fatalf("switches=%v, čakám 1× timeout", switches)
	}
}

// TestCompleteWithFallback_NoChain: prázdny reťazec → single Complete
// (behavior-preserving pre nekonfigurovaný requirement).
func TestCompleteWithFallback_NoChain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"SOLO"}}]}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	resp, used, err := c.CompleteWithFallback(context.Background(), nil,
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback(none) = %v", err)
	}
	if resp.Content != "SOLO" {
		t.Fatalf("content=%q, čakám SOLO", resp.Content)
	}
	if used != "lead" {
		t.Fatalf("used=%q, čakám lead (c.model)", used)
	}
}

// TestCompleteWithFallback_PrimaryEqualsFallback: [m, m] → model skúšaný raz
// (dedup), nie dvakrát (quorum kolízia).
func TestCompleteWithFallback_PrimaryEqualsFallback(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"GOOD"}}]}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "m", testKey)
	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"m", "m"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, nil)
	if err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if calls != 1 {
		t.Fatalf("model volaný %d×, čakám 1× (dedup primary==fallback)", calls)
	}
}

// TestProbe_RawBodyMaxTokens — D8: overuje, že v1.2 max_tokens=256 je skutočne
// serializovaný na wire (nie len v pamäti, kde D1-fix držal len lokálny literál).
// Chytí SUROVÉ bajty probe POST tela priamym čítaním r.Body (nie decode do
// structu — ten by neznáme/omitempty polia preskočil) a tvrdí, že JSON obsahuje
// "max_tokens":256 AJ "2+2" user správu. Mock-only (httptest), žiadne živé LLM.
func TestProbe_RawBodyMaxTokens(t *testing.T) {
	var bodyBytes []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ = io.ReadAll(r.Body)
		// healthy odpoveď, aby Probe prešlo a telo sa skutočne odoslalo.
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"4"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "gnot-agent", testKey)
	if err := c.Probe(context.Background(), "gnot-agent"); err != nil {
		t.Fatalf("Probe = %v", err)
	}
	body := string(bodyBytes)
	if !strings.Contains(body, `"max_tokens":256`) {
		t.Fatalf("probe telo neobsahuje serializované max_tokens=256 (v1.2 D1): %s", body)
	}
	if !strings.Contains(body, `"content":"2+2"`) {
		t.Fatalf("probe telo neobsahuje 2+2 user správu: %s", body)
	}
}

// captureLogger — Logger seam zachytávajúci (msg, fields) pre assertion
// side-effect logov (W1/W2 #79). Warn ukladá do slice; testy volajú sekvenčne.
type captureLogger struct {
	warns []capturedLog
}

type capturedLog struct {
	msg    string
	fields map[string]any
}

func (c *captureLogger) Info(string, map[string]any)  {}
func (c *captureLogger) Error(string, map[string]any) {}
func (c *captureLogger) Warn(msg string, fields map[string]any) {
	c.warns = append(c.warns, capturedLog{msg: msg, fields: fields})
}

// findWarn — prvý záznam s daným msg (nil ak žiadny).
func (c *captureLogger) findWarn(msg string) *capturedLog {
	for i := range c.warns {
		if c.warns[i].msg == msg {
			return &c.warns[i]
		}
	}
	return nil
}

// lastWarn — posledný záznam s daným msg (nil ak žiadny). Walk emituje WARN
// na dvoch úrovniach (per-member honest error + chain-level exhaustion), takže
// testy na "konci reťaze" musia čítať posledný, nie prvý.
func (c *captureLogger) lastWarn(msg string) *capturedLog {
	for i := len(c.warns) - 1; i >= 0; i-- {
		if c.warns[i].msg == msg {
			return &c.warns[i]
		}
	}
	return nil
}

// TestCompleteWithFallback_ExhaustedLogsWarn — W1 (#79): vyčerpanie reťaze
// emituje "llm_fallback_exhausted" WARN na DVOH úrovniach: (1) per-member
// honest error garbage site (last_model = člen s garbage), (2) chain-level
// exhaustion site (last_model = posledný skúšaný člen, reason = jeho dôvod).
// Assertuje obe — inak by test nezachytil silent path z live behu 8508.
func TestCompleteWithFallback_ExhaustedLogsWarn(t *testing.T) {
	srv := modelServer(t, "bad1", "bad2") // bad1 = garbage, bad2 = 500
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))

	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"bad1", "bad2"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, nil)
	if err == nil {
		t.Fatalf("čakám vyčerpanie reťaze")
	}
	// (2) chain-level exhaustion: posledný skúšaný člen = bad2 (500 → http error).
	end := cap.lastWarn("llm_fallback_exhausted")
	if end == nil {
		t.Fatalf("chýba WARN llm_fallback_exhausted (zachytené: %+v)", cap.warns)
	}
	if end.fields["last_model"] != "bad2" {
		t.Fatalf("exhaustion last_model=%v, čakám bad2", end.fields["last_model"])
	}
	if end.fields["models_tried"] != 2 {
		t.Fatalf("models_tried=%v, čakám 2", end.fields["models_tried"])
	}
	if end.fields["last_reason"] != "http error" {
		t.Fatalf("last_reason=%v, čakám http error", end.fields["last_reason"])
	}
	if _, ok := end.fields["err"]; !ok {
		t.Fatalf("chýba err field: %+v", end.fields)
	}
	// (1) per-member garbage honest-error site: last_model = bad1 + raw vzorka.
	first := cap.findWarn("llm_fallback_exhausted")
	if first.fields["last_model"] != "bad1" {
		t.Fatalf("per-member last_model=%v, čakám bad1", first.fields["last_model"])
	}
	if first.fields["last_reason"] != "garbage output" {
		t.Fatalf("per-member last_reason=%v, čakám garbage output", first.fields["last_reason"])
	}
}

// TestCompleteWithEscalation_ExhaustedLogsWarn — W1 (#79): vyčerpaný eskalation
// budget (truncated JSON × 3 pokusy) emituje "llm_fallback_exhausted" WARN s
// last_reason z honestError() (truncated JSON text).
func TestCompleteWithEscalation_ExhaustedLogsWarn(t *testing.T) {
	// Odrezaný JSON (parse zlyhá + nevybalansované zátvorky) pre každý pokus →
	// eskalácia beží (2×) → honest error (walk).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"action\": \"final_report\", \"timeline\": [\"a\""},"finish_reason":"length"}]}`)
	}))
	defer srv.Close()
	cap := &captureLogger{}
	c := NewLiteLLMClient(srv.URL, "lead", testKey, WithLogger(cap))

	_, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"t1"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, nil)
	if err == nil {
		t.Fatalf("čakám chybu po vyčerpaní eskalácií")
	}
	got := cap.findWarn("llm_fallback_exhausted")
	if got == nil {
		t.Fatalf("chýba WARN llm_fallback_exhausted (zachytené: %+v)", cap.warns)
	}
	reason, _ := got.fields["last_reason"].(string)
	if !strings.Contains(reason, "truncated JSON") {
		t.Fatalf("last_reason=%q, čakám 'truncated JSON'", reason)
	}
	if got.fields["last_model"] != "t1" {
		t.Fatalf("last_model=%v, čakám t1", got.fields["last_model"])
	}
}

// TestRun_TurnCapLogsLeadRunFailed — W2 (#79): turn cap bez final_report emituje
// "lead_run_failed" WARN (err text + turn) pred návratom ErrLoopTurnCap.
func TestRun_TurnCapLogsLeadRunFailed(t *testing.T) {
	// LLM vracia samé plan akcie (netoolová slučka) → turn cap.
	llm := &fakeLLM{responses: []LLMResponse{
		{Content: `{"action":"plan","steps":["a"]}`},
		{Content: `{"action":"plan","steps":["b"]}`},
		{Content: `{"action":"plan","steps":["c"]}`},
	}}
	cap := &captureLogger{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, Logger: cap, TurnCap: 2, ReportSink: sink})

	out := loop.Run(context.Background(), investigate.ExecutionInput{InvestigationID: "inv-w2"})
	if out.Err == nil {
		t.Fatalf("čakám ErrLoopTurnCap")
	}
	if !errors.Is(out.Err, ErrLoopTurnCap) {
		t.Fatalf("err=%v, čakám ErrLoopTurnCap", out.Err)
	}
	// review finding D2 (#217): turn-cap stall report nesie data_limited + klasifikovaný
	// dôvod (ErrLoopTurnCap → protocol_error, golden taxonómia).
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (turn-cap syntetizovaný report)", sink.calls)
	}
	assertStallReportSurfaced(t, sink.reports[0], string(investigate.StallReasonProtocolError))
	got := cap.findWarn("lead_run_failed")
	if got == nil {
		t.Fatalf("chýba WARN lead_run_failed (zachytené: %+v)", cap.warns)
	}
	if got.fields["turn"] == nil {
		t.Fatalf("chýba turn field: %+v", got.fields)
	}
	if got.fields["investigation_id"] != "inv-w2" {
		t.Fatalf("investigation_id=%v, čakám inv-w2", got.fields["investigation_id"])
	}
}

// TestCompleteWithFallback_RecoverySwitchBack: call 1 primary (500) → prepne na
// fallback (1 switch, reason "http error"); po zotavení primárneho modelu call 2
// začne znova na models[0] (walk je stateless) → primár slúži GOOD a NEprepína
// (onSwitch sa v calle 2 nevolá). D1: recovery = ďalší úspešný call na primári.
func TestCompleteWithFallback_RecoverySwitchBack(t *testing.T) {
	primFail := true // po zotavení (call 2) prepíme na false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "prim" && primFail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"GOOD"}}]}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	// call 1: prim 500 → fallback na good.
	var sw1 []string
	resp1, used1, err := c.CompleteWithFallback(context.Background(),
		[]string{"prim", "good"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		func(from, to, reason string) { sw1 = append(sw1, from+"→"+to+":"+reason) })
	if err != nil {
		t.Fatalf("call 1 = %v", err)
	}
	if resp1.Content != "GOOD" || used1 != "good" {
		t.Fatalf("call1 content=%q used=%q, čakám GOOD/good", resp1.Content, used1)
	}
	if len(sw1) != 1 || !strings.Contains(sw1[0], "http error") {
		t.Fatalf("call1 switches=%v, čakám 1× http error (prim→good)", sw1)
	}

	// recovery: prim opäť zdravý → walk začína models[0]=prim, žiadny fallback.
	primFail = false
	var sw2 []string
	resp2, used2, err := c.CompleteWithFallback(context.Background(),
		[]string{"prim", "good"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		func(from, to, reason string) { sw2 = append(sw2, from+"→"+to+":"+reason) })
	if err != nil {
		t.Fatalf("call 2 (recovery) = %v", err)
	}
	if resp2.Content != "GOOD" || used2 != "prim" {
		t.Fatalf("call2 content=%q used=%q, čakám GOOD/prim (návrat na primár)", resp2.Content, used2)
	}
	if len(sw2) != 0 {
		t.Fatalf("call2 switches=%v, čakám 0 switchov (prim zdravý, bez fallbacku)", sw2)
	}
}

// TestFallbackReason: priama tabuľka klasifikátora dôvodov prepinu (llm_fallback.go:
// 542-567). Each reason string exaktne: unknown (nil), timeout (deadline/canceled),
// http error (status), garbage output + truncated json (ErrProtocolError + text),
// protocol error (ErrProtocolError iný text), transport error (default). Nezávislá
// hodnota oproti integration testom — pokrýva inak neodchytané vetvy unknown,
// transport error a protocol error a pripína presné znenie každého dôvodu.
func TestFallbackReason(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil → unknown", nil, "unknown"},
		{"deadline → timeout", errors.New("context deadline exceeded"), "timeout"},
		{"canceled → timeout", context.Canceled, "timeout"},
		{"status → http error", errors.New("GET /v1/models: status 500"), "http error"},
		{"no choices → garbage output", fmt.Errorf("%w: response has no choices", ErrProtocolError), "garbage output"},
		{"truncated json → truncated json", fmt.Errorf("%w: truncated JSON output", ErrProtocolError), "truncated json"},
		{"protocol error (iný ErrProtocolError)", fmt.Errorf("%w: malformed response body", ErrProtocolError), "protocol error"},
		{"default → transport error", errors.New("connection refused"), "transport error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := fallbackReason(tc.err); got != tc.want {
				t.Fatalf("fallbackReason(%v)=%q, čakám %q", tc.err, got, tc.want)
			}
		})
	}
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
